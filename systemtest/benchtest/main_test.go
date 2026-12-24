// Licensed to Elasticsearch B.V. under one or more contributor
// license agreements. See the NOTICE file distributed with
// this work for additional information regarding copyright
// ownership. Elasticsearch B.V. licenses this file to you under
// the Apache License, Version 2.0 (the "License"); you may
// not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing,
// software distributed under the License is distributed on an
// "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY
// KIND, either express or implied.  See the License for the
// specific language governing permissions and limitations
// under the License.

package benchtest

import (
	"bufio"
	"compress/zlib"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest"
	"go.uber.org/zap/zaptest/observer"

	"github.com/elastic/apm-server/systemtest/benchtest/expvar"
)

func Test_warmup(t *testing.T) {
	type testCase struct {
		agents   int
		duration time.Duration
	}
	cases := []testCase{
		{1, 2 * time.Second},
		{4, 4 * time.Second},
	}
	for _, c := range cases {
		t.Run(fmt.Sprintf("%d_agent_%s", c.agents, c.duration.String()), func(t *testing.T) {
			var received atomic.Uint64
			var ongoingRequests atomic.Int64
			var closeOnce sync.Once
			atLeastOneRequest := make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/debug/vars" {
					// NOTE: There were cases in CI environment where this test handler reports idle
					// before any previous requests were even completed.
					select {
					case <-atLeastOneRequest:
						// Wait until there is at least one received request.
						output := fmt.Sprintf(`{"libbeat.output.events.active":%d}`, ongoingRequests.Load())
						_, _ = w.Write([]byte(output))
					default:
						// Prevent stopping the warmup before any requests are even received.
						_, _ = w.Write([]byte(`{"libbeat.output.events.active":1}`))
					}
					return
				}

				if !strings.HasPrefix(r.URL.Path, "/intake") {
					t.Logf("unhandled URL path received: %s", r.URL.Path)
					return
				}

				// Signal that there is at least one request received.
				closeOnce.Do(func() { close(atLeastOneRequest) })
				ongoingRequests.Add(1)
				defer func() {
					ongoingRequests.Add(-1)
				}()

				var reader io.Reader
				switch r.Header.Get("Content-Encoding") {
				case "deflate":
					zreader, err := zlib.NewReader(r.Body)
					if err != nil {
						http.Error(w, fmt.Sprintf("zlib.NewReader(): %v", err), 400)
						return
					}
					defer zreader.Close()
					reader = zreader
				default:
					reader = r.Body
				}
				scanner := bufio.NewScanner(reader)
				var localReceive uint64
				var readMeta bool
				for scanner.Scan() {
					if readMeta {
						localReceive++
					} else {
						readMeta = true
					}
				}
				if scanner.Err() != nil {
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				received.Add(localReceive)
				w.WriteHeader(http.StatusAccepted)
			}))

			t.Cleanup(srv.Close)
			err := warmup(zaptest.NewLogger(t, zaptest.Level(zap.InfoLevel)), c.agents, c.duration, srv.URL, "", "")
			assert.NoError(t, err)
			assert.Greater(t, received.Load(), uint64(c.agents))
		})
	}

	t.Run("logs_ignored_errors", func(t *testing.T) {
		// The first 3 intake requests return 503, the next ones succeed.
		var intakeRequests atomic.Int64
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/debug/vars" {
				_, _ = w.Write([]byte(`{"libbeat.output.events.active":0}`))
				return
			}
			_, _ = io.Copy(io.Discard, r.Body)
			if intakeRequests.Add(1) <= 3 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.WriteHeader(http.StatusAccepted)
		}))
		t.Cleanup(srv.Close)

		core, logs := observer.New(zap.InfoLevel)
		err := warmup(zap.New(core), 1, 2*time.Second, srv.URL, "", "")
		require.NoError(t, err)

		entries := logs.FilterMessage("warm-up ignored errors").All()
		require.Len(t, entries, 1)
		assert.Equal(t, map[string]int{"503": 3}, entries[0].ContextMap()["ignored_errors"])
	})

	t.Run("fails_on_other_server_errors", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasPrefix(r.URL.Path, "/intake") {
				_, _ = io.Copy(io.Discard, r.Body)
				w.WriteHeader(http.StatusInternalServerError)
			}
		}))
		t.Cleanup(srv.Close)

		err := warmup(zaptest.NewLogger(t, zaptest.Level(zap.InfoLevel)), 2, 4*time.Second, srv.URL, "", "")
		assert.Error(t, err)
	})
}

func Test_ignoredWarmupErrorType(t *testing.T) {
	// connReset has the same error chain as a failed POST to the intake
	// endpoint when the remote end resets the connection.
	connReset := &url.Error{Op: "Post", URL: "https://apm", Err: &net.OpError{
		Op: "write", Net: "tcp", Err: os.NewSyscallError("write", syscall.ECONNRESET),
	}}
	// An empty errType means that the warm-up does not ignore the error.
	for name, tc := range map[string]struct {
		err     error
		errType string
	}{
		"502":              {errors.New("cannot send batch: unexpected server error: 502"), "502"},
		"503":              {errors.New("cannot send batch: unexpected server error: 503"), "503"},
		"504":              {errors.New("cannot send batch: unexpected server error: 504"), "504"},
		"connection_reset": {fmt.Errorf("cannot send batch: %w", connReset), "connection_reset"},
		"eof":              {fmt.Errorf("cannot send batch: %w", &url.Error{Op: "Post", URL: "https://apm", Err: io.EOF}), "eof"},
		"unexpected_eof":   {fmt.Errorf("cannot send batch: %w", io.ErrUnexpectedEOF), "eof"},
		"deadline":         {fmt.Errorf("cannot send batch: %w", context.DeadlineExceeded), "deadline_exceeded"},
		"canceled":         {fmt.Errorf("cannot send batch: %w", context.Canceled), "canceled"},
		"500":              {errors.New("cannot send batch: unexpected server error: 500"), ""},
		"403":              {errors.New("cannot send batch: unexpected client error: 403"), ""},
		"connection_refused": {
			fmt.Errorf("cannot send batch: %w", os.NewSyscallError("connect", syscall.ECONNREFUSED)), "",
		},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.errType, ignoredWarmupErrorType(tc.err))
		})
	}
}

func Test_warmupErrors(t *testing.T) {
	start := time.Now()
	w := newWarmupErrors(start)
	w.add("502", start.Add(10*time.Second))
	w.add("502", start.Add(50*time.Second))
	w.add("deadline_exceeded", start.Add(90*time.Second))
	w.add("502", start.Add(150*time.Second))

	core, logs := observer.New(zap.InfoLevel)
	zap.New(core).Info("warm-up ignored errors", w.fields(start.Add(4*time.Minute))...)

	fields := logs.All()[0].ContextMap()
	assert.Equal(t, map[string]int{"502": 3, "deadline_exceeded": 1}, fields["ignored_errors"])
	assert.Equal(t, map[string][]int{
		"502":               {2, 0, 1, 0, 0},
		"deadline_exceeded": {0, 1, 0, 0, 0},
	}, fields["ignored_errors_per_minute"])
}

func TestAddExpvarMetrics(t *testing.T) {
	tests := []struct {
		name            string
		detailed        bool
		responseMetrics []string
		memstatsMetrics []string
		expectedEvents  int64
		expectedResult  map[string]float64
	}{
		{
			name:     "with false detailed flag and no error resp",
			detailed: false,
			responseMetrics: []string{
				`"libbeat.output.events.total": 10`,
				`"beat.runtime.goroutines": 4`,
				`"beat.memstats.rss": 1048576`,
				`"apm-server.otlp.grpc.metrics.response.errors.count": 0`,
			},
			expectedEvents: 10,
			expectedResult: map[string]float64{
				"events/sec": 10,
			},
		},
		{
			name:     "with false detailed flag and error resp",
			detailed: false,
			responseMetrics: []string{
				`"libbeat.output.events.total": 10`,
				`"beat.runtime.goroutines": 4`,
				`"beat.memstats.rss": 1048576`,
				`"apm-server.otlp.grpc.metrics.response.errors.count": 1`,
			},
			expectedEvents: 10,
			expectedResult: map[string]float64{
				"events/sec":          10,
				"error_responses/sec": 1,
			},
		},
		{
			name:     "with true detailed flag and error resp",
			detailed: true,
			responseMetrics: []string{
				`"libbeat.output.events.total": 24`,
				`"apm-server.processor.stream.accepted": 111`,
				`"apm-server.processor.stream.errors.invalid": 200`,
				`"apm-server.processor.stream.errors.toolarge": 300`,
				`"apm-server.processor.transaction.transformations": 7`,
				`"apm-server.processor.span.transformations": 5`,
				`"apm-server.processor.metric.transformations": 9`,
				`"apm-server.processor.error.transformations": 3`,
				`"apm-server.sampling.tail.storage.lsm_size": 10`,
				`"apm-server.sampling.tail.storage.value_log_size": 11`,
				`"beat.runtime.goroutines": 4`,
				`"beat.memstats.rss": 1048576`,
				`"output.elasticsearch.bulk_requests.available": 0`,
				`"apm-server.otlp.grpc.metrics.response.errors.count": 1`,
			},
			memstatsMetrics: []string{
				`"Alloc": 10240`,
				`"NumGC": 10`,
				`"HeapAlloc": 10240`,
				`"HeapObjects": 102`,
			},
			expectedEvents: 24,
			expectedResult: map[string]float64{
				"events/sec":                 24,
				"intake_events_accepted/sec": 111,
				"intake_events_errors/sec":   500,
				"txs/sec":                    7,
				"spans/sec":                  5,
				"metrics/sec":                9,
				"errors/sec":                 3,
				"gc_cycles":                  10,
				"max_rss":                    1048576,
				"max_goroutines":             4,
				"max_heap_alloc":             10240,
				"max_heap_objects":           102,
				"mean_available_indexers":    0,
				"error_responses/sec":        1,
				"tbs_lsm_size":               10,
				"tbs_vlog_size":              11,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := getTestServer(t, tt.responseMetrics, tt.memstatsMetrics)
			defer server.Close()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			collector, err := expvar.StartNewCollector(ctx, server.URL, 10*time.Millisecond, zaptest.NewLogger(t))
			require.NoError(t, err)
			// Wait for the first non-empty expvar sample.
			watch, err := collector.WatchMetric(expvar.TotalEvents, tt.expectedEvents)
			require.NoError(t, err)
			select {
			case ok := <-watch:
				require.True(t, ok, "collector stopped before observing metrics")
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for collector to observe metrics")
			}
			cancel()

			r := testing.BenchmarkResult{
				Extra: make(map[string]float64),
				T:     time.Second,
			}
			addExpvarMetrics(&r, collector, tt.detailed)

			assert.Equal(t, tt.expectedResult, r.Extra)
		})
	}
}

// first response is always empty, second response has responseMetrics
func getTestServer(t *testing.T, responseMetrics, memstats []string) *httptest.Server {
	var count int64
	return httptest.NewServer(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/debug/vars" {
				t.Errorf("unexpcted path: %s", r.URL.Path)
			}
			w.WriteHeader(http.StatusOK)
			response := "{}"
			// 12 comes from the repeated calls made while querying expvar
			if atomic.AddInt64(&count, 1) > 13 {
				response = createResponse(responseMetrics, memstats)
			}
			w.Write([]byte(response))
		}),
	)
}

func createResponse(metrics, memstats []string) string {
	var resp strings.Builder
	resp.WriteByte('{')

	for i, m := range metrics {
		if i > 0 {
			resp.WriteByte(',')
		}
		resp.WriteString(m)
	}

	if len(memstats) > 0 {
		resp.WriteByte(',')
		resp.WriteString(`"memstats":{`)
		for i, m := range memstats {
			if i > 0 {
				resp.WriteByte(',')
			}
			resp.WriteString(m)
		}
		resp.WriteByte('}')
	}

	resp.WriteByte('}')

	return resp.String()
}
