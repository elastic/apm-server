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
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"runtime"
	"time"

	"go.uber.org/zap"
)

const (
	cloudProxyHeader = "x-found-handling-instance"
)

// failurePolicy controls how many failed expvar queries are tolerated.
type failurePolicy struct {
	// maxConsecutive is the number of failed queries in a row that stops
	// the queries. A successful query resets the count.
	maxConsecutive int
	// pause is the time to wait after a failed query.
	pause time.Duration
}

// defaultFailurePolicy tolerates short network problems. It does not
// tolerate long outages, because the benchmark results would be misleading.
var defaultFailurePolicy = failurePolicy{
	maxConsecutive: 3,
	pause:          time.Second,
}

// failureCounter counts the failed expvar queries in a row, as defined by
// a failurePolicy.
type failureCounter struct {
	policy failurePolicy
	logger *zap.Logger
	count  int
}

// fail records a failed query. When the number of failed queries in a row
// reaches policy.maxConsecutive, fail returns an error. Otherwise, fail logs
// err, waits for policy.pause and returns nil. If ctx is done during the
// pause, fail returns ctx.Err().
func (f *failureCounter) fail(ctx context.Context, err error) error {
	f.count++
	if f.count >= f.policy.maxConsecutive {
		return fmt.Errorf("%d consecutive expvar queries failed: %w", f.count, err)
	}
	f.logger.Warn("expvar query failed",
		zap.Error(err),
		zap.Int("consecutive_failures", f.count),
		zap.Int("max_consecutive_failures", f.policy.maxConsecutive),
	)
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(f.policy.pause):
		return nil
	}
}

// reset records a successful query.
func (f *failureCounter) reset() {
	f.count = 0
}

// TODO(axw) reuse apmservertest.Expvar, expose function(s) for fetching
// from APM Server given a URL.

type expvar struct {
	runtime.MemStats `json:"memstats"`
	LibbeatStats
	ElasticResponseStats
	OTLPResponseStats
	TailSamplingStats

	// UncompressedBytes holds the number of bytes of uncompressed
	// data that the server has read from the Elastic APM events
	// intake endpoint.
	//
	// TODO(axw) instrument the net/http.Transport to count bytes
	// transferred, so we can measure for OTLP and Jaeger too.
	// Alternatively, implement an in-memory reverse proxy that
	// does the same.
	UncompressedBytes     int64 `json:"apm-server.decoder.uncompressed.bytes"`
	AvailableBulkRequests int64 `json:"output.elasticsearch.bulk_requests.available"`
}

type ElasticResponseStats struct {
	TotalElasticResponses      int64 `json:"apm-server.server.response.count"`
	ErrorElasticResponses      int64 `json:"apm-server.server.response.errors.count"`
	TransactionsProcessed      int64 `json:"apm-server.processor.transaction.transformations"`
	SpansProcessed             int64 `json:"apm-server.processor.span.transformations"`
	MetricsProcessed           int64 `json:"apm-server.processor.metric.transformations"`
	ErrorsProcessed            int64 `json:"apm-server.processor.error.transformations"`
	IntakeEventsAccepted       int64 `json:"apm-server.processor.stream.accepted"`
	IntakeEventsErrorsInvalid  int64 `json:"apm-server.processor.stream.errors.invalid"`
	IntakeEventsErrorsTooLarge int64 `json:"apm-server.processor.stream.errors.toolarge"`
}

type OTLPResponseStats struct {
	TotalOTLPMetricsResponses int64 `json:"apm-server.otlp.grpc.metrics.response.count"`
	ErrorOTLPMetricsResponses int64 `json:"apm-server.otlp.grpc.metrics.response.errors.count"`
	TotalOTLPTracesResponses  int64 `json:"apm-server.otlp.grpc.traces.response.count"`
	ErrorOTLPTracesResponses  int64 `json:"apm-server.otlp.grpc.traces.response.errors.count"`
}

type LibbeatStats struct {
	ActiveEvents   int64 `json:"libbeat.output.events.active"`
	TotalEvents    int64 `json:"libbeat.output.events.total"`
	Goroutines     int64 `json:"beat.runtime.goroutines"`
	RSSMemoryBytes int64 `json:"beat.memstats.rss"`
	UptimeMillis   int64 `json:"beat.info.uptime.ms"`
}

type TailSamplingStats struct {
	TBSLsmSize  int64 `json:"apm-server.sampling.tail.storage.lsm_size"`
	TBSVlogSize int64 `json:"apm-server.sampling.tail.storage.value_log_size"`
}

func queryExpvar(ctx context.Context, out *expvar, srv string, stats *requestStats) error {
	req, err := http.NewRequest("GET", srv+"/debug/vars", nil)
	if err != nil {
		return err
	}
	req = req.WithContext(ctx)
	req.Header.Set("Accept", "application/json")

	agg := make(map[string]expvar)
	var seen int
	const timesSeen = 10
	for {
		var tmp expvar
		// NOTE(marclop) we could also aggregate based on the beats ephemeral id.
		// However, that has the drawback of not being to replace a node when it
		// restarts.
		// For example, if we push too hard and it falls out of the LB, the beats
		// ID will change if the APM Server process is restarted, resulting in
		// some stats never being updated.
		start := time.Now()
		id, err := doExpvar(req, &tmp)
		stats.observe(time.Since(start), err)
		if err != nil {
			return err
		}
		if _, ok := agg[id]; ok {
			seen++
		}
		agg[id] = tmp
		// We must ensure that we have made enough requests to the remote APM
		// Server to guarantee with a degree of certainty that all the remote
		// APM Servers metrics have been queried.
		if seen > timesSeen*len(agg) {
			break
		}
	}

	result := expvar{LibbeatStats: LibbeatStats{UptimeMillis: math.MaxInt64}}
	for _, s := range agg {
		aggregateMemStats(s.MemStats, &result.MemStats)
		aggregateResponseStats(s.ElasticResponseStats, &result.ElasticResponseStats)
		aggregateOTLPResponseStats(s.OTLPResponseStats, &result.OTLPResponseStats)
		aggregateLibbeatStats(s.LibbeatStats, &result.LibbeatStats)
		// The lowest uptime shows a restart of any instance.
		result.UptimeMillis = min(result.UptimeMillis, s.UptimeMillis)
		aggregateTailSamplingStats(s.TailSamplingStats, &result.TailSamplingStats)
		result.UncompressedBytes += s.UncompressedBytes
		result.AvailableBulkRequests += s.AvailableBulkRequests
	}
	*out = result
	return nil
}

func doExpvar(req *http.Request, out *expvar) (string, error) {
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		// Include the start of the body to help troubleshooting, for example
		// a 502 response from the Elastic Cloud proxy.
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return "", fmt.Errorf("unexpected status code %d: %s", resp.StatusCode, body)
	}
	id := resp.Header.Get(cloudProxyHeader)
	err = json.NewDecoder(resp.Body).Decode(out)
	return id, err
}

// WaitUntilServerInactive blocks until one of the conditions occurs:
// * APM Server is inactive (has no "active" events on the output buffer).
// * Queries fail maxConsecutive times in a row (see defaultFailurePolicy).
// * Context is done.
func WaitUntilServerInactive(ctx context.Context, server string, logger *zap.Logger) error {
	return waitUntilServerInactive(ctx, server, logger, defaultFailurePolicy)
}

func waitUntilServerInactive(ctx context.Context, server string, logger *zap.Logger, policy failurePolicy) error {
	result := expvar{LibbeatStats: LibbeatStats{ActiveEvents: 1}}
	failures := failureCounter{policy: policy, logger: logger}
	// Avoid a busy loop querying the expvar endpoint by using a ticker.
	// 100ms is completely arbitrary.
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()

	for result.ActiveEvents > 0 {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			if err := queryExpvar(ctx, &result, server, nil); err != nil {
				if ctx.Err() != nil {
					return err
				}
				if err := failures.fail(ctx, err); err != nil {
					return err
				}
				continue
			}
			failures.reset()
		}
	}
	return nil
}

// NOTE(marclop): There are some fields that aren't being aggregated
// like the circular buffers PauseNS, PauseEnd, BySize, and booleans
// (DebugGC, EnableGC).
func aggregateMemStats(from runtime.MemStats, to *runtime.MemStats) {
	to.Alloc += from.Alloc
	to.TotalAlloc += from.TotalAlloc
	to.Sys += from.Sys
	to.Lookups += from.Lookups
	to.Mallocs += from.Mallocs
	to.Frees += from.Frees
	to.HeapAlloc += from.HeapAlloc
	to.HeapSys += from.HeapSys
	to.HeapIdle += from.HeapIdle
	to.HeapInuse += from.HeapInuse
	to.HeapReleased += from.HeapReleased
	to.HeapObjects += from.HeapObjects
	to.StackInuse += from.StackInuse
	to.StackSys += from.StackSys
	to.MSpanInuse += from.MSpanInuse
	to.MSpanSys += from.MSpanSys
	to.MCacheInuse += from.MCacheInuse
	to.MCacheSys += from.MCacheSys
	to.BuckHashSys += from.BuckHashSys
	to.GCSys += from.GCSys
	to.OtherSys += from.OtherSys
	to.NextGC += from.NextGC
	to.LastGC += from.LastGC
	to.PauseTotalNs += from.PauseTotalNs
	to.NumGC += from.NumGC
	to.NumForcedGC += from.NumForcedGC
	to.GCCPUFraction += from.GCCPUFraction
}

func aggregateLibbeatStats(from LibbeatStats, to *LibbeatStats) {
	to.ActiveEvents += from.ActiveEvents
	to.TotalEvents += from.TotalEvents
	to.Goroutines += from.Goroutines
	to.RSSMemoryBytes += from.RSSMemoryBytes
}

func aggregateResponseStats(from ElasticResponseStats, to *ElasticResponseStats) {
	to.ErrorElasticResponses += from.ErrorElasticResponses
	to.ErrorsProcessed += from.ErrorsProcessed
	to.MetricsProcessed += from.MetricsProcessed
	to.SpansProcessed += from.SpansProcessed
	to.TransactionsProcessed += from.TransactionsProcessed
	to.TotalElasticResponses += from.TotalElasticResponses
	to.IntakeEventsAccepted += from.IntakeEventsAccepted
	to.IntakeEventsErrorsInvalid += from.IntakeEventsErrorsInvalid
	to.IntakeEventsErrorsTooLarge += from.IntakeEventsErrorsTooLarge
}

func aggregateOTLPResponseStats(from OTLPResponseStats, to *OTLPResponseStats) {
	to.TotalOTLPMetricsResponses += from.TotalOTLPMetricsResponses
	to.TotalOTLPTracesResponses += from.TotalOTLPTracesResponses
	to.ErrorOTLPTracesResponses += from.ErrorOTLPTracesResponses
	to.ErrorOTLPMetricsResponses += from.ErrorOTLPMetricsResponses
}

func aggregateTailSamplingStats(from TailSamplingStats, to *TailSamplingStats) {
	to.TBSLsmSize += from.TBSLsmSize
	to.TBSVlogSize += from.TBSVlogSize
}
