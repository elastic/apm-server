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

package interceptors_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"google.golang.org/grpc"

	"github.com/elastic/apm-data/input/otlp"
	"github.com/elastic/apm-data/model/modelpb"

	"github.com/elastic/apm-server/internal/beater/interceptors"
)

func TestTracingSpanIsRPC(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	interceptor := interceptors.Tracing(tp)

	_, err := interceptor(context.Background(), "request", &grpc.UnaryServerInfo{
		FullMethod: "/opentelemetry.proto.collector.trace.v1.TraceService/Export",
	}, func(ctx context.Context, req any) (any, error) {
		return nil, nil
	})
	require.NoError(t, err)

	spans := recorder.Ended()
	require.Len(t, spans, 1)
	assert.Contains(t, spans[0].Attributes(), attribute.String("rpc.system", "grpc"))

	// Translate the span attributes the way the OTLP input does, and check
	// that the resulting transaction is typed "request".
	attrs := pcommon.NewMap()
	for _, kv := range spans[0].Attributes() {
		attrs.PutStr(string(kv.Key), kv.Value.AsString())
	}
	event := &modelpb.APMEvent{
		Agent:       &modelpb.Agent{Name: "otlp"},
		Event:       &modelpb.Event{},
		Transaction: &modelpb.Transaction{},
	}
	otlp.TranslateTransaction(attrs, ptrace.NewStatus(), pcommon.NewInstrumentationScope(), event)
	assert.Equal(t, "request", event.Transaction.Type)
}
