package adversarial_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/gusset"
	"github.com/bharathvbcr/gusset/internal/loadharness"
)

// BenchmarkAdversarialDeadlineStorm drives open-loop arrivals with staggered
// deadlines against cooperative mode 5 (checks ctx.check() every 10 ms) and
// non-cooperative mode 9 (sleeps without checking ctx.check()).
// Reports engine-cancel/op, caller-timeout/op, cpu-ns/op, and per-request tail
// latency measured from scheduledAt.
func BenchmarkAdversarialDeadlineStorm(b *testing.B) {
	ps := min(poolSize(), 8)
	conc := max(ps*4, 16)

	// Cooperative mode 5: 20 iterations * 10ms = 200ms full run, well past the
	// staggered 15ms..45ms deadlines. Submit receives the staggered deadline and
	// Wait uses context.Background(), so admitted jobs cancel inside Rust
	// (engine-cancel/op) while queued jobs that expire before admission time out
	// on the caller side (caller-timeout/op).
	b.Run("CooperativeMode5", func(b *testing.B) {
		h, err := gusset.Open(gusset.WithPoolSize(ps), gusset.WithDiagnosticEngine())
		if err != nil {
			b.Fatalf("Open failed: %v", err)
		}
		defer h.Close()

		payload := []byte{5, 20}
		var engineCancels atomic.Int64
		var callerTimeouts atomic.Int64
		var completedCalls atomic.Int64
		var inflight atomic.Int64
		var peakDepth atomic.Int64
		hist := loadharness.NewHistogram()
		var histMu sync.Mutex

		pacerCfg := loadharness.PacerConfig{
			Mode:        "open",
			Schedule:    loadharness.ScheduleConstant,
			RateRPS:     float64(conc) * 20,
			MaxInflight: conc,
			MaxRequests: uint64(b.N) * uint64(conc),
		}

		b.ReportAllocs()
		b.ResetTimer()
		cpuStart := loadharness.CPUTimeNS()
		loadharness.RunPacer(context.Background(), pacerCfg, func(workCtx context.Context, _ int, seq uint64, _ time.Time) loadharness.RequestOutcome {
			completedCalls.Add(1)
			timeout := time.Duration(15+(seq%7)*5) * time.Millisecond
			ctx, cancel := context.WithTimeout(workCtx, timeout)
			ticket, err := h.Submit(ctx, payload)
			cancel()
			if err != nil {
				if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
					callerTimeouts.Add(1)
					return loadharness.RequestOutcome{DeadlineExceeded: true}
				}
				b.Errorf("Submit unexpected error: %v", err)
				return loadharness.RequestOutcome{UnexpectedError: true}
			}
			_, err = h.Wait(context.Background(), ticket)
			if err == nil {
				return loadharness.RequestOutcome{Succeeded: true}
			}
			if _, ok := errors.AsType[*gusset.Error](err); ok && (errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)) {
				engineCancels.Add(1)
				return loadharness.RequestOutcome{Canceled: true}
			}
			if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
				callerTimeouts.Add(1)
				return loadharness.RequestOutcome{DeadlineExceeded: true}
			}
			b.Errorf("Wait unexpected error: %v", err)
			return loadharness.RequestOutcome{UnexpectedError: true}
		}, loadharness.PacerHooks{
			OnOutcome: func(out loadharness.RequestOutcome) {
				recordOutcomeLatency(&histMu, hist, out, false)
			},
			Inflight:  &inflight,
			PeakDepth: &peakDepth,
		})
		b.StopTimer()

		totalCalls := float64(max(completedCalls.Load(), 1))
		reportHistogramPercentiles(b, hist)
		reportCPUTime(b, cpuStart)
		b.ReportMetric(float64(engineCancels.Load())/totalCalls, "engine-cancel/op")
		b.ReportMetric(float64(callerTimeouts.Load())/totalCalls, "caller-timeout/op")
	})

	// Non-cooperative mode 9: 4 * 10ms = 40ms sleep with no ctx.check(). Callers
	// pass staggered 10ms..25ms deadlines to h.Call, exercising Go-side timeout,
	// cancellation signaling, and abandoned-ticket reclamation under contention.
	b.Run("NonCooperativeMode9", func(b *testing.B) {
		h, err := gusset.Open(gusset.WithPoolSize(ps), gusset.WithDiagnosticEngine())
		if err != nil {
			b.Fatalf("Open failed: %v", err)
		}
		defer h.Close()

		payload := []byte{9, 4}
		var engineCancels atomic.Int64
		var callerTimeouts atomic.Int64
		var completedCalls atomic.Int64
		var inflight atomic.Int64
		var peakDepth atomic.Int64
		hist := loadharness.NewHistogram()
		var histMu sync.Mutex

		pacerCfg := loadharness.PacerConfig{
			Mode:        "open",
			Schedule:    loadharness.ScheduleConstant,
			RateRPS:     float64(conc) * 25,
			MaxInflight: conc,
			MaxRequests: uint64(b.N) * uint64(conc),
		}

		b.ReportAllocs()
		b.ResetTimer()
		cpuStart := loadharness.CPUTimeNS()
		loadharness.RunPacer(context.Background(), pacerCfg, func(workCtx context.Context, _ int, seq uint64, _ time.Time) loadharness.RequestOutcome {
			completedCalls.Add(1)
			timeout := time.Duration(10+(seq%4)*5) * time.Millisecond
			ctx, cancel := context.WithTimeout(workCtx, timeout)
			defer cancel()
			_, err := h.Call(ctx, payload)
			if err == nil {
				return loadharness.RequestOutcome{Succeeded: true}
			}
			if _, ok := errors.AsType[*gusset.Error](err); ok && (errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)) {
				engineCancels.Add(1)
				return loadharness.RequestOutcome{Canceled: true}
			}
			if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
				callerTimeouts.Add(1)
				return loadharness.RequestOutcome{DeadlineExceeded: true}
			}
			b.Errorf("Call unexpected error: %v", err)
			return loadharness.RequestOutcome{UnexpectedError: true}
		}, loadharness.PacerHooks{
			OnOutcome: func(out loadharness.RequestOutcome) {
				recordOutcomeLatency(&histMu, hist, out, false)
			},
			Inflight:  &inflight,
			PeakDepth: &peakDepth,
		})
		b.StopTimer()

		totalCalls := float64(max(completedCalls.Load(), 1))
		reportHistogramPercentiles(b, hist)
		reportCPUTime(b, cpuStart)
		b.ReportMetric(float64(engineCancels.Load())/totalCalls, "engine-cancel/op")
		b.ReportMetric(float64(callerTimeouts.Load())/totalCalls, "caller-timeout/op")
	})
}
