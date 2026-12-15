// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License 2.0;
// you may not use this file except in compliance with the Elastic License 2.0.

package aggregators

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"net/netip"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.elastic.co/apm/module/apmotel/v2"
	"go.elastic.co/apm/v2"
	"go.elastic.co/apm/v2/apmtest"
	apmmodel "go.elastic.co/apm/v2/model"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.opentelemetry.io/otel/sdk/metric/metricdata/metricdatatest"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	"golang.org/x/sync/errgroup"
	"google.golang.org/protobuf/testing/protocmp"

	"github.com/elastic/apm-data/model/modelpb"
	"github.com/elastic/apm-server/x-pack/apm-server/aggregation/aggregationpb"
	"github.com/elastic/apm-server/x-pack/apm-server/aggregation/aggregators/internal/hdrhistogram"
)

func TestNew(t *testing.T) {
	agg, err := New(WithDataDir(t.TempDir()))
	require.NoError(t, err)
	assert.NotNil(t, agg)
	assert.NoError(t, agg.Close(context.Background()))
}

func TestAggregateBatch(t *testing.T) {
	exp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithSyncer(exp),
	)
	gatherer, err := apmotel.NewGatherer()
	require.NoError(t, err)
	mp := metric.NewMeterProvider(metric.WithReader(gatherer))

	cmID := EncodeToCombinedMetricsKeyID(t, "ab01")
	eventDuration := 100 * time.Millisecond
	dssDuration := 10 * time.Millisecond
	uniqueEventCount := 100 // for each of txns and spans
	uniqueServices := 10
	repCount := 5
	ts := time.Date(2022, 12, 31, 0, 0, 0, 0, time.UTC)
	batch := make(modelpb.Batch, 0, uniqueEventCount*repCount*2)
	// Distribute the total unique transaction count amongst the total
	// unique services uniformly.
	for i := 0; i < uniqueEventCount*repCount; i++ {
		batch = append(batch, &modelpb.APMEvent{
			Event: &modelpb.Event{
				Outcome:  "success",
				Duration: uint64(eventDuration),
				Received: modelpb.FromTime(ts),
			},
			Transaction: &modelpb.Transaction{
				Name:                fmt.Sprintf("foo%d", i%uniqueEventCount),
				Type:                fmt.Sprintf("txtype%d", i%uniqueEventCount),
				RepresentativeCount: 1,
				DroppedSpansStats: []*modelpb.DroppedSpanStats{
					{
						DestinationServiceResource: fmt.Sprintf("dropped_dest_resource%d", i%uniqueEventCount),
						Outcome:                    "success",
						Duration: &modelpb.AggregatedDuration{
							Count: 1,
							Sum:   uint64(dssDuration),
						},
					},
				},
			},
			Service: &modelpb.Service{Name: fmt.Sprintf("svc%d", i%uniqueServices)},
		})
		batch = append(batch, &modelpb.APMEvent{
			Event: &modelpb.Event{
				Duration: uint64(eventDuration),
				Received: modelpb.FromTime(ts),
			},
			Span: &modelpb.Span{
				Name:                fmt.Sprintf("bar%d", i%uniqueEventCount),
				Type:                "type",
				RepresentativeCount: 1,
				DestinationService: &modelpb.DestinationService{
					Resource: "test_dest",
				},
			},
			Service: &modelpb.Service{Name: fmt.Sprintf("svc%d", i%uniqueServices)},
		})
	}

	out := make(chan *aggregationpb.CombinedMetrics, 1)
	aggIvl := time.Minute
	agg, err := New(
		WithDataDir(t.TempDir()),
		WithLimits(Limits{
			MaxSpanGroups:                         1000,
			MaxSpanGroupsPerService:               100,
			MaxTransactionGroups:                  100,
			MaxTransactionGroupsPerService:        10,
			MaxServiceTransactionGroups:           100,
			MaxServiceTransactionGroupsPerService: 10,
			MaxServices:                           10,
		}),
		WithProcessor(combinedMetricsProcessor(out)),
		WithAggregationIntervals([]time.Duration{aggIvl}),
		WithHarvestDelay(time.Hour), // disable auto harvest
		WithTracer(tp.Tracer("test")),
		WithMeter(mp.Meter("test")),
		WithCombinedMetricsIDToKVs(func(id [16]byte) []attribute.KeyValue {
			return []attribute.KeyValue{attribute.String("id_key", string(id[:]))}
		}),
	)
	require.NoError(t, err)

	require.NoError(t, agg.AggregateBatch(context.Background(), cmID, &batch))
	require.NoError(t, agg.Close(context.Background()))
	var cm *aggregationpb.CombinedMetrics
	select {
	case cm = <-out:
	default:
		t.Error("failed to get aggregated metrics")
		t.FailNow()
	}

	var span tracetest.SpanStub
	for _, s := range exp.GetSpans() {
		if s.Name == "AggregateBatch" {
			span = s
		}
	}
	assert.NotNil(t, span)

	expectedCombinedMetrics := NewTestCombinedMetrics(
		WithEventsTotal(float64(len(batch))),
		WithYoungestEventTimestamp(ts),
	)
	expectedMeasurements := []apmmodel.Metrics{
		{
			Samples: map[string]apmmodel.Metric{
				"events.processed.count":          {Value: float64(len(batch))},
				"events.processed.latency":        {Type: "histogram", Counts: []uint64{1}, Values: []float64{0}},
				"events.processed.queued-latency": {Type: "histogram", Counts: []uint64{1}, Values: []float64{0}},
			},
			Labels: apmmodel.StringMap{
				apmmodel.StringMapItem{Key: aggregationIvlKey, Value: formatDuration(aggIvl)},
				apmmodel.StringMapItem{Key: "id_key", Value: string(cmID[:])},
				apmmodel.StringMapItem{Key: "outcome", Value: string("success")},
			},
		},
		{
			Samples: map[string]apmmodel.Metric{
				"events.processed.bytes": {Value: 20029},
			},
			Labels: apmmodel.StringMap{
				apmmodel.StringMapItem{Key: "id_key", Value: string(cmID[:])},
				apmmodel.StringMapItem{Key: "outcome", Value: string("success")},
			},
		},
	}
	for i := 0; i < uniqueEventCount*repCount; i++ {
		svcKey := serviceAggregationKey{
			Timestamp:   time.Unix(0, 0).UTC(),
			ServiceName: fmt.Sprintf("svc%d", i%uniqueServices),
		}
		txKey := transactionAggregationKey{
			TraceRoot:       true,
			TransactionName: fmt.Sprintf("foo%d", i%uniqueEventCount),
			TransactionType: fmt.Sprintf("txtype%d", i%uniqueEventCount),
			EventOutcome:    "success",
		}
		stxKey := serviceTransactionAggregationKey{
			TransactionType: fmt.Sprintf("txtype%d", i%uniqueEventCount),
		}
		spanKey := spanAggregationKey{
			SpanName: fmt.Sprintf("bar%d", i%uniqueEventCount),
			Resource: "test_dest",
		}
		dssKey := spanAggregationKey{
			SpanName: "",
			Resource: fmt.Sprintf("dropped_dest_resource%d", i%uniqueEventCount),
			Outcome:  "success",
		}
		expectedCombinedMetrics.
			AddServiceMetrics(svcKey).
			AddTransaction(txKey, WithTransactionDuration(eventDuration)).
			AddServiceTransaction(stxKey, WithTransactionDuration(eventDuration)).
			AddSpan(spanKey, WithSpanDuration(eventDuration)).
			AddSpan(dssKey, WithSpanDuration(dssDuration))
	}
	assert.Empty(t, cmp.Diff(
		expectedCombinedMetrics.GetProto(), cm,
		append(combinedMetricsSliceSorters,
			cmpopts.EquateEmpty(),
			cmpopts.EquateApprox(0, 0.01),
			cmp.Comparer(func(a, b hdrhistogram.HybridCountsRep) bool {
				return a.Equal(&b)
			}),
			protocmp.Transform(),
		)...,
	))
	assert.Empty(t, cmp.Diff(
		expectedMeasurements,
		gatherMetrics(
			gatherer,
			withIgnoreMetricPrefix("pebble."),
			withZeroHistogramValues(true),
		),
		cmpopts.IgnoreUnexported(apmmodel.Time{}),
		cmpopts.EquateApprox(0, 0.01),
	))
}

func TestAggregateSpanMetrics(t *testing.T) {
	type input struct {
		serviceName         string
		agentName           string
		destination         string
		targetType          string
		targetName          string
		outcome             string
		representativeCount float64
	}

	destinationX := "destination-X"
	destinationZ := "destination-Z"
	trgTypeX := "trg-type-X"
	trgNameX := "trg-name-X"
	trgTypeZ := "trg-type-Z"
	trgNameZ := "trg-name-Z"
	defaultLabels := modelpb.Labels{
		"department_name": &modelpb.LabelValue{Global: true, Value: "apm"},
		"organization":    &modelpb.LabelValue{Global: true, Value: "observability"},
		"company":         &modelpb.LabelValue{Global: true, Value: "elastic"},
	}
	defaultNumericLabels := modelpb.NumericLabels{
		"user_id":     &modelpb.NumericLabelValue{Global: true, Value: 100},
		"cost_center": &modelpb.NumericLabelValue{Global: true, Value: 10},
	}

	now := time.Now()
	for _, tt := range []struct {
		name              string
		inputs            []input
		getExpectedEvents func(time.Time, time.Duration, time.Duration, int) []*modelpb.APMEvent
	}{
		{
			name: "with destination and service targets",
			inputs: []input{
				{serviceName: "service-A", agentName: "java", destination: destinationZ, targetType: trgTypeZ, targetName: trgNameZ, outcome: "success", representativeCount: 2},
				{serviceName: "service-A", agentName: "java", destination: destinationX, targetType: trgTypeX, targetName: trgNameX, outcome: "success", representativeCount: 1},
				{serviceName: "service-B", agentName: "python", destination: destinationZ, targetType: trgTypeZ, targetName: trgNameZ, outcome: "success", representativeCount: 1},
				{serviceName: "service-A", agentName: "java", destination: destinationZ, targetType: trgTypeZ, targetName: trgNameZ, outcome: "success", representativeCount: 1},
				{serviceName: "service-A", agentName: "java", destination: destinationZ, targetType: trgTypeZ, targetName: trgNameZ, outcome: "success", representativeCount: 0},
				{serviceName: "service-A", agentName: "java", destination: destinationZ, targetType: trgTypeZ, targetName: trgNameZ, outcome: "failure", representativeCount: 1},
			},
			getExpectedEvents: func(ts time.Time, duration, ivl time.Duration, count int) []*modelpb.APMEvent {
				return []*modelpb.APMEvent{
					{
						Timestamp: modelpb.FromTime(ts.Truncate(ivl)),
						Agent:     &modelpb.Agent{Name: "java"},
						Service: &modelpb.Service{
							Name: "service-A",
						},
						Event: &modelpb.Event{
							Received: modelpb.FromTime(now),
						},
						Metricset: &modelpb.Metricset{
							Name:     "service_summary",
							Interval: formatDuration(ivl),
						},
						Labels:        defaultLabels,
						NumericLabels: defaultNumericLabels,
					}, {
						Timestamp: modelpb.FromTime(ts.Truncate(ivl)),
						Agent:     &modelpb.Agent{Name: "python"},
						Service: &modelpb.Service{
							Name: "service-B",
						},
						Event: &modelpb.Event{
							Received: modelpb.FromTime(now),
						},
						Metricset: &modelpb.Metricset{
							Name:     "service_summary",
							Interval: formatDuration(ivl),
						},
						Labels:        defaultLabels,
						NumericLabels: defaultNumericLabels,
					}, {
						Timestamp: modelpb.FromTime(ts.Truncate(ivl)),
						Agent:     &modelpb.Agent{Name: "java"},
						Service: &modelpb.Service{
							Name: "service-A",
							Target: &modelpb.ServiceTarget{
								Type: trgTypeX,
								Name: trgNameX,
							},
						},
						Event: &modelpb.Event{
							Outcome:  "success",
							Received: modelpb.FromTime(now),
						},
						Metricset: &modelpb.Metricset{
							Name:     "service_destination",
							Interval: formatDuration(ivl),
							DocCount: uint64(count),
						},
						Span: &modelpb.Span{
							Name: "service-A:" + destinationX,
							DestinationService: &modelpb.DestinationService{
								Resource: destinationX,
								ResponseTime: &modelpb.AggregatedDuration{
									Count: uint64(count),
									Sum:   uint64(time.Duration(count) * duration),
								},
							},
						},
						Labels:        defaultLabels,
						NumericLabels: defaultNumericLabels,
					}, {
						Timestamp: modelpb.FromTime(ts.Truncate(ivl)),
						Agent:     &modelpb.Agent{Name: "java"},
						Service: &modelpb.Service{
							Name: "service-A",
							Target: &modelpb.ServiceTarget{
								Type: trgTypeZ,
								Name: trgNameZ,
							},
						},
						Event: &modelpb.Event{
							Outcome:  "failure",
							Received: modelpb.FromTime(now),
						},
						Metricset: &modelpb.Metricset{
							Name:     "service_destination",
							Interval: formatDuration(ivl),
							DocCount: uint64(count),
						},
						Span: &modelpb.Span{
							Name: "service-A:" + destinationZ,
							DestinationService: &modelpb.DestinationService{
								Resource: destinationZ,
								ResponseTime: &modelpb.AggregatedDuration{
									Count: uint64(count),
									Sum:   uint64(time.Duration(count) * duration),
								},
							},
						},
						Labels:        defaultLabels,
						NumericLabels: defaultNumericLabels,
					}, {
						Timestamp: modelpb.FromTime(ts.Truncate(ivl)),
						Agent:     &modelpb.Agent{Name: "java"},
						Service: &modelpb.Service{
							Name: "service-A",
							Target: &modelpb.ServiceTarget{
								Type: trgTypeZ,
								Name: trgNameZ,
							},
						},
						Event: &modelpb.Event{
							Outcome:  "success",
							Received: modelpb.FromTime(now),
						},
						Metricset: &modelpb.Metricset{
							Name:     "service_destination",
							Interval: formatDuration(ivl),
							DocCount: uint64(3 * count),
						},
						Span: &modelpb.Span{
							Name: "service-A:" + destinationZ,
							DestinationService: &modelpb.DestinationService{
								Resource: destinationZ,
								ResponseTime: &modelpb.AggregatedDuration{
									Count: uint64(3 * count),
									Sum:   uint64(time.Duration(3*count) * duration),
								},
							},
						},
						Labels:        defaultLabels,
						NumericLabels: defaultNumericLabels,
					}, {
						Timestamp: modelpb.FromTime(ts.Truncate(ivl)),
						Agent:     &modelpb.Agent{Name: "python"},
						Service: &modelpb.Service{
							Name: "service-B",
							Target: &modelpb.ServiceTarget{
								Type: trgTypeZ,
								Name: trgNameZ,
							},
						},
						Event: &modelpb.Event{
							Outcome:  "success",
							Received: modelpb.FromTime(now),
						},
						Metricset: &modelpb.Metricset{
							Name:     "service_destination",
							Interval: formatDuration(ivl),
							DocCount: uint64(count),
						},
						Span: &modelpb.Span{
							Name: "service-B:" + destinationZ,
							DestinationService: &modelpb.DestinationService{
								Resource: destinationZ,
								ResponseTime: &modelpb.AggregatedDuration{
									Count: uint64(count),
									Sum:   uint64(time.Duration(count) * duration),
								},
							},
						},
						Labels:        defaultLabels,
						NumericLabels: defaultNumericLabels,
					},
				}
			},
		}, {
			name: "with_no_destination_and_no_service_target",
			inputs: []input{
				{serviceName: "service-A", agentName: "java", outcome: "success", representativeCount: 1},
			},
			getExpectedEvents: func(ts time.Time, duration, ivl time.Duration, _ int) []*modelpb.APMEvent {
				return []*modelpb.APMEvent{
					{
						Timestamp: modelpb.FromTime(ts.Truncate(ivl)),
						Agent:     &modelpb.Agent{Name: "java"},
						Service: &modelpb.Service{
							Name: "service-A",
						},
						Event: &modelpb.Event{
							Received: modelpb.FromTime(now),
						},
						Metricset: &modelpb.Metricset{
							Name:     "service_summary",
							Interval: formatDuration(ivl),
						},
						Labels:        defaultLabels,
						NumericLabels: defaultNumericLabels,
					},
				}
			},
		}, {
			name: "with no destination and a service target",
			inputs: []input{
				{serviceName: "service-A", agentName: "java", targetType: trgTypeZ, targetName: trgNameZ, outcome: "success", representativeCount: 1},
			},
			getExpectedEvents: func(ts time.Time, duration, ivl time.Duration, count int) []*modelpb.APMEvent {
				return []*modelpb.APMEvent{
					{
						Timestamp: modelpb.FromTime(ts.Truncate(ivl)),
						Agent:     &modelpb.Agent{Name: "java"},
						Service: &modelpb.Service{
							Name: "service-A",
						},
						Event: &modelpb.Event{
							Received: modelpb.FromTime(now),
						},
						Metricset: &modelpb.Metricset{
							Name:     "service_summary",
							Interval: formatDuration(ivl),
						},
						Labels:        defaultLabels,
						NumericLabels: defaultNumericLabels,
					}, {
						Timestamp: modelpb.FromTime(ts.Truncate(ivl)),
						Agent:     &modelpb.Agent{Name: "java"},
						Service: &modelpb.Service{
							Name: "service-A",
							Target: &modelpb.ServiceTarget{
								Type: trgTypeZ,
								Name: trgNameZ,
							},
						},
						Event: &modelpb.Event{
							Outcome:  "success",
							Received: modelpb.FromTime(now),
						},
						Metricset: &modelpb.Metricset{
							Name:     "service_destination",
							Interval: formatDuration(ivl),
							DocCount: uint64(count),
						},
						Span: &modelpb.Span{
							Name: "service-A:",
							DestinationService: &modelpb.DestinationService{
								ResponseTime: &modelpb.AggregatedDuration{
									Count: uint64(count),
									Sum:   uint64(time.Duration(count) * duration),
								},
							},
						},
						Labels:        defaultLabels,
						NumericLabels: defaultNumericLabels,
					},
				}
			},
		}, {
			name: "with a destination and no service target",
			inputs: []input{
				{serviceName: "service-A", agentName: "java", destination: destinationZ, outcome: "success", representativeCount: 1},
			},
			getExpectedEvents: func(ts time.Time, duration, ivl time.Duration, count int) []*modelpb.APMEvent {
				return []*modelpb.APMEvent{
					{
						Timestamp: modelpb.FromTime(ts.Truncate(ivl)),
						Agent:     &modelpb.Agent{Name: "java"},
						Service: &modelpb.Service{
							Name: "service-A",
						},
						Event: &modelpb.Event{
							Received: modelpb.FromTime(now),
						},
						Metricset: &modelpb.Metricset{
							Name:     "service_summary",
							Interval: formatDuration(ivl),
						},
						Labels:        defaultLabels,
						NumericLabels: defaultNumericLabels,
					}, {
						Timestamp: modelpb.FromTime(ts.Truncate(ivl)),
						Agent:     &modelpb.Agent{Name: "java"},
						Service: &modelpb.Service{
							Name: "service-A",
						},
						Event: &modelpb.Event{
							Outcome:  "success",
							Received: modelpb.FromTime(now),
						},
						Metricset: &modelpb.Metricset{
							Name:     "service_destination",
							Interval: formatDuration(ivl),
							DocCount: uint64(count),
						},
						Span: &modelpb.Span{
							Name: "service-A:" + destinationZ,
							DestinationService: &modelpb.DestinationService{
								Resource: destinationZ,
								ResponseTime: &modelpb.AggregatedDuration{
									Count: uint64(count),
									Sum:   uint64(time.Duration(count) * duration),
								},
							},
						},
						Labels:        defaultLabels,
						NumericLabels: defaultNumericLabels,
					},
				}
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var actualEvents []*modelpb.APMEvent
			aggregationIvls := []time.Duration{time.Minute, 10 * time.Minute, time.Hour}
			agg, err := New(
				WithLimits(Limits{
					MaxSpanGroups:                         1000,
					MaxSpanGroupsPerService:               100,
					MaxTransactionGroups:                  100,
					MaxTransactionGroupsPerService:        10,
					MaxServiceTransactionGroups:           100,
					MaxServiceTransactionGroupsPerService: 10,
					MaxServices:                           10,
				}),
				WithAggregationIntervals(aggregationIvls),
				WithProcessor(sliceProcessor(&actualEvents)),
				WithDataDir(t.TempDir()),
			)
			require.NoError(t, err)

			count := 100
			duration := 100 * time.Millisecond
			for _, in := range tt.inputs {
				span := makeSpan(
					now,
					in.serviceName,
					in.agentName,
					in.destination,
					in.targetType,
					in.targetName,
					in.outcome,
					duration,
					in.representativeCount,
					defaultLabels,
					defaultNumericLabels,
				)
				for i := 0; i < count; i++ {
					err := agg.AggregateBatch(
						context.Background(),
						EncodeToCombinedMetricsKeyID(t, "ab01"),
						&modelpb.Batch{span},
					)
					require.NoError(t, err)
				}
			}
			require.NoError(t, agg.Close(context.Background()))
			var expectedEvents []*modelpb.APMEvent
			for _, ivl := range aggregationIvls {
				expectedEvents = append(expectedEvents, tt.getExpectedEvents(now, duration, ivl, count)...)
			}
			sortKey := func(e *modelpb.APMEvent) string {
				var sb strings.Builder
				sb.WriteString(e.GetService().GetName())
				sb.WriteString(e.GetAgent().GetName())
				sb.WriteString(e.GetMetricset().GetName())
				sb.WriteString(e.GetMetricset().GetInterval())
				destSvc := e.GetSpan().GetDestinationService()
				if destSvc != nil {
					sb.WriteString(destSvc.GetResource())
				}
				target := e.GetService().GetTarget()
				if target != nil {
					sb.WriteString(target.GetName())
					sb.WriteString(target.GetType())
				}
				sb.WriteString(e.GetEvent().GetOutcome())
				return sb.String()
			}
			sort.Slice(expectedEvents, func(i, j int) bool {
				return sortKey(expectedEvents[i]) < sortKey(expectedEvents[j])
			})
			sort.Slice(actualEvents, func(i, j int) bool {
				return sortKey(actualEvents[i]) < sortKey(actualEvents[j])
			})
			assert.Empty(t, cmp.Diff(
				expectedEvents, actualEvents,
				cmpopts.EquateEmpty(),
				cmpopts.IgnoreTypes(netip.Addr{}),
				protocmp.Transform(),
				protocmp.IgnoreFields(&modelpb.Event{}, "received"),
			))
		})
	}
}

func TestAggregateCombinedMetrics(t *testing.T) {
	aggIvl := time.Second
	now := time.Now().Truncate(aggIvl)
	cmkID := EncodeToCombinedMetricsKeyID(t, "ab01")

	for _, tc := range []struct {
		name            string
		cfgOpts         []Option
		input           []*TestCombinedMetrics
		expected        []*aggregationpb.CombinedMetrics
		expectedOutcome string
		eventsCount     int
	}{
		{
			name: "base",
			input: []*TestCombinedMetrics{
				NewTestCombinedMetrics(
					WithEventsTotal(1),
					WithKey(CombinedMetricsKey{
						Interval:       aggIvl,
						ProcessingTime: now,
						ID:             cmkID,
					}),
				).AddServiceMetrics(serviceAggregationKey{
					Timestamp:   now,
					ServiceName: "test-svc",
				}).AddTransaction(transactionAggregationKey{
					TransactionName: "txntest",
					TransactionType: "txntype",
				}).AddServiceTransaction(serviceTransactionAggregationKey{
					TransactionType: "txntype",
				}).GetTest(),

				NewTestCombinedMetrics(
					WithEventsTotal(1),
					WithKey(CombinedMetricsKey{
						Interval:       aggIvl,
						ProcessingTime: now,
						ID:             cmkID,
					}),
				).AddServiceMetrics(serviceAggregationKey{
					Timestamp:   now,
					ServiceName: "test-svc",
				}).AddSpan(spanAggregationKey{
					SpanName:   "spantest",
					TargetType: "db",
					TargetName: "test",
				}, WithSpanDuration(time.Second), WithSpanCount(100)).GetTest(),
			},
			expected: []*aggregationpb.CombinedMetrics{
				NewTestCombinedMetrics(WithEventsTotal(2)).
					AddServiceMetrics(serviceAggregationKey{
						Timestamp:   now,
						ServiceName: "test-svc",
					}).
					AddSpan(spanAggregationKey{
						SpanName:   "spantest",
						TargetType: "db",
						TargetName: "test",
					}, WithSpanDuration(time.Second), WithSpanCount(100)).
					AddTransaction(transactionAggregationKey{
						TransactionName: "txntest",
						TransactionType: "txntype",
					}).
					AddServiceTransaction(serviceTransactionAggregationKey{
						TransactionType: "txntype",
					}).GetProto(),
			},
			expectedOutcome: "success",
			eventsCount:     2,
		},
		{
			name: "without_lookback",
			input: []*TestCombinedMetrics{
				NewTestCombinedMetrics(
					WithEventsTotal(1),
					// Key with very old processing time will be dropped if
					// it is not within lookback period.
					WithKey(CombinedMetricsKey{
						Interval:       aggIvl,
						ProcessingTime: now.Add(-time.Hour),
						ID:             cmkID,
					}),
				).AddServiceMetrics(serviceAggregationKey{
					Timestamp:   now,
					ServiceName: "test-svc",
				}).AddTransaction(transactionAggregationKey{
					TransactionName: "txntest",
					TransactionType: "txntype",
				}).AddServiceTransaction(serviceTransactionAggregationKey{
					TransactionType: "txntype",
				}).GetTest(),
			},
			expected:        []*aggregationpb.CombinedMetrics{}, // metrics are silently dropped
			expectedOutcome: "failure",
			eventsCount:     1,
		},
		{
			name:    "with_lookback",
			cfgOpts: []Option{WithLookback(2 * time.Hour)},
			input: []*TestCombinedMetrics{
				NewTestCombinedMetrics(
					WithEventsTotal(1),
					// Key with very old processing time will be dropped if
					// it is not within lookback period.
					WithKey(CombinedMetricsKey{
						Interval:       aggIvl,
						ProcessingTime: now.Add(-time.Hour),
						ID:             cmkID,
					}),
				).AddServiceMetrics(serviceAggregationKey{
					Timestamp:   now,
					ServiceName: "test-svc",
				}).AddTransaction(transactionAggregationKey{
					TransactionName: "txntest",
					TransactionType: "txntype",
				}).AddServiceTransaction(serviceTransactionAggregationKey{
					TransactionType: "txntype",
				}).GetTest(),
			},
			expected: []*aggregationpb.CombinedMetrics{
				NewTestCombinedMetrics(WithEventsTotal(1)).
					AddServiceMetrics(serviceAggregationKey{
						Timestamp:   now,
						ServiceName: "test-svc",
					}).
					AddTransaction(transactionAggregationKey{
						TransactionName: "txntest",
						TransactionType: "txntype",
					}).
					AddServiceTransaction(serviceTransactionAggregationKey{
						TransactionType: "txntype",
					}).GetProto(),
			},
			expectedOutcome: "success",
			eventsCount:     1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var output []*aggregationpb.CombinedMetrics
			gatherer, err := apmotel.NewGatherer()
			require.NoError(t, err)
			mp := metric.NewMeterProvider(metric.WithReader(gatherer))
			agg, err := New(append(
				tc.cfgOpts,
				WithDataDir(t.TempDir()),
				WithAggregationIntervals([]time.Duration{aggIvl}),
				WithProcessor(combinedMetricsSliceProcessor(&output)),
				WithLimits(Limits{
					MaxServices:                           100,
					MaxSpanGroups:                         100,
					MaxSpanGroupsPerService:               100,
					MaxTransactionGroups:                  100,
					MaxTransactionGroupsPerService:        100,
					MaxServiceTransactionGroups:           100,
					MaxServiceTransactionGroupsPerService: 100,
				}),
				WithHarvestDelay(time.Hour),
				WithMeter(mp.Meter("test")),
			)...)
			require.NoError(t, err)

			for _, tcm := range tc.input {
				err := agg.AggregateCombinedMetrics(context.Background(), tcm.GetKey(), tcm.GetProto())
				require.NoError(t, err)
			}
			require.NoError(t, agg.Close(context.Background()))

			assert.Empty(t, cmp.Diff(
				tc.expected,
				output,
				append(combinedMetricsSliceSorters,
					cmpopts.EquateEmpty(),
					cmpopts.EquateApprox(0, 0.01),
					cmp.Comparer(func(a, b hdrhistogram.HybridCountsRep) bool {
						return a.Equal(&b)
					}),
					protocmp.Transform(),
				)...,
			))

			expectedMeasurements := []apmmodel.Metrics{
				{
					Samples: map[string]apmmodel.Metric{
						"events.processed.count": {Value: float64(tc.eventsCount)},
					},
					Labels: apmmodel.StringMap{
						apmmodel.StringMapItem{Key: aggregationIvlKey, Value: formatDuration(aggIvl)},
						apmmodel.StringMapItem{Key: "outcome", Value: tc.expectedOutcome},
					},
				},
			}
			assert.Empty(t, cmp.Diff(
				expectedMeasurements,
				gatherMetrics(
					gatherer,
					withFilterMetrics([]string{"events.processed.count"}),
					withZeroHistogramValues(true),
				),
				cmpopts.IgnoreUnexported(apmmodel.Time{}),
			))
		})
	}
}

func TestCombinedMetricsKeyOrdered(t *testing.T) {
	// To Allow for retrieving combined metrics by time range, the metrics should
	// be ordered by processing time.
	ts := time.Now().Add(-time.Hour)
	ivl := time.Minute

	cmID := EncodeToCombinedMetricsKeyID(t, "ab01")
	before := CombinedMetricsKey{
		ProcessingTime: ts.Truncate(time.Minute),
		Interval:       ivl,
		ID:             cmID,
	}
	beforeBytes := make([]byte, CombinedMetricsKeyEncodedSize)
	afterBytes := make([]byte, CombinedMetricsKeyEncodedSize)

	for i := 0; i < 10; i++ {
		ts = ts.Add(time.Minute)
		cmID = EncodeToCombinedMetricsKeyID(t, fmt.Sprintf("ab%02d", rand.Intn(100)))
		after := CombinedMetricsKey{
			ProcessingTime: ts.Truncate(time.Minute),
			Interval:       ivl,
			// combined metrics ID shouldn't matter. Keep length to be
			// 5 to ensure it is within expected bounds of the
			// sized buffer.
			ID: cmID,
		}
		require.NoError(t, after.MarshalBinaryToSizedBuffer(afterBytes))
		require.NoError(t, before.MarshalBinaryToSizedBuffer(beforeBytes))

		// before should always come first
		assert.Equal(t, -1, pebble.DefaultComparer.Compare(beforeBytes, afterBytes))

		before = after
	}
}

// Keys should be ordered such that all the partitions for a specific ID is listed
// before any other combined metrics ID.
func TestCombinedMetricsKeyOrderedByProjectID(t *testing.T) {
	// To Allow for retrieving combined metrics by time range, the metrics should
	// be ordered by processing time.
	ts := time.Now().Add(-time.Hour)
	ivl := time.Minute

	keyTemplate := CombinedMetricsKey{
		ProcessingTime: ts.Truncate(time.Minute),
		Interval:       ivl,
	}
	cmCount := 1000
	pidCount := 500
	keys := make([]CombinedMetricsKey, 0, cmCount*pidCount)

	for i := 0; i < cmCount; i++ {
		cmID := EncodeToCombinedMetricsKeyID(t, fmt.Sprintf("ab%06d", i))
		for k := 0; k < pidCount; k++ {
			key := keyTemplate
			key.PartitionID = uint16(k)
			key.ID = cmID
			keys = append(keys, key)
		}
	}

	before := keys[0]
	beforeBytes := make([]byte, CombinedMetricsKeyEncodedSize)
	afterBytes := make([]byte, CombinedMetricsKeyEncodedSize)

	for i := 1; i < len(keys); i++ {
		ts = ts.Add(time.Minute)
		after := keys[i]
		require.NoError(t, after.MarshalBinaryToSizedBuffer(afterBytes))
		require.NoError(t, before.MarshalBinaryToSizedBuffer(beforeBytes))

		// before should always come first
		if !assert.Equal(
			t, -1,
			pebble.DefaultComparer.Compare(beforeBytes, afterBytes),
			fmt.Sprintf("(%s, %d) should come before (%s, %d)", before.ID, before.PartitionID, after.ID, after.PartitionID),
		) {
			assert.FailNow(t, "keys not in expected order")
		}

		before = after
	}
}

func TestHarvest(t *testing.T) {
	cmCount := 5
	ivls := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second}
	m := make(map[time.Duration]map[[16]byte]bool)
	processorDone := make(chan struct{})
	processor := func(
		_ context.Context,
		cmk CombinedMetricsKey,
		_ *aggregationpb.CombinedMetrics,
		ivl time.Duration,
	) error {
		cmMap, ok := m[ivl]
		if !ok {
			m[ivl] = make(map[[16]byte]bool)
			cmMap = m[ivl]
		}
		// For each unique interval, we should only have a single combined metrics ID
		if _, ok := cmMap[cmk.ID]; ok {
			assert.FailNow(t, "duplicate combined metrics ID found")
		}
		cmMap[cmk.ID] = true
		// For successful harvest, all combined metrics IDs foreach interval should be
		// harvested
		if len(m) == len(ivls) {
			var remaining bool
			for k := range m {
				if len(m[k]) != cmCount {
					remaining = true
				}
			}
			if !remaining {
				close(processorDone)
			}
		}
		return nil
	}
	gatherer, err := apmotel.NewGatherer()
	require.NoError(t, err)

	agg, err := New(
		WithDataDir(t.TempDir()),
		WithLimits(Limits{
			MaxSpanGroups:                         1000,
			MaxTransactionGroups:                  100,
			MaxTransactionGroupsPerService:        10,
			MaxServiceTransactionGroups:           100,
			MaxServiceTransactionGroupsPerService: 10,
			MaxServices:                           10,
		}),
		WithProcessor(processor),
		WithAggregationIntervals(ivls),
		WithMeter(metric.NewMeterProvider(metric.WithReader(gatherer)).Meter("test")),
		WithCombinedMetricsIDToKVs(func(id [16]byte) []attribute.KeyValue {
			return []attribute.KeyValue{attribute.String("id_key", string(id[:]))}
		}),
	)
	require.NoError(t, err)
	go func() {
		agg.Run(context.Background())
	}()
	t.Cleanup(func() {
		agg.Close(context.Background())
	})

	var batch modelpb.Batch
	batch = append(batch, &modelpb.APMEvent{
		Transaction: &modelpb.Transaction{
			Name:                "txn",
			Type:                "type",
			RepresentativeCount: 1,
		},
	})
	expectedMeasurements := make([]apmmodel.Metrics, 0, cmCount+(cmCount*len(ivls)))
	for i := 0; i < cmCount; i++ {
		cmID := EncodeToCombinedMetricsKeyID(t, fmt.Sprintf("ab%2d", i))
		require.NoError(t, agg.AggregateBatch(context.Background(), cmID, &batch))
		expectedMeasurements = append(expectedMeasurements, apmmodel.Metrics{
			Samples: map[string]apmmodel.Metric{
				"events.processed.bytes": {Value: 252},
			},
			Labels: apmmodel.StringMap{
				apmmodel.StringMapItem{Key: "id_key", Value: string(cmID[:])},
				apmmodel.StringMapItem{Key: "outcome", Value: string("success")},
			},
		})
		for _, ivl := range ivls {
			expectedMeasurements = append(expectedMeasurements, apmmodel.Metrics{
				Samples: map[string]apmmodel.Metric{
					"events.processed.count":          {Value: float64(len(batch))},
					"events.processed.latency":        {Type: "histogram", Counts: []uint64{1}, Values: []float64{0}},
					"events.processed.queued-latency": {Type: "histogram", Counts: []uint64{1}, Values: []float64{0}},
				},
				Labels: apmmodel.StringMap{
					apmmodel.StringMapItem{Key: aggregationIvlKey, Value: ivl.String()},
					apmmodel.StringMapItem{Key: "id_key", Value: string(cmID[:])},
					apmmodel.StringMapItem{Key: "outcome", Value: string("success")},
				},
			})
		}
	}

	// The test is designed to timeout if it fails. The test asserts most of the
	// logic in processor. If all expected metrics are harvested then the
	// processor broadcasts this by closing the processorDone channel and we call
	// it a success. If the harvest hasn't finished then the test times out and
	// we call it a failure. Due to the nature of how the aggregator works, it is
	// possible that this test becomes flaky if there is a bug.
	select {
	case <-processorDone:
	case <-time.After(8 * time.Second):
		t.Fatal("harvest didn't finish within expected time")
	}
	assert.Empty(t, cmp.Diff(
		expectedMeasurements,
		gatherMetrics(
			gatherer,
			withIgnoreMetricPrefix("pebble."),
			withZeroHistogramValues(true),
		),
		cmpopts.IgnoreUnexported(apmmodel.Time{}),
		cmpopts.SortSlices(func(a, b apmmodel.Metrics) bool {
			if len(a.Labels) != len(b.Labels) {
				return len(a.Labels) < len(b.Labels)
			}
			for i := 0; i < len(a.Labels); i++ {
				// assuming keys are ordered
				if a.Labels[i].Value != b.Labels[i].Value {
					return a.Labels[i].Value < b.Labels[i].Value
				}
			}
			return false
		}),
	))
}

func TestAggregateAndHarvest(t *testing.T) {
	txnDuration := 100 * time.Millisecond

	runTest := func(t *testing.T, batch modelpb.Batch, expected []*modelpb.APMEvent) {
		var events []*modelpb.APMEvent
		agg, err := New(
			WithDataDir(t.TempDir()),
			WithLimits(Limits{
				MaxSpanGroups:                         1000,
				MaxSpanGroupsPerService:               100,
				MaxTransactionGroups:                  100,
				MaxTransactionGroupsPerService:        10,
				MaxServiceTransactionGroups:           100,
				MaxServiceTransactionGroupsPerService: 10,
				MaxServices:                           10,
			}),
			WithProcessor(sliceProcessor(&events)),
			WithAggregationIntervals([]time.Duration{time.Second}),
		)
		require.NoError(t, err)
		require.NoError(t, agg.AggregateBatch(
			context.Background(),
			EncodeToCombinedMetricsKeyID(t, "ab01"),
			&batch,
		))
		require.NoError(t, agg.Close(context.Background()))

		assert.Empty(t, cmp.Diff(
			expected,
			events,
			cmpopts.IgnoreTypes(netip.Addr{}),
			cmpopts.SortSlices(func(a, b *modelpb.APMEvent) bool {
				return strings.Compare(a.String(), b.String()) == -1
			}),
			protocmp.Transform(),
			protocmp.IgnoreFields(&modelpb.Event{}, "received"),
		))
	}

	t.Run("success case", func(t *testing.T) {
		input := modelpb.Batch{
			{
				Event: &modelpb.Event{
					Outcome:  "success",
					Duration: uint64(txnDuration),
				},
				Transaction: &modelpb.Transaction{
					Name:                "foo",
					Type:                "txtype",
					RepresentativeCount: 1,
				},
				Service: &modelpb.Service{Name: "svc"},
				Labels: modelpb.Labels{
					"department_name": &modelpb.LabelValue{Global: true, Value: "apm"},
					"organization":    &modelpb.LabelValue{Global: true, Value: "observability"},
					"company":         &modelpb.LabelValue{Global: true, Value: "elastic"},
					"mylabel":         &modelpb.LabelValue{Global: false, Value: "myvalue"},
				},
				NumericLabels: modelpb.NumericLabels{
					"user_id":        &modelpb.NumericLabelValue{Global: true, Value: 100},
					"cost_center":    &modelpb.NumericLabelValue{Global: true, Value: 10},
					"mynumericlabel": &modelpb.NumericLabelValue{Global: false, Value: 1},
				},
			},
		}

		expected := []*modelpb.APMEvent{
			{
				Timestamp: modelpb.FromTime(time.Unix(0, 0).UTC()),
				Event: &modelpb.Event{
					SuccessCount: &modelpb.SummaryMetric{
						Count: 1,
						Sum:   1,
					},
					Outcome: "success",
				},
				Transaction: &modelpb.Transaction{
					Name: "foo",
					Type: "txtype",
					Root: true,
					DurationSummary: &modelpb.SummaryMetric{
						Count: 1,
						Sum:   100351, // Estimate from histogram
					},
					DurationHistogram: &modelpb.Histogram{
						Values: []float64{100351},
						Counts: []uint64{1},
					},
				},
				Service: &modelpb.Service{
					Name: "svc",
				},
				Labels: modelpb.Labels{
					"department_name": &modelpb.LabelValue{Global: true, Value: "apm"},
					"organization":    &modelpb.LabelValue{Global: true, Value: "observability"},
					"company":         &modelpb.LabelValue{Global: true, Value: "elastic"},
				},
				NumericLabels: modelpb.NumericLabels{
					"user_id":     &modelpb.NumericLabelValue{Global: true, Value: 100},
					"cost_center": &modelpb.NumericLabelValue{Global: true, Value: 10},
				},
				Metricset: &modelpb.Metricset{
					Name:     "transaction",
					DocCount: 1,
					Interval: "1s",
				},
			},
			{
				Timestamp: modelpb.FromTime(time.Unix(0, 0).UTC()),
				Event:     &modelpb.Event{},
				Service: &modelpb.Service{
					Name: "svc",
				},
				Labels: modelpb.Labels{
					"department_name": &modelpb.LabelValue{Global: true, Value: "apm"},
					"organization":    &modelpb.LabelValue{Global: true, Value: "observability"},
					"company":         &modelpb.LabelValue{Global: true, Value: "elastic"},
				},
				NumericLabels: modelpb.NumericLabels{
					"user_id":     &modelpb.NumericLabelValue{Global: true, Value: 100},
					"cost_center": &modelpb.NumericLabelValue{Global: true, Value: 10},
				},
				Metricset: &modelpb.Metricset{
					Name:     "service_summary",
					Interval: "1s",
				},
			},
			{
				Timestamp: modelpb.FromTime(time.Unix(0, 0).UTC()),
				Event: &modelpb.Event{
					SuccessCount: &modelpb.SummaryMetric{
						Count: 1,
						Sum:   1,
					},
				},
				Transaction: &modelpb.Transaction{
					Type: "txtype",
					DurationSummary: &modelpb.SummaryMetric{
						Count: 1,
						Sum:   100351, // Estimate from histogram
					},
					DurationHistogram: &modelpb.Histogram{
						Values: []float64{100351},
						Counts: []uint64{1},
					},
				},
				Service: &modelpb.Service{
					Name: "svc",
				},
				Labels: modelpb.Labels{
					"department_name": &modelpb.LabelValue{Global: true, Value: "apm"},
					"organization":    &modelpb.LabelValue{Global: true, Value: "observability"},
					"company":         &modelpb.LabelValue{Global: true, Value: "elastic"},
				},
				NumericLabels: modelpb.NumericLabels{
					"user_id":     &modelpb.NumericLabelValue{Global: true, Value: 100},
					"cost_center": &modelpb.NumericLabelValue{Global: true, Value: 10},
				},
				Metricset: &modelpb.Metricset{
					Name:     "service_transaction",
					DocCount: 1,
					Interval: "1s",
				},
			},
		}

		runTest(t, input, expected)
	})

	t.Run("with multiple global labels values", func(t *testing.T) {
		input := modelpb.Batch{
			{
				Event: &modelpb.Event{
					Outcome:  "success",
					Duration: uint64(txnDuration),
				},
				Transaction: &modelpb.Transaction{
					Name:                "foo",
					Type:                "txtype",
					RepresentativeCount: 1,
				},
				Service: &modelpb.Service{Name: "svc"},
				Labels: modelpb.Labels{
					"baz": &modelpb.LabelValue{Global: true, Values: []string{"asd", "qwe"}},
					"tag": &modelpb.LabelValue{Global: true, Values: []string{"asd", "qwe"}},
				},
				NumericLabels: modelpb.NumericLabels{
					"bar": &modelpb.NumericLabelValue{Global: true, Values: []float64{1, 2}},
				},
			},
			{
				Event: &modelpb.Event{
					Outcome:  "success",
					Duration: uint64(txnDuration),
				},
				Transaction: &modelpb.Transaction{
					Name:                "foo",
					Type:                "txtype",
					RepresentativeCount: 1,
				},
				Service: &modelpb.Service{Name: "svc"},
				Labels: modelpb.Labels{
					"baz": &modelpb.LabelValue{Global: true, Values: []string{"rty", "fgh"}},
				},
				NumericLabels: modelpb.NumericLabels{
					"bar": &modelpb.NumericLabelValue{Global: true, Values: []float64{4, 5}},
				},
			},
		}

		expected := []*modelpb.APMEvent{
			{
				Timestamp: modelpb.FromTime(time.Unix(0, 0).UTC()),
				Event: &modelpb.Event{
					SuccessCount: &modelpb.SummaryMetric{
						Count: 1,
						Sum:   1,
					},
					Outcome: "success",
				},
				Transaction: &modelpb.Transaction{
					Name: "foo",
					Type: "txtype",
					Root: true,
					DurationSummary: &modelpb.SummaryMetric{
						Count: 1,
						Sum:   100351, // Estimate from histogram
					},
					DurationHistogram: &modelpb.Histogram{
						Values: []float64{100351},
						Counts: []uint64{1},
					},
				},
				Service: &modelpb.Service{
					Name: "svc",
				},
				Labels: modelpb.Labels{
					"baz": &modelpb.LabelValue{Global: true, Values: []string{"rty", "fgh"}},
				},
				NumericLabels: modelpb.NumericLabels{
					"bar": &modelpb.NumericLabelValue{Global: true, Values: []float64{4, 5}},
				},
				Metricset: &modelpb.Metricset{
					Name:     "transaction",
					DocCount: 1,
					Interval: "1s",
				},
			},
			{
				Timestamp: modelpb.FromTime(time.Unix(0, 0).UTC()),
				Event: &modelpb.Event{
					SuccessCount: &modelpb.SummaryMetric{
						Count: 1,
						Sum:   1,
					},
					Outcome: "success",
				},
				Transaction: &modelpb.Transaction{
					Name: "foo",
					Type: "txtype",
					Root: true,
					DurationSummary: &modelpb.SummaryMetric{
						Count: 1,
						Sum:   100351, // Estimate from histogram
					},
					DurationHistogram: &modelpb.Histogram{
						Values: []float64{100351},
						Counts: []uint64{1},
					},
				},
				Service: &modelpb.Service{
					Name: "svc",
				},
				Labels: modelpb.Labels{
					"baz": &modelpb.LabelValue{Global: true, Values: []string{"asd", "qwe"}},
					"tag": &modelpb.LabelValue{Global: true, Values: []string{"asd", "qwe"}},
				},
				NumericLabels: modelpb.NumericLabels{
					"bar": &modelpb.NumericLabelValue{Global: true, Values: []float64{1, 2}},
				},
				Metricset: &modelpb.Metricset{
					Name:     "transaction",
					DocCount: 1,
					Interval: "1s",
				},
			},
			{
				Timestamp: modelpb.FromTime(time.Unix(0, 0).UTC()),
				Event:     &modelpb.Event{},
				Service: &modelpb.Service{
					Name: "svc",
				},
				Labels: modelpb.Labels{
					"baz": &modelpb.LabelValue{Global: true, Values: []string{"rty", "fgh"}},
				},
				NumericLabels: modelpb.NumericLabels{
					"bar": &modelpb.NumericLabelValue{Global: true, Values: []float64{4, 5}},
				},
				Metricset: &modelpb.Metricset{
					Name:     "service_summary",
					Interval: "1s",
				},
			},
			{
				Timestamp: modelpb.FromTime(time.Unix(0, 0).UTC()),
				Event:     &modelpb.Event{},
				Service: &modelpb.Service{
					Name: "svc",
				},
				Labels: modelpb.Labels{
					"baz": &modelpb.LabelValue{Global: true, Values: []string{"asd", "qwe"}},
					"tag": &modelpb.LabelValue{Global: true, Values: []string{"asd", "qwe"}},
				},
				NumericLabels: modelpb.NumericLabels{
					"bar": &modelpb.NumericLabelValue{Global: true, Values: []float64{1, 2}},
				},
				Metricset: &modelpb.Metricset{
					Name:     "service_summary",
					Interval: "1s",
				},
			},
			{
				Timestamp: modelpb.FromTime(time.Unix(0, 0).UTC()),
				Event: &modelpb.Event{
					SuccessCount: &modelpb.SummaryMetric{
						Count: 1,
						Sum:   1,
					},
				},
				Transaction: &modelpb.Transaction{
					Type: "txtype",
					DurationSummary: &modelpb.SummaryMetric{
						Count: 1,
						Sum:   100351, // Estimate from histogram
					},
					DurationHistogram: &modelpb.Histogram{
						Values: []float64{100351},
						Counts: []uint64{1},
					},
				},
				Service: &modelpb.Service{
					Name: "svc",
				},
				Labels: modelpb.Labels{
					"baz": &modelpb.LabelValue{Global: true, Values: []string{"rty", "fgh"}},
				},
				NumericLabels: modelpb.NumericLabels{
					"bar": &modelpb.NumericLabelValue{Global: true, Values: []float64{4, 5}},
				},
				Metricset: &modelpb.Metricset{
					Name:     "service_transaction",
					DocCount: 1,
					Interval: "1s",
				},
			},
			{
				Timestamp: modelpb.FromTime(time.Unix(0, 0).UTC()),
				Event: &modelpb.Event{
					SuccessCount: &modelpb.SummaryMetric{
						Count: 1,
						Sum:   1,
					},
				},
				Transaction: &modelpb.Transaction{
					Type: "txtype",
					DurationSummary: &modelpb.SummaryMetric{
						Count: 1,
						Sum:   100351, // Estimate from histogram
					},
					DurationHistogram: &modelpb.Histogram{
						Values: []float64{100351},
						Counts: []uint64{1},
					},
				},
				Service: &modelpb.Service{
					Name: "svc",
				},
				Labels: modelpb.Labels{
					"baz": &modelpb.LabelValue{Global: true, Values: []string{"asd", "qwe"}},
					"tag": &modelpb.LabelValue{Global: true, Values: []string{"asd", "qwe"}},
				},
				NumericLabels: modelpb.NumericLabels{
					"bar": &modelpb.NumericLabelValue{Global: true, Values: []float64{1, 2}},
				},
				Metricset: &modelpb.Metricset{
					Name:     "service_transaction",
					DocCount: 1,
					Interval: "1s",
				},
			},
		}

		runTest(t, input, expected)
	})

}

func TestHarvestOverflowCount(t *testing.T) {
	for _, tc := range []struct {
		limits                Limits
		expectedLogPerService bool
	}{
		{
			limits: Limits{
				MaxSpanGroups:                         4,
				MaxSpanGroupsPerService:               4,
				MaxTransactionGroups:                  3,
				MaxTransactionGroupsPerService:        3,
				MaxServiceTransactionGroups:           2,
				MaxServiceTransactionGroupsPerService: 2,
				MaxServices:                           1,
			},
			expectedLogPerService: true,
		},
		{
			limits: Limits{
				MaxSpanGroups:                         4,
				MaxSpanGroupsPerService:               100,
				MaxTransactionGroups:                  3,
				MaxTransactionGroupsPerService:        100,
				MaxServiceTransactionGroups:           2,
				MaxServiceTransactionGroupsPerService: 100,
				MaxServices:                           1,
			},
			expectedLogPerService: false,
		},
	} {
		limits := tc.limits
		ivls := []time.Duration{time.Minute}
		reader := metric.NewManualReader()
		meter := metric.NewMeterProvider(metric.WithReader(reader)).Meter("test")

		observedZapCore, observedLogs := observer.New(zap.WarnLevel)
		observedLogger := zap.New(observedZapCore)
		agg := newTestAggregator(t,
			WithLimits(limits),
			WithAggregationIntervals(ivls),
			WithMeter(meter),
			WithCombinedMetricsIDToKVs(func(id [16]byte) []attribute.KeyValue {
				return []attribute.KeyValue{attribute.String("id_key", "id_value")}
			}),
			WithLogger(observedLogger),
			WithOverflowLogging(true),
		)

		var batch modelpb.Batch
		for i := 0; i < limits.MaxServices+1; i++ {
			serviceName := fmt.Sprintf("service_name_%d", i)
			for i := 0; i < limits.MaxTransactionGroups+1; i++ {
				transactionName := fmt.Sprintf("transaction_name_%d", i)
				transactionType := fmt.Sprintf(
					"transaction_type_%d", i%(limits.MaxServiceTransactionGroups+1),
				)
				batch = append(batch, &modelpb.APMEvent{
					Service: &modelpb.Service{Name: serviceName},
					Transaction: &modelpb.Transaction{
						Name:                transactionName,
						Type:                transactionType,
						RepresentativeCount: 1,
					},
				})
			}
			for i := 0; i < limits.MaxSpanGroups+1; i++ {
				serviceTargetName := fmt.Sprintf("service_target_name_%d", i)
				batch = append(batch, &modelpb.APMEvent{
					Service: &modelpb.Service{
						Name: serviceName,
						Target: &modelpb.ServiceTarget{
							Name: serviceTargetName,
							Type: "service_target_type",
						},
					},
					Span: &modelpb.Span{
						Name:                "span_name",
						Type:                "span_type",
						RepresentativeCount: 1,
					},
				})
			}
		}
		cmID := EncodeToCombinedMetricsKeyID(t, "cm_id")
		require.NoError(t, agg.AggregateBatch(context.Background(), cmID, &batch))

		// Force harvest.
		require.NoError(t, agg.Close(context.Background()))

		var resourceMetrics metricdata.ResourceMetrics
		require.NoError(t, reader.Collect(context.Background(), &resourceMetrics))
		require.Len(t, resourceMetrics.ScopeMetrics, 1)
		scopeMetrics := resourceMetrics.ScopeMetrics[0]

		expected := metricdata.Sum[int64]{
			IsMonotonic: true,
			Temporality: metricdata.CumulativeTemporality,
			DataPoints: []metricdata.DataPoint[int64]{{
				Attributes: attribute.NewSet(
					attribute.String(aggregationIvlKey, "1m"),
					attribute.String(aggregationTypeKey, "service"),
					attribute.String("id_key", "id_value"),
				),
				Value: 1,
			}, {
				Attributes: attribute.NewSet(
					attribute.String(aggregationIvlKey, "1m"),
					attribute.String(aggregationTypeKey, "service_destination"),
					attribute.String("id_key", "id_value"),
				),
				Value: int64(limits.MaxSpanGroups) + 2,
			}, {
				Attributes: attribute.NewSet(
					attribute.String(aggregationIvlKey, "1m"),
					attribute.String(aggregationTypeKey, "service_transaction"),
					attribute.String("id_key", "id_value"),
				),
				Value: int64(limits.MaxServiceTransactionGroups) + 2,
			}, {
				Attributes: attribute.NewSet(
					attribute.String(aggregationIvlKey, "1m"),
					attribute.String(aggregationTypeKey, "transaction"),
					attribute.String("id_key", "id_value"),
				),
				Value: int64(limits.MaxTransactionGroups) + 2,
			}},
		}

		var found bool
		for _, metric := range scopeMetrics.Metrics {
			if metric.Name != "metrics.overflowed.count" {
				continue
			}
			metricdatatest.AssertAggregationsEqual(
				t, expected, metric.Data,
				metricdatatest.IgnoreTimestamp(),
			)
			found = true
			break
		}
		assert.True(t, found)

		assert.Len(t, observedLogs.Filter(func(entry observer.LoggedEntry) bool {
			return strings.Contains(entry.Message, "Service limit reached") &&
				entry.ContextMap()["id_key"] == "id_value"
		}).All(), 1)

		var expectedLogPerServiceCount, expectedGlobalLogCount int
		if tc.expectedLogPerService {
			expectedLogPerServiceCount = 1
			expectedGlobalLogCount = 0
		} else {
			expectedLogPerServiceCount = 0
			expectedGlobalLogCount = 1
		}

		assert.Len(t, observedLogs.Filter(func(entry observer.LoggedEntry) bool {
			return strings.Contains(entry.Message, "Transaction group per service limit reached") &&
				entry.ContextMap()["id_key"] == "id_value"
		}).All(), expectedLogPerServiceCount)

		assert.Len(t, observedLogs.Filter(func(entry observer.LoggedEntry) bool {
			return strings.Contains(entry.Message, "Service transaction group per service limit reached") &&
				entry.ContextMap()["id_key"] == "id_value"
		}).All(), expectedLogPerServiceCount)

		assert.Len(t, observedLogs.Filter(func(entry observer.LoggedEntry) bool {
			return strings.Contains(entry.Message, "Span group per service limit reached") &&
				entry.ContextMap()["id_key"] == "id_value"
		}).All(), expectedLogPerServiceCount)

		assert.Len(t, observedLogs.Filter(func(entry observer.LoggedEntry) bool {
			return strings.Contains(entry.Message, "Overall transaction group limit reached") &&
				entry.ContextMap()["id_key"] == "id_value"
		}).All(), expectedGlobalLogCount)

		assert.Len(t, observedLogs.Filter(func(entry observer.LoggedEntry) bool {
			return strings.Contains(entry.Message, "Overall service transaction group limit reached") &&
				entry.ContextMap()["id_key"] == "id_value"
		}).All(), expectedGlobalLogCount)

		assert.Len(t, observedLogs.Filter(func(entry observer.LoggedEntry) bool {
			return strings.Contains(entry.Message, "Overall span group limit reached") &&
				entry.ContextMap()["id_key"] == "id_value"
		}).All(), expectedGlobalLogCount)
	}
}

func TestRunStopOrchestration(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var firstHarvestDone atomic.Bool
	newAggregator := func() *Aggregator {
		agg, err := New(
			WithDataDir(t.TempDir()),
			WithProcessor(func(_ context.Context, _ CombinedMetricsKey, _ *aggregationpb.CombinedMetrics, _ time.Duration) error {
				firstHarvestDone.Swap(true)
				return nil
			}),
			WithAggregationIntervals([]time.Duration{time.Second}),
		)
		if err != nil {
			t.Fatal("failed to create test aggregator", err)
		}
		return agg
	}
	callAggregateBatch := func(agg *Aggregator) error {
		return agg.AggregateBatch(
			context.Background(),
			EncodeToCombinedMetricsKeyID(t, "ab01"),
			&modelpb.Batch{
				&modelpb.APMEvent{
					Event: &modelpb.Event{Duration: uint64(time.Millisecond)},
					Transaction: &modelpb.Transaction{
						Name:                "T-1000",
						Type:                "type",
						RepresentativeCount: 1,
					},
				},
			},
		)
	}

	t.Run("run_before_close", func(t *testing.T) {
		agg := newAggregator()
		// Should aggregate even without running
		assert.NoError(t, callAggregateBatch(agg))
		go func() { agg.Run(ctx) }()
		assert.Eventually(t, func() bool {
			return firstHarvestDone.Load()
		}, 10*time.Second, 10*time.Millisecond, "failed while waiting for first harvest")
		assert.NoError(t, callAggregateBatch(agg))
		assert.NoError(t, agg.Close(ctx))
		assert.ErrorIs(t, callAggregateBatch(agg), ErrAggregatorClosed)
	})
	t.Run("close_before_run", func(t *testing.T) {
		agg := newAggregator()
		assert.NoError(t, agg.Close(ctx))
		assert.ErrorIs(t, callAggregateBatch(agg), ErrAggregatorClosed)
		assert.ErrorIs(t, agg.Run(ctx), ErrAggregatorClosed)
	})
	t.Run("multiple_run", func(t *testing.T) {
		agg := newAggregator()
		defer agg.Close(ctx)

		g, ctx := errgroup.WithContext(ctx)
		g.Go(func() error { return agg.Run(ctx) })
		g.Go(func() error { return agg.Run(ctx) })
		err := g.Wait()
		assert.Error(t, err)
		assert.EqualError(t, err, "aggregator is already running")
	})
	t.Run("multiple_close", func(t *testing.T) {
		agg := newAggregator()
		defer agg.Close(ctx)
		go func() { agg.Run(ctx) }()
		time.Sleep(time.Second)

		g, ctx := errgroup.WithContext(ctx)
		g.Go(func() error { return agg.Close(ctx) })
		g.Go(func() error { return agg.Close(ctx) })
		assert.NoError(t, g.Wait())
	})
}

func TestAggregateBatchPreAggregationMultiInterval(t *testing.T) {
	ivls := []time.Duration{time.Minute, 10 * time.Minute, time.Hour}
	var mu sync.Mutex
	harvested := make(map[time.Duration]*aggregationpb.CombinedMetrics)

	agg, err := New(
		WithInMemory(true),
		WithLimits(Limits{
			MaxSpanGroups:                         100,
			MaxSpanGroupsPerService:               100,
			MaxTransactionGroups:                  100,
			MaxTransactionGroupsPerService:        100,
			MaxServiceTransactionGroups:           100,
			MaxServiceTransactionGroupsPerService: 100,
			MaxServices:                           100,
		}),
		WithAggregationIntervals(ivls),
		WithHarvestDelay(time.Hour),
		WithLogger(zap.NewNop()),
		WithProcessor(func(_ context.Context, _ CombinedMetricsKey, cm *aggregationpb.CombinedMetrics, ivl time.Duration) error {
			mu.Lock()
			defer mu.Unlock()
			harvested[ivl] = cm.CloneVT()
			return nil
		}),
	)
	require.NoError(t, err)

	t1 := time.Date(2026, 12, 15, 12, 5, 30, 0, time.UTC)
	t2 := time.Date(2026, 12, 15, 12, 14, 20, 0, time.UTC)
	t3 := time.Date(2026, 12, 15, 12, 14, 50, 0, time.UTC)
	batch := modelpb.Batch{
		{
			Timestamp: modelpb.FromTime(t1),
			Event:     &modelpb.Event{Outcome: "success", Duration: uint64(10 * time.Millisecond), Received: modelpb.FromTime(t1)},
			Service:   &modelpb.Service{Name: "svc-a"},
			Transaction: &modelpb.Transaction{
				Name:                "GET /items",
				Type:                "request",
				RepresentativeCount: 1,
			},
		},
		{
			Timestamp: modelpb.FromTime(t2),
			Event:     &modelpb.Event{Outcome: "success", Duration: uint64(20 * time.Millisecond), Received: modelpb.FromTime(t2)},
			Service:   &modelpb.Service{Name: "svc-a"},
			Transaction: &modelpb.Transaction{
				Name:                "GET /items",
				Type:                "request",
				RepresentativeCount: 1,
			},
		},
		{
			Timestamp: modelpb.FromTime(t3),
			Event:     &modelpb.Event{Outcome: "success", Duration: uint64(30 * time.Millisecond), Received: modelpb.FromTime(t3)},
			Service:   &modelpb.Service{Name: "svc-a"},
			Span: &modelpb.Span{
				Name:                "SELECT",
				Type:                "db",
				RepresentativeCount: 1,
				DestinationService:  &modelpb.DestinationService{Resource: "pg"},
			},
		},
	}

	cmID := EncodeToCombinedMetricsKeyID(t, "ivl1")
	require.NoError(t, agg.AggregateBatch(context.Background(), cmID, &batch))
	require.NoError(t, agg.Close(context.Background()))

	require.Len(t, harvested, 3)

	timestampsFor := func(cm *aggregationpb.CombinedMetrics) []time.Time {
		ts := make([]time.Time, 0, len(cm.ServiceMetrics))
		for _, ksm := range cm.ServiceMetrics {
			ts = append(ts, modelpb.ToTime(ksm.Key.Timestamp).UTC())
		}
		sort.Slice(ts, func(i, j int) bool { return ts[i].Before(ts[j]) })
		return ts
	}

	for _, ivl := range ivls {
		cm := harvested[ivl]
		require.NotNil(t, cm)
		assert.Equal(t, float64(len(batch)), cm.EventsTotal)
		assert.Equal(t, modelpb.FromTime(t3), cm.YoungestEventTimestamp)
	}

	assert.Equal(t, []time.Time{
		time.Date(2026, 12, 15, 12, 5, 0, 0, time.UTC),
		time.Date(2026, 12, 15, 12, 14, 0, 0, time.UTC),
	}, timestampsFor(harvested[time.Minute]))
	assert.Equal(t, []time.Time{
		time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC),
		time.Date(2026, 12, 15, 12, 10, 0, 0, time.UTC),
	}, timestampsFor(harvested[10*time.Minute]))
	assert.Equal(t, []time.Time{
		time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC),
	}, timestampsFor(harvested[time.Hour]))
}

func TestAggregateBatchPreAggregationMultiPartition(t *testing.T) {
	limits := Limits{
		MaxSpanGroups:                         1000,
		MaxSpanGroupsPerService:               100,
		MaxTransactionGroups:                  1000,
		MaxTransactionGroupsPerService:        100,
		MaxServiceTransactionGroups:           1000,
		MaxServiceTransactionGroupsPerService: 100,
		MaxServices:                           100,
	}

	ts := time.Date(2026, 12, 15, 12, 34, 56, 0, time.UTC)
	batch := make(modelpb.Batch, 0, 80)
	for i := 0; i < 40; i++ {
		batch = append(batch,
			&modelpb.APMEvent{
				Timestamp: modelpb.FromTime(ts),
				Event:     &modelpb.Event{Outcome: "success", Duration: uint64(15 * time.Millisecond), Received: modelpb.FromTime(ts.Add(time.Duration(i) * time.Millisecond))},
				Service:   &modelpb.Service{Name: fmt.Sprintf("svc-%d", i%4)},
				Transaction: &modelpb.Transaction{
					Name:                fmt.Sprintf("tx-%d", i%10),
					Type:                fmt.Sprintf("type-%d", i%3),
					RepresentativeCount: 1,
					DroppedSpansStats: []*modelpb.DroppedSpanStats{{
						DestinationServiceResource: fmt.Sprintf("dst-%d", i%5),
						Outcome:                    "success",
						Duration:                   &modelpb.AggregatedDuration{Count: 2, Sum: uint64(10 * time.Millisecond)},
					}},
				},
			},
			&modelpb.APMEvent{
				Timestamp: modelpb.FromTime(ts),
				Event:     &modelpb.Event{Outcome: "success", Duration: uint64(5 * time.Millisecond), Received: modelpb.FromTime(ts)},
				Service:   &modelpb.Service{Name: fmt.Sprintf("svc-%d", i%4)},
				Span: &modelpb.Span{
					Name:                fmt.Sprintf("span-%d", i%10),
					Type:                "db",
					RepresentativeCount: 1,
					DestinationService:  &modelpb.DestinationService{Resource: "db-1"},
				},
			},
		)
	}

	runWithPartitions := func(partitions uint16) []*aggregationpb.CombinedMetrics {
		var mu sync.Mutex
		var out []*aggregationpb.CombinedMetrics
		agg, err := New(
			WithInMemory(true),
			WithPartitions(partitions),
			WithLimits(limits),
			WithAggregationIntervals([]time.Duration{time.Minute}),
			WithHarvestDelay(time.Hour),
			WithLogger(zap.NewNop()),
			WithProcessor(func(_ context.Context, _ CombinedMetricsKey, cm *aggregationpb.CombinedMetrics, _ time.Duration) error {
				mu.Lock()
				defer mu.Unlock()
				out = append(out, cm.CloneVT())
				return nil
			}),
		)
		require.NoError(t, err)
		require.NoError(t, agg.AggregateBatch(context.Background(), EncodeToCombinedMetricsKeyID(t, "prt1"), &batch))
		require.NoError(t, agg.Close(context.Background()))
		return out
	}

	single := runWithPartitions(1)
	require.Len(t, single, 1)

	partitioned := runWithPartitions(4)
	require.Greater(t, len(partitioned), 1)

	merged := MergeCombinedMetrics(limits, partitioned...)
	assert.InDelta(t, float64(len(batch)), merged.EventsTotal, 0.01)
	assert.Equal(t, single[0].YoungestEventTimestamp, merged.YoungestEventTimestamp)
	assert.Empty(t, cmp.Diff(
		single[0], merged,
		append(combinedMetricsSliceSorters,
			cmpopts.EquateEmpty(),
			cmpopts.EquateApprox(0, 0.01),
			protocmp.Transform(),
		)...,
	))
}

func TestAggregateBatchPreAggregationEmptyAndEdgeCases(t *testing.T) {
	var count atomic.Int64
	agg, err := New(
		WithInMemory(true),
		WithLimits(Limits{MaxServices: 10}),
		WithAggregationIntervals([]time.Duration{time.Minute, 10 * time.Minute}),
		WithHarvestDelay(time.Hour),
		WithLogger(zap.NewNop()),
		WithProcessor(func(_ context.Context, _ CombinedMetricsKey, _ *aggregationpb.CombinedMetrics, _ time.Duration) error {
			count.Add(1)
			return nil
		}),
	)
	require.NoError(t, err)

	cmID := EncodeToCombinedMetricsKeyID(t, "edg1")

	// Empty batch should succeed and not produce combined metrics.
	require.NoError(t, agg.AggregateBatch(context.Background(), cmID, &modelpb.Batch{}))

	// Cancelled context should fail fast before writing.
	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	assert.ErrorIs(t, agg.AggregateBatch(cancelledCtx, cmID, newTestMultiEventBatchForBenchmark(5)), context.Canceled)

	require.NoError(t, agg.Close(context.Background()))
	assert.Equal(t, int64(0), count.Load())

	// Closed aggregator should return ErrAggregatorClosed.
	assert.ErrorIs(t, agg.AggregateBatch(context.Background(), cmID, newTestMultiEventBatchForBenchmark(5)), ErrAggregatorClosed)
}

func TestAggregateBatchConcurrentWithRunAndClose(t *testing.T) {
	var harvestedEvents atomic.Int64
	agg, err := New(
		WithInMemory(true),
		WithLimits(Limits{
			MaxSpanGroups:                         1000,
			MaxSpanGroupsPerService:               100,
			MaxTransactionGroups:                  1000,
			MaxTransactionGroupsPerService:        100,
			MaxServiceTransactionGroups:           1000,
			MaxServiceTransactionGroupsPerService: 100,
			MaxServices:                           100,
		}),
		WithAggregationIntervals([]time.Duration{time.Second}),
		WithLogger(zap.NewNop()),
		WithProcessor(func(_ context.Context, _ CombinedMetricsKey, cm *aggregationpb.CombinedMetrics, _ time.Duration) error {
			harvestedEvents.Add(int64(cm.EventsTotal))
			return nil
		}),
	)
	require.NoError(t, err)

	runDone := make(chan error, 1)
	go func() {
		runDone <- agg.Run(context.Background())
	}()

	const (
		workers   = 8
		batchSize = 50
	)
	batch := newTestMultiEventBatchForBenchmark(batchSize)
	cmID := EncodeToCombinedMetricsKeyID(t, "cnc1")

	stopWriters := make(chan struct{})
	var acceptedEvents atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stopWriters:
					return
				default:
				}
				err := agg.AggregateBatch(context.Background(), cmID, batch)
				if errors.Is(err, ErrAggregatorClosed) {
					return
				}
				if err != nil {
					t.Errorf("unexpected AggregateBatch error: %v", err)
					return
				}
				acceptedEvents.Add(batchSize)
			}
		}()
	}

	// Let concurrent batches and periodic 1s harvests overlap.
	time.Sleep(1500 * time.Millisecond)
	close(stopWriters)
	require.NoError(t, agg.Close(context.Background()))
	wg.Wait()

	assert.ErrorIs(t, <-runDone, ErrAggregatorClosed)
	assert.Greater(t, acceptedEvents.Load(), int64(0))
	assert.Equal(t, acceptedEvents.Load(), harvestedEvents.Load())
}

func TestDetachedCommitConcurrentWithHarvestAndClose(t *testing.T) {
	cmID := EncodeToCombinedMetricsKeyID(t, "dcm1")
	cmID2 := EncodeToCombinedMetricsKeyID(t, "dcm2")
	var harvestedBatchEvents, harvestedCMEvents atomic.Int64
	agg, err := New(
		WithInMemory(true),
		WithLimits(Limits{
			MaxSpanGroups:                         1000,
			MaxSpanGroupsPerService:               100,
			MaxTransactionGroups:                  1000,
			MaxTransactionGroupsPerService:        100,
			MaxServiceTransactionGroups:           1000,
			MaxServiceTransactionGroupsPerService: 100,
			MaxServices:                           100,
		}),
		WithAggregationIntervals([]time.Duration{time.Second}),
		WithLookback(time.Minute),
		WithLogger(zap.NewNop()),
		WithProcessor(func(_ context.Context, cmk CombinedMetricsKey, cm *aggregationpb.CombinedMetrics, _ time.Duration) error {
			if cmk.ID == cmID {
				harvestedBatchEvents.Add(int64(cm.EventsTotal))
			} else {
				harvestedCMEvents.Add(int64(cm.EventsTotal))
			}
			return nil
		}),
	)
	require.NoError(t, err)
	// Force frequent detached Pebble batch commits outside a.mu.
	agg.commitThresholdBytes = 256

	runDone := make(chan error, 1)
	go func() {
		runDone <- agg.Run(context.Background())
	}()

	const (
		batchWorkers = 8
		cmWorkers    = 4
		batchSize    = 20
	)
	batch := newTestMultiEventBatchForBenchmark(batchSize)
	cmTemplate := NewTestCombinedMetrics(WithEventsTotal(1)).
		AddServiceMetrics(serviceAggregationKey{
			Timestamp:   time.Now().Truncate(time.Second),
			ServiceName: "svc-cm",
		}).
		AddTransaction(transactionAggregationKey{
			TransactionName: "tx-cm",
			TransactionType: "request",
		}).
		GetProto()

	stopWriters := make(chan struct{})
	var acceptedBatchEvents, acceptedCMEvents atomic.Int64
	var wg sync.WaitGroup

	for i := 0; i < batchWorkers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stopWriters:
					return
				default:
				}
				err := agg.AggregateBatch(context.Background(), cmID, batch)
				if errors.Is(err, ErrAggregatorClosed) {
					return
				}
				if err != nil {
					t.Errorf("unexpected AggregateBatch error: %v", err)
					return
				}
				acceptedBatchEvents.Add(batchSize)
			}
		}()
	}

	// Use a ProcessingTime safely after the test duration so concurrent
	// AggregateCombinedMetrics writes are not deleted by an in-progress
	// harvest DeleteRange for an earlier time bucket.
	cmProcessingTime := time.Now().Truncate(time.Second).Add(10 * time.Second)
	for i := 0; i < cmWorkers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stopWriters:
					return
				default:
				}
				cmk := CombinedMetricsKey{
					Interval:       time.Second,
					ProcessingTime: cmProcessingTime,
					ID:             cmID2,
				}
				err := agg.AggregateCombinedMetrics(context.Background(), cmk, cmTemplate)
				if errors.Is(err, ErrAggregatorClosed) {
					return
				}
				if err != nil {
					t.Errorf("unexpected AggregateCombinedMetrics error: %v", err)
					return
				}
				acceptedCMEvents.Add(1)
			}
		}()
	}

	// Let high-frequency detached commits race with periodic 1s harvests.
	time.Sleep(2200 * time.Millisecond)
	close(stopWriters)
	// Also test Close racing with still-finishing writers before wg.Wait().
	require.NoError(t, agg.Close(context.Background()))
	wg.Wait()

	assert.ErrorIs(t, <-runDone, ErrAggregatorClosed)
	assert.Greater(t, acceptedBatchEvents.Load(), int64(0))
	assert.Equal(t, acceptedBatchEvents.Load(), harvestedBatchEvents.Load())
	assert.Greater(t, acceptedCMEvents.Load(), int64(0))
}

func TestDetachedCommitOnCloseWithoutRun(t *testing.T) {
	cmID := EncodeToCombinedMetricsKeyID(t, "cls1")
	cmID2 := EncodeToCombinedMetricsKeyID(t, "cls2")
	var harvestedBatchEvents, harvestedCMEvents atomic.Int64
	agg, err := New(
		WithInMemory(true),
		WithLimits(Limits{
			MaxSpanGroups:                         1000,
			MaxSpanGroupsPerService:               100,
			MaxTransactionGroups:                  1000,
			MaxTransactionGroupsPerService:        100,
			MaxServiceTransactionGroups:           1000,
			MaxServiceTransactionGroupsPerService: 100,
			MaxServices:                           100,
		}),
		WithAggregationIntervals([]time.Duration{time.Minute}),
		WithHarvestDelay(time.Hour),
		WithLogger(zap.NewNop()),
		WithProcessor(func(_ context.Context, cmk CombinedMetricsKey, cm *aggregationpb.CombinedMetrics, _ time.Duration) error {
			if cmk.ID == cmID {
				harvestedBatchEvents.Add(int64(cm.EventsTotal))
			} else {
				harvestedCMEvents.Add(int64(cm.EventsTotal))
			}
			return nil
		}),
	)
	require.NoError(t, err)
	agg.commitThresholdBytes = 256

	const (
		batchWorkers = 8
		cmWorkers    = 4
		batchSize    = 20
	)
	batch := newTestMultiEventBatchForBenchmark(batchSize)
	cmTemplate := NewTestCombinedMetrics(WithEventsTotal(1)).
		AddServiceMetrics(serviceAggregationKey{
			Timestamp:   time.Now().Truncate(time.Minute),
			ServiceName: "svc-cm",
		}).
		AddTransaction(transactionAggregationKey{
			TransactionName: "tx-cm",
			TransactionType: "request",
		}).
		GetProto()

	var acceptedBatchEvents, acceptedCMEvents atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < batchWorkers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				err := agg.AggregateBatch(context.Background(), cmID, batch)
				if errors.Is(err, ErrAggregatorClosed) {
					return
				}
				if err != nil {
					t.Errorf("unexpected AggregateBatch error: %v", err)
					return
				}
				acceptedBatchEvents.Add(batchSize)
			}
		}()
	}

	cmProcessingTime := time.Now().Truncate(time.Minute)
	for i := 0; i < cmWorkers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				cmk := CombinedMetricsKey{
					Interval:       time.Minute,
					ProcessingTime: cmProcessingTime,
					ID:             cmID2,
				}
				err := agg.AggregateCombinedMetrics(context.Background(), cmk, cmTemplate)
				if errors.Is(err, ErrAggregatorClosed) {
					return
				}
				if err != nil {
					t.Errorf("unexpected AggregateCombinedMetrics error: %v", err)
					return
				}
				acceptedCMEvents.Add(1)
			}
		}()
	}

	// Close mid-flight while writers are detaching and committing batches.
	time.Sleep(50 * time.Millisecond)
	require.NoError(t, agg.Close(context.Background()))
	wg.Wait()

	assert.Greater(t, acceptedBatchEvents.Load(), int64(0))
	assert.Equal(t, acceptedBatchEvents.Load(), harvestedBatchEvents.Load())
	assert.Greater(t, acceptedCMEvents.Load(), int64(0))
	assert.Equal(t, acceptedCMEvents.Load(), harvestedCMEvents.Load())
}

func BenchmarkAggregateCombinedMetrics(b *testing.B) {
	gatherer, err := apmotel.NewGatherer()
	if err != nil {
		b.Fatal(err)
	}
	mp := metric.NewMeterProvider(metric.WithReader(gatherer))
	aggIvl := time.Minute
	agg, err := New(
		WithDataDir(b.TempDir()),
		WithLimits(Limits{
			MaxSpanGroups:                         1000,
			MaxSpanGroupsPerService:               100,
			MaxTransactionGroups:                  1000,
			MaxTransactionGroupsPerService:        100,
			MaxServiceTransactionGroups:           1000,
			MaxServiceTransactionGroupsPerService: 100,
			MaxServices:                           100,
		}),
		WithProcessor(noOpProcessor()),
		WithMeter(mp.Meter("test")),
		WithLogger(zap.NewNop()),
	)
	if err != nil {
		b.Fatal(err)
	}
	go func() {
		agg.Run(context.Background())
	}()
	b.Cleanup(func() {
		agg.Close(context.Background())
	})
	cmk := CombinedMetricsKey{
		Interval:       aggIvl,
		ProcessingTime: time.Now().Truncate(aggIvl),
		ID:             EncodeToCombinedMetricsKeyID(b, "ab01"),
	}
	cm := NewTestCombinedMetrics(WithEventsTotal(1)).
		AddServiceMetrics(serviceAggregationKey{
			Timestamp:   time.Now(),
			ServiceName: "test-svc",
		}).
		AddTransaction(transactionAggregationKey{
			TransactionName: "txntest",
			TransactionType: "txntype",
		}).
		AddServiceTransaction(serviceTransactionAggregationKey{
			TransactionType: "txntype",
		}).
		GetProto()
	ctx, cancel := context.WithCancel(context.Background())
	b.Cleanup(func() { cancel() })
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := agg.AggregateCombinedMetrics(ctx, cmk, cm); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkAggregateBatchSerial(b *testing.B) {
	b.ReportAllocs()
	agg := newTestAggregator(b)
	defer agg.Close(context.Background())
	batch := newTestBatchForBenchmark()
	cmID := EncodeToCombinedMetricsKeyID(b, "ab01")
	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		if err := agg.AggregateBatch(context.Background(), cmID, batch); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkAggregateBatchParallel(b *testing.B) {
	b.ReportAllocs()
	agg := newTestAggregator(b)
	defer agg.Close(context.Background())
	batch := newTestBatchForBenchmark()
	cmID := EncodeToCombinedMetricsKeyID(b, "ab01")
	b.ResetTimer()

	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if err := agg.AggregateBatch(context.Background(), cmID, batch); err != nil {
				b.Fatal(err)
			}
		}
	})
}

func BenchmarkAggregateBatchMultiEventSerial(b *testing.B) {
	b.ReportAllocs()
	agg := newTestAggregator(b,
		WithInMemory(true),
		WithAggregationIntervals([]time.Duration{time.Minute, 10 * time.Minute, time.Hour}),
	)
	batch := newTestMultiEventBatchForBenchmark(200)
	cmID := EncodeToCombinedMetricsKeyID(b, "ab01")
	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		if err := agg.AggregateBatch(context.Background(), cmID, batch); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkAggregateBatchMultiEventParallel(b *testing.B) {
	b.ReportAllocs()
	agg := newTestAggregator(b,
		WithInMemory(true),
		WithAggregationIntervals([]time.Duration{time.Minute, 10 * time.Minute, time.Hour}),
	)
	batch := newTestMultiEventBatchForBenchmark(200)
	cmID := EncodeToCombinedMetricsKeyID(b, "ab01")
	b.ResetTimer()

	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if err := agg.AggregateBatch(context.Background(), cmID, batch); err != nil {
				b.Fatal(err)
			}
		}
	})
}

func newTestMultiEventBatchForBenchmark(n int) *modelpb.Batch {
	ts := time.Date(2026, 12, 15, 12, 34, 56, 0, time.UTC)
	batch := make(modelpb.Batch, 0, n)
	for i := 0; i < n; i++ {
		if i%2 == 0 {
			batch = append(batch, &modelpb.APMEvent{
				Timestamp: modelpb.FromTime(ts),
				Event: &modelpb.Event{
					Outcome:  "success",
					Duration: uint64(time.Duration(10+i%50) * time.Millisecond),
					Received: modelpb.FromTime(ts),
				},
				Transaction: &modelpb.Transaction{
					Name:                fmt.Sprintf("GET /api/v1/item/%d", i%10),
					Type:                "request",
					RepresentativeCount: 1,
				},
				Service: &modelpb.Service{Name: fmt.Sprintf("svc-%d", i%5)},
			})
		} else {
			batch = append(batch, &modelpb.APMEvent{
				Timestamp: modelpb.FromTime(ts),
				Event: &modelpb.Event{
					Outcome:  "success",
					Duration: uint64(time.Duration(5+i%20) * time.Millisecond),
					Received: modelpb.FromTime(ts),
				},
				Span: &modelpb.Span{
					Name:                fmt.Sprintf("SELECT %d", i%10),
					Type:                "db",
					RepresentativeCount: 1,
					DestinationService: &modelpb.DestinationService{
						Resource: "postgres",
					},
				},
				Service: &modelpb.Service{Name: fmt.Sprintf("svc-%d", i%5)},
			})
		}
	}
	return &batch
}

func newTestAggregator(tb testing.TB, opts ...Option) *Aggregator {
	agg, err := New(append([]Option{
		WithDataDir(tb.TempDir()),
		WithLimits(Limits{
			MaxSpanGroups:                         1000,
			MaxSpanGroupsPerService:               100,
			MaxTransactionGroups:                  1000,
			MaxTransactionGroupsPerService:        100,
			MaxServiceTransactionGroups:           1000,
			MaxServiceTransactionGroupsPerService: 100,
			MaxServices:                           100,
		}),
		WithProcessor(noOpProcessor()),
		WithAggregationIntervals([]time.Duration{time.Second, time.Minute, time.Hour}),
		WithLogger(zap.NewNop()),
	}, opts...)...)
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() {
		if err := agg.Close(context.Background()); err != nil {
			tb.Fatal(err)
		}
	})
	return agg
}

func newTestBatchForBenchmark() *modelpb.Batch {
	return &modelpb.Batch{
		&modelpb.APMEvent{
			Event: &modelpb.Event{Duration: uint64(time.Millisecond)},
			Transaction: &modelpb.Transaction{
				Name:                "T-1000",
				Type:                "type",
				RepresentativeCount: 1,
			},
		},
	}
}

func noOpProcessor() Processor {
	return func(_ context.Context, _ CombinedMetricsKey, _ *aggregationpb.CombinedMetrics, _ time.Duration) error {
		return nil
	}
}

func combinedMetricsProcessor(out chan<- *aggregationpb.CombinedMetrics) Processor {
	return func(
		_ context.Context,
		_ CombinedMetricsKey,
		cm *aggregationpb.CombinedMetrics,
		_ time.Duration,
	) error {
		out <- cm.CloneVT()
		return nil
	}
}

func combinedMetricsSliceProcessor(slice *[]*aggregationpb.CombinedMetrics) Processor {
	return func(
		_ context.Context,
		_ CombinedMetricsKey,
		cm *aggregationpb.CombinedMetrics,
		_ time.Duration,
	) error {
		*slice = append(*slice, cm.CloneVT())
		return nil
	}
}

func sliceProcessor(slice *[]*modelpb.APMEvent) Processor {
	return func(
		ctx context.Context,
		cmk CombinedMetricsKey,
		cm *aggregationpb.CombinedMetrics,
		aggregationIvl time.Duration,
	) error {
		batch, err := CombinedMetricsToBatch(cm, cmk.ProcessingTime, aggregationIvl)
		if err != nil {
			return err
		}
		if batch != nil {
			for _, e := range *batch {
				*slice = append(*slice, e)
			}
		}
		return nil
	}
}

type gatherMetricsCfg struct {
	ignoreMetricPrefix  string
	filterMetrics       map[string]bool
	zeroHistogramValues bool
}

type gatherMetricsOpt func(gatherMetricsCfg) gatherMetricsCfg

// withFilterMetrics selects a set of metric names from the gathered metrics.
// The filters are applied after withIgnoreMetricPrefix option is applied.
func withFilterMetrics(metrics []string) gatherMetricsOpt {
	return func(cfg gatherMetricsCfg) gatherMetricsCfg {
		cfg.filterMetrics = make(map[string]bool, len(metrics))
		for _, m := range metrics {
			cfg.filterMetrics[m] = true
		}
		return cfg
	}
}

// withIgnoreMetricPrefix ignores some metric prefixes from the gathered
// metrics.
func withIgnoreMetricPrefix(s string) gatherMetricsOpt {
	return func(cfg gatherMetricsCfg) gatherMetricsCfg {
		cfg.ignoreMetricPrefix = s
		return cfg
	}
}

// withZeroHistogramValues zeroes all histogram values if true. Useful
// for testing where histogram values are harder to estimate correctly.
func withZeroHistogramValues(b bool) gatherMetricsOpt {
	return func(cfg gatherMetricsCfg) gatherMetricsCfg {
		cfg.zeroHistogramValues = b
		return cfg
	}
}

func gatherMetrics(g apm.MetricsGatherer, opts ...gatherMetricsOpt) []apmmodel.Metrics {
	var cfg gatherMetricsCfg
	for _, opt := range opts {
		cfg = opt(cfg)
	}
	tracer := apmtest.NewRecordingTracer()
	defer tracer.Close()
	tracer.RegisterMetricsGatherer(g)
	tracer.SendMetrics(nil)
	metrics := tracer.Payloads().Metrics
	for i := range metrics {
		metrics[i].Timestamp = apmmodel.Time{}
	}

	for _, m := range metrics {
		for k, s := range m.Samples {
			// Remove internal metrics
			if strings.HasPrefix(k, "golang.") || strings.HasPrefix(k, "system.") {
				delete(m.Samples, k)
				continue
			}
			// Remove any metrics that has been explicitly ignored
			if cfg.ignoreMetricPrefix != "" && strings.HasPrefix(k, cfg.ignoreMetricPrefix) {
				delete(m.Samples, k)
				continue
			}
			// If filter metrics option is passed then drop all unfiltered metrics
			if len(cfg.filterMetrics) > 0 && !cfg.filterMetrics[k] {
				delete(m.Samples, k)
				continue
			}
			// Zero out histogram values if required
			if s.Type == "histogram" && cfg.zeroHistogramValues {
				for j := range s.Values {
					s.Values[j] = 0
				}
			}
		}
	}
	// Filter out any metrics with 0 samples
	var filledTill int
	for i, m := range metrics {
		if len(m.Samples) == 0 {
			continue
		}
		if filledTill != i {
			metrics[filledTill] = metrics[i]
		}
		filledTill++
	}
	return metrics[:filledTill]
}

func makeSpan(
	ts time.Time,
	serviceName, agentName, destinationServiceResource, targetType, targetName, outcome string,
	duration time.Duration,
	representativeCount float64,
	labels modelpb.Labels,
	numericLabels modelpb.NumericLabels,
) *modelpb.APMEvent {
	event := &modelpb.APMEvent{
		Timestamp: modelpb.FromTime(ts),
		Agent:     &modelpb.Agent{Name: agentName},
		Service:   &modelpb.Service{Name: serviceName},
		Event: &modelpb.Event{
			Received: modelpb.FromTime(time.Now()),
			Outcome:  outcome,
			Duration: uint64(duration),
		},
		Span: &modelpb.Span{
			Name:                serviceName + ":" + destinationServiceResource,
			Type:                "type",
			RepresentativeCount: representativeCount,
		},
		Labels:        labels,
		NumericLabels: numericLabels,
	}
	if destinationServiceResource != "" {
		event.Span.DestinationService = &modelpb.DestinationService{
			Resource: destinationServiceResource,
		}
	}
	if targetType != "" {
		event.Service.Target = &modelpb.ServiceTarget{
			Type: targetType,
			Name: targetName,
		}
	}
	return event
}
