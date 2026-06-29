package main

import "sort"

// Summary holds the statistical summary of a set of samples. Units are
// whatever the caller passed in (ms by convention).
type Summary struct {
	Count            int
	Min, Max, Mean   float64
	P50, P95, P99    float64
}

// computeStats computes nearest-rank percentiles. Empty input returns a zero Summary.
func computeStats(samples []float64) Summary {
	if len(samples) == 0 {
		return Summary{}
	}
	sorted := make([]float64, len(samples))
	copy(sorted, samples)
	sort.Float64s(sorted)

	var sum float64
	for _, v := range sorted {
		sum += v
	}
	return Summary{
		Count: len(samples),
		Min:   sorted[0],
		Max:   sorted[len(sorted)-1],
		Mean:  sum / float64(len(samples)),
		P50:   percentile(sorted, 0.50),
		P95:   percentile(sorted, 0.95),
		P99:   percentile(sorted, 0.99),
	}
}

// percentile requires sorted to be ascending and non-empty.
func percentile(sorted []float64, p float64) float64 {
	idx := int(float64(len(sorted)-1) * p)
	return sorted[idx]
}
