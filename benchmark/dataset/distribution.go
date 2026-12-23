package dataset

import (
	"encoding/binary"
	"sort"
)

// LengthBucket is one normative ADR-0015 digest bucket. OffsetBytes contains
// the inclusive zero-based digest byte positions for the big-endian uint16.
// JSON field names mirror docs/contract/benchmark-profile-v1.json exactly.
type LengthBucket struct {
	DigestBucketMin int    `json:"digestBucketMin"`
	DigestBucketMax int    `json:"digestBucketMax"`
	SharePercent    int    `json:"sharePercent"`
	LengthMin       int    `json:"lengthMin"`
	LengthMax       int    `json:"lengthMax"`
	OffsetBytes     [2]int `json:"offsetBytes"`
	Modulus         int    `json:"modulus"`
}

// ValueLengthDistribution returns the five normative value-byte-length
// buckets. The returned slice is independent of generator storage.
func ValueLengthDistribution() []LengthBucket {
	return []LengthBucket{
		{DigestBucketMin: 0, DigestBucketMax: 59, SharePercent: 60, LengthMin: 32, LengthMax: 63, OffsetBytes: [2]int{1, 2}, Modulus: 32},
		{DigestBucketMin: 60, DigestBucketMax: 84, SharePercent: 25, LengthMin: 64, LengthMax: 127, OffsetBytes: [2]int{1, 2}, Modulus: 64},
		{DigestBucketMin: 85, DigestBucketMax: 94, SharePercent: 10, LengthMin: 128, LengthMax: 255, OffsetBytes: [2]int{1, 2}, Modulus: 128},
		{DigestBucketMin: 95, DigestBucketMax: 98, SharePercent: 4, LengthMin: 256, LengthMax: 511, OffsetBytes: [2]int{1, 2}, Modulus: 256},
		{DigestBucketMin: 99, DigestBucketMax: 99, SharePercent: 1, LengthMin: 512, LengthMax: 1023, OffsetBytes: [2]int{1, 2}, Modulus: 512},
	}
}

// KeyLengthDistribution returns the four normative logical-key-length buckets.
// The returned slice is independent of generator storage.
func KeyLengthDistribution() []LengthBucket {
	return []LengthBucket{
		{DigestBucketMin: 0, DigestBucketMax: 69, SharePercent: 70, LengthMin: 8, LengthMax: 15, OffsetBytes: [2]int{5, 6}, Modulus: 8},
		{DigestBucketMin: 70, DigestBucketMax: 89, SharePercent: 20, LengthMin: 16, LengthMax: 31, OffsetBytes: [2]int{5, 6}, Modulus: 16},
		{DigestBucketMin: 90, DigestBucketMax: 97, SharePercent: 8, LengthMin: 32, LengthMax: 63, OffsetBytes: [2]int{5, 6}, Modulus: 32},
		{DigestBucketMin: 98, DigestBucketMax: 99, SharePercent: 2, LengthMin: 64, LengthMax: 96, OffsetBytes: [2]int{5, 6}, Modulus: 33},
	}
}

func selectLength(digest []byte, buckets []LengthBucket, bucketByte int) int {
	choice := int(digest[bucketByte] % 100)
	for _, bucket := range buckets {
		if choice < bucket.DigestBucketMin || choice > bucket.DigestBucketMax {
			continue
		}
		start, end := bucket.OffsetBytes[0], bucket.OffsetBytes[1]
		offset := binary.BigEndian.Uint16(digest[start : end+1])
		return bucket.LengthMin + int(offset)%bucket.Modulus
	}
	panic("dataset: digest does not match a normative length bucket")
}

// HistogramBucket is one observed exact-length bucket. Normative target ranges
// and shares are published separately as LengthBucket descriptors.
type HistogramBucket struct {
	Length           int     `json:"length"`
	Count            int64   `json:"count"`
	ObservedFraction float64 `json:"observed_fraction"`
}

// Histogram contains observed exact-length counts and summary statistics.
// P50, P95, and P99 use nearest-rank rank ceil(p*N) over sorted observations.
// All numeric summaries are zero when Count is zero.
type Histogram struct {
	Unit             string            `json:"unit"`
	Count            int64             `json:"count"`
	Min              int               `json:"min"`
	Max              int               `json:"max"`
	Mean             float64           `json:"mean"`
	PercentileMethod string            `json:"percentile_method"`
	P50              int               `json:"p50"`
	P95              int               `json:"p95"`
	P99              int               `json:"p99"`
	Buckets          []HistogramBucket `json:"buckets"`
}

// NearestRankMethod is the published percentile method for Histogram.
const NearestRankMethod = "nearest-rank"

type histogramAccumulator struct {
	unit   string
	counts map[int]int64
	count  int64
	min    int
	max    int
	mean   float64
}

func newHistogramAccumulator(unit string) *histogramAccumulator {
	return &histogramAccumulator{unit: unit, counts: make(map[int]int64)}
}

func (h *histogramAccumulator) add(length int) {
	if h.count == 0 || length < h.min {
		h.min = length
	}
	if h.count == 0 || length > h.max {
		h.max = length
	}
	h.counts[length]++
	h.count++
	// Welford's update avoids a dataset-sized sum-of-squares intermediate.
	delta := float64(length) - h.mean
	h.mean += delta / float64(h.count)
}

func (h *histogramAccumulator) finish() Histogram {
	lengths := make([]int, 0, len(h.counts))
	for length := range h.counts {
		lengths = append(lengths, length)
	}
	sort.Ints(lengths)

	result := Histogram{
		Unit: h.unit, Count: h.count, Min: h.min, Max: h.max, Mean: h.mean,
		PercentileMethod: NearestRankMethod,
		Buckets:          make([]HistogramBucket, 0, len(lengths)),
	}
	for _, length := range lengths {
		count := h.counts[length]
		bucket := HistogramBucket{Length: length, Count: count}
		if h.count > 0 {
			bucket.ObservedFraction = float64(count) / float64(h.count)
		}
		result.Buckets = append(result.Buckets, bucket)
	}
	if h.count == 0 {
		return result
	}

	ranks := [3]int64{
		nearestRank(h.count, 50),
		nearestRank(h.count, 95),
		nearestRank(h.count, 99),
	}
	percentiles := [3]int{}
	var cumulative int64
	for _, bucket := range result.Buckets {
		cumulative += bucket.Count
		for i, rank := range ranks {
			if rank != 0 && cumulative >= rank {
				percentiles[i] = bucket.Length
				ranks[i] = 0
			}
		}
	}
	result.P50, result.P95, result.P99 = percentiles[0], percentiles[1], percentiles[2]
	return result
}

// nearestRank returns ceil(count*percentile/100) without floating-point
// rounding or an overflowing count*percentile intermediate.
func nearestRank(count int64, percentile int64) int64 {
	if count <= 0 || percentile <= 0 {
		return 0
	}
	whole := (count / 100) * percentile
	remainder := (count % 100) * percentile
	return whole + (remainder+99)/100
}
