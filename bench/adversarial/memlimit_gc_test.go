package adversarial_test

import (
	"context"
	"runtime"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/gusset"
	"github.com/bharathvbcr/gusset/internal/loadharness"
)

const (
	memLimitTotalBudget   = 128 << 20 // 128 MiB combined Go+Rust soft budget
	memLimitRustBufBytes  = 2 << 20   // 2 MiB per Rust round-trip buffer
	memLimitRustRingSlots = 36        // 36 * 2 MiB = 72 MiB sustained live Rust ring (56% of budget)
	memLimitGoSlotBytes   = 1 << 20   // 1 MiB per retained Go working-set slot
	memLimitGoRingSlots   = 32        // 32 * 1 MiB = 32 MiB retained Go heap working set
	memLimitGoChurnBytes  = 2 << 20   // 2 MiB transient Go heap churn per op
)

// touchPages writes one byte per 4 KiB page so resident set size reflects the
// allocated slice.
func touchPages(buf []byte, seed byte) {
	for off := 0; off < len(buf); off += 4096 {
		buf[off] = seed
	}
	if len(buf) > 0 {
		buf[len(buf)-1] = seed
	}
}

// BenchmarkAdversarialMemLimitGC measures Go GC interaction with GOMEMLIMIT
// (debug.SetMemoryLimit) and gusset.AdviseMemoryLimit under sustained Rust
// buffer occupancy (72 MiB of the 128 MiB budget) alongside retained Go heap
// working-set churn. Reports p99-gc-pause-ns, peak-rss-mib, rust-live-bytes,
// and cpu-ns/op alongside per-op latency percentiles.
func BenchmarkAdversarialMemLimitGC(b *testing.B) {
	ps := min(poolSize(), 4)

	modes := []struct {
		name   string
		advise bool
	}{
		{name: "AdviseMemoryLimit", advise: true},
		{name: "StaticMemoryLimit", advise: false},
	}

	for _, tc := range modes {
		b.Run(tc.name, func(b *testing.B) {
			prevLimit := debug.SetMemoryLimit(memLimitTotalBudget)
			defer debug.SetMemoryLimit(prevLimit)

			h, err := gusset.Open(gusset.WithPoolSize(ps), gusset.WithDiagnosticEngine())
			if err != nil {
				b.Fatalf("Open failed: %v", err)
			}
			defer h.Close()

			// Sustain a live ring of Rust buffers (72 MiB, >= 50% of the 128 MiB
			// budget) so AdviseMemoryLimit actively lowers GOMEMLIMIT to ~52-56 MiB
			// and diverges from StaticMemoryLimit (128 MiB).
			rustRing := make([]*gusset.Buffer, memLimitRustRingSlots)
			defer func() {
				for _, buf := range rustRing {
					if buf != nil {
						_ = buf.Free()
					}
				}
			}()
			for i := range rustRing {
				buf, err := h.NewBuffer(memLimitRustBufBytes)
				if err != nil {
					b.Fatalf("pre-fill NewBuffer[%d] failed: %v", i, err)
				}
				if err := fillEcho(buf, byte(i)); err != nil {
					_ = buf.Free()
					b.Fatalf("pre-fill fillEcho[%d] failed: %v", i, err)
				}
				rustRing[i] = buf
			}

			// Retain a Go heap working set so GC pressure responds to the lowered
			// GOMEMLIMIT under AdviseMemoryLimit.
			goRing := make([][]byte, memLimitGoRingSlots)
			for i := range goRing {
				slot := make([]byte, memLimitGoSlotBytes)
				touchPages(slot, byte(i))
				goRing[i] = slot
			}

			if tc.advise {
				gusset.AdviseMemoryLimit(memLimitTotalBudget)
			}

			// Stabilize heap before measurement.
			runtime.GC()

			var peakRSS atomic.Int64
			peakRSS.Store(readRSSKiB())
			stop := make(chan struct{})
			rssSampler := sampleRSS(stop, &peakRSS)

			// Capture GC pauses during the benchmark window.
			var gcMu sync.Mutex
			var gcPauses []int64
			var lastNumGC int64
			var initialGC debug.GCStats
			debug.ReadGCStats(&initialGC)
			lastNumGC = initialGC.NumGC
			benchStart := time.Now()

			var gcWG sync.WaitGroup
			gcWG.Add(1)
			go func() {
				defer gcWG.Done()
				var st debug.GCStats
				st.Pause = make([]time.Duration, 256)
				st.PauseEnd = make([]time.Time, 256)
				for {
					select {
					case <-stop:
						return
					default:
					}
					debug.ReadGCStats(&st)
					if st.NumGC > lastNumGC {
						newCount := min(int(st.NumGC-lastNumGC), len(st.Pause))
						gcMu.Lock()
						for k := range newCount {
							if k < len(st.PauseEnd) && !st.PauseEnd[k].Before(benchStart) {
								gcPauses = append(gcPauses, st.Pause[k].Nanoseconds())
							}
						}
						gcMu.Unlock()
						lastNumGC = st.NumGC
					}
					time.Sleep(10 * time.Millisecond)
				}
			}()

			ctx := context.Background()
			hist := loadharness.NewHistogram()
			var peakLiveBytes atomic.Uint64
			peakLiveBytes.Store(gusset.Stats().LiveBytes)

			b.ReportAllocs()
			b.ResetTimer()
			cpuStart := loadharness.CPUTimeNS()
			for i := 0; i < b.N; i++ {
				start := time.Now()

				// Rotate Go working-set slot and allocate transient Go heap churn.
				goSlot := make([]byte, memLimitGoSlotBytes)
				touchPages(goSlot, byte(i))
				goRing[i%memLimitGoRingSlots] = goSlot

				churn := make([]byte, memLimitGoChurnBytes)
				touchPages(churn, byte(i>>8))
				runtime.KeepAlive(churn)

				// Rotate one slot of the live Rust buffer ring via an echo round-trip.
				inBuf, err := h.NewBuffer(memLimitRustBufBytes)
				if err != nil {
					b.Fatalf("NewBuffer failed: %v", err)
				}
				if err := fillEcho(inBuf, byte(i)); err != nil {
					_ = inBuf.Free()
					b.Fatalf("Buffer.Write failed: %v", err)
				}

				if tc.advise {
					gusset.AdviseMemoryLimit(memLimitTotalBudget)
				}
				if live := gusset.Stats().LiveBytes; live > peakLiveBytes.Load() {
					peakLiveBytes.Store(live)
				}

				ticket, err := h.Submit(ctx, inBuf)
				if err != nil {
					_ = inBuf.Free()
					b.Fatalf("Submit failed: %v", err)
				}
				outBuf, err := h.WaitBuffer(ctx, ticket)
				if err != nil {
					_ = inBuf.Free()
					b.Fatalf("WaitBuffer failed: %v", err)
				}
				if live := gusset.Stats().LiveBytes; live > peakLiveBytes.Load() {
					peakLiveBytes.Store(live)
				}

				ringIdx := i % memLimitRustRingSlots
				oldBuf := rustRing[ringIdx]
				rustRing[ringIdx] = outBuf
				_ = oldBuf.Free()
				_ = inBuf.Free()

				if tc.advise {
					gusset.AdviseMemoryLimit(memLimitTotalBudget)
				}
				hist.Record(time.Since(start).Nanoseconds())
			}
			b.StopTimer()
			runtime.KeepAlive(goRing)

			close(stop)
			rssSampler.Wait()
			gcWG.Wait()

			// Final GCStats read to catch any pause that landed right at stop.
			var finalGC debug.GCStats
			finalGC.Pause = make([]time.Duration, 256)
			finalGC.PauseEnd = make([]time.Time, 256)
			debug.ReadGCStats(&finalGC)
			if finalGC.NumGC > lastNumGC {
				newCount := min(int(finalGC.NumGC-lastNumGC), len(finalGC.Pause))
				for k := range newCount {
					if k < len(finalGC.PauseEnd) && !finalGC.PauseEnd[k].Before(benchStart) {
						gcPauses = append(gcPauses, finalGC.Pause[k].Nanoseconds())
					}
				}
			}

			gcSummary := computePercentiles(gcPauses)
			reportHistogramPercentiles(b, hist)
			reportCPUTime(b, cpuStart)
			b.ReportMetric(gcSummary.p99, "p99-gc-pause-ns")
			b.ReportMetric(float64(peakRSS.Load())/1024.0, "peak-rss-mib")
			b.ReportMetric(float64(peakLiveBytes.Load()), "rust-live-bytes")
		})
	}
}
