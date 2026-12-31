package main

import (
	"context"

	"github.com/bharathvbcr/gusset/internal/loadharness"
)

// ArrivalSchedule selects how open-loop arrivals are spaced in time.
type ArrivalSchedule = loadharness.ArrivalSchedule

const (
	ScheduleConstant = loadharness.ScheduleConstant
	ScheduleBurst    = loadharness.ScheduleBurst
)

// PacerConfig controls open-loop or closed-loop request generation.
type PacerConfig = loadharness.PacerConfig

// RequestOutcome classifies one completed request for telemetry accounting.
type RequestOutcome = loadharness.RequestOutcome

// WorkFunc executes one unit of workload for worker workerID and sequence seq.
type WorkFunc = loadharness.WorkFunc

// PacerHooks receives live events from the pacer so telemetry can update
// histograms, counters, and queue-depth gauges without retaining raw samples.
type PacerHooks = loadharness.PacerHooks

// RunPacer executes work according to cfg via the shared internal/loadharness
// pacer.
func RunPacer(ctx context.Context, cfg PacerConfig, work WorkFunc, hooks PacerHooks) {
	loadharness.RunPacer(ctx, cfg, work, hooks)
}
