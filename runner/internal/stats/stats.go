// Package stats computes latency summaries and histograms.
package stats

import (
	"math"
	"slices"
)

// Latency summary in milliseconds.
type Latency struct {
	Min  float64 `json:"min"`
	Mean float64 `json:"mean"`
	P50  float64 `json:"p50"`
	P90  float64 `json:"p90"`
	P95  float64 `json:"p95"`
	P99  float64 `json:"p99"`
	P999 float64 `json:"p999"`
	Max  float64 `json:"max"`
}

// Bucket is one histogram bar: Count samples with latency ≤ LeMs (and > previous LeMs).
// LeMs = -1 means +Inf.
type Bucket struct {
	LeMs  float64 `json:"le_ms"`
	Count int     `json:"count"`
}

var bucketBoundsUs = []uint32{
	50, 100, 200, 300, 500, 750, 1000, 1500, 2000, 3000, 5000, 7500, 10000,
	20000, 50000, 100000, 200000, 500000, 1000000, 2000000, 5000000,
}

// Summarize sorts lat (microseconds) in place and returns the summary and histogram.
func Summarize(lat []uint32) (Latency, []Bucket) {
	if len(lat) == 0 {
		return Latency{}, nil
	}
	slices.Sort(lat)
	var sum float64
	for _, v := range lat {
		sum += float64(v)
	}
	ms := func(us uint32) float64 { return float64(us) / 1000 }
	l := Latency{
		Min:  ms(lat[0]),
		Mean: round3(sum / float64(len(lat)) / 1000),
		P50:  ms(Percentile(lat, 50)),
		P90:  ms(Percentile(lat, 90)),
		P95:  ms(Percentile(lat, 95)),
		P99:  ms(Percentile(lat, 99)),
		P999: ms(Percentile(lat, 99.9)),
		Max:  ms(lat[len(lat)-1]),
	}
	hist := make([]Bucket, 0, len(bucketBoundsUs)+1)
	i := 0
	for _, b := range bucketBoundsUs {
		n := 0
		for i < len(lat) && lat[i] <= b {
			i++
			n++
		}
		hist = append(hist, Bucket{LeMs: float64(b) / 1000, Count: n})
	}
	hist = append(hist, Bucket{LeMs: -1, Count: len(lat) - i})
	return l, hist
}

// Percentile of a sorted slice (nearest-rank).
func Percentile(sorted []uint32, p float64) uint32 {
	if len(sorted) == 0 {
		return 0
	}
	rank := int(math.Ceil(p / 100 * float64(len(sorted))))
	if rank < 1 {
		rank = 1
	}
	if rank > len(sorted) {
		rank = len(sorted)
	}
	return sorted[rank-1]
}

func round3(f float64) float64 { return math.Round(f*1000) / 1000 }

// Round rounds to n decimals.
func Round(f float64, n int) float64 {
	p := math.Pow(10, float64(n))
	return math.Round(f*p) / p
}
