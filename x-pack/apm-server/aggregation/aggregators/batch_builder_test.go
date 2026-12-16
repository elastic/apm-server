// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License 2.0;
// you may not use this file except in compliance with the Elastic License 2.0.

package aggregators

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"google.golang.org/protobuf/testing/protocmp"

	"github.com/elastic/apm-data/model/modelpb"
	"github.com/elastic/apm-server/x-pack/apm-server/aggregation/aggregationpb"
)

// referencePreAggregateBatch reproduces the legacy per-event
// EventToCombinedMetrics + combinedMetricsMerger pre-aggregation path for
// equivalence testing.
func referencePreAggregateBatch(
	t *testing.T,
	b *modelpb.Batch,
	intervals []time.Duration,
	partitions uint16,
	limits Limits,
) map[time.Duration]map[uint16]*aggregationpb.CombinedMetrics {
	t.Helper()
	out := make(map[time.Duration]map[uint16]*aggregationpb.CombinedMetrics, len(intervals))
	if len(*b) == 0 {
		return out
	}
	var id [16]byte
	for _, ivl := range intervals {
		unpartitionedKey := CombinedMetricsKey{ID: id, Interval: ivl}
		partMap := make(map[uint16]*aggregationpb.CombinedMetrics)
		if len(*b) == 1 {
			err := EventToCombinedMetrics((*b)[0], unpartitionedKey, partitions, func(
				k CombinedMetricsKey,
				cm *aggregationpb.CombinedMetrics,
			) error {
				partMap[k.PartitionID] = cm.CloneVT()
				return nil
			})
			require.NoError(t, err)
			out[ivl] = partMap
			continue
		}

		mergers := make(map[uint16]*combinedMetricsMerger)
		for _, e := range *b {
			err := EventToCombinedMetrics(e, unpartitionedKey, partitions, func(
				k CombinedMetricsKey,
				cm *aggregationpb.CombinedMetrics,
			) error {
				m, ok := mergers[k.PartitionID]
				if !ok {
					m = &combinedMetricsMerger{
						limits:      limits,
						constraints: newConstraints(limits),
					}
					mergers[k.PartitionID] = m
				}
				m.merge(cm)
				return nil
			})
			require.NoError(t, err)
		}
		for partID, m := range mergers {
			partMap[partID] = m.metrics.ToProto()
		}
		out[ivl] = partMap
	}
	return out
}

func decodeRecords(
	t *testing.T,
	records []preAggregatedRecord,
) map[time.Duration]map[uint16]*aggregationpb.CombinedMetrics {
	t.Helper()
	out := make(map[time.Duration]map[uint16]*aggregationpb.CombinedMetrics)
	for _, rec := range records {
		var cm aggregationpb.CombinedMetrics
		require.NoError(t, cm.UnmarshalVT(rec.data))
		if out[rec.interval] == nil {
			out[rec.interval] = make(map[uint16]*aggregationpb.CombinedMetrics)
		}
		require.NotContains(t, out[rec.interval], rec.partitionID, "duplicate record for interval %s partition %d", rec.interval, rec.partitionID)
		out[rec.interval][rec.partitionID] = &cm
	}
	return out
}

func assertCombinedMetricsMapEqual(
	t *testing.T,
	want, got map[time.Duration]map[uint16]*aggregationpb.CombinedMetrics,
) {
	t.Helper()
	require.Equal(t, len(want), len(got), "interval count mismatch")
	for ivl, wantParts := range want {
		gotParts, ok := got[ivl]
		require.True(t, ok, "missing interval %s", ivl)
		require.Equal(t, len(wantParts), len(gotParts), "partition count mismatch for interval %s", ivl)
		for partID, wantCM := range wantParts {
			gotCM, ok := gotParts[partID]
			require.True(t, ok, "missing partition %d for interval %s", partID, ivl)
			assert.Empty(t, cmp.Diff(
				wantCM,
				gotCM,
				append(combinedMetricsSliceSorters,
					cmpopts.EquateEmpty(),
					cmpopts.EquateApprox(0, 1e-9),
					protocmp.Transform(),
				)...,
			), "mismatch for interval %s partition %d", ivl, partID)
		}
	}
}

func TestBatchPreAggregationEquivalence(t *testing.T) {
	baseTS := time.Date(2026, 12, 15, 12, 5, 30, 0, time.UTC)
	defaultLimits := Limits{
		MaxServices:                           100,
		MaxTransactionGroups:                  1000,
		MaxTransactionGroupsPerService:        100,
		MaxServiceTransactionGroups:           1000,
		MaxServiceTransactionGroupsPerService: 100,
		MaxSpanGroups:                         1000,
		MaxSpanGroupsPerService:               100,
	}
	threeIvls := []time.Duration{time.Minute, 10 * time.Minute, time.Hour}
	boolTrue := true
	boolFalse := false

	testCases := []struct {
		name       string
		intervals  []time.Duration
		partitions uint16
		limits     Limits
		buildBatch func() modelpb.Batch
	}{
		{
			name:       "single_event_single_partition_multi_interval",
			intervals:  threeIvls,
			partitions: 1,
			limits:     defaultLimits,
			buildBatch: func() modelpb.Batch {
				return modelpb.Batch{
					{
						Timestamp: modelpb.FromTime(baseTS),
						Service:   &modelpb.Service{Name: "svc-only", Environment: "prod"},
						Event:     &modelpb.Event{Outcome: "success", Duration: uint64(42 * time.Millisecond), Received: modelpb.FromTime(baseTS)},
						Transaction: &modelpb.Transaction{
							Name:                "GET /health",
							Type:                "request",
							RepresentativeCount: 1,
						},
					},
				}
			},
		},
		{
			name:       "single_event_multi_partition_multi_interval",
			intervals:  threeIvls,
			partitions: 4,
			limits:     defaultLimits,
			buildBatch: func() modelpb.Batch {
				return modelpb.Batch{
					{
						Timestamp: modelpb.FromTime(baseTS),
						Service:   &modelpb.Service{Name: "svc-only"},
						Event:     &modelpb.Event{Outcome: "failure", Duration: uint64(17 * time.Millisecond), Received: modelpb.FromTime(baseTS)},
						Transaction: &modelpb.Transaction{
							Name:                "POST /orders",
							Type:                "request",
							RepresentativeCount: 2,
							DroppedSpansStats: []*modelpb.DroppedSpanStats{
								{
									DestinationServiceResource: "redis",
									ServiceTargetType:          "cache",
									ServiceTargetName:          "redis-primary",
									Outcome:                    "success",
									Duration:                   &modelpb.AggregatedDuration{Count: 3, Sum: uint64(9 * time.Millisecond)},
								},
							},
						},
					},
				}
			},
		},
		{
			name:       "same_bucket_mixed_event_types_and_all_fields",
			intervals:  threeIvls,
			partitions: 1,
			limits:     defaultLimits,
			buildBatch: func() modelpb.Batch {
				return modelpb.Batch{
					// Transaction with every aggregation key field populated and FaaS coldstart=true.
					{
						Timestamp: modelpb.FromTime(baseTS),
						ParentId:  "parent-1",
						Service: &modelpb.Service{
							Name:        "checkout",
							Environment: "prod",
							Version:     "1.2.3",
							Node:        &modelpb.ServiceNode{Name: "node-1"},
							Runtime:     &modelpb.Runtime{Name: "go", Version: "1.27"},
							Language:    &modelpb.Language{Name: "go", Version: "1.27.4"},
						},
						Agent:      &modelpb.Agent{Name: "go"},
						Container:  &modelpb.Container{Id: "ctr-1"},
						Kubernetes: &modelpb.Kubernetes{PodName: "pod-1"},
						Host: &modelpb.Host{
							Hostname: "host-1.internal",
							Name:     "host-1",
							Os:       &modelpb.OS{Platform: "linux"},
						},
						Faas: &modelpb.Faas{
							ColdStart:   &boolTrue,
							Id:          "faas-id",
							Name:        "fn-checkout",
							Version:     "v1",
							TriggerType: "http",
						},
						Cloud: &modelpb.Cloud{
							Provider:         "gcp",
							Region:           "us-central1",
							AvailabilityZone: "us-central1-a",
							ServiceName:      "cloud-run",
							AccountId:        "acct-1",
							AccountName:      "prod-acct",
							MachineType:      "n2-standard-4",
							ProjectId:        "proj-1",
							ProjectName:      "apm-prod",
						},
						Event: &modelpb.Event{
							Outcome:  "success",
							Duration: uint64(25 * time.Millisecond),
							Received: modelpb.FromTime(baseTS.Add(time.Second)),
						},
						Transaction: &modelpb.Transaction{
							Name:                "POST /checkout",
							Type:                "request",
							Result:              "HTTP 2xx",
							RepresentativeCount: 2.5,
							DroppedSpansStats: []*modelpb.DroppedSpanStats{
								{
									DestinationServiceResource: "payments",
									ServiceTargetType:          "http",
									ServiceTargetName:          "payments-api",
									Outcome:                    "success",
									Duration:                   &modelpb.AggregatedDuration{Count: 2, Sum: uint64(12 * time.Millisecond)},
								},
							},
						},
						Labels: modelpb.Labels{
							"tenant": &modelpb.LabelValue{Global: true, Value: "acme"},
							"local":  &modelpb.LabelValue{Global: false, Value: "ignored"},
						},
						NumericLabels: modelpb.NumericLabels{
							"tier": &modelpb.NumericLabelValue{Global: true, Value: 1},
						},
					},
					// Same transaction key with different duration -> tests histogram bucket merge.
					{
						Timestamp: modelpb.FromTime(baseTS.Add(10 * time.Second)),
						ParentId:  "parent-2",
						Service: &modelpb.Service{
							Name:        "checkout",
							Environment: "prod",
							Version:     "1.2.3",
							Node:        &modelpb.ServiceNode{Name: "node-1"},
							Runtime:     &modelpb.Runtime{Name: "go", Version: "1.27"},
							Language:    &modelpb.Language{Name: "go", Version: "1.27.4"},
						},
						Agent:      &modelpb.Agent{Name: "go"},
						Container:  &modelpb.Container{Id: "ctr-1"},
						Kubernetes: &modelpb.Kubernetes{PodName: "pod-1"},
						Host: &modelpb.Host{
							Hostname: "host-1.internal",
							Name:     "host-1",
							Os:       &modelpb.OS{Platform: "linux"},
						},
						Faas: &modelpb.Faas{
							ColdStart:   &boolTrue,
							Id:          "faas-id",
							Name:        "fn-checkout",
							Version:     "v1",
							TriggerType: "http",
						},
						Cloud: &modelpb.Cloud{
							Provider:         "gcp",
							Region:           "us-central1",
							AvailabilityZone: "us-central1-a",
							ServiceName:      "cloud-run",
							AccountId:        "acct-1",
							AccountName:      "prod-acct",
							MachineType:      "n2-standard-4",
							ProjectId:        "proj-1",
							ProjectName:      "apm-prod",
						},
						Event: &modelpb.Event{
							Outcome:  "success",
							Duration: uint64(5 * time.Millisecond),
							Received: modelpb.FromTime(baseTS.Add(5 * time.Second)),
						},
						Transaction: &modelpb.Transaction{
							Name:                "POST /checkout",
							Type:                "request",
							Result:              "HTTP 2xx",
							RepresentativeCount: 1,
						},
						Labels: modelpb.Labels{
							"tenant": &modelpb.LabelValue{Global: true, Value: "acme"},
						},
						NumericLabels: modelpb.NumericLabels{
							"tier": &modelpb.NumericLabelValue{Global: true, Value: 1},
						},
					},
					// Same transaction with FaaS coldstart=false and failure outcome + out-of-range duration.
					{
						Timestamp: modelpb.FromTime(baseTS),
						Service:   &modelpb.Service{Name: "checkout", Environment: "prod"},
						Faas:      &modelpb.Faas{ColdStart: &boolFalse},
						Event: &modelpb.Event{
							Outcome:  "failure",
							Duration: uint64(2 * time.Hour), // > 1h highest trackable value
							Received: modelpb.FromTime(baseTS.Add(2 * time.Second)),
						},
						Transaction: &modelpb.Transaction{
							Name:                "POST /checkout",
							Type:                "request",
							RepresentativeCount: 1,
						},
					},
					// Transaction with unknown outcome and tiny representative count (scales to 0 at duration 0).
					{
						Timestamp: modelpb.FromTime(baseTS),
						Service:   &modelpb.Service{Name: "checkout", Environment: "prod"},
						Event: &modelpb.Event{
							Outcome:  "unknown",
							Duration: 0,
							Received: modelpb.FromTime(baseTS),
						},
						Transaction: &modelpb.Transaction{
							Name:                "GET /tiny",
							Type:                "request",
							RepresentativeCount: 0.0001,
						},
					},
					// Transaction with RepresentativeCount <= 0 -> service summary only.
					{
						Timestamp: modelpb.FromTime(baseTS),
						Service:   &modelpb.Service{Name: "svc-zero-rep"},
						Event:     &modelpb.Event{Received: modelpb.FromTime(baseTS)},
						Transaction: &modelpb.Transaction{
							Name:                "ignored",
							Type:                "request",
							RepresentativeCount: 0,
						},
					},
					// Composite span.
					{
						Timestamp: modelpb.FromTime(baseTS),
						Service: &modelpb.Service{
							Name:   "checkout",
							Target: &modelpb.ServiceTarget{Type: "db", Name: "orders-pg"},
						},
						Event: &modelpb.Event{
							Outcome:  "success",
							Duration: uint64(10 * time.Millisecond),
							Received: modelpb.FromTime(baseTS.Add(3 * time.Second)),
						},
						Span: &modelpb.Span{
							Name:                "SELECT orders",
							Type:                "db",
							RepresentativeCount: 2,
							Composite:           &modelpb.Composite{Count: 4, Sum: 12.5},
							DestinationService:  &modelpb.DestinationService{Resource: "postgresql"},
						},
					},
					// Non-exit span (no target, no destination service) -> service summary only.
					{
						Timestamp: modelpb.FromTime(baseTS),
						Service:   &modelpb.Service{Name: "svc-non-exit"},
						Event:     &modelpb.Event{Received: modelpb.FromTime(baseTS)},
						Span: &modelpb.Span{
							Name:                "internal",
							Type:                "app",
							RepresentativeCount: 1,
						},
					},
					// Log event -> service summary only.
					{
						Timestamp: modelpb.FromTime(baseTS),
						Service:   &modelpb.Service{Name: "svc-log"},
						Event:     &modelpb.Event{Received: modelpb.FromTime(baseTS)},
						Log:       &modelpb.Log{},
					},
				}
			},
		},
		{
			name:       "multi_bucket_timestamps_across_intervals",
			intervals:  threeIvls,
			partitions: 1,
			limits:     defaultLimits,
			buildBatch: func() modelpb.Batch {
				timestamps := []time.Time{
					time.Date(2026, 12, 15, 12, 5, 10, 0, time.UTC),
					time.Date(2026, 12, 15, 12, 6, 45, 0, time.UTC),
					time.Date(2026, 12, 15, 12, 14, 20, 0, time.UTC),
					time.Date(2026, 12, 15, 13, 2, 5, 0, time.UTC),
				}
				var batch modelpb.Batch
				for i, ts := range timestamps {
					batch = append(batch,
						&modelpb.APMEvent{
							Timestamp: modelpb.FromTime(ts),
							Service:   &modelpb.Service{Name: "svc-a"},
							Event:     &modelpb.Event{Outcome: "success", Duration: uint64(time.Duration(10+i*5) * time.Millisecond), Received: modelpb.FromTime(ts)},
							Transaction: &modelpb.Transaction{
								Name:                "GET /items",
								Type:                "request",
								RepresentativeCount: 1,
							},
						},
						&modelpb.APMEvent{
							Timestamp: modelpb.FromTime(ts),
							Service:   &modelpb.Service{Name: "svc-a"},
							Event:     &modelpb.Event{Outcome: "success", Duration: uint64(time.Duration(3+i) * time.Millisecond), Received: modelpb.FromTime(ts.Add(time.Second))},
							Span: &modelpb.Span{
								Name:                "SELECT",
								Type:                "db",
								RepresentativeCount: 1,
								DestinationService:  &modelpb.DestinationService{Resource: "pg"},
							},
						},
					)
				}
				return batch
			},
		},
		{
			name:       "high_cardinality_exercises_hash_indexes",
			intervals:  threeIvls,
			partitions: 1,
			limits:     defaultLimits,
			buildBatch: func() modelpb.Batch {
				// > linearScanThreshold (8) services, txn groups, svcTxn groups, and span groups.
				var batch modelpb.Batch
				for i := 0; i < 240; i++ {
					svcName := fmt.Sprintf("svc-%d", i%12)
					txName := fmt.Sprintf("GET /resource/%d", i%20)
					txType := fmt.Sprintf("type-%d", i%12)
					spanName := fmt.Sprintf("span-%d", i%20)
					batch = append(batch,
						&modelpb.APMEvent{
							Timestamp: modelpb.FromTime(baseTS),
							Service:   &modelpb.Service{Name: svcName},
							Event: &modelpb.Event{
								Outcome:  "success",
								Duration: uint64(time.Duration(1+i%30) * time.Millisecond),
								Received: modelpb.FromTime(baseTS.Add(time.Duration(i) * time.Millisecond)),
							},
							Transaction: &modelpb.Transaction{
								Name:                txName,
								Type:                txType,
								RepresentativeCount: 1,
							},
						},
						&modelpb.APMEvent{
							Timestamp: modelpb.FromTime(baseTS),
							Service:   &modelpb.Service{Name: svcName},
							Event: &modelpb.Event{
								Outcome:  "success",
								Duration: uint64(time.Duration(1+i%10) * time.Millisecond),
								Received: modelpb.FromTime(baseTS),
							},
							Span: &modelpb.Span{
								Name:                spanName,
								Type:                "db",
								RepresentativeCount: 1,
								DestinationService:  &modelpb.DestinationService{Resource: fmt.Sprintf("db-%d", i%3)},
							},
						},
					)
				}
				return batch
			},
		},
		{
			name:       "txn_hash_index_collision_chaining",
			intervals:  []time.Duration{time.Minute},
			partitions: 1,
			limits:     defaultLimits,
			buildBatch: func() modelpb.Batch {
				// > linearScanThreshold transactions sharing identical fast-hash fields
				// while differing in CloudProjectName to force hash-bucket collisions.
				var batch modelpb.Batch
				for rep := 0; rep < 3; rep++ {
					for i := 0; i < 12; i++ {
						batch = append(batch, &modelpb.APMEvent{
							Timestamp: modelpb.FromTime(baseTS),
							Service:   &modelpb.Service{Name: "svc-collide"},
							Cloud:     &modelpb.Cloud{ProjectName: fmt.Sprintf("proj-%d", i)},
							Event: &modelpb.Event{
								Outcome:  "success",
								Duration: uint64(time.Duration(10+i+rep) * time.Millisecond),
								Received: modelpb.FromTime(baseTS),
							},
							Transaction: &modelpb.Transaction{
								Name:                "GET /same",
								Type:                "request",
								RepresentativeCount: 1,
							},
						})
					}
				}
				return batch
			},
		},
		{
			name:       "per_service_and_global_overflow_with_span_name_drop",
			intervals:  threeIvls,
			partitions: 1,
			limits: Limits{
				MaxServices:                           2,
				MaxTransactionGroups:                  5,
				MaxTransactionGroupsPerService:        3,
				MaxServiceTransactionGroups:           4,
				MaxServiceTransactionGroupsPerService: 2,
				MaxSpanGroups:                         6,
				MaxSpanGroupsPerService:               4, // half = 2 -> drops span.name on 3rd & 4th, overflows on 5th+
			},
			buildBatch: func() modelpb.Batch {
				var batch modelpb.Batch
				for s := 0; s < 4; s++ { // 2 services fit, 2 overflow MaxServices
					svcName := fmt.Sprintf("svc-%d", s)
					for i := 0; i < 6; i++ {
						batch = append(batch,
							&modelpb.APMEvent{
								Timestamp: modelpb.FromTime(baseTS),
								Service:   &modelpb.Service{Name: svcName},
								Event: &modelpb.Event{
									Outcome:  "success",
									Duration: uint64(time.Duration(10+i) * time.Millisecond),
									Received: modelpb.FromTime(baseTS.Add(time.Duration(s*10+i) * time.Millisecond)),
								},
								Transaction: &modelpb.Transaction{
									Name:                fmt.Sprintf("tx-%d", i),
									Type:                fmt.Sprintf("type-%d", i%4),
									RepresentativeCount: 1,
									DroppedSpansStats: []*modelpb.DroppedSpanStats{
										{
											DestinationServiceResource: fmt.Sprintf("dss-%d", i),
											Outcome:                    "success",
											Duration:                   &modelpb.AggregatedDuration{Count: 1, Sum: uint64(time.Millisecond)},
										},
									},
								},
							},
							&modelpb.APMEvent{
								Timestamp: modelpb.FromTime(baseTS),
								Service: &modelpb.Service{
									Name:   svcName,
									Target: &modelpb.ServiceTarget{Type: "db", Name: fmt.Sprintf("tgt-%d", i%3)},
								},
								Event: &modelpb.Event{
									Outcome:  "success",
									Duration: uint64(time.Duration(2+i) * time.Millisecond),
									Received: modelpb.FromTime(baseTS),
								},
								Span: &modelpb.Span{
									Name:                fmt.Sprintf("span-%d", i),
									Type:                "db",
									RepresentativeCount: 1,
									DestinationService:  &modelpb.DestinationService{Resource: "pg"},
								},
							},
						)
					}
					// Also include a service-summary-only event for overflowed services.
					batch = append(batch, &modelpb.APMEvent{
						Timestamp: modelpb.FromTime(baseTS),
						Service:   &modelpb.Service{Name: svcName},
						Event:     &modelpb.Event{Received: modelpb.FromTime(baseTS)},
						Log:       &modelpb.Log{},
					})
				}
				return batch
			},
		},
		{
			name:       "max_span_groups_per_service_one_drops_first_span_name",
			intervals:  []time.Duration{time.Minute},
			partitions: 1,
			limits: Limits{
				MaxServices:                           10,
				MaxTransactionGroups:                  10,
				MaxTransactionGroupsPerService:        10,
				MaxServiceTransactionGroups:           10,
				MaxServiceTransactionGroupsPerService: 10,
				MaxSpanGroups:                         10,
				MaxSpanGroupsPerService:               1, // half = 0
			},
			buildBatch: func() modelpb.Batch {
				return modelpb.Batch{
					{
						Timestamp: modelpb.FromTime(baseTS),
						Service:   &modelpb.Service{Name: "svc"},
						Event:     &modelpb.Event{Duration: uint64(5 * time.Millisecond), Received: modelpb.FromTime(baseTS)},
						Span: &modelpb.Span{
							Name:                "span-a",
							RepresentativeCount: 1,
							DestinationService:  &modelpb.DestinationService{Resource: "db-1"},
						},
					},
					{
						Timestamp: modelpb.FromTime(baseTS),
						Service:   &modelpb.Service{Name: "svc"},
						Event:     &modelpb.Event{Duration: uint64(7 * time.Millisecond), Received: modelpb.FromTime(baseTS)},
						Span: &modelpb.Span{
							Name:                "span-b",
							RepresentativeCount: 1,
							DestinationService:  &modelpb.DestinationService{Resource: "db-1"}, // merges into dropped SpanName=""
						},
					},
					{
						Timestamp: modelpb.FromTime(baseTS),
						Service:   &modelpb.Service{Name: "svc"},
						Event:     &modelpb.Event{Duration: uint64(9 * time.Millisecond), Received: modelpb.FromTime(baseTS)},
						Span: &modelpb.Span{
							Name:                "span-c",
							RepresentativeCount: 1,
							DestinationService:  &modelpb.DestinationService{Resource: "db-2"}, // overflows with SpanName="span-c"
						},
					},
				}
			},
		},
		{
			name:       "zero_limits_all_overflow",
			intervals:  []time.Duration{time.Minute, 10 * time.Minute},
			partitions: 1,
			limits:     Limits{},
			buildBatch: func() modelpb.Batch {
				return modelpb.Batch{
					{
						Timestamp: modelpb.FromTime(baseTS),
						Service:   &modelpb.Service{Name: "svc-1"},
						Event:     &modelpb.Event{Outcome: "success", Duration: uint64(5 * time.Millisecond), Received: modelpb.FromTime(baseTS)},
						Transaction: &modelpb.Transaction{
							Name:                "tx-1",
							Type:                "request",
							RepresentativeCount: 1,
						},
					},
					{
						Timestamp: modelpb.FromTime(baseTS),
						Service:   &modelpb.Service{Name: "svc-2"},
						Event:     &modelpb.Event{Outcome: "success", Duration: uint64(5 * time.Millisecond), Received: modelpb.FromTime(baseTS)},
						Span: &modelpb.Span{
							Name:                "sp-1",
							RepresentativeCount: 1,
							DestinationService:  &modelpb.DestinationService{Resource: "pg"},
						},
					},
				}
			},
		},
		{
			name:       "interval_dependent_service_overflow",
			intervals:  []time.Duration{time.Minute, 10 * time.Minute},
			partitions: 1,
			limits: Limits{
				MaxServices:                           1, // 1m has 2 buckets (overflows!), 10m collapses to 1 bucket (no overflow!)
				MaxTransactionGroups:                  10,
				MaxTransactionGroupsPerService:        10,
				MaxServiceTransactionGroups:           10,
				MaxServiceTransactionGroupsPerService: 10,
				MaxSpanGroups:                         10,
				MaxSpanGroupsPerService:               10,
			},
			buildBatch: func() modelpb.Batch {
				t1 := time.Date(2026, 12, 15, 12, 5, 10, 0, time.UTC)
				t2 := time.Date(2026, 12, 15, 12, 6, 10, 0, time.UTC)
				return modelpb.Batch{
					{
						Timestamp: modelpb.FromTime(t1),
						Service:   &modelpb.Service{Name: "svc-a"},
						Event:     &modelpb.Event{Outcome: "success", Duration: uint64(10 * time.Millisecond), Received: modelpb.FromTime(t1)},
						Transaction: &modelpb.Transaction{
							Name:                "tx-1",
							Type:                "request",
							RepresentativeCount: 1,
						},
					},
					{
						Timestamp: modelpb.FromTime(t2),
						Service:   &modelpb.Service{Name: "svc-a"},
						Event:     &modelpb.Event{Outcome: "success", Duration: uint64(20 * time.Millisecond), Received: modelpb.FromTime(t2)},
						Transaction: &modelpb.Transaction{
							Name:                "tx-1",
							Type:                "request",
							RepresentativeCount: 1,
						},
					},
				}
			},
		},
		{
			name:       "over_128_dropped_span_stats_single_partition",
			intervals:  []time.Duration{time.Minute},
			partitions: 1,
			limits:     defaultLimits,
			buildBatch: func() modelpb.Batch {
				dss := make([]*modelpb.DroppedSpanStats, 140)
				for i := range dss {
					dss[i] = &modelpb.DroppedSpanStats{
						DestinationServiceResource: fmt.Sprintf("dst-%d", i),
						Outcome:                    "success",
						Duration:                   &modelpb.AggregatedDuration{Count: 1, Sum: uint64(time.Millisecond)},
					}
				}
				return modelpb.Batch{
					{
						Timestamp: modelpb.FromTime(baseTS),
						Service:   &modelpb.Service{Name: "svc-huge"},
						Event:     &modelpb.Event{Outcome: "success", Duration: uint64(50 * time.Millisecond), Received: modelpb.FromTime(baseTS)},
						Transaction: &modelpb.Transaction{
							Name:                "GET /huge",
							Type:                "request",
							RepresentativeCount: 1,
							DroppedSpansStats:   dss,
						},
					},
					{
						Timestamp: modelpb.FromTime(baseTS),
						Service:   &modelpb.Service{Name: "svc-huge"},
						Event:     &modelpb.Event{Outcome: "success", Duration: uint64(10 * time.Millisecond), Received: modelpb.FromTime(baseTS)},
						Transaction: &modelpb.Transaction{
							Name:                "GET /small",
							Type:                "request",
							RepresentativeCount: 1,
						},
					},
				}
			},
		},
		{
			name:       "multi_partition_4_with_overflow_and_dropped_spans",
			intervals:  threeIvls,
			partitions: 4,
			limits: Limits{
				MaxServices:                           2,
				MaxTransactionGroups:                  6,
				MaxTransactionGroupsPerService:        3,
				MaxServiceTransactionGroups:           4,
				MaxServiceTransactionGroupsPerService: 2,
				MaxSpanGroups:                         8,
				MaxSpanGroupsPerService:               4,
			},
			buildBatch: func() modelpb.Batch {
				var batch modelpb.Batch
				for i := 0; i < 40; i++ {
					svcName := fmt.Sprintf("svc-%d", i%4)
					batch = append(batch,
						&modelpb.APMEvent{
							Timestamp: modelpb.FromTime(baseTS.Add(time.Duration(i%2) * time.Minute)),
							Service:   &modelpb.Service{Name: svcName},
							Event: &modelpb.Event{
								Outcome:  "success",
								Duration: uint64(time.Duration(10+i%15) * time.Millisecond),
								Received: modelpb.FromTime(baseTS.Add(time.Duration(i) * time.Millisecond)),
							},
							Transaction: &modelpb.Transaction{
								Name:                fmt.Sprintf("tx-%d", i%6),
								Type:                fmt.Sprintf("type-%d", i%3),
								RepresentativeCount: 1,
								DroppedSpansStats: []*modelpb.DroppedSpanStats{
									{
										DestinationServiceResource: fmt.Sprintf("dst-%d", i%5),
										Outcome:                    "success",
										Duration:                   &modelpb.AggregatedDuration{Count: 2, Sum: uint64(4 * time.Millisecond)},
									},
									{
										DestinationServiceResource: fmt.Sprintf("dst-extra-%d", i%3),
										Outcome:                    "failure",
										Duration:                   &modelpb.AggregatedDuration{Count: 1, Sum: uint64(8 * time.Millisecond)},
									},
								},
							},
						},
						&modelpb.APMEvent{
							Timestamp: modelpb.FromTime(baseTS),
							Service: &modelpb.Service{
								Name:   svcName,
								Target: &modelpb.ServiceTarget{Type: "db", Name: fmt.Sprintf("t-%d", i%4)},
							},
							Event: &modelpb.Event{
								Outcome:  "success",
								Duration: uint64(5 * time.Millisecond),
								Received: modelpb.FromTime(baseTS),
							},
							Span: &modelpb.Span{
								Name:                fmt.Sprintf("sp-%d", i%6),
								Type:                "db",
								RepresentativeCount: 1,
								DestinationService:  &modelpb.DestinationService{Resource: "pg"},
							},
						},
					)
				}
				return batch
			},
		},
		{
			name:       "multi_partition_over_direct_slot_limit_80",
			intervals:  []time.Duration{time.Minute, 10 * time.Minute},
			partitions: 80, // > maxDirectPartitionSlots (64), exercises map fallback
			limits:     defaultLimits,
			buildBatch: func() modelpb.Batch {
				var batch modelpb.Batch
				for i := 0; i < 30; i++ {
					batch = append(batch,
						&modelpb.APMEvent{
							Timestamp: modelpb.FromTime(baseTS),
							Service:   &modelpb.Service{Name: fmt.Sprintf("svc-%d", i%5)},
							Event: &modelpb.Event{
								Outcome:  "success",
								Duration: uint64(time.Duration(5+i) * time.Millisecond),
								Received: modelpb.FromTime(baseTS.Add(time.Duration(i) * time.Millisecond)),
							},
							Transaction: &modelpb.Transaction{
								Name:                fmt.Sprintf("tx-%d", i),
								Type:                fmt.Sprintf("type-%d", i%3),
								RepresentativeCount: 1,
							},
						},
						&modelpb.APMEvent{
							Timestamp: modelpb.FromTime(baseTS),
							Service:   &modelpb.Service{Name: fmt.Sprintf("svc-%d", i%5)},
							Event:     &modelpb.Event{Outcome: "success", Duration: uint64(2 * time.Millisecond), Received: modelpb.FromTime(baseTS)},
							Span: &modelpb.Span{
								Name:                fmt.Sprintf("sp-%d", i),
								RepresentativeCount: 1,
								DestinationService:  &modelpb.DestinationService{Resource: "redis"},
							},
						},
					)
				}
				return batch
			},
		},
		{
			name:       "multi_partition_over_128_dropped_span_stats",
			intervals:  []time.Duration{time.Minute},
			partitions: 2,
			limits:     defaultLimits,
			buildBatch: func() modelpb.Batch {
				dss := make([]*modelpb.DroppedSpanStats, 300)
				for i := range dss {
					dss[i] = &modelpb.DroppedSpanStats{
						DestinationServiceResource: fmt.Sprintf("dst-%d", i),
						Outcome:                    "success",
						Duration:                   &modelpb.AggregatedDuration{Count: 1, Sum: uint64(time.Millisecond)},
					}
				}
				return modelpb.Batch{
					{
						Timestamp: modelpb.FromTime(baseTS),
						Service:   &modelpb.Service{Name: "svc-huge"},
						Event:     &modelpb.Event{Outcome: "success", Duration: uint64(10 * time.Millisecond), Received: modelpb.FromTime(baseTS)},
						Transaction: &modelpb.Transaction{
							Name:                "tx-huge",
							Type:                "request",
							RepresentativeCount: 1,
							DroppedSpansStats:   dss,
						},
					},
					{
						Timestamp: modelpb.FromTime(baseTS),
						Service:   &modelpb.Service{Name: "svc-huge"},
						Event:     &modelpb.Event{Received: modelpb.FromTime(baseTS)},
						Log:       &modelpb.Log{},
					},
				}
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			batch := tc.buildBatch()
			want := referencePreAggregateBatch(t, &batch, tc.intervals, tc.partitions, tc.limits)

			records, errs := batchToPreAggregatedRecords([16]byte{}, &batch, tc.intervals, tc.partitions, tc.limits)
			require.Empty(t, errs)
			got := decodeRecords(t, records)

			assertCombinedMetricsMapEqual(t, want, got)

			// Also verify batchToCombinedMetrics directly for each interval when len(batch) > 1.
			if len(batch) > 1 {
				for _, ivl := range tc.intervals {
					directGot, directErrs := batchToCombinedMetrics(&batch, ivl, tc.partitions, tc.limits)
					require.Empty(t, directErrs)
					assertCombinedMetricsMapEqual(
						t,
						map[time.Duration]map[uint16]*aggregationpb.CombinedMetrics{ivl: want[ivl]},
						map[time.Duration]map[uint16]*aggregationpb.CombinedMetrics{ivl: directGot},
					)
				}
			}
		})
	}
}

func TestBatchBuilderPoolReuseAndOversizedDrop(t *testing.T) {
	ts := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	ivls := []time.Duration{time.Minute, 10 * time.Minute, time.Hour}
	limits := Limits{
		MaxServices:                           200,
		MaxTransactionGroups:                  2000,
		MaxTransactionGroupsPerService:        200,
		MaxServiceTransactionGroups:           2000,
		MaxServiceTransactionGroupsPerService: 200,
		MaxSpanGroups:                         2000,
		MaxSpanGroupsPerService:               200,
	}

	// Build an oversized batch (> maxPooledBatchServices) to ensure it is processed
	// accurately and safely discarded instead of pinned in the pool.
	oversized := make(modelpb.Batch, 0, maxPooledBatchServices+10)
	for i := 0; i < maxPooledBatchServices+10; i++ {
		oversized = append(oversized, &modelpb.APMEvent{
			Timestamp: modelpb.FromTime(ts),
			Service:   &modelpb.Service{Name: fmt.Sprintf("oversized-svc-%d", i)},
			Event:     &modelpb.Event{Outcome: "success", Duration: uint64(5 * time.Millisecond), Received: modelpb.FromTime(ts)},
			Transaction: &modelpb.Transaction{
				Name:                "tx",
				Type:                "request",
				RepresentativeCount: 1,
			},
		})
	}

	wantOversized := referencePreAggregateBatch(t, &oversized, ivls, 1, limits)
	recs, errs := batchToPreAggregatedRecords([16]byte{}, &oversized, ivls, 1, limits)
	require.Empty(t, errs)
	assertCombinedMetricsMapEqual(t, wantOversized, decodeRecords(t, recs))

	// Run concurrent batches with varied limits and partition counts to verify
	// pool reset isolation under -race.
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			batch := newTestMultiEventBatchForBenchmark(40)
			parts := uint16(1)
			if worker%2 == 1 {
				parts = 4
			}
			for iter := 0; iter < 25; iter++ {
				gotRecs, gotErrs := batchToPreAggregatedRecords([16]byte{}, batch, ivls, parts, limits)
				assert.Empty(t, gotErrs)
				assert.NotEmpty(t, gotRecs)
			}
		}(g)
	}
	wg.Wait()
}

func TestAggregateBatchWithLookbackAndOutOfWindowCombinedMetrics(t *testing.T) {
	aggIvl := time.Minute
	cmID := EncodeToCombinedMetricsKeyID(t, "lb01")
	var mu sync.Mutex
	var harvested []*aggregationpb.CombinedMetrics

	agg, err := New(
		WithInMemory(true),
		WithAggregationIntervals([]time.Duration{aggIvl}),
		WithLookback(5*time.Minute),
		WithHarvestDelay(time.Hour),
		WithLogger(zap.NewNop()),
		WithLimits(Limits{
			MaxServices:                           100,
			MaxTransactionGroups:                  100,
			MaxTransactionGroupsPerService:        100,
			MaxServiceTransactionGroups:           100,
			MaxServiceTransactionGroupsPerService: 100,
			MaxSpanGroups:                         100,
			MaxSpanGroupsPerService:               100,
		}),
		WithProcessor(func(_ context.Context, _ CombinedMetricsKey, cm *aggregationpb.CombinedMetrics, _ time.Duration) error {
			mu.Lock()
			defer mu.Unlock()
			harvested = append(harvested, cm.CloneVT())
			return nil
		}),
	)
	require.NoError(t, err)

	// Aggregate a multi-event batch spanning two event timestamps.
	t1 := time.Date(2026, 12, 15, 12, 0, 15, 0, time.UTC)
	t2 := time.Date(2026, 12, 15, 12, 1, 45, 0, time.UTC)
	batch := modelpb.Batch{
		{
			Timestamp: modelpb.FromTime(t1),
			Service:   &modelpb.Service{Name: "svc-a"},
			Event:     &modelpb.Event{Outcome: "success", Duration: uint64(10 * time.Millisecond), Received: modelpb.FromTime(t1)},
			Transaction: &modelpb.Transaction{
				Name:                "GET /a",
				Type:                "request",
				RepresentativeCount: 1,
			},
		},
		{
			Timestamp: modelpb.FromTime(t2),
			Service:   &modelpb.Service{Name: "svc-a"},
			Event:     &modelpb.Event{Outcome: "success", Duration: uint64(20 * time.Millisecond), Received: modelpb.FromTime(t2)},
			Transaction: &modelpb.Transaction{
				Name:                "GET /b",
				Type:                "request",
				RepresentativeCount: 1,
			},
		},
	}
	require.NoError(t, agg.AggregateBatch(context.Background(), cmID, &batch))

	// Expired CombinedMetrics outside Lookback should still be silently dropped.
	expiredCM := NewTestCombinedMetrics(WithEventsTotal(5)).
		AddServiceMetrics(serviceAggregationKey{Timestamp: t1, ServiceName: "svc-expired"}).
		GetProto()
	expiredKey := CombinedMetricsKey{
		Interval:       aggIvl,
		ProcessingTime: time.Now().Truncate(aggIvl).Add(-time.Hour),
		ID:             cmID,
	}
	require.NoError(t, agg.AggregateCombinedMetrics(context.Background(), expiredKey, expiredCM))

	require.NoError(t, agg.Close(context.Background()))
	require.Len(t, harvested, 1)
	assert.Equal(t, float64(len(batch)), harvested[0].EventsTotal)
	assert.Len(t, harvested[0].ServiceMetrics, 2)
}

func BenchmarkPreAggregateBatch(b *testing.B) {
	ivls := []time.Duration{time.Minute, 10 * time.Minute, time.Hour}
	limits := Limits{
		MaxSpanGroups:                         1000,
		MaxSpanGroupsPerService:               100,
		MaxTransactionGroups:                  1000,
		MaxTransactionGroupsPerService:        100,
		MaxServiceTransactionGroups:           1000,
		MaxServiceTransactionGroupsPerService: 100,
		MaxServices:                           100,
	}
	cmID := EncodeToCombinedMetricsKeyID(b, "ab01")

	b.Run("SingleBucket_1Part", func(b *testing.B) {
		agg := newTestAggregator(b, WithInMemory(true), WithAggregationIntervals(ivls), WithLimits(limits))
		batch := newTestMultiEventBatchForBenchmark(200)
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			recs, errs := agg.preAggregateBatch(cmID, batch)
			if len(errs) != 0 || len(recs) != len(ivls) {
				b.Fatalf("unexpected result: recs=%d errs=%v", len(recs), errs)
			}
		}
	})

	b.Run("MultiBucket_1Part", func(b *testing.B) {
		agg := newTestAggregator(b, WithInMemory(true), WithAggregationIntervals(ivls), WithLimits(limits))
		batch := newTestMultiEventBatchForBenchmark(200)
		base := time.Date(2026, 12, 15, 12, 34, 56, 0, time.UTC)
		for i, e := range *batch {
			e.Timestamp = modelpb.FromTime(base.Add(time.Duration(i%3) * time.Minute))
		}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			recs, errs := agg.preAggregateBatch(cmID, batch)
			if len(errs) != 0 || len(recs) != len(ivls) {
				b.Fatalf("unexpected result: recs=%d errs=%v", len(recs), errs)
			}
		}
	})

	b.Run("HighCardinality_1Part", func(b *testing.B) {
		agg := newTestAggregator(b, WithInMemory(true), WithAggregationIntervals(ivls), WithLimits(limits))
		ts := time.Date(2026, 12, 15, 12, 34, 56, 0, time.UTC)
		batch := make(modelpb.Batch, 0, 200)
		for i := 0; i < 200; i++ {
			if i%2 == 0 {
				batch = append(batch, &modelpb.APMEvent{
					Timestamp: modelpb.FromTime(ts),
					Event: &modelpb.Event{
						Outcome:  "success",
						Duration: uint64(time.Duration(10+i%50) * time.Millisecond),
						Received: modelpb.FromTime(ts),
					},
					Transaction: &modelpb.Transaction{
						Name:                fmt.Sprintf("GET /api/v1/item/%d", i%30),
						Type:                fmt.Sprintf("type-%d", i%4),
						RepresentativeCount: 1,
					},
					Service: &modelpb.Service{Name: fmt.Sprintf("svc-%d", i%12)},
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
						Name:                fmt.Sprintf("SELECT %d", i%30),
						Type:                "db",
						RepresentativeCount: 1,
						DestinationService:  &modelpb.DestinationService{Resource: "postgres"},
					},
					Service: &modelpb.Service{Name: fmt.Sprintf("svc-%d", i%12)},
				})
			}
		}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			recs, errs := agg.preAggregateBatch(cmID, &batch)
			if len(errs) != 0 || len(recs) != len(ivls) {
				b.Fatalf("unexpected result: recs=%d errs=%v", len(recs), errs)
			}
		}
	})

	b.Run("MultiPart_4Parts", func(b *testing.B) {
		agg := newTestAggregator(b, WithInMemory(true), WithAggregationIntervals(ivls), WithPartitions(4), WithLimits(limits))
		batch := newTestMultiEventBatchForBenchmark(200)
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			recs, errs := agg.preAggregateBatch(cmID, batch)
			if len(errs) != 0 || len(recs) == 0 {
				b.Fatalf("unexpected result: recs=%d errs=%v", len(recs), errs)
			}
		}
	})
}
