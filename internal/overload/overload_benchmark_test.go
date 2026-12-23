package overload

import (
	"fmt"
	"testing"
	"time"
)

// This file holds the P3-008 round-2 regression-guard benchmarks for
// BucketManager.Allow at the accepted capacity ceiling (ADR-0048): the
// amortized idle-reap design targets ~10k tracked subjects at <400ns/call.
// These benchmarks guard against regression toward the round-1 O(n)-per-call
// defect (600-1000× slowdown at 10k subjects) that the 256-call amortization
// fixed.
//
// Run all overload benchmarks:
//
//	go test ./internal/overload/ -run XXX -bench BucketManager -benchtime 1000x

// prepopulateSubjects fills a BucketManager with n distinct subject buckets,
// simulating the steady state where n subjects are being tracked. Each
// subject gets a unique key so the map reaches the target size.
func prepopulateSubjects(m *BucketManager, n int) {
	for i := 0; i < n; i++ {
		m.Allow(fmt.Sprintf("subject-%d", i))
	}
}

// BenchmarkBucketManagerAllow_1kSubjects measures Allow at 1,000 tracked
// subjects — well within the design target. The amortized reap scan runs
// once per 256 calls over a 1,000-entry map.
func BenchmarkBucketManagerAllow_1kSubjects(b *testing.B) {
	m := NewBucketManager(1000, 2000, 10*time.Minute, nil)
	prepopulateSubjects(m, 1000)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		m.Allow(fmt.Sprintf("subject-%d", i%1000))
	}
}

// BenchmarkBucketManagerAllow_10kSubjects measures Allow at 10,000 tracked
// subjects — the upper bound of the accepted capacity ceiling (ADR-0048:
// <400ns/call at this scale). The amortized reap scan runs once per 256
// calls over a 10,000-entry map, giving an amortized cost of O(10000/256)
// per call.
func BenchmarkBucketManagerAllow_10kSubjects(b *testing.B) {
	m := NewBucketManager(1000, 2000, 10*time.Minute, nil)
	prepopulateSubjects(m, 10000)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		m.Allow(fmt.Sprintf("subject-%d", i%10000))
	}
}

// BenchmarkBucketManagerAllow_SmallMap measures Allow at 32 tracked subjects
// — below the bucketManagerReapMinEntries threshold (64), so no reap scan
// ever runs. This is the pure O(1) common case for a small stable subject
// set, included as a baseline for comparison against the larger maps.
func BenchmarkBucketManagerAllow_SmallMap(b *testing.B) {
	m := NewBucketManager(1000, 2000, 10*time.Minute, nil)
	prepopulateSubjects(m, 32)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		m.Allow(fmt.Sprintf("subject-%d", i%32))
	}
}

// BenchmarkBucketManagerAllow_NoReap measures Allow with reaping disabled
// (idleTimeout = 0), isolating the cost of the map lookup + token bucket
// from the amortized reap scan. Included to quantify the reap scan's
// contribution at each scale.
func BenchmarkBucketManagerAllow_NoReap_10kSubjects(b *testing.B) {
	m := NewBucketManager(1000, 2000, 0, nil)
	prepopulateSubjects(m, 10000)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		m.Allow(fmt.Sprintf("subject-%d", i%10000))
	}
}
