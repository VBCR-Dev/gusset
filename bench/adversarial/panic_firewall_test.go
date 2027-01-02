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

// BenchmarkAdversarialPanicFirewall measures Rust panic-firewall overhead under
// concurrent load across diagnostic modes 1 (plain panic), 12 (1 MiB string
// panic with payload truncation), and 15 (DropBomb destructor panic). Each
// iteration contends multiple goroutines against a shared handle as a panic
// poisons it, then closes the poisoned handle, opens a fresh handle, and
// verifies recovery with a mode-0 call.
func BenchmarkAdversarialPanicFirewall(b *testing.B) {
	modes := []struct {
		name    string
		payload []byte
	}{
		{name: "Mode1Plain", payload: []byte{1}},
		{name: "Mode12Megabyte", payload: []byte{12}},
		{name: "Mode15DropBomb", payload: []byte{15, 2}},
	}

	ps := min(poolSize(), 4)
	conc := max(ps*2, 8)

	for _, tc := range modes {
		b.Run(tc.name, func(b *testing.B) {
			ctx := context.Background()
			healthyPayload := []byte{0, 1, 2, 3}

			h, err := gusset.Open(gusset.WithPoolSize(ps), gusset.WithDiagnosticEngine())
			if err != nil {
				b.Fatalf("initial Open failed: %v", err)
			}
			defer func() {
				if h != nil {
					_ = h.Close()
				}
			}()

			var panicsCaught atomic.Int64
			var poisonedCalls atomic.Int64
			var totalRecoveryNS int64
			cycleSamples := make([]int64, 0, b.N)

			b.ReportAllocs()
			b.ResetTimer()
			cpuStart := loadharness.CPUTimeNS()
			for i := 0; i < b.N; i++ {
				cycleStart := time.Now()
				var wg sync.WaitGroup
				wg.Add(conc)
				for j := range conc {
					go func(slot int) {
						defer wg.Done()
						req := healthyPayload
						if slot == 0 {
							req = tc.payload
						}
						_, err := h.Call(ctx, req)
						if err == nil {
							return
						}
						if errors.Is(err, gusset.ErrPanic) {
							panicsCaught.Add(1)
							return
						}
						if errors.Is(err, gusset.ErrPoisoned) {
							poisonedCalls.Add(1)
							return
						}
						b.Errorf("Call unexpected error: %v", err)
					}(j)
				}
				wg.Wait()

				// Probe the poisoned fast-fail path explicitly after contention.
				if _, err := h.Call(ctx, healthyPayload); errors.Is(err, gusset.ErrPoisoned) {
					poisonedCalls.Add(1)
				} else if !errors.Is(err, gusset.ErrPanic) {
					b.Fatalf("expected ErrPoisoned on poisoned handle, got %v", err)
				}

				// Time fresh handle recovery: Close poisoned handle, Open fresh handle,
				// and confirm a mode-0 health check succeeds.
				recStart := time.Now()
				if err := h.Close(); err != nil {
					b.Fatalf("Close poisoned handle failed: %v", err)
				}
				h = nil
				fresh, err := gusset.Open(gusset.WithPoolSize(ps), gusset.WithDiagnosticEngine())
				if err != nil {
					b.Fatalf("recovery Open failed: %v", err)
				}
				h = fresh
				if _, err := h.Call(ctx, healthyPayload); err != nil {
					b.Fatalf("recovery health check failed: %v", err)
				}
				totalRecoveryNS += time.Since(recStart).Nanoseconds()
				cycleSamples = append(cycleSamples, time.Since(cycleStart).Nanoseconds())
			}
			b.StopTimer()

			reportLatencyPercentiles(b, cycleSamples)
			reportCPUTime(b, cpuStart)
			b.ReportMetric(float64(totalRecoveryNS)/float64(b.N), "recovery-ns")
			b.ReportMetric(float64(panicsCaught.Load())/float64(b.N), "panic-caught/op")
			b.ReportMetric(float64(poisonedCalls.Load())/float64(b.N), "poisoned/op")
		})
	}
}

// BenchmarkAdversarialPostPanicSteadyState drives PANIC_LOCATIONS toward high
// water with a concurrent burst of delayed panics on a 256-worker handle, closes
// that poisoned handle, and then measures steady-state healthy Call latency on
// a fresh handle.
func BenchmarkAdversarialPostPanicSteadyState(b *testing.B) {
	ctx := context.Background()
	const highWaterWorkers = 256

	// Use diagnostic mode 9 (20ms sleep) prefixed to mode 1 (panic) so all 256
	// submissions land before the first worker panics and poisons the handle,
	// driving PANIC_LOCATIONS.used toward MAX_PANIC_LOCATIONS (256).
	saturate, err := gusset.Open(gusset.WithPoolSize(highWaterWorkers), gusset.WithDiagnosticEngine())
	if err != nil {
		b.Fatalf("saturation Open failed: %v", err)
	}
	delayedPanic := []byte{9, 2, 1}
	tickets := make([]uint64, 0, highWaterWorkers)
	for range highWaterWorkers {
		ticket, err := saturate.Submit(ctx, delayedPanic)
		if err != nil {
			if errors.Is(err, gusset.ErrPoisoned) {
				break
			}
			_ = saturate.Close()
			b.Fatalf("saturation Submit unexpected error: %v", err)
		}
		tickets = append(tickets, ticket)
	}
	for _, ticket := range tickets {
		_, err := saturate.Wait(ctx, ticket)
		if err != nil && !errors.Is(err, gusset.ErrPanic) && !errors.Is(err, gusset.ErrPoisoned) {
			_ = saturate.Close()
			b.Fatalf("saturation Wait unexpected error: %v", err)
		}
	}
	if err := saturate.Close(); err != nil {
		b.Fatalf("saturation Close failed: %v", err)
	}

	ps := poolSize()
	healthyPayload := []byte{0, 1, 2, 3}

	b.Run("Serial", func(b *testing.B) {
		h, err := gusset.Open(gusset.WithPoolSize(ps), gusset.WithDiagnosticEngine())
		if err != nil {
			b.Fatalf("Open failed: %v", err)
		}
		defer h.Close()

		if _, err := h.Call(ctx, healthyPayload); err != nil {
			b.Fatalf("warm-up Call failed: %v", err)
		}

		samples := make([]int64, 0, b.N)
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			start := time.Now()
			if _, err := h.Call(ctx, healthyPayload); err != nil {
				b.Fatalf("Call failed: %v", err)
			}
			samples = append(samples, time.Since(start).Nanoseconds())
		}
		b.StopTimer()
		reportLatencyPercentiles(b, samples)
	})

	b.Run("Parallel", func(b *testing.B) {
		h, err := gusset.Open(gusset.WithPoolSize(ps), gusset.WithDiagnosticEngine())
		if err != nil {
			b.Fatalf("Open failed: %v", err)
		}
		defer h.Close()

		if _, err := h.Call(ctx, healthyPayload); err != nil {
			b.Fatalf("warm-up Call failed: %v", err)
		}

		b.ReportAllocs()
		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				if _, err := h.Call(ctx, healthyPayload); err != nil {
					b.Errorf("Call failed: %v", err)
					return
				}
			}
		})
	})
}
