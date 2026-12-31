package adversarial_test

import (
	"context"
	"fmt"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/gusset"
	"github.com/bharathvbcr/gusset/internal/loadharness"
)

const (
	tailLatencyChildEnvKey  = "GUSSET_TAIL_LATENCY_ISOLATED"
	tailLatencyResultEnvKey = "GUSSET_TAIL_LATENCY_RESULT"
)

// BenchmarkAdversarialTailLatency measures open-loop queueing and tail latency
// percentiles (p50, p95, p99, p99.9) under heavy oversubscription: up to C
// in-flight callers (64 to 2048) sharing a pool sized to GOMAXPROCS running
// fixed CPU work via diagnostic mode 11. Each concurrency level executes in a
// fresh subprocess to isolate OS thread high-water marks (peak-threads).
//
// Each of the b.N iterations schedules C arrivals, and arrivals aim past the
// pool's calibrated capacity, so some find C callers already in flight and are
// dropped. drop-ratio reports their share of the schedule. The percentiles cover
// the admitted arrivals only and the per-op costs are per completed call, so
// compare two runs only when their drop-ratios are close.
func BenchmarkAdversarialTailLatency(b *testing.B) {
	const spinIters = 100_000
	concurrencies := []int{64, 256, 512, 2048}

	for _, conc := range concurrencies {
		b.Run(fmt.Sprintf("conc%d", conc), func(b *testing.B) {
			if !loadharness.IsIsolatedSubprocess(tailLatencyChildEnvKey) {
				pattern := fmt.Sprintf("^BenchmarkAdversarialTailLatency$/^conc%d$", conc)
				b.ResetTimer()
				res, err := loadharness.RunIsolatedBenchmark(
					context.Background(),
					tailLatencyChildEnvKey,
					tailLatencyResultEnvKey,
					pattern,
					b.N,
				)
				b.StopTimer()
				if err != nil {
					b.Fatalf("isolated subprocess for conc%d failed: %v", conc, err)
				}
				// The child's allocs/op and B/op replace this process's own, which
				// would describe launching the child.
				b.ReportAllocs()
				reportMetrics(b, res.Metrics)
				return
			}

			ps := poolSize()
			h, err := gusset.Open(gusset.WithPoolSize(ps), gusset.WithDiagnosticEngine())
			if err != nil {
				b.Fatalf("Open failed: %v", err)
			}
			defer h.Close()

			ctx := context.Background()
			payload := spinPayload(spinIters)

			// Calibrate single-call service time during warm-up so open-loop
			// arrival rate genuinely oversubscribes the pool across hardware speeds.
			const warmCalls = 8
			warmStart := time.Now()
			for range warmCalls {
				if _, err := h.Call(ctx, payload); err != nil {
					b.Fatalf("warm-up Call failed: %v", err)
				}
			}
			avgSvcSec := max(time.Since(warmStart).Seconds()/warmCalls, 1e-5)
			poolCapacityRPS := float64(ps) / avgSvcSec
			rateRPS := min(max(poolCapacityRPS*1.5, float64(conc)*10), 200_000)

			baseThreads := gusset.Threads()
			var peakThreads atomic.Int64
			peakThreads.Store(baseThreads)
			stop := make(chan struct{})
			sampler := sampleThreads(stop, &peakThreads)

			run := newOpenLoopRun()
			pacerCfg := loadharness.PacerConfig{
				Mode:        "open",
				Schedule:    loadharness.ScheduleConstant,
				RateRPS:     rateRPS,
				MaxInflight: conc,
				MaxRequests: uint64(b.N) * uint64(conc),
			}

			b.ReportAllocs()
			b.ResetTimer()
			err = run.run(ctx, pacerCfg, true, func(workCtx context.Context, _ int, _ uint64, _ time.Time) loadharness.RequestOutcome {
				if _, err := h.Call(workCtx, payload); err != nil {
					b.Errorf("Call failed: %v", err)
					return loadharness.RequestOutcome{UnexpectedError: true}
				}
				return loadharness.RequestOutcome{Succeeded: true}
			})
			b.StopTimer()

			close(stop)
			sampler.Wait()
			if err != nil {
				b.Fatal(err)
			}

			metrics := run.metrics()
			metrics["concurrency"] = float64(conc)
			metrics["peak-threads"] = float64(peakThreads.Load())
			reportMetrics(b, metrics)

			if err := loadharness.WriteSubprocessResult(tailLatencyResultEnvKey, loadharness.SubprocessResult{
				PID:     os.Getpid(),
				NsPerOp: metrics["ns/op"],
				Metrics: metrics,
			}); err != nil {
				b.Fatalf("WriteSubprocessResult failed: %v", err)
			}
		})
	}
}
