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
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestRequestStatsSummary(t *testing.T) {
	var s requestStats
	assert.Equal(t, RequestStats{}, s.summary())

	// Record 1ms..100ms in reverse order. The 100ms request fails.
	for i := 100; i >= 1; i-- {
		var err error
		if i == 100 {
			err = errors.New("timeout")
		}
		s.observe(time.Duration(i)*time.Millisecond, err)
	}
	s.observeFailedQuery()

	assert.Equal(t, RequestStats{
		Requests:       100,
		FailedRequests: 1,
		FailedQueries:  1,
		P50:            50 * time.Millisecond,
		P99:            99 * time.Millisecond,
		Max:            100 * time.Millisecond,
	}, s.summary())
}

func TestRequestStatsNil(t *testing.T) {
	var s *requestStats
	s.observe(time.Second, nil)
	s.observeFailedQuery()
	assert.Equal(t, RequestStats{}, s.summary())
}
