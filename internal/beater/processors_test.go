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

package beater

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/time/rate"

	"github.com/elastic/apm-data/model/modelpb"
	"github.com/elastic/apm-server/internal/beater/ratelimit"
	"github.com/elastic/go-docappender/v2"
	"github.com/elastic/go-docappender/v2/docappendertest"
)

func TestRateLimitBatchProcessor(t *testing.T) {
	limiter := rate.NewLimiter(1, 10)
	ctx := ratelimit.ContextWithLimiter(context.Background(), limiter)

	batch := make(modelpb.Batch, 5)
	for i := range batch {
		batch[i] = &modelpb.APMEvent{Transaction: &modelpb.Transaction{}}
	}
	for range 2 {
		err := rateLimitBatchProcessor(ctx, &batch)
		require.NoError(t, err)
	}

	// After the second batch, the rate limiter burst has been exhausted,
	// and the limit is not high enough to allow another one.
	err := rateLimitBatchProcessor(ctx, &batch)
	assert.Equal(t, ratelimit.ErrRateLimitExceeded, err)
}

func TestDocappenderBatchProcessor(t *testing.T) {
	var mu sync.Mutex
	var indices []string
	var docs [][]byte
	client := docappendertest.NewMockElasticsearchClient(t, func(w http.ResponseWriter, r *http.Request) {
		bodies, meta, result, _ := docappendertest.DecodeBulkRequestWithStatsAndMeta(r)
		mu.Lock()
		defer mu.Unlock()
		docs = append(docs, bodies...)
		for _, m := range meta {
			indices = append(indices, m.Index)
		}
		json.NewEncoder(w).Encode(result)
	})
	appender, err := docappender.New(client, docappender.Config{
		FlushInterval: time.Hour,
		Scaling:       docappender.ScalingConfig{Disabled: true},
	})
	require.NoError(t, err)

	processor := newDocappenderBatchProcessor(appender)

	// An empty batch is a no-op.
	require.NoError(t, processor(context.Background(), &modelpb.Batch{}))

	// Batches that span none, one and several full docappender batches.
	sizes := []int{3, 255, 256, 257, 1000}
	var total int
	for _, n := range sizes {
		total += n
		batch := make(modelpb.Batch, n)
		for i := range batch {
			batch[i] = &modelpb.APMEvent{
				Timestamp:  modelpb.FromTime(time.Now()),
				DataStream: &modelpb.DataStream{Type: "logs", Dataset: "foo", Namespace: "bar"},
				Message:    "hello",
			}
		}
		require.NoError(t, processor(context.Background(), &batch))
	}

	// Closing the appender flushes the queued events.
	require.NoError(t, appender.Close(context.Background()))

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, docs, total)
	for i := range docs {
		assert.Equal(t, "logs-foo-bar", indices[i])
		assert.Contains(t, string(docs[i]), `"message":"hello"`)
	}

	// Once the appender is closed, adding events fails.
	batch := modelpb.Batch{{
		Timestamp:  modelpb.FromTime(time.Now()),
		DataStream: &modelpb.DataStream{Type: "logs", Dataset: "foo", Namespace: "bar"},
	}}
	assert.ErrorIs(t, processor(context.Background(), &batch), docappender.ErrClosed)
}

func TestPooledReaderReleaseIsIdempotent(t *testing.T) {
	for _, tc := range []struct {
		name    string
		release func(r *pooledReader)
	}{
		{name: "Release twice", release: func(r *pooledReader) { r.Release(); r.Release() }},
		{name: "WriteTo then Release", release: func(r *pooledReader) {
			_, err := r.WriteTo(io.Discard)
			require.NoError(t, err)
			r.Release()
		}},
		{name: "Release then WriteTo", release: func(r *pooledReader) {
			r.Release()
			_, err := r.WriteTo(io.Discard)
			require.NoError(t, err)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var pool sync.Pool
			pool.New = func() any { return &pooledReader{pool: &pool} }
			r := pool.Get().(*pooledReader)
			tc.release(r)

			// The reader was returned to the pool once, so it can not be
			// handed to two users at the same time.
			first := pool.Get().(*pooledReader)
			second := pool.Get().(*pooledReader)
			assert.NotSame(t, first, second)
		})
	}
}
