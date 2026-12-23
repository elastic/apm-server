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
	"math"
	"slices"
	"sync"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

// RequestStats summarizes the requests to the expvar endpoint, measured on the
// client side (apmbench). The latency includes the network, the Elastic Cloud
// proxy (if any) and APM Server.
type RequestStats struct {
	Requests       int
	FailedRequests int
	FailedQueries  int
	P50            time.Duration
	P99            time.Duration
	Max            time.Duration
}

// MarshalLogObject implements zapcore.ObjectMarshaler.
func (s RequestStats) MarshalLogObject(enc zapcore.ObjectEncoder) error {
	enc.AddInt("requests", s.Requests)
	enc.AddInt("failed_requests", s.FailedRequests)
	enc.AddInt("failed_queries", s.FailedQueries)
	enc.AddDuration("p50", s.P50)
	enc.AddDuration("p99", s.P99)
	enc.AddDuration("max", s.Max)
	return nil
}

// Field returns s as a zap field.
func (s RequestStats) Field() zap.Field {
	return zap.Object("expvar_requests", s)
}

// requestStats records the latency of the requests to the expvar endpoint.
// The latency of failed requests is also recorded. All the methods are safe
// to call on a nil *requestStats.
type requestStats struct {
	mu             sync.Mutex
	latencies      []time.Duration
	failedRequests int
	failedQueries  int
}

func (s *requestStats) observe(latency time.Duration, err error) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.latencies = append(s.latencies, latency)
	if err != nil {
		s.failedRequests++
	}
}

func (s *requestStats) observeFailedQuery() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failedQueries++
}

func (s *requestStats) summary() RequestStats {
	if s == nil {
		return RequestStats{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	result := RequestStats{
		Requests:       len(s.latencies),
		FailedRequests: s.failedRequests,
		FailedQueries:  s.failedQueries,
	}
	if len(s.latencies) == 0 {
		return result
	}
	sorted := slices.Clone(s.latencies)
	slices.Sort(sorted)
	result.P50 = percentile(sorted, 0.50)
	result.P99 = percentile(sorted, 0.99)
	result.Max = sorted[len(sorted)-1]
	return result
}

// percentile returns the p-th percentile (nearest rank) of sorted.
// sorted must not be empty.
func percentile(sorted []time.Duration, p float64) time.Duration {
	i := int(math.Ceil(float64(len(sorted))*p)) - 1
	return sorted[max(0, min(i, len(sorted)-1))]
}
