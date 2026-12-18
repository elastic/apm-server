// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License 2.0;
// you may not use this file except in compliance with the Elastic License 2.0.

package aggregators

import (
	"fmt"
	"sync"
	"time"

	"github.com/axiomhq/hyperloglog"
	"github.com/cespare/xxhash/v2"

	"github.com/elastic/apm-data/model/modelpb"
	"github.com/elastic/apm-server/x-pack/apm-server/aggregation/aggregationpb"
	"github.com/elastic/apm-server/x-pack/apm-server/aggregation/aggregators/internal/hdrhistogram"
	"github.com/elastic/apm-server/x-pack/apm-server/aggregation/aggregators/internal/protohash"
)

const (
	// Pooling bounds prevent outlier high-cardinality batches from pinning
	// oversized maps and slab slices inside sync.Pool.
	maxPooledBatchServices     = 64
	maxPooledBatchTotalGroups  = 1024
	maxPooledHistogramCap      = 128
	maxDirectPartitionSlots    = 64
	maxPooledMultiPartitions   = 32
	maxDroppedSpanStatsPerPart = 128

	// Below this threshold a linear scan over contiguous entries avoids
	// hashing multi-string map keys and allocating Go maps for low-cardinality
	// batches.
	linearScanThreshold = 8
)

var (
	batchPartitionAccumulatorPool sync.Pool
	multiPartitionBatchPool       sync.Pool
)

type batchServiceKey struct {
	Timestamp           uint64
	ServiceName         string
	ServiceEnvironment  string
	ServiceLanguageName string
	AgentName           string
	GlobalLabelsStr     string
}

type batchTxnEntry struct {
	keyed   aggregationpb.KeyedTransactionMetrics
	key     aggregationpb.TransactionAggregationKey
	metrics aggregationpb.TransactionMetrics
	hist    aggregationpb.HDRHistogram
	hash    uint64
	next    int32 // collision chain index in txnEntries; -1 terminates
}

type batchSvcTxnEntry struct {
	keyed   aggregationpb.KeyedServiceTransactionMetrics
	key     aggregationpb.ServiceTransactionAggregationKey
	metrics aggregationpb.ServiceTransactionMetrics
	hist    aggregationpb.HDRHistogram
}

type batchSpanEntry struct {
	keyed   aggregationpb.KeyedSpanMetrics
	key     aggregationpb.SpanAggregationKey
	metrics aggregationpb.SpanMetrics
}

type batchServiceEntry struct {
	sk      batchServiceKey
	keyed   aggregationpb.KeyedServiceMetrics
	key     aggregationpb.ServiceAggregationKey
	metrics aggregationpb.ServiceMetrics

	overflow      overflow
	overflowProto aggregationpb.Overflow

	// Transaction groups use a uint64-keyed map with intrusive chaining when
	// len(txnEntries) > linearScanThreshold. Using uint64 keys avoids Go's
	// >128-byte indirect map key heap allocation on transactionAggregationKey.
	txnHashIndex map[uint64]int32
	txnEntries   []batchTxnEntry
	txnPtrs      []*aggregationpb.KeyedTransactionMetrics

	svcTxnIndex   map[serviceTransactionAggregationKey]uint32
	svcTxnEntries []batchSvcTxnEntry
	svcTxnPtrs    []*aggregationpb.KeyedServiceTransactionMetrics

	spanIndex   map[spanAggregationKey]uint32
	spanEntries []batchSpanEntry
	spanPtrs    []*aggregationpb.KeyedSpanMetrics

	hasServiceHash bool
	serviceHash    xxhash.Digest
}

func (s *batchServiceEntry) getServiceHash() xxhash.Digest {
	if !s.hasServiceHash {
		s.serviceHash = protohash.HashServiceAggregationKey(xxhash.Digest{}, &s.key)
		s.hasServiceHash = true
	}
	return s.serviceHash
}

func (s *batchServiceEntry) setServiceHash(h xxhash.Digest) {
	s.serviceHash = h
	s.hasServiceHash = true
}

func (s *batchServiceEntry) totalSlabCap() int {
	return cap(s.txnEntries) + cap(s.svcTxnEntries) + cap(s.spanEntries)
}

func (s *batchServiceEntry) reset() {
	s.sk = batchServiceKey{}
	s.key = aggregationpb.ServiceAggregationKey{}
	s.metrics = aggregationpb.ServiceMetrics{}
	s.keyed = aggregationpb.KeyedServiceMetrics{}
	s.overflow = overflow{}
	s.overflowProto = aggregationpb.Overflow{}
	s.hasServiceHash = false

	if len(s.txnHashIndex) > 0 {
		clear(s.txnHashIndex)
	}
	for i := range s.txnEntries {
		e := &s.txnEntries[i]
		e.key = aggregationpb.TransactionAggregationKey{}
		e.keyed = aggregationpb.KeyedTransactionMetrics{}
		e.metrics = aggregationpb.TransactionMetrics{}
		e.hash = 0
		e.next = -1
		if cap(e.hist.Buckets) > maxPooledHistogramCap {
			e.hist = aggregationpb.HDRHistogram{}
		} else {
			e.hist.Buckets = e.hist.Buckets[:0]
			e.hist.Counts = e.hist.Counts[:0]
		}
	}
	s.txnEntries = s.txnEntries[:0]
	clear(s.txnPtrs)
	s.txnPtrs = s.txnPtrs[:0]

	if len(s.svcTxnIndex) > 0 {
		clear(s.svcTxnIndex)
	}
	for i := range s.svcTxnEntries {
		e := &s.svcTxnEntries[i]
		e.key = aggregationpb.ServiceTransactionAggregationKey{}
		e.keyed = aggregationpb.KeyedServiceTransactionMetrics{}
		e.metrics = aggregationpb.ServiceTransactionMetrics{}
		if cap(e.hist.Buckets) > maxPooledHistogramCap {
			e.hist = aggregationpb.HDRHistogram{}
		} else {
			e.hist.Buckets = e.hist.Buckets[:0]
			e.hist.Counts = e.hist.Counts[:0]
		}
	}
	s.svcTxnEntries = s.svcTxnEntries[:0]
	clear(s.svcTxnPtrs)
	s.svcTxnPtrs = s.svcTxnPtrs[:0]

	if len(s.spanIndex) > 0 {
		clear(s.spanIndex)
	}
	for i := range s.spanEntries {
		e := &s.spanEntries[i]
		e.key = aggregationpb.SpanAggregationKey{}
		e.keyed = aggregationpb.KeyedSpanMetrics{}
		e.metrics = aggregationpb.SpanMetrics{}
	}
	s.spanEntries = s.spanEntries[:0]
	clear(s.spanPtrs)
	s.spanPtrs = s.spanPtrs[:0]
}

func (s *batchServiceEntry) prepareProto() {
	s.keyed.Key = &s.key
	s.keyed.Metrics = &s.metrics

	s.metrics.OverflowGroups = s.overflow.setProto(&s.overflowProto)

	if n := len(s.txnEntries); n > 0 {
		if cap(s.txnPtrs) < n {
			s.txnPtrs = make([]*aggregationpb.KeyedTransactionMetrics, n)
		} else {
			s.txnPtrs = s.txnPtrs[:n]
		}
		for i := 0; i < n; i++ {
			e := &s.txnEntries[i]
			e.keyed.Key = &e.key
			e.keyed.Metrics = &e.metrics
			e.metrics.Histogram = &e.hist
			s.txnPtrs[i] = &e.keyed
		}
		s.metrics.TransactionMetrics = s.txnPtrs
	} else {
		s.metrics.TransactionMetrics = nil
	}

	if n := len(s.svcTxnEntries); n > 0 {
		if cap(s.svcTxnPtrs) < n {
			s.svcTxnPtrs = make([]*aggregationpb.KeyedServiceTransactionMetrics, n)
		} else {
			s.svcTxnPtrs = s.svcTxnPtrs[:n]
		}
		for i := 0; i < n; i++ {
			e := &s.svcTxnEntries[i]
			e.keyed.Key = &e.key
			e.keyed.Metrics = &e.metrics
			e.metrics.Histogram = &e.hist
			s.svcTxnPtrs[i] = &e.keyed
		}
		s.metrics.ServiceTransactionMetrics = s.svcTxnPtrs
	} else {
		s.metrics.ServiceTransactionMetrics = nil
	}

	if n := len(s.spanEntries); n > 0 {
		if cap(s.spanPtrs) < n {
			s.spanPtrs = make([]*aggregationpb.KeyedSpanMetrics, n)
		} else {
			s.spanPtrs = s.spanPtrs[:n]
		}
		for i := 0; i < n; i++ {
			e := &s.spanEntries[i]
			e.keyed.Key = &e.key
			e.keyed.Metrics = &e.metrics
			s.spanPtrs[i] = &e.keyed
		}
		s.metrics.SpanMetrics = s.spanPtrs
	} else {
		s.metrics.SpanMetrics = nil
	}
}

// batchPartitionAccumulator accumulates all events belonging to a single
// partition directly into pooled maps and protobuf slabs, enforcing the exact
// same limits, span-name dropping, and overflow cardinality estimation as
// per-event EventToCombinedMetrics + combinedMetricsMerger.
type batchPartitionAccumulator struct {
	partitionID uint16
	limits      Limits

	totalTxnGroups    int
	totalSvcTxnGroups int
	totalSpanGroups   int

	serviceIndex   map[batchServiceKey]uint32
	serviceEntries []*batchServiceEntry
	activeServices int

	hasLastService      bool
	lastServiceKey      batchServiceKey
	lastService         *batchServiceEntry
	lastServiceOverflow bool

	overflowServices          overflow
	overflowServicesEstimator *hyperloglog.Sketch
	overflowServicesProto     aggregationpb.Overflow
	hasOverflow               bool

	eventsTotal            float64
	youngestEventTimestamp uint64

	svcPtrs         []*aggregationpb.KeyedServiceMetrics
	combinedMetrics aggregationpb.CombinedMetrics
}

func getBatchPartitionAccumulator(partitionID uint16, limits Limits) *batchPartitionAccumulator {
	pa, ok := batchPartitionAccumulatorPool.Get().(*batchPartitionAccumulator)
	if !ok {
		pa = &batchPartitionAccumulator{}
	}
	pa.partitionID = partitionID
	pa.limits = limits
	return pa
}

func (pa *batchPartitionAccumulator) canPool() bool {
	if len(pa.serviceEntries) > maxPooledBatchServices {
		return false
	}
	var totalCap int
	for _, s := range pa.serviceEntries {
		totalCap += s.totalSlabCap()
		if totalCap > maxPooledBatchTotalGroups {
			return false
		}
	}
	return true
}

func (pa *batchPartitionAccumulator) reset(partitionID uint16, limits Limits) {
	for i := 0; i < pa.activeServices; i++ {
		pa.serviceEntries[i].reset()
	}
	pa.activeServices = 0
	if len(pa.serviceIndex) > 0 {
		clear(pa.serviceIndex)
	}
	pa.partitionID = partitionID
	pa.limits = limits
	pa.totalTxnGroups = 0
	pa.totalSvcTxnGroups = 0
	pa.totalSpanGroups = 0
	pa.hasLastService = false
	pa.lastServiceKey = batchServiceKey{}
	pa.lastService = nil
	pa.lastServiceOverflow = false
	pa.overflowServices = overflow{}
	pa.overflowServicesEstimator = nil
	pa.overflowServicesProto = aggregationpb.Overflow{}
	pa.hasOverflow = false
	pa.eventsTotal = 0
	pa.youngestEventTimestamp = 0
	clear(pa.svcPtrs)
	pa.svcPtrs = pa.svcPtrs[:0]
	pa.combinedMetrics = aggregationpb.CombinedMetrics{}
}

func (pa *batchPartitionAccumulator) release() {
	if !pa.canPool() {
		return
	}
	pa.reset(0, Limits{})
	batchPartitionAccumulatorPool.Put(pa)
}

func (pa *batchPartitionAccumulator) recordEventMeta(eventsShare float64, received uint64) {
	pa.eventsTotal += eventsShare
	if pa.youngestEventTimestamp < received {
		pa.youngestEventTimestamp = received
	}
}

func (pa *batchPartitionAccumulator) getService(
	sk batchServiceKey,
	globalLabelsBytes []byte,
) (*batchServiceEntry, bool) {
	if pa.hasLastService && pa.lastServiceKey == sk {
		return pa.lastService, pa.lastServiceOverflow
	}
	if len(pa.serviceIndex) == 0 {
		for i := 0; i < pa.activeServices; i++ {
			svc := pa.serviceEntries[i]
			if svc.sk.ServiceName == sk.ServiceName && svc.sk == sk {
				pa.hasLastService = true
				pa.lastServiceKey = sk
				pa.lastService = svc
				pa.lastServiceOverflow = false
				return svc, false
			}
		}
	} else if idx, ok := pa.serviceIndex[sk]; ok {
		svc := pa.serviceEntries[idx]
		pa.hasLastService = true
		pa.lastServiceKey = sk
		pa.lastService = svc
		pa.lastServiceOverflow = false
		return svc, false
	}

	if pa.activeServices >= pa.limits.MaxServices {
		pa.hasLastService = true
		pa.lastServiceKey = sk
		pa.lastService = nil
		pa.lastServiceOverflow = true
		pa.hasOverflow = true
		return nil, true
	}
	idx := pa.activeServices
	pa.activeServices++
	var svc *batchServiceEntry
	if idx < len(pa.serviceEntries) {
		svc = pa.serviceEntries[idx]
	} else {
		svc = &batchServiceEntry{}
		pa.serviceEntries = append(pa.serviceEntries, svc)
	}
	svc.sk = sk
	svc.key = aggregationpb.ServiceAggregationKey{
		Timestamp:           sk.Timestamp,
		ServiceName:         sk.ServiceName,
		ServiceEnvironment:  sk.ServiceEnvironment,
		ServiceLanguageName: sk.ServiceLanguageName,
		AgentName:           sk.AgentName,
		GlobalLabelsStr:     globalLabelsBytes,
	}
	if len(pa.serviceIndex) > 0 {
		pa.serviceIndex[sk] = uint32(idx)
	} else if pa.activeServices > linearScanThreshold {
		if pa.serviceIndex == nil {
			pa.serviceIndex = make(map[batchServiceKey]uint32, pa.activeServices*2)
		}
		for i := 0; i < pa.activeServices; i++ {
			pa.serviceIndex[pa.serviceEntries[i].sk] = uint32(i)
		}
	}
	pa.hasLastService = true
	pa.lastServiceKey = sk
	pa.lastService = svc
	pa.lastServiceOverflow = false
	return svc, false
}

func (pa *batchPartitionAccumulator) addTransaction(
	svc *batchServiceEntry,
	tk *transactionAggregationKey,
	precomputedHash uint64,
	hasHash bool,
	bucket int32,
	scaledCount int64,
	bucketOK bool,
) {
	var fastHash uint64
	if len(svc.txnHashIndex) == 0 {
		for i := range svc.txnEntries {
			if txnKeyEqualsProto(tk, &svc.txnEntries[i].key) {
				recordHistogramBucket(&svc.txnEntries[i].hist, bucket, scaledCount, bucketOK)
				return
			}
		}
	} else {
		fastHash = hashTransactionKeyFast(tk)
		if head, ok := svc.txnHashIndex[fastHash]; ok {
			for idx := head; idx >= 0; idx = svc.txnEntries[idx].next {
				if txnKeyEqualsProto(tk, &svc.txnEntries[idx].key) {
					recordHistogramBucket(&svc.txnEntries[idx].hist, bucket, scaledCount, bucketOK)
					return
				}
			}
		}
	}

	if len(svc.txnEntries) >= pa.limits.MaxTransactionGroupsPerService ||
		pa.totalTxnGroups >= pa.limits.MaxTransactionGroups {
		pa.hasOverflow = true
		hashVal := precomputedHash
		if !hasHash {
			hashVal = hashTransactionKeySum64(svc.getServiceHash(), tk)
		}
		recordOverflowTransaction(&svc.overflow.OverflowTransaction, bucket, scaledCount, bucketOK, hashVal)
		return
	}
	idx := len(svc.txnEntries)
	if idx < cap(svc.txnEntries) {
		svc.txnEntries = svc.txnEntries[:idx+1]
	} else {
		svc.txnEntries = append(svc.txnEntries, batchTxnEntry{})
	}
	entry := &svc.txnEntries[idx]
	copyTransactionKeyToProto(tk, &entry.key)
	initHistogramProto(&entry.hist, bucket, scaledCount, bucketOK)
	entry.next = -1

	if len(svc.txnHashIndex) > 0 {
		entry.hash = fastHash
		if head, ok := svc.txnHashIndex[fastHash]; ok {
			entry.next = head
		}
		svc.txnHashIndex[fastHash] = int32(idx)
	} else if len(svc.txnEntries) > linearScanThreshold {
		if svc.txnHashIndex == nil {
			svc.txnHashIndex = make(map[uint64]int32, len(svc.txnEntries)*2)
		}
		for i := range svc.txnEntries {
			e := &svc.txnEntries[i]
			h := hashProtoTransactionKeyFast(&e.key)
			e.hash = h
			if head, ok := svc.txnHashIndex[h]; ok {
				e.next = head
			} else {
				e.next = -1
			}
			svc.txnHashIndex[h] = int32(i)
		}
	}
	pa.totalTxnGroups++
}

func (pa *batchPartitionAccumulator) addServiceTransaction(
	svc *batchServiceEntry,
	stk serviceTransactionAggregationKey,
	precomputedHash uint64,
	hasHash bool,
	bucket int32,
	scaledCount int64,
	bucketOK bool,
	outcome string,
	repCount float64,
) {
	if len(svc.svcTxnIndex) == 0 {
		for i := range svc.svcTxnEntries {
			if svc.svcTxnEntries[i].key.TransactionType == stk.TransactionType {
				entry := &svc.svcTxnEntries[i]
				recordHistogramBucket(&entry.hist, bucket, scaledCount, bucketOK)
				addOutcomeCount(&entry.metrics, outcome, repCount)
				return
			}
		}
	} else if idx, ok := svc.svcTxnIndex[stk]; ok {
		entry := &svc.svcTxnEntries[idx]
		recordHistogramBucket(&entry.hist, bucket, scaledCount, bucketOK)
		addOutcomeCount(&entry.metrics, outcome, repCount)
		return
	}

	if len(svc.svcTxnEntries) >= pa.limits.MaxServiceTransactionGroupsPerService ||
		pa.totalSvcTxnGroups >= pa.limits.MaxServiceTransactionGroups {
		pa.hasOverflow = true
		hashVal := precomputedHash
		if !hasHash {
			hashVal = hashServiceTransactionKeySum64(svc.getServiceHash(), stk)
		}
		recordOverflowServiceTransaction(
			&svc.overflow.OverflowServiceTransaction,
			bucket, scaledCount, bucketOK, outcome, repCount, hashVal,
		)
		return
	}
	idx := len(svc.svcTxnEntries)
	if idx < cap(svc.svcTxnEntries) {
		svc.svcTxnEntries = svc.svcTxnEntries[:idx+1]
	} else {
		svc.svcTxnEntries = append(svc.svcTxnEntries, batchSvcTxnEntry{})
	}
	entry := &svc.svcTxnEntries[idx]
	entry.key = aggregationpb.ServiceTransactionAggregationKey{
		TransactionType: stk.TransactionType,
	}
	entry.metrics = aggregationpb.ServiceTransactionMetrics{}
	addOutcomeCount(&entry.metrics, outcome, repCount)
	initHistogramProto(&entry.hist, bucket, scaledCount, bucketOK)

	if len(svc.svcTxnIndex) > 0 {
		svc.svcTxnIndex[stk] = uint32(idx)
	} else if len(svc.svcTxnEntries) > linearScanThreshold {
		if svc.svcTxnIndex == nil {
			svc.svcTxnIndex = make(map[serviceTransactionAggregationKey]uint32, len(svc.svcTxnEntries)*2)
		}
		for i := range svc.svcTxnEntries {
			svc.svcTxnIndex[serviceTransactionAggregationKey{
				TransactionType: svc.svcTxnEntries[i].key.TransactionType,
			}] = uint32(i)
		}
	}
	pa.totalSvcTxnGroups++
}

func (s *batchServiceEntry) findSpan(spk spanAggregationKey) (uint32, bool) {
	if len(s.spanIndex) == 0 {
		for i := range s.spanEntries {
			k := &s.spanEntries[i].key
			if k.SpanName == spk.SpanName &&
				k.Resource == spk.Resource &&
				k.TargetName == spk.TargetName &&
				k.TargetType == spk.TargetType &&
				k.Outcome == spk.Outcome {
				return uint32(i), true
			}
		}
		return 0, false
	}
	idx, ok := s.spanIndex[spk]
	return idx, ok
}

func (pa *batchPartitionAccumulator) addSpan(
	svc *batchServiceEntry,
	spk spanAggregationKey,
	precomputedHash uint64,
	hasHash bool,
	count float64,
	sum float64,
) {
	idx, ok := svc.findSpan(spk)
	if !ok {
		originalSpanName := spk.SpanName
		half := pa.limits.MaxSpanGroupsPerService / 2
		if len(svc.spanEntries) >= half {
			spk.SpanName = ""
			idx, ok = svc.findSpan(spk)
		}
		if !ok {
			if len(svc.spanEntries) >= pa.limits.MaxSpanGroupsPerService ||
				pa.totalSpanGroups >= pa.limits.MaxSpanGroups {
				pa.hasOverflow = true
				hashVal := precomputedHash
				if !hasHash {
					spk.SpanName = originalSpanName
					hashVal = hashSpanKeySum64(svc.getServiceHash(), &spk)
				}
				recordOverflowSpan(&svc.overflow.OverflowSpan, count, sum, hashVal)
				return
			}
			newIdx := len(svc.spanEntries)
			if newIdx < cap(svc.spanEntries) {
				svc.spanEntries = svc.spanEntries[:newIdx+1]
			} else {
				svc.spanEntries = append(svc.spanEntries, batchSpanEntry{})
			}
			entry := &svc.spanEntries[newIdx]
			entry.key = aggregationpb.SpanAggregationKey{
				SpanName:   spk.SpanName,
				Outcome:    spk.Outcome,
				TargetType: spk.TargetType,
				TargetName: spk.TargetName,
				Resource:   spk.Resource,
			}
			entry.metrics = aggregationpb.SpanMetrics{
				Count: count,
				Sum:   sum,
			}
			if len(svc.spanIndex) > 0 {
				svc.spanIndex[spk] = uint32(newIdx)
			} else if len(svc.spanEntries) > linearScanThreshold {
				if svc.spanIndex == nil {
					svc.spanIndex = make(map[spanAggregationKey]uint32, len(svc.spanEntries)*2)
				}
				for i := range svc.spanEntries {
					k := &svc.spanEntries[i].key
					svc.spanIndex[spanAggregationKey{
						SpanName:   k.SpanName,
						Outcome:    k.Outcome,
						TargetType: k.TargetType,
						TargetName: k.TargetName,
						Resource:   k.Resource,
					}] = uint32(i)
				}
			}
			pa.totalSpanGroups++
			return
		}
	}
	entry := &svc.spanEntries[idx]
	entry.metrics.Count += count
	entry.metrics.Sum += sum
}

func (pa *batchPartitionAccumulator) processEvent(
	e *modelpb.APMEvent,
	sk batchServiceKey,
	globalLabelsBytes []byte,
) {
	pa.recordEventMeta(1, e.GetEvent().GetReceived())
	svc, overflowed := pa.getService(sk, globalLabelsBytes)

	switch e.Type() {
	case modelpb.TransactionEventType:
		tx := e.GetTransaction()
		repCount := tx.GetRepresentativeCount()
		if repCount <= 0 {
			if overflowed {
				svcHash := hashBatchServiceKey(&sk, globalLabelsBytes)
				insertHash(&pa.overflowServicesEstimator, svcHash.Sum64())
			}
			return
		}
		ev := e.GetEvent()
		duration := time.Duration(ev.GetDuration())
		outcome := ev.GetOutcome()
		bucket, scaledCount, bucketOK := hdrhistogram.DurationBucket(duration, repCount)

		var tk transactionAggregationKey
		setBatchTransactionKey(e, &tk)
		stk := serviceTransactionAggregationKey{TransactionType: tx.GetType()}

		dssList := tx.GetDroppedSpansStats()
		if len(dssList) > maxDroppedSpanStatsPerPart {
			dssList = dssList[:maxDroppedSpanStatsPerPart]
		}

		if overflowed {
			svcHash := hashBatchServiceKey(&sk, globalLabelsBytes)
			insertHash(&pa.overflowServicesEstimator, svcHash.Sum64())

			txHash := hashTransactionKeySum64(svcHash, &tk)
			recordOverflowTransaction(&pa.overflowServices.OverflowTransaction, bucket, scaledCount, bucketOK, txHash)

			svcTxHash := hashServiceTransactionKeySum64(svcHash, stk)
			recordOverflowServiceTransaction(
				&pa.overflowServices.OverflowServiceTransaction,
				bucket, scaledCount, bucketOK, outcome, repCount, svcTxHash,
			)

			for _, dss := range dssList {
				var spk spanAggregationKey
				setBatchDroppedSpanStatsKey(dss, &spk)
				dssHash := hashSpanKeySum64(svcHash, &spk)
				count, sum := droppedSpanStatsValues(dss, repCount)
				recordOverflowSpan(&pa.overflowServices.OverflowSpan, count, sum, dssHash)
			}
			return
		}

		pa.addTransaction(svc, &tk, 0, false, bucket, scaledCount, bucketOK)
		pa.addServiceTransaction(svc, stk, 0, false, bucket, scaledCount, bucketOK, outcome, repCount)
		for _, dss := range dssList {
			var spk spanAggregationKey
			setBatchDroppedSpanStatsKey(dss, &spk)
			count, sum := droppedSpanStatsValues(dss, repCount)
			pa.addSpan(svc, spk, 0, false, count, sum)
		}

	case modelpb.SpanEventType:
		target := e.GetService().GetTarget()
		repCount := e.GetSpan().GetRepresentativeCount()
		destSvc := e.GetSpan().GetDestinationService().GetResource()
		if repCount <= 0 || (target == nil && destSvc == "") {
			if overflowed {
				svcHash := hashBatchServiceKey(&sk, globalLabelsBytes)
				insertHash(&pa.overflowServicesEstimator, svcHash.Sum64())
			}
			return
		}
		var spk spanAggregationKey
		setBatchSpanKey(e, &spk)
		count, sum := spanMetricValues(e, repCount)
		if overflowed {
			svcHash := hashBatchServiceKey(&sk, globalLabelsBytes)
			insertHash(&pa.overflowServicesEstimator, svcHash.Sum64())
			spanHash := hashSpanKeySum64(svcHash, &spk)
			recordOverflowSpan(&pa.overflowServices.OverflowSpan, count, sum, spanHash)
			return
		}
		pa.addSpan(svc, spk, 0, false, count, sum)

	default:
		if overflowed {
			svcHash := hashBatchServiceKey(&sk, globalLabelsBytes)
			insertHash(&pa.overflowServicesEstimator, svcHash.Sum64())
		}
	}
}

func (pa *batchPartitionAccumulator) prepareProto() *aggregationpb.CombinedMetrics {
	n := pa.activeServices
	if cap(pa.svcPtrs) < n {
		pa.svcPtrs = make([]*aggregationpb.KeyedServiceMetrics, n)
	} else {
		pa.svcPtrs = pa.svcPtrs[:n]
	}
	for i := 0; i < n; i++ {
		s := pa.serviceEntries[i]
		s.prepareProto()
		pa.svcPtrs[i] = &s.keyed
	}
	pa.combinedMetrics = aggregationpb.CombinedMetrics{
		ServiceMetrics:         pa.svcPtrs,
		EventsTotal:            pa.eventsTotal,
		YoungestEventTimestamp: pa.youngestEventTimestamp,
	}
	if pa.overflowServicesEstimator != nil {
		pa.combinedMetrics.OverflowServices = pa.overflowServices.setProto(&pa.overflowServicesProto)
		pa.combinedMetrics.OverflowServicesEstimator = hllBytes(pa.overflowServicesEstimator)
	}
	return &pa.combinedMetrics
}

// multiPartitionBatchBuilder accumulates a batch across multiple partitions.
type multiPartitionBatchBuilder struct {
	partitions uint16
	limits     Limits

	// Direct-indexed slots used when partitions <= maxDirectPartitionSlots.
	slots       []*batchPartitionAccumulator
	slotActive  []bool
	activeParts []uint16

	// Fallback map used when partitions > maxDirectPartitionSlots.
	byPartition map[uint16]*batchPartitionAccumulator
}

func getMultiPartitionBatchBuilder(partitions uint16, limits Limits) *multiPartitionBatchBuilder {
	mpb, ok := multiPartitionBatchPool.Get().(*multiPartitionBatchBuilder)
	if !ok {
		mpb = &multiPartitionBatchBuilder{}
	}
	mpb.init(partitions, limits)
	return mpb
}

func (mpb *multiPartitionBatchBuilder) init(partitions uint16, limits Limits) {
	mpb.partitions = partitions
	mpb.limits = limits
	if int(partitions) <= maxDirectPartitionSlots {
		if len(mpb.slots) < int(partitions) {
			newSlots := make([]*batchPartitionAccumulator, int(partitions))
			copy(newSlots, mpb.slots)
			mpb.slots = newSlots
			mpb.slotActive = make([]bool, int(partitions))
		}
	}
}

func (mpb *multiPartitionBatchBuilder) reset(partitions uint16, limits Limits) {
	for _, partID := range mpb.activeParts {
		if int(mpb.partitions) <= maxDirectPartitionSlots {
			mpb.slots[partID].reset(partID, limits)
			mpb.slotActive[partID] = false
		}
	}
	mpb.activeParts = mpb.activeParts[:0]
	if len(mpb.byPartition) > 0 {
		for _, pa := range mpb.byPartition {
			pa.release()
		}
		clear(mpb.byPartition)
	}
	mpb.init(partitions, limits)
}

func (mpb *multiPartitionBatchBuilder) release() {
	if len(mpb.byPartition) > 0 {
		for _, pa := range mpb.byPartition {
			pa.release()
		}
		clear(mpb.byPartition)
	}
	if len(mpb.slots) > maxPooledMultiPartitions {
		for _, pa := range mpb.slots {
			if pa != nil {
				pa.release()
			}
		}
		return
	}
	for _, partID := range mpb.activeParts {
		pa := mpb.slots[partID]
		if !pa.canPool() {
			mpb.slots[partID] = nil
		} else {
			pa.reset(0, Limits{})
		}
		mpb.slotActive[partID] = false
	}
	mpb.activeParts = mpb.activeParts[:0]
	mpb.partitions = 0
	mpb.limits = Limits{}
	multiPartitionBatchPool.Put(mpb)
}

func (mpb *multiPartitionBatchBuilder) getPartition(partID uint16) *batchPartitionAccumulator {
	if int(mpb.partitions) <= maxDirectPartitionSlots {
		pa := mpb.slots[partID]
		if pa == nil {
			pa = getBatchPartitionAccumulator(partID, mpb.limits)
			mpb.slots[partID] = pa
		}
		if !mpb.slotActive[partID] {
			pa.partitionID = partID
			pa.limits = mpb.limits
			mpb.slotActive[partID] = true
			mpb.activeParts = append(mpb.activeParts, partID)
		}
		return pa
	}
	if mpb.byPartition == nil {
		mpb.byPartition = make(map[uint16]*batchPartitionAccumulator)
	}
	pa, ok := mpb.byPartition[partID]
	if !ok {
		pa = getBatchPartitionAccumulator(partID, mpb.limits)
		mpb.byPartition[partID] = pa
	}
	return pa
}

func (mpb *multiPartitionBatchBuilder) forEachPartition(fn func(partID uint16, pa *batchPartitionAccumulator)) {
	if int(mpb.partitions) <= maxDirectPartitionSlots {
		for _, partID := range mpb.activeParts {
			fn(partID, mpb.slots[partID])
		}
		return
	}
	for partID, pa := range mpb.byPartition {
		fn(partID, pa)
	}
}

func (mpb *multiPartitionBatchBuilder) processEvent(
	e *modelpb.APMEvent,
	sk batchServiceKey,
	globalLabelsBytes []byte,
) {
	svcHash := hashBatchServiceKey(&sk, globalLabelsBytes)
	received := e.GetEvent().GetReceived()
	parts := uint64(mpb.partitions)

	switch e.Type() {
	case modelpb.TransactionEventType:
		tx := e.GetTransaction()
		repCount := tx.GetRepresentativeCount()
		if repCount <= 0 {
			partID := uint16(svcHash.Sum64() % parts)
			pa := mpb.getPartition(partID)
			pa.recordEventMeta(1, received)
			if svc, overflowed := pa.getService(sk, globalLabelsBytes); overflowed {
				insertHash(&pa.overflowServicesEstimator, svcHash.Sum64())
			} else {
				svc.setServiceHash(svcHash)
			}
			return
		}

		ev := e.GetEvent()
		duration := time.Duration(ev.GetDuration())
		outcome := ev.GetOutcome()
		bucket, scaledCount, bucketOK := hdrhistogram.DurationBucket(duration, repCount)

		var tk transactionAggregationKey
		setBatchTransactionKey(e, &tk)
		txHash := hashTransactionKeySum64(svcHash, &tk)
		txPart := uint16(txHash % parts)

		stk := serviceTransactionAggregationKey{TransactionType: tx.GetType()}
		svcTxHash := hashServiceTransactionKeySum64(svcHash, stk)
		svcTxPart := uint16(svcTxHash % parts)

		dssList := tx.GetDroppedSpansStats()
		if len(dssList) == 0 {
			if txPart == svcTxPart {
				pa := mpb.getPartition(txPart)
				pa.recordEventMeta(1, received)
				svc, overflowed := pa.getService(sk, globalLabelsBytes)
				if overflowed {
					insertHash(&pa.overflowServicesEstimator, svcHash.Sum64())
					recordOverflowTransaction(&pa.overflowServices.OverflowTransaction, bucket, scaledCount, bucketOK, txHash)
					recordOverflowServiceTransaction(
						&pa.overflowServices.OverflowServiceTransaction,
						bucket, scaledCount, bucketOK, outcome, repCount, svcTxHash,
					)
				} else {
					svc.setServiceHash(svcHash)
					pa.addTransaction(svc, &tk, txHash, true, bucket, scaledCount, bucketOK)
					pa.addServiceTransaction(svc, stk, svcTxHash, true, bucket, scaledCount, bucketOK, outcome, repCount)
				}
				return
			}

			paTx := mpb.getPartition(txPart)
			paTx.recordEventMeta(0.5, received)
			if svc, overflowed := paTx.getService(sk, globalLabelsBytes); overflowed {
				insertHash(&paTx.overflowServicesEstimator, svcHash.Sum64())
				recordOverflowTransaction(&paTx.overflowServices.OverflowTransaction, bucket, scaledCount, bucketOK, txHash)
			} else {
				svc.setServiceHash(svcHash)
				paTx.addTransaction(svc, &tk, txHash, true, bucket, scaledCount, bucketOK)
			}

			paSvcTx := mpb.getPartition(svcTxPart)
			paSvcTx.recordEventMeta(0.5, received)
			if svc, overflowed := paSvcTx.getService(sk, globalLabelsBytes); overflowed {
				insertHash(&paSvcTx.overflowServicesEstimator, svcHash.Sum64())
				recordOverflowServiceTransaction(
					&paSvcTx.overflowServices.OverflowServiceTransaction,
					bucket, scaledCount, bucketOK, outcome, repCount, svcTxHash,
				)
			} else {
				svc.setServiceHash(svcHash)
				paSvcTx.addServiceTransaction(svc, stk, svcTxHash, true, bucket, scaledCount, bucketOK, outcome, repCount)
			}
			return
		}

		// Transaction with dropped span stats: compute partitions for all metrics
		// first so EventsTotal is distributed uniformly across distinct touched partitions.
		var touchedBuf [8]uint16
		touched := append(touchedBuf[:0], txPart)
		if svcTxPart != txPart {
			touched = append(touched, svcTxPart)
		}

		var dssKeysBuf [8]spanAggregationKey
		var dssHashesBuf [8]uint64
		var dssPartsBuf [8]uint16
		var dssKeys []spanAggregationKey
		var dssHashes []uint64
		var dssParts []uint16
		if len(dssList) <= len(dssKeysBuf) {
			dssKeys = dssKeysBuf[:len(dssList)]
			dssHashes = dssHashesBuf[:len(dssList)]
			dssParts = dssPartsBuf[:len(dssList)]
		} else {
			dssKeys = make([]spanAggregationKey, len(dssList))
			dssHashes = make([]uint64, len(dssList))
			dssParts = make([]uint16, len(dssList))
		}

		for i, dss := range dssList {
			setBatchDroppedSpanStatsKey(dss, &dssKeys[i])
			h := hashSpanKeySum64(svcHash, &dssKeys[i])
			pID := uint16(h % parts)
			dssHashes[i] = h
			dssParts[i] = pID
			if !containsUint16(touched, pID) {
				touched = append(touched, pID)
			}
		}

		eventsShare := 1 / float64(len(touched))
		for _, partID := range touched {
			pa := mpb.getPartition(partID)
			pa.recordEventMeta(eventsShare, received)
			if svc, overflowed := pa.getService(sk, globalLabelsBytes); overflowed {
				insertHash(&pa.overflowServicesEstimator, svcHash.Sum64())
			} else {
				svc.setServiceHash(svcHash)
			}
		}

		paTx := mpb.getPartition(txPart)
		if svc, overflowed := paTx.getService(sk, globalLabelsBytes); overflowed {
			recordOverflowTransaction(&paTx.overflowServices.OverflowTransaction, bucket, scaledCount, bucketOK, txHash)
		} else {
			paTx.addTransaction(svc, &tk, txHash, true, bucket, scaledCount, bucketOK)
		}

		paSvcTx := mpb.getPartition(svcTxPart)
		if svc, overflowed := paSvcTx.getService(sk, globalLabelsBytes); overflowed {
			recordOverflowServiceTransaction(
				&paSvcTx.overflowServices.OverflowServiceTransaction,
				bucket, scaledCount, bucketOK, outcome, repCount, svcTxHash,
			)
		} else {
			paSvcTx.addServiceTransaction(svc, stk, svcTxHash, true, bucket, scaledCount, bucketOK, outcome, repCount)
		}

		var dssPerPartCounts map[uint16]int
		if len(dssList) > maxDroppedSpanStatsPerPart {
			dssPerPartCounts = make(map[uint16]int, len(touched))
		}
		for i, dss := range dssList {
			partID := dssParts[i]
			if dssPerPartCounts != nil {
				if dssPerPartCounts[partID] >= maxDroppedSpanStatsPerPart {
					continue
				}
				dssPerPartCounts[partID]++
			}
			pa := mpb.getPartition(partID)
			count, sum := droppedSpanStatsValues(dss, repCount)
			if svc, overflowed := pa.getService(sk, globalLabelsBytes); overflowed {
				recordOverflowSpan(&pa.overflowServices.OverflowSpan, count, sum, dssHashes[i])
			} else {
				pa.addSpan(svc, dssKeys[i], dssHashes[i], true, count, sum)
			}
		}

	case modelpb.SpanEventType:
		target := e.GetService().GetTarget()
		repCount := e.GetSpan().GetRepresentativeCount()
		destSvc := e.GetSpan().GetDestinationService().GetResource()
		if repCount <= 0 || (target == nil && destSvc == "") {
			partID := uint16(svcHash.Sum64() % parts)
			pa := mpb.getPartition(partID)
			pa.recordEventMeta(1, received)
			if svc, overflowed := pa.getService(sk, globalLabelsBytes); overflowed {
				insertHash(&pa.overflowServicesEstimator, svcHash.Sum64())
			} else {
				svc.setServiceHash(svcHash)
			}
			return
		}
		var spk spanAggregationKey
		setBatchSpanKey(e, &spk)
		spanHash := hashSpanKeySum64(svcHash, &spk)
		partID := uint16(spanHash % parts)
		pa := mpb.getPartition(partID)
		pa.recordEventMeta(1, received)
		count, sum := spanMetricValues(e, repCount)
		if svc, overflowed := pa.getService(sk, globalLabelsBytes); overflowed {
			insertHash(&pa.overflowServicesEstimator, svcHash.Sum64())
			recordOverflowSpan(&pa.overflowServices.OverflowSpan, count, sum, spanHash)
		} else {
			svc.setServiceHash(svcHash)
			pa.addSpan(svc, spk, spanHash, true, count, sum)
		}

	default:
		partID := uint16(svcHash.Sum64() % parts)
		pa := mpb.getPartition(partID)
		pa.recordEventMeta(1, received)
		if svc, overflowed := pa.getService(sk, globalLabelsBytes); overflowed {
			insertHash(&pa.overflowServicesEstimator, svcHash.Sum64())
		} else {
			svc.setServiceHash(svcHash)
		}
	}
}

// batchToPreAggregatedRecords converts and pre-aggregates all events in b
// across intervals and partitions directly into marshaled records.
func batchToPreAggregatedRecords(
	id [16]byte,
	b *modelpb.Batch,
	intervals []time.Duration,
	partitions uint16,
	limits Limits,
) ([]preAggregatedRecord, []error) {
	if len(*b) == 0 {
		return nil, nil
	}

	var errs []error
	records := make([]preAggregatedRecord, 0, len(intervals))

	if len(*b) == 1 {
		e := (*b)[0]
		if partitions == 1 {
			firstIvl := intervals[0]
			firstTS := modelpb.ToTime(e.GetTimestamp()).Truncate(firstIvl)
			unpartitionedKey := CombinedMetricsKey{ID: id, Interval: firstIvl}
			err := EventToCombinedMetrics(e, unpartitionedKey, 1, func(
				k CombinedMetricsKey,
				cm *aggregationpb.CombinedMetrics,
			) error {
				data, err := cm.MarshalVT()
				if err != nil {
					return fmt.Errorf("failed to marshal combined metrics: %w", err)
				}
				records = append(records, preAggregatedRecord{
					interval:    firstIvl,
					partitionID: k.PartitionID,
					data:        data,
				})
				for _, ivl := range intervals[1:] {
					cm.ServiceMetrics[0].Key.Timestamp = modelpb.FromTime(firstTS.Truncate(ivl))
					data, err := cm.MarshalVT()
					if err != nil {
						errs = append(errs, fmt.Errorf("failed to aggregate combined metrics: %w",
							fmt.Errorf("failed to marshal combined metrics: %w", err)))
						continue
					}
					records = append(records, preAggregatedRecord{
						interval:    ivl,
						partitionID: k.PartitionID,
						data:        data,
					})
				}
				return nil
			})
			if err != nil {
				errs = append(errs, fmt.Errorf("failed to aggregate combined metrics: %w", err))
			}
			return records, errs
		}

		for _, ivl := range intervals {
			unpartitionedKey := CombinedMetricsKey{ID: id, Interval: ivl}
			err := EventToCombinedMetrics(e, unpartitionedKey, partitions, func(
				k CombinedMetricsKey,
				cm *aggregationpb.CombinedMetrics,
			) error {
				data, err := cm.MarshalVT()
				if err != nil {
					return fmt.Errorf("failed to marshal combined metrics: %w", err)
				}
				records = append(records, preAggregatedRecord{
					interval:    ivl,
					partitionID: k.PartitionID,
					data:        data,
				})
				return nil
			})
			if err != nil {
				errs = append(errs, fmt.Errorf("failed to aggregate combined metrics: %w", err))
			}
		}
		return records, errs
	}

	if partitions == 1 {
		pa := getBatchPartitionAccumulator(0, limits)
		defer pa.release()

		firstIvl := intervals[0]
		firstTS, singleTS, ivlErrs := accumulateBatchSinglePartition(pa, b, firstIvl)
		errs = append(errs, ivlErrs...)
		if pa.eventsTotal > 0 {
			cm := pa.prepareProto()
			data, err := cm.MarshalVT()
			if err != nil {
				errs = append(errs, fmt.Errorf("failed to marshal combined metrics: %w", err))
			} else {
				records = append(records, preAggregatedRecord{
					interval:    firstIvl,
					partitionID: 0,
					data:        data,
				})
			}

			// When every event in the batch falls in the same base-interval bucket
			// and no overflow occurred, every larger interval (which is an exact
			// multiple of intervals[0]) produces the identical CombinedMetrics
			// structure with only ServiceAggregationKey.Timestamp truncated to ivl.
			if len(intervals) > 1 && singleTS && !pa.hasOverflow && len(ivlErrs) == 0 {
				for _, ivl := range intervals[1:] {
					ts := modelpb.FromTime(firstTS.Truncate(ivl))
					for _, ksm := range cm.ServiceMetrics {
						ksm.Key.Timestamp = ts
					}
					data, err := cm.MarshalVT()
					if err != nil {
						errs = append(errs, fmt.Errorf("failed to marshal combined metrics: %w", err))
						continue
					}
					records = append(records, preAggregatedRecord{
						interval:    ivl,
						partitionID: 0,
						data:        data,
					})
				}
				return records, errs
			}
		}

		for _, ivl := range intervals[1:] {
			pa.reset(0, limits)
			_, _, ivlErrs := accumulateBatchSinglePartition(pa, b, ivl)
			errs = append(errs, ivlErrs...)
			if pa.eventsTotal == 0 {
				continue
			}
			data, err := pa.prepareProto().MarshalVT()
			if err != nil {
				errs = append(errs, fmt.Errorf("failed to marshal combined metrics: %w", err))
				continue
			}
			records = append(records, preAggregatedRecord{
				interval:    ivl,
				partitionID: 0,
				data:        data,
			})
		}
		return records, errs
	}

	mpb := getMultiPartitionBatchBuilder(partitions, limits)
	defer mpb.release()

	for i, ivl := range intervals {
		if i > 0 {
			mpb.reset(partitions, limits)
		}
		ivlErrs := accumulateBatchMultiPartition(mpb, b, ivl)
		errs = append(errs, ivlErrs...)
		mpb.forEachPartition(func(partID uint16, pa *batchPartitionAccumulator) {
			data, err := pa.prepareProto().MarshalVT()
			if err != nil {
				errs = append(errs, fmt.Errorf("failed to marshal combined metrics: %w", err))
				return
			}
			records = append(records, preAggregatedRecord{
				interval:    ivl,
				partitionID: partID,
				data:        data,
			})
		})
	}
	return records, errs
}

// batchToCombinedMetrics converts all events in b for a single aggregation
// interval into per-partition CombinedMetrics, enforcing limits identically to
// per-event EventToCombinedMetrics + combinedMetricsMerger.
func batchToCombinedMetrics(
	b *modelpb.Batch,
	ivl time.Duration,
	partitions uint16,
	limits Limits,
) (map[uint16]*aggregationpb.CombinedMetrics, []error) {
	if len(*b) == 0 {
		return nil, nil
	}
	if partitions == 1 {
		pa := getBatchPartitionAccumulator(0, limits)
		defer pa.release()
		_, _, errs := accumulateBatchSinglePartition(pa, b, ivl)
		if pa.eventsTotal == 0 {
			return nil, errs
		}
		return map[uint16]*aggregationpb.CombinedMetrics{
			0: pa.prepareProto().CloneVT(),
		}, errs
	}

	mpb := getMultiPartitionBatchBuilder(partitions, limits)
	defer mpb.release()
	errs := accumulateBatchMultiPartition(mpb, b, ivl)
	out := make(map[uint16]*aggregationpb.CombinedMetrics)
	mpb.forEachPartition(func(partID uint16, pa *batchPartitionAccumulator) {
		out[partID] = pa.prepareProto().CloneVT()
	})
	return out, errs
}

func accumulateBatchSinglePartition(
	pa *batchPartitionAccumulator,
	b *modelpb.Batch,
	ivl time.Duration,
) (firstTS time.Time, singleTS bool, errs []error) {
	singleTS = true
	var (
		hasFirstTS   bool
		firstTruncTS uint64
		lastRawTS    uint64
		lastTruncTS  uint64
		hasLastTS    bool
	)
	for _, e := range *b {
		globalLabelsBytes, err := marshalEventGlobalLabels(e)
		if err != nil {
			errs = append(errs, fmt.Errorf("failed to aggregate combined metrics: %w",
				fmt.Errorf("failed to marshal global labels: %w", err)))
			continue
		}
		rawTS := e.GetTimestamp()
		var truncTS uint64
		if hasLastTS && rawTS == lastRawTS {
			truncTS = lastTruncTS
		} else {
			t := modelpb.ToTime(rawTS).Truncate(ivl)
			truncTS = modelpb.FromTime(t)
			lastRawTS = rawTS
			lastTruncTS = truncTS
			hasLastTS = true
			if !hasFirstTS {
				firstTS = t
				firstTruncTS = truncTS
				hasFirstTS = true
			} else if truncTS != firstTruncTS {
				singleTS = false
			}
		}

		sk := makeBatchServiceKey(e, truncTS, globalLabelsBytes)
		pa.processEvent(e, sk, globalLabelsBytes)
	}
	return firstTS, singleTS, errs
}

func accumulateBatchMultiPartition(
	mpb *multiPartitionBatchBuilder,
	b *modelpb.Batch,
	ivl time.Duration,
) []error {
	var (
		errs        []error
		lastRawTS   uint64
		lastTruncTS uint64
		hasLastTS   bool
	)
	for _, e := range *b {
		globalLabelsBytes, err := marshalEventGlobalLabels(e)
		if err != nil {
			errs = append(errs, fmt.Errorf("failed to aggregate combined metrics: %w",
				fmt.Errorf("failed to marshal global labels: %w", err)))
			continue
		}
		rawTS := e.GetTimestamp()
		var truncTS uint64
		if hasLastTS && rawTS == lastRawTS {
			truncTS = lastTruncTS
		} else {
			truncTS = modelpb.FromTime(modelpb.ToTime(rawTS).Truncate(ivl))
			lastRawTS = rawTS
			lastTruncTS = truncTS
			hasLastTS = true
		}
		sk := makeBatchServiceKey(e, truncTS, globalLabelsBytes)
		mpb.processEvent(e, sk, globalLabelsBytes)
	}
	return errs
}

func makeBatchServiceKey(e *modelpb.APMEvent, truncTS uint64, globalLabelsBytes []byte) batchServiceKey {
	sk := batchServiceKey{
		Timestamp: truncTS,
	}
	if svc := e.GetService(); svc != nil {
		sk.ServiceName = svc.Name
		sk.ServiceEnvironment = svc.Environment
		if lang := svc.Language; lang != nil {
			sk.ServiceLanguageName = lang.Name
		}
	}
	if agent := e.GetAgent(); agent != nil {
		sk.AgentName = agent.Name
	}
	if len(globalLabelsBytes) > 0 {
		sk.GlobalLabelsStr = string(globalLabelsBytes)
	}
	return sk
}

func hashBatchServiceKey(sk *batchServiceKey, globalLabelsBytes []byte) xxhash.Digest {
	pb := aggregationpb.ServiceAggregationKey{
		Timestamp:           sk.Timestamp,
		ServiceName:         sk.ServiceName,
		ServiceEnvironment:  sk.ServiceEnvironment,
		ServiceLanguageName: sk.ServiceLanguageName,
		AgentName:           sk.AgentName,
		GlobalLabelsStr:     globalLabelsBytes,
	}
	return protohash.HashServiceAggregationKey(xxhash.Digest{}, &pb)
}

func hashTransactionKeySum64(svcHash xxhash.Digest, tk *transactionAggregationKey) uint64 {
	var pb aggregationpb.TransactionAggregationKey
	copyTransactionKeyToProto(tk, &pb)
	h := protohash.HashTransactionAggregationKey(svcHash, &pb)
	return h.Sum64()
}

func hashServiceTransactionKeySum64(svcHash xxhash.Digest, stk serviceTransactionAggregationKey) uint64 {
	pb := aggregationpb.ServiceTransactionAggregationKey{
		TransactionType: stk.TransactionType,
	}
	h := protohash.HashServiceTransactionAggregationKey(svcHash, &pb)
	return h.Sum64()
}

func hashSpanKeySum64(svcHash xxhash.Digest, spk *spanAggregationKey) uint64 {
	pb := aggregationpb.SpanAggregationKey{
		SpanName:   spk.SpanName,
		Outcome:    spk.Outcome,
		TargetType: spk.TargetType,
		TargetName: spk.TargetName,
		Resource:   spk.Resource,
	}
	h := protohash.HashSpanAggregationKey(svcHash, &pb)
	return h.Sum64()
}

func fnvMixString(h uint64, s string) uint64 {
	const prime64 = 1099511628211
	for i := 0; i < len(s); i++ {
		h ^= uint64(s[i])
		h *= prime64
	}
	h ^= 0xff
	h *= prime64
	return h
}

func hashTransactionKeyFast(tk *transactionAggregationKey) uint64 {
	const offset64 = 14695981039346656037
	const prime64 = 1099511628211
	h := uint64(offset64)
	if tk.TraceRoot {
		h ^= 1
		h *= prime64
	}
	h = fnvMixString(h, tk.TransactionName)
	h = fnvMixString(h, tk.TransactionType)
	h = fnvMixString(h, tk.EventOutcome)
	if tk.TransactionResult != "" {
		h = fnvMixString(h, tk.TransactionResult)
	}
	if tk.ServiceVersion != "" {
		h = fnvMixString(h, tk.ServiceVersion)
	}
	if tk.ServiceNodeName != "" {
		h = fnvMixString(h, tk.ServiceNodeName)
	}
	if tk.HostName != "" {
		h = fnvMixString(h, tk.HostName)
	}
	if tk.ContainerID != "" {
		h = fnvMixString(h, tk.ContainerID)
	}
	if tk.KubernetesPodName != "" {
		h = fnvMixString(h, tk.KubernetesPodName)
	}
	return h
}

func hashProtoTransactionKeyFast(pb *aggregationpb.TransactionAggregationKey) uint64 {
	const offset64 = 14695981039346656037
	const prime64 = 1099511628211
	h := uint64(offset64)
	if pb.TraceRoot {
		h ^= 1
		h *= prime64
	}
	h = fnvMixString(h, pb.TransactionName)
	h = fnvMixString(h, pb.TransactionType)
	h = fnvMixString(h, pb.EventOutcome)
	if pb.TransactionResult != "" {
		h = fnvMixString(h, pb.TransactionResult)
	}
	if pb.ServiceVersion != "" {
		h = fnvMixString(h, pb.ServiceVersion)
	}
	if pb.ServiceNodeName != "" {
		h = fnvMixString(h, pb.ServiceNodeName)
	}
	if pb.HostName != "" {
		h = fnvMixString(h, pb.HostName)
	}
	if pb.ContainerId != "" {
		h = fnvMixString(h, pb.ContainerId)
	}
	if pb.KubernetesPodName != "" {
		h = fnvMixString(h, pb.KubernetesPodName)
	}
	return h
}

func txnKeyEqualsProto(tk *transactionAggregationKey, pb *aggregationpb.TransactionAggregationKey) bool {
	return pb.TransactionName == tk.TransactionName &&
		pb.TransactionType == tk.TransactionType &&
		pb.EventOutcome == tk.EventOutcome &&
		pb.TransactionResult == tk.TransactionResult &&
		pb.TraceRoot == tk.TraceRoot &&
		pb.ServiceVersion == tk.ServiceVersion &&
		pb.ServiceNodeName == tk.ServiceNodeName &&
		pb.HostName == tk.HostName &&
		pb.HostHostname == tk.HostHostname &&
		pb.ContainerId == tk.ContainerID &&
		pb.KubernetesPodName == tk.KubernetesPodName &&
		pb.ServiceRuntimeName == tk.ServiceRuntimeName &&
		pb.ServiceRuntimeVersion == tk.ServiceRuntimeVersion &&
		pb.ServiceLanguageVersion == tk.ServiceLanguageVersion &&
		pb.HostOsPlatform == tk.HostOSPlatform &&
		pb.FaasColdstart == uint32(tk.FAASColdstart) &&
		pb.FaasId == tk.FAASID &&
		pb.FaasName == tk.FAASName &&
		pb.FaasVersion == tk.FAASVersion &&
		pb.FaasTriggerType == tk.FAASTriggerType &&
		pb.CloudProvider == tk.CloudProvider &&
		pb.CloudRegion == tk.CloudRegion &&
		pb.CloudAvailabilityZone == tk.CloudAvailabilityZone &&
		pb.CloudServiceName == tk.CloudServiceName &&
		pb.CloudAccountId == tk.CloudAccountID &&
		pb.CloudAccountName == tk.CloudAccountName &&
		pb.CloudMachineType == tk.CloudMachineType &&
		pb.CloudProjectId == tk.CloudProjectID &&
		pb.CloudProjectName == tk.CloudProjectName
}

func setBatchTransactionKey(e *modelpb.APMEvent, key *transactionAggregationKey) {
	key.TraceRoot = e.GetParentId() == ""
	if c := e.GetContainer(); c != nil {
		key.ContainerID = c.Id
	}
	if k := e.GetKubernetes(); k != nil {
		key.KubernetesPodName = k.PodName
	}
	if s := e.GetService(); s != nil {
		key.ServiceVersion = s.Version
		if n := s.Node; n != nil {
			key.ServiceNodeName = n.Name
		}
		if r := s.Runtime; r != nil {
			key.ServiceRuntimeName = r.Name
			key.ServiceRuntimeVersion = r.Version
		}
		if l := s.Language; l != nil {
			key.ServiceLanguageVersion = l.Version
		}
	}
	if h := e.GetHost(); h != nil {
		key.HostHostname = h.Hostname
		key.HostName = h.Name
		if os := h.Os; os != nil {
			key.HostOSPlatform = os.Platform
		}
	}
	if ev := e.GetEvent(); ev != nil {
		key.EventOutcome = ev.Outcome
	}
	if tx := e.GetTransaction(); tx != nil {
		key.TransactionName = tx.Name
		key.TransactionType = tx.Type
		key.TransactionResult = tx.Result
	}
	if faas := e.GetFaas(); faas != nil {
		key.FAASColdstart.ParseBoolPtr(faas.ColdStart)
		key.FAASID = faas.Id
		key.FAASName = faas.Name
		key.FAASVersion = faas.Version
		key.FAASTriggerType = faas.TriggerType
	}
	if cloud := e.GetCloud(); cloud != nil {
		key.CloudProvider = cloud.Provider
		key.CloudRegion = cloud.Region
		key.CloudAvailabilityZone = cloud.AvailabilityZone
		key.CloudServiceName = cloud.ServiceName
		key.CloudAccountID = cloud.AccountId
		key.CloudAccountName = cloud.AccountName
		key.CloudMachineType = cloud.MachineType
		key.CloudProjectID = cloud.ProjectId
		key.CloudProjectName = cloud.ProjectName
	}
}

func copyTransactionKeyToProto(k *transactionAggregationKey, pb *aggregationpb.TransactionAggregationKey) {
	pb.TraceRoot = k.TraceRoot
	pb.ContainerId = k.ContainerID
	pb.KubernetesPodName = k.KubernetesPodName
	pb.ServiceVersion = k.ServiceVersion
	pb.ServiceNodeName = k.ServiceNodeName
	pb.ServiceRuntimeName = k.ServiceRuntimeName
	pb.ServiceRuntimeVersion = k.ServiceRuntimeVersion
	pb.ServiceLanguageVersion = k.ServiceLanguageVersion
	pb.HostHostname = k.HostHostname
	pb.HostName = k.HostName
	pb.HostOsPlatform = k.HostOSPlatform
	pb.EventOutcome = k.EventOutcome
	pb.TransactionName = k.TransactionName
	pb.TransactionType = k.TransactionType
	pb.TransactionResult = k.TransactionResult
	pb.FaasColdstart = uint32(k.FAASColdstart)
	pb.FaasId = k.FAASID
	pb.FaasName = k.FAASName
	pb.FaasVersion = k.FAASVersion
	pb.FaasTriggerType = k.FAASTriggerType
	pb.CloudProvider = k.CloudProvider
	pb.CloudRegion = k.CloudRegion
	pb.CloudAvailabilityZone = k.CloudAvailabilityZone
	pb.CloudServiceName = k.CloudServiceName
	pb.CloudAccountId = k.CloudAccountID
	pb.CloudAccountName = k.CloudAccountName
	pb.CloudMachineType = k.CloudMachineType
	pb.CloudProjectId = k.CloudProjectID
	pb.CloudProjectName = k.CloudProjectName
}

func setBatchSpanKey(e *modelpb.APMEvent, key *spanAggregationKey) {
	if target := e.GetService().GetTarget(); target != nil {
		key.TargetType = target.Type
		key.TargetName = target.Name
	}
	if span := e.GetSpan(); span != nil {
		key.SpanName = span.Name
		if destSvc := span.DestinationService; destSvc != nil {
			key.Resource = destSvc.Resource
		}
	}
	if ev := e.GetEvent(); ev != nil {
		key.Outcome = ev.Outcome
	}
}

func setBatchDroppedSpanStatsKey(dss *modelpb.DroppedSpanStats, key *spanAggregationKey) {
	key.Outcome = dss.GetOutcome()
	key.TargetType = dss.GetServiceTargetType()
	key.TargetName = dss.GetServiceTargetName()
	key.Resource = dss.GetDestinationServiceResource()
}

func spanMetricValues(e *modelpb.APMEvent, repCount float64) (count, sum float64) {
	var rawCount uint32 = 1
	duration := time.Duration(e.GetEvent().GetDuration())
	if composite := e.GetSpan().GetComposite(); composite != nil {
		rawCount = composite.GetCount()
		duration = time.Duration(composite.GetSum() * float64(time.Millisecond))
	}
	return float64(rawCount) * repCount, float64(duration) * repCount
}

func droppedSpanStatsValues(dss *modelpb.DroppedSpanStats, repCount float64) (count, sum float64) {
	dur := dss.GetDuration()
	return float64(dur.GetCount()) * repCount, float64(dur.GetSum()) * repCount
}

func addOutcomeCount(m *aggregationpb.ServiceTransactionMetrics, outcome string, count float64) {
	switch outcome {
	case "failure":
		m.FailureCount += count
	case "success":
		m.SuccessCount += count
	}
}

func initHistogramProto(h *aggregationpb.HDRHistogram, bucket int32, scaledCount int64, ok bool) {
	h.LowestTrackableValue = hdrhistogram.LowestTrackableValue
	h.HighestTrackableValue = hdrhistogram.HighestTrackableValue
	h.SignificantFigures = hdrhistogram.SignificantFigures
	h.Buckets = h.Buckets[:0]
	h.Counts = h.Counts[:0]
	if ok {
		h.Buckets = append(h.Buckets, bucket)
		h.Counts = append(h.Counts, scaledCount)
	}
}

func recordHistogramBucket(h *aggregationpb.HDRHistogram, bucket int32, scaledCount int64, ok bool) {
	if !ok {
		return
	}
	n := len(h.Buckets)
	if n == 0 {
		h.Buckets = append(h.Buckets, bucket)
		h.Counts = append(h.Counts, scaledCount)
		return
	}
	if n == 1 {
		b0 := h.Buckets[0]
		if b0 == bucket {
			h.Counts[0] += scaledCount
			return
		}
		if b0 < bucket {
			h.Buckets = append(h.Buckets, bucket)
			h.Counts = append(h.Counts, scaledCount)
			return
		}
		h.Buckets = append(h.Buckets, b0)
		h.Buckets[0] = bucket
		h.Counts = append(h.Counts, h.Counts[0])
		h.Counts[0] = scaledCount
		return
	}
	lo, hi := 0, n
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if h.Buckets[mid] < bucket {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	if lo < n && h.Buckets[lo] == bucket {
		h.Counts[lo] += scaledCount
		return
	}
	h.Buckets = append(h.Buckets, 0)
	copy(h.Buckets[lo+1:], h.Buckets[lo:])
	h.Buckets[lo] = bucket
	h.Counts = append(h.Counts, 0)
	copy(h.Counts[lo+1:], h.Counts[lo:])
	h.Counts[lo] = scaledCount
}

func recordOverflowTransaction(
	o *overflowTransaction,
	bucket int32,
	scaledCount int64,
	bucketOK bool,
	hash uint64,
) {
	if o.Metrics == nil {
		o.Metrics = &aggregationpb.TransactionMetrics{
			Histogram: &aggregationpb.HDRHistogram{},
		}
	} else if o.Metrics.Histogram == nil {
		o.Metrics.Histogram = &aggregationpb.HDRHistogram{}
	}
	recordHistogramBucket(o.Metrics.Histogram, bucket, scaledCount, bucketOK)
	insertHash(&o.Estimator, hash)
}

func recordOverflowServiceTransaction(
	o *overflowServiceTransaction,
	bucket int32,
	scaledCount int64,
	bucketOK bool,
	outcome string,
	repCount float64,
	hash uint64,
) {
	if o.Metrics == nil {
		o.Metrics = &aggregationpb.ServiceTransactionMetrics{
			Histogram: &aggregationpb.HDRHistogram{},
		}
	} else if o.Metrics.Histogram == nil {
		o.Metrics.Histogram = &aggregationpb.HDRHistogram{}
	}
	recordHistogramBucket(o.Metrics.Histogram, bucket, scaledCount, bucketOK)
	addOutcomeCount(o.Metrics, outcome, repCount)
	insertHash(&o.Estimator, hash)
}

func recordOverflowSpan(o *overflowSpan, count, sum float64, hash uint64) {
	if o.Metrics == nil {
		o.Metrics = &aggregationpb.SpanMetrics{}
	}
	o.Metrics.Count += count
	o.Metrics.Sum += sum
	insertHash(&o.Estimator, hash)
}

func (o *overflow) setProto(pb *aggregationpb.Overflow) *aggregationpb.Overflow {
	*pb = aggregationpb.Overflow{}
	if !o.OverflowTransaction.Empty() {
		pb.OverflowTransactions = o.OverflowTransaction.Metrics
		pb.OverflowTransactionsEstimator = hllBytes(o.OverflowTransaction.Estimator)
	}
	if !o.OverflowServiceTransaction.Empty() {
		pb.OverflowServiceTransactions = o.OverflowServiceTransaction.Metrics
		pb.OverflowServiceTransactionsEstimator = hllBytes(o.OverflowServiceTransaction.Estimator)
	}
	if !o.OverflowSpan.Empty() {
		pb.OverflowSpans = o.OverflowSpan.Metrics
		pb.OverflowSpansEstimator = hllBytes(o.OverflowSpan.Estimator)
	}
	return pb
}

func containsUint16(s []uint16, v uint16) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}
