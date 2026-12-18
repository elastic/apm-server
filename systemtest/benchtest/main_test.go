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
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest"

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

	t.Run("ignores_503_and_continues", func(t *testing.T) {
		var intakeCalls atomic.Int64
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/debug/vars" {
				_, _ = w.Write([]byte(`{"libbeat.output.events.active":0}`))
				return
			}
			if !strings.HasPrefix(r.URL.Path, "/intake") {
				return
			}
			_, _ = io.Copy(io.Discard, r.Body)
			// Each of the two agents makes its first request before any
			// retry, so both see a 503. Exceeding two calls therefore
			// requires retrying after a 503.
			if intakeCalls.Add(1) <= 2 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.WriteHeader(http.StatusAccepted)
		}))
		t.Cleanup(srv.Close)

		err := warmup(zaptest.NewLogger(t, zaptest.Level(zap.InfoLevel)), 2, 4*time.Second, srv.URL, "", "")
		assert.NoError(t, err)
		assert.Greater(t, intakeCalls.Load(), int64(2))
	})
}

func TestIgnoreWarmupErrors(t *testing.T) {
	assert.True(t, ignoreWarmupErrors(errors.New("cannot send events through transport: unexpected server error: 502")))
	assert.True(t, ignoreWarmupErrors(errors.New("cannot send events through transport: unexpected server error: 503")))
	assert.True(t, ignoreWarmupErrors(errors.New("cannot send events through transport: unexpected server error: 504")))
	assert.True(t, ignoreWarmupErrors(fmt.Errorf("wrapped: %w", context.DeadlineExceeded)))
	assert.True(t, ignoreWarmupErrors(fmt.Errorf("wrapped: %w", context.Canceled)))
	assert.False(t, ignoreWarmupErrors(errors.New("cannot send events through transport: unexpected server error: 500")))
	assert.False(t, ignoreWarmupErrors(errors.New("cannot send events through transport: unexpected server error: 400")))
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

func TestWarmupRetriesWhenServerNeverResponds(t *testing.T) {
	// Client-side request timeout used by the load generator's HTTP client.
	t.Setenv("ELASTIC_APM_SERVER_TIMEOUT", "100ms")

	var intakeCalls atomic.Int64
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/debug/vars" {
			_, _ = w.Write([]byte(`{"libbeat.output.events.active":0}`))
			return
		}
		if strings.HasPrefix(r.URL.Path, "/intake") {
			intakeCalls.Add(1)
			_, _ = io.Copy(io.Discard, r.Body)
			<-release // never respond
		}
	}))
	t.Cleanup(func() { close(release); srv.Close() })

	start := time.Now()
	err := warmup(zaptest.NewLogger(t, zaptest.Level(zap.InfoLevel)), 2, 3*time.Second, srv.URL, "", "")
	assert.NoError(t, err)
	// Agents keep retrying after each client timeout until the warmup
	// duration elapses, rather than exiting after the first one.
	assert.GreaterOrEqual(t, time.Since(start), 3*time.Second)
	assert.Greater(t, intakeCalls.Load(), int64(2))
}
