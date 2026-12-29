package adversarial_test

import (
	"context"
	"fmt"
	"os"
	"sync"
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
				if res.NsPerOp > 0 {
					b.ReportMetric(res.NsPerOp, "ns/op")
				}
				for unit, val := range res.Metrics {
					b.ReportMetric(val, unit)
				}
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

			hist := loadharness.NewHistogram()
			var histMu sync.Mutex
			var inflight atomic.Int64
			var peakDepth atomic.Int64

			pacerCfg := loadharness.PacerConfig{
				Mode:        "open",
				Schedule:    loadharness.ScheduleConstant,
				RateRPS:     rateRPS,
				MaxInflight: conc,
				MaxRequests: uint64(b.N) * uint64(conc),
			}

			b.ReportAllocs()
			b.ResetTimer()
			wallStart := time.Now()
			cpuStart := loadharness.CPUTimeNS()
			loadharness.RunPacer(ctx, pacerCfg, func(workCtx context.Context, _ int, _ uint64, _ time.Time) loadharness.RequestOutcome {
				if _, err := h.Call(workCtx, payload); err != nil {
					b.Errorf("Call failed: %v", err)
					return loadharness.RequestOutcome{UnexpectedError: true}
				}
				return loadharness.RequestOutcome{Succeeded: true}
			}, loadharness.PacerHooks{
				OnOutcome: func(out loadharness.RequestOutcome) {
					recordOutcomeLatency(&histMu, hist, out, true)
				},
				Inflight:  &inflight,
				PeakDepth: &peakDepth,
			})
			b.StopTimer()
			wallElapsed := time.Since(wallStart)
			cpuNS := max(loadharness.CPUTimeNS()-cpuStart, 0)

			close(stop)
			sampler.Wait()

			snap := hist.Snapshot()
			denom := float64(max(b.N, 1))
			nsPerOp := float64(wallElapsed.Nanoseconds()) / denom
			cpuPerOp := float64(cpuNS) / denom
			peak := float64(peakThreads.Load())

			reportHistogramPercentiles(b, hist)
			b.ReportMetric(cpuPerOp, "cpu-ns/op")
			b.ReportMetric(float64(conc), "concurrency")
			b.ReportMetric(peak, "peak-threads")

			if err := loadharness.WriteSubprocessResult(tailLatencyResultEnvKey, loadharness.SubprocessResult{
				PID:     os.Getpid(),
				NsPerOp: nsPerOp,
				Metrics: map[string]float64{
					"p50-ns":       float64(snap.P50),
					"p95-ns":       float64(snap.P95),
					"p99-ns":       float64(snap.P99),
					"p99.9-ns":     float64(snap.P999),
					"cpu-ns/op":    cpuPerOp,
					"concurrency":  float64(conc),
					"peak-threads": peak,
				},
			}); err != nil {
				b.Fatalf("WriteSubprocessResult failed: %v", err)
			}
		})
	}
}
