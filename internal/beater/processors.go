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
	"errors"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"go.elastic.co/fastjson"

	"github.com/elastic/apm-data/model/modeljson"
	"github.com/elastic/apm-data/model/modelpb"
	"github.com/elastic/apm-server/internal/beater/auth"
	"github.com/elastic/apm-server/internal/beater/ratelimit"
	"github.com/elastic/apm-server/internal/version"
	"github.com/elastic/go-docappender/v2"
)

const (
	rateLimitTimeout = time.Second
)

// authorizeEventIngestProcessor is a model.BatchProcessor that checks that the
// client is authorized to ingest events for the given agent and service name.
func authorizeEventIngestProcessor(ctx context.Context, batch *modelpb.Batch) error {
	for _, event := range *batch {
		if err := auth.Authorize(ctx, auth.ActionEventIngest, auth.Resource{
			AgentName:   event.Agent.Name,
			ServiceName: event.Service.Name,
		}); err != nil {
			return err
		}
	}
	return nil
}

// rateLimitBatchProcessor is a model.BatchProcessor that rate limits based on
// the batch size. This will be invoked after decoding events, but before sending
// on to the libbeat publisher.
func rateLimitBatchProcessor(ctx context.Context, batch *modelpb.Batch) error {
	if limiter, ok := ratelimit.FromContext(ctx); ok {
		ctx, cancel := context.WithTimeout(ctx, rateLimitTimeout)
		defer cancel()
		if err := limiter.WaitN(ctx, len(*batch)); err != nil {
			return ratelimit.ErrRateLimitExceeded
		}
	}
	return nil
}

// newObserverBatchProcessor returns a model.BatchProcessor that sets
// observer fields from information about the apm-server process.
func newObserverBatchProcessor() modelpb.ProcessBatchFunc {
	hostname, _ := os.Hostname()
	return func(ctx context.Context, b *modelpb.Batch) error {
		for i := range *b {
			if (*b)[i].Observer == nil {
				(*b)[i].Observer = &modelpb.Observer{}
			}
			observer := (*b)[i].Observer
			observer.Hostname = hostname
			observer.Type = "apm-server"
			observer.Version = version.VersionWithQualifier()
		}
		return nil
	}
}

func newDocappenderBatchProcessor(a *docappender.Appender) modelpb.ProcessBatchFunc {
	var pool sync.Pool
	pool.New = func() any {
		return &pooledReader{pool: &pool}
	}
	// releaseReaders returns the readers of documents that were not enqueued
	// to the pool. Enqueued documents are reset by the Appender, when it has
	// written them.
	releaseReaders := func(items []docappender.BulkIndexerItem) {
		for _, item := range items {
			item.Body.(*pooledReader).reset()
		}
	}
	return func(ctx context.Context, b *modelpb.Batch) error {
		// Documents are appended straight into batches owned by the Appender,
		// and each full batch is enqueued with a single call, rather than one
		// call per event: this avoids contention on the Appender's internal
		// queue when many requests are processed concurrently. At most
		// batch.Cap() readers are held by this call and not yet enqueued.
		batch := a.NewBatch()
		// fail releases the unenqueued batch and its readers.
		fail := func(err error) error {
			releaseReaders(batch.Items())
			batch.Discard()
			return err
		}
		for _, event := range *b {
			r := pool.Get().(*pooledReader)
			if err := modeljson.MarshalAPMEvent(event, &r.jsonw); err != nil {
				r.reset()
				// Keep the events before the invalid one, like events that
				// were enqueued one at a time.
				if enqueueErr := a.EnqueueBatch(ctx, batch); enqueueErr != nil {
					fail(enqueueErr)
				}
				return err
			}
			r.indexBuilder.Grow(len(event.DataStream.Type) + 1 +
				len(event.DataStream.Dataset) + 1 + len(event.DataStream.Namespace))
			r.indexBuilder.WriteString(event.DataStream.Type)
			r.indexBuilder.WriteByte('-')
			r.indexBuilder.WriteString(event.DataStream.Dataset)
			r.indexBuilder.WriteByte('-')
			r.indexBuilder.WriteString(event.DataStream.Namespace)
			item := docappender.BulkIndexerItem{
				Index: r.indexBuilder.String(),
				Body:  r,
			}
			err := batch.Append(item)
			if errors.Is(err, docappender.ErrBatchFull) {
				// Enqueue the full batch, and start a new one with the item.
				if err = a.EnqueueBatch(ctx, batch); err != nil {
					r.reset()
					return fail(err)
				}
				batch = a.NewBatch()
				err = batch.Append(item)
			}
			if err != nil {
				r.reset()
				return fail(err)
			}
		}
		if err := a.EnqueueBatch(ctx, batch); err != nil {
			return fail(err)
		}
		return nil
	}
}

type pooledReader struct {
	pool         *sync.Pool
	jsonw        fastjson.Writer
	indexBuilder strings.Builder
}

func (r *pooledReader) Read(p []byte) (int, error) {
	panic("should've called WriteTo")
}

func (r *pooledReader) WriteTo(w io.Writer) (int64, error) {
	n, err := w.Write(r.jsonw.Bytes())
	r.reset()
	return int64(n), err
}

func (r *pooledReader) reset() {
	r.jsonw.Reset()
	r.indexBuilder.Reset()
	r.pool.Put(r)
}
