package main

import "github.com/bharathvbcr/gusset/internal/loadharness"

// Histogram records non-negative nanosecond latency samples in fixed memory.
type Histogram = loadharness.Histogram

// NewHistogram returns an empty fixed-memory Histogram.
func NewHistogram() *Histogram {
	return loadharness.NewHistogram()
}
