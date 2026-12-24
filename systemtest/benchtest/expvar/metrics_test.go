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

package expvar

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"
)

func TestStart(t *testing.T) {
	serverURL := setupTestServer(t, 1, make(chan bool, 1))
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	c, err := StartNewCollector(ctx, serverURL, 10*time.Second, zaptest.NewLogger(t))
	assert.NoError(t, err)
	assert.Equal(t, int64(1), c.Get(Goroutines).samples)
	assert.Equal(t, int64(1), c.Get(Goroutines).First)
	assert.Equal(t, int64(1), c.Get(Goroutines).Last)
}

func TestAggregate(t *testing.T) {
	done := make(chan bool)
	samples := 5
	serverURL := setupTestServer(t, samples, done)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	c, err := StartNewCollector(ctx, serverURL, 10*time.Millisecond, zaptest.NewLogger(t))
	assert.NoError(t, err)
	assert.True(t, <-done)
	stats := c.Get(Goroutines)
	// asserting with samples-1 since done on samples means atleast samples-1 events are fully consumed
	assert.GreaterOrEqual(t, stats.Last, int64(samples-1))
	expectedMean := (float64(stats.samples*(stats.samples+1)) / float64(2*stats.samples))
	assert.Equal(t, expectedMean, stats.Mean)
	assert.Equal(t, stats.Last, stats.Max)
	assert.Equal(t, stats.First, stats.Min)
}

func TestWatchMetric(t *testing.T) {
	serverURL := setupTestServer(t, 5, make(chan bool, 1))
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	c, err := StartNewCollector(ctx, serverURL, 10*time.Millisecond, zaptest.NewLogger(t))
	assert.NoError(t, err)
	watcher, err := c.WatchMetric(Goroutines, int64(5))
	assert.NoError(t, err)
	select {
	case w := <-watcher:
		assert.True(t, w)
		assert.Equal(t, c.Get(Goroutines).Last, int64(5))
	case <-time.After(100 * time.Millisecond):
		assert.Fail(t, "timed out while waiting for watcher")
	}
}

func TestWatchMetricFail(t *testing.T) {
	serverURL := setupTestServer(t, 1, make(chan bool, 1))
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	c, err := StartNewCollector(ctx, serverURL, 10*time.Millisecond, zaptest.NewLogger(t))
	assert.NoError(t, err)
	cancel()
	<-time.After(100 * time.Millisecond)
	_, err = c.WatchMetric(Goroutines, 10)
	assert.ErrorContains(t, err, "collector has stopped")
}

func TestWatchMetricFalse(t *testing.T) {
	serverURL := setupTestServer(t, 1, make(chan bool, 1))
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	c, err := StartNewCollector(ctx, serverURL, 10*time.Millisecond, zaptest.NewLogger(t))
	assert.NoError(t, err)
	watcher, err := c.WatchMetric(Goroutines, 20)
	assert.NoError(t, err)
	cancel()

	select {
	case w := <-watcher:
		assert.False(t, w)
	case <-time.After(100 * time.Millisecond):
		assert.Fail(t, "timed out while waiting for watcher")
	}
}

func TestWatchMetricNonBlocking(t *testing.T) {
	done := make(chan bool)
	serverURL := setupTestServer(t, 5, done)
	timeout := 100 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	c, err := StartNewCollector(ctx, serverURL, 10*time.Millisecond, zaptest.NewLogger(t))
	assert.NoError(t, err)
	watcher, err := c.WatchMetric(Goroutines, int64(5))
	assert.NoError(t, err)
	// Wait for the context to be cancelled.
	<-time.After(timeout)
	assert.True(t, <-done)

	// Verify the values are updated even when there isn't an active receiver
	// on the watch.
	assert.GreaterOrEqual(t, c.Get(Goroutines).Max, int64(5))
	select {
	case w := <-watcher:
		assert.True(t, w)
	case <-time.After(100 * time.Millisecond):
		assert.Fail(t, "timed out while waiting for watcher")
	}
}

// setupTestServer creates a test http server with following properties:
//   - max number of responses are controlled using channels
//   - max number of responses is configured using count which represents
//     the number of samples that the collector witnesses
//   - if the responses are not consumed in 1 second the server returns error
//   - each metric creates a timeseries of natural numbers
//
// TODO: @lahsivjar the logic of querying expvar multiple times leaks into
// these test cases due to the logic in test server to keep the aggregation
// deterministic for unit testing
func setupTestServer(t *testing.T, count int, done chan<- bool) string {
	factorBasedOnQueryExpvar := 12
	resChan := make(chan string)
	timeout := time.Second
	server := getTestServer(t, resChan, timeout)
	t.Cleanup(func() {
		server.Close()
	})

	go func() {
		var val int
		for i := 0; i < count; i++ {
			val++
			for j := 0; j < factorBasedOnQueryExpvar; j++ {
				select {
				case resChan <- fmt.Sprintf(`{"beat.runtime.goroutines": %d}`, val):
				case <-time.After(timeout):
					done <- false
					return
				}
			}
		}
		done <- true
	}()

	return server.URL
}

func getTestServer(t *testing.T, resChan <-chan string, timeout time.Duration) *httptest.Server {
	return httptest.NewServer(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/debug/vars" {
				t.Errorf("unexpcted path: %s", r.URL.Path)
			}
			select {
			case res := <-resChan:
				w.Header().Set(cloudProxyHeader, "1")
				w.WriteHeader(http.StatusOK)
				w.Write([]byte(res))
			case <-time.After(timeout):
				w.WriteHeader(http.StatusInternalServerError)
			}
		}),
	)
}

// testFailurePolicy has a short pause to keep the tests fast.
var testFailurePolicy = failurePolicy{maxConsecutive: 3, pause: 10 * time.Millisecond}

// scriptedServer returns an expvar test server. For each request to
// /debug/vars, respond receives the 0-based request number and returns the
// response body, or ok=false to return 502 Bad Gateway.
//
// With one APM Server instance, one query sends 12 requests.
func scriptedServer(t *testing.T, respond func(n int64) (body string, ok bool)) string {
	var requests atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, ok := respond(requests.Add(1) - 1)
		if !ok {
			w.WriteHeader(http.StatusBadGateway)
			w.Write([]byte("<html>502 Bad Gateway</html>"))
			return
		}
		w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	return server.URL
}

func goroutines(n int) string {
	return fmt.Sprintf(`{"beat.runtime.goroutines": %d}`, n)
}

func TestCollectorToleratesFailedQueries(t *testing.T) {
	// The first query succeeds. Then each request fails once, which fails
	// one query in every two. Then the server returns a new value.
	serverURL := scriptedServer(t, func(n int64) (string, bool) {
		switch {
		case n < 12:
			return goroutines(1), true
		case n < 40:
			return goroutines(1), n%13 != 0
		default:
			return goroutines(7), true
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, err := startNewCollector(ctx, serverURL, 10*time.Millisecond, zaptest.NewLogger(t), testFailurePolicy)
	require.NoError(t, err)
	watcher, err := c.WatchMetric(Goroutines, 7)
	require.NoError(t, err)
	select {
	case ok := <-watcher:
		assert.True(t, ok, "collector stopped instead of skipping the failed queries")
	case <-time.After(5 * time.Second):
		assert.Fail(t, "timed out while waiting for watcher")
	}
	stats := c.RequestStats()
	assert.Greater(t, stats.FailedQueries, 0)
	assert.Equal(t, stats.FailedQueries, stats.FailedRequests)
	assert.Greater(t, stats.Requests, 40)
}

func TestCollectorStopsAfterConsecutiveFailedQueries(t *testing.T) {
	// The first query succeeds. Then the server is unavailable.
	serverURL := scriptedServer(t, func(n int64) (string, bool) {
		return goroutines(1), n < 12
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, err := startNewCollector(ctx, serverURL, 10*time.Millisecond, zaptest.NewLogger(t), testFailurePolicy)
	require.NoError(t, err)
	watcher, err := c.WatchMetric(Goroutines, 7)
	require.NoError(t, err)
	select {
	case ok := <-watcher:
		assert.False(t, ok)
	case <-time.After(5 * time.Second):
		assert.Fail(t, "collector did not stop")
	}
	_, err = c.WatchMetric(Goroutines, 7)
	assert.ErrorContains(t, err, "collector has stopped")
	assert.Equal(t, 3, c.RequestStats().FailedQueries)
}

func TestCollectorDetectsRestart(t *testing.T) {
	// The uptime decreases after the first two queries.
	serverURL := scriptedServer(t, func(n int64) (string, bool) {
		uptime := 60000 + n
		if n >= 24 {
			uptime = n
		}
		return fmt.Sprintf(`{"beat.info.uptime.ms": %d, "beat.runtime.goroutines": %d}`, uptime, n/12), true
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, err := startNewCollector(ctx, serverURL, 10*time.Millisecond, zaptest.NewLogger(t), testFailurePolicy)
	require.NoError(t, err)
	assert.Equal(t, 0, c.Restarts())
	// The first query ends with request n=11.
	assert.Equal(t, 60011*time.Millisecond, c.UptimeAtStart())
	watcher, err := c.WatchMetric(Goroutines, 3)
	require.NoError(t, err)
	select {
	case ok := <-watcher:
		require.True(t, ok)
	case <-time.After(5 * time.Second):
		require.Fail(t, "timed out while waiting for watcher")
	}
	assert.Equal(t, 1, c.Restarts())
}

func TestWaitUntilServerInactive(t *testing.T) {
	active := func(n int) string { return fmt.Sprintf(`{"libbeat.output.events.active": %d}`, n) }

	t.Run("tolerates_failed_queries", func(t *testing.T) {
		// The second and third queries fail, then APM Server is inactive.
		serverURL := scriptedServer(t, func(n int64) (string, bool) {
			switch {
			case n < 12:
				return active(10), true
			case n < 14:
				return "", false
			default:
				return active(0), true
			}
		})
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		err := waitUntilServerInactive(ctx, serverURL, zaptest.NewLogger(t), testFailurePolicy)
		assert.NoError(t, err)
	})

	t.Run("stops_after_consecutive_failed_queries", func(t *testing.T) {
		serverURL := scriptedServer(t, func(int64) (string, bool) { return "", false })
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		err := waitUntilServerInactive(ctx, serverURL, zaptest.NewLogger(t), testFailurePolicy)
		assert.ErrorContains(t, err, "3 consecutive expvar queries failed: unexpected status code 502")
	})
}
