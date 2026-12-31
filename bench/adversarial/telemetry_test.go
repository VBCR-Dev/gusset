package adversarial_test

import (
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/gusset"
	"github.com/bharathvbcr/gusset/internal/loadharness"
)

// latencySummary holds standard-library-computed latency percentiles in nanoseconds.
type latencySummary struct {
	p50  float64
	p95  float64
	p99  float64
	p999 float64
}

// computePercentiles sorts a copy of samples (in nanoseconds) and returns
// p50, p95, p99, and p99.9 using nearest-rank indexing.
func computePercentiles(samples []int64) latencySummary {
	if len(samples) == 0 {
		return latencySummary{}
	}
	sorted := make([]int64, len(samples))
	copy(sorted, samples)
	slices.Sort(sorted)
	return latencySummary{
		p50:  float64(percentileAt(sorted, 0.50)),
		p95:  float64(percentileAt(sorted, 0.95)),
		p99:  float64(percentileAt(sorted, 0.99)),
		p999: float64(percentileAt(sorted, 0.999)),
	}
}

// percentileAt returns the nearest-rank element for p in (0, 1] from a non-empty sorted slice.
func percentileAt(sorted []int64, p float64) int64 {
	if len(sorted) == 0 {
		return 0
	}
	idx := max(int(math.Ceil(p*float64(len(sorted))))-1, 0)
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx]
}

// reportLatencyPercentiles publishes p50-ns, p95-ns, p99-ns, and p99.9-ns via b.ReportMetric.
func reportLatencyPercentiles(b *testing.B, samples []int64) {
	b.Helper()
	s := computePercentiles(samples)
	b.ReportMetric(s.p50, "p50-ns")
	b.ReportMetric(s.p95, "p95-ns")
	b.ReportMetric(s.p99, "p99-ns")
	b.ReportMetric(s.p999, "p99.9-ns")
}

// reportHistogramPercentiles publishes p50-ns, p95-ns, p99-ns, and p99.9-ns
// from a shared loadharness.Histogram via b.ReportMetric.
func reportHistogramPercentiles(b *testing.B, h *loadharness.Histogram) {
	b.Helper()
	snap := h.Snapshot()
	b.ReportMetric(float64(snap.P50), "p50-ns")
	b.ReportMetric(float64(snap.P95), "p95-ns")
	b.ReportMetric(float64(snap.P99), "p99-ns")
	b.ReportMetric(float64(snap.P999), "p99.9-ns")
}

// reportCPUTime publishes cpu-ns/op measured from cpuStartNS to now via
// loadharness.CPUTimeNS().
func reportCPUTime(b *testing.B, cpuStartNS int64) {
	b.Helper()
	cpuNS := max(loadharness.CPUTimeNS()-cpuStartNS, 0)
	b.ReportMetric(float64(cpuNS)/float64(max(b.N, 1)), "cpu-ns/op")
}

// recordOutcomeLatency records out.LatencyNS into h while excluding errored
// outcomes from latency percentiles. When requireSucceeded is true, only
// Succeeded outcomes without UnexpectedError are recorded; otherwise all
// outcomes without UnexpectedError (such as expected deadline-storm timeouts)
// are recorded.
func recordOutcomeLatency(mu *sync.Mutex, h *loadharness.Histogram, out loadharness.RequestOutcome, requireSucceeded bool) {
	if out.UnexpectedError {
		return
	}
	if requireSucceeded && !out.Succeeded {
		return
	}
	mu.Lock()
	h.Record(out.LatencyNS)
	mu.Unlock()
}

// openLoopRun accounts for every arrival of one open-loop pacer run. The pacer
// discards an arrival that finds MaxInflight requests outstanding, so a run
// that oversubscribes the pool completes fewer calls than it scheduled. Costs
// are therefore reported per completed call, next to the share that was dropped.
type openLoopRun struct {
	hist      *loadharness.Histogram
	completed atomic.Int64
	dropped   atomic.Int64

	wallNS     int64
	cpuNS      int64
	mallocs    uint64
	allocBytes uint64
}

func newOpenLoopRun() *openLoopRun {
	return &openLoopRun{hist: loadharness.NewHistogram()}
}

// run drives cfg to completion, recording latencies as recordOutcomeLatency
// does and counting completed and dropped arrivals. MaxRequests must be set.
func (r *openLoopRun) run(ctx context.Context, cfg loadharness.PacerConfig, requireSucceeded bool, work loadharness.WorkFunc) error {
	var histMu sync.Mutex
	var inflight, peakDepth atomic.Int64

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	wallStart := time.Now()
	cpuStart := loadharness.CPUTimeNS()
	loadharness.RunPacer(ctx, cfg, work, loadharness.PacerHooks{
		OnOutcome: func(out loadharness.RequestOutcome) {
			r.completed.Add(1)
			recordOutcomeLatency(&histMu, r.hist, out, requireSucceeded)
		},
		OnDrop:    func() { r.dropped.Add(1) },
		Inflight:  &inflight,
		PeakDepth: &peakDepth,
	})
	r.wallNS = time.Since(wallStart).Nanoseconds()
	r.cpuNS = max(loadharness.CPUTimeNS()-cpuStart, 0)
	runtime.ReadMemStats(&after)
	r.mallocs = after.Mallocs - before.Mallocs
	r.allocBytes = after.TotalAlloc - before.TotalAlloc

	completed, dropped := r.completed.Load(), r.dropped.Load()
	if got := uint64(completed + dropped); got != cfg.MaxRequests {
		return fmt.Errorf("open-loop run accounts for %d arrivals (%d completed, %d dropped), want %d",
			got, completed, dropped, cfg.MaxRequests)
	}
	if completed == 0 {
		return fmt.Errorf("open-loop run completed none of %d arrivals", cfg.MaxRequests)
	}
	return nil
}

// metrics returns the run's benchmark metrics. One op is one completed call;
// drop-ratio is dropped arrivals over scheduled arrivals, and the latency
// percentiles describe the admitted arrivals only.
func (r *openLoopRun) metrics() map[string]float64 {
	snap := r.hist.Snapshot()
	calls := float64(max(r.completed.Load(), 1))
	dropped := float64(r.dropped.Load())
	return map[string]float64{
		"p50-ns":     float64(snap.P50),
		"p95-ns":     float64(snap.P95),
		"p99-ns":     float64(snap.P99),
		"p99.9-ns":   float64(snap.P999),
		"ns/op":      float64(r.wallNS) / calls,
		"cpu-ns/op":  float64(r.cpuNS) / calls,
		"allocs/op":  float64(r.mallocs) / calls,
		"B/op":       float64(r.allocBytes) / calls,
		"drop-ratio": dropped / (calls + dropped),
	}
}

// reportMetrics publishes every entry of metrics via b.ReportMetric.
func reportMetrics(b *testing.B, metrics map[string]float64) {
	b.Helper()
	for unit, val := range metrics {
		b.ReportMetric(val, unit)
	}
}

// poolSize returns GOMAXPROCS clamped to [1, gusset.MaxPoolSize].
func poolSize() int {
	n := min(max(runtime.GOMAXPROCS(0), 1), gusset.MaxPoolSize)
	return n
}

// spinPayload builds a diagnostic mode 11 payload for the given iteration count.
func spinPayload(iters uint32) []byte {
	p := make([]byte, 5)
	p[0] = 11
	binary.LittleEndian.PutUint32(p[1:], iters)
	return p
}

// sampleThreads polls gusset.Threads() until stop is closed, updating peak.
func sampleThreads(stop <-chan struct{}, peak *atomic.Int64) *sync.WaitGroup {
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			if n := gusset.Threads(); n > peak.Load() {
				peak.Store(n)
			}
			time.Sleep(time.Millisecond)
		}
	}()
	return &wg
}

// readRSSKiB returns the current process resident set size in KiB, or -1 if unavailable.
// Uses /proc/self/statm on Linux and ps(1) on Darwin.
func readRSSKiB() int64 {
	if runtime.GOOS == "darwin" {
		out, err := exec.Command("ps", "-o", "rss=", "-p", strconv.Itoa(os.Getpid())).Output()
		if err != nil {
			return -1
		}
		v, err := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
		if err != nil {
			return -1
		}
		return v
	}
	data, err := os.ReadFile("/proc/self/statm")
	if err != nil {
		return -1
	}
	fields := strings.Fields(string(data))
	if len(fields) < 2 {
		return -1
	}
	pages, err := strconv.ParseInt(fields[1], 10, 64)
	if err != nil {
		return -1
	}
	return pages * int64(os.Getpagesize()) / 1024
}

// sampleRSS polls readRSSKiB until stop is closed, recording the peak RSS in KiB.
func sampleRSS(stop <-chan struct{}, peakKiB *atomic.Int64) *sync.WaitGroup {
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			if rss := readRSSKiB(); rss > peakKiB.Load() {
				peakKiB.Store(rss)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	return &wg
}

func TestComputePercentiles(t *testing.T) {
	samples := make([]int64, 1000)
	for i := range samples {
		// Unsorted reverse order to ensure sorting is performed on a copy.
		samples[i] = int64(1000 - i)
	}
	got := computePercentiles(samples)
	if got.p50 != 500 {
		t.Errorf("p50 = %v, want 500", got.p50)
	}
	if got.p95 != 950 {
		t.Errorf("p95 = %v, want 950", got.p95)
	}
	if got.p99 != 990 {
		t.Errorf("p99 = %v, want 990", got.p99)
	}
	if got.p999 != 999 {
		t.Errorf("p99.9 = %v, want 999", got.p999)
	}
	// Verify caller slice was not mutated.
	if samples[0] != 1000 || samples[999] != 1 {
		t.Errorf("input slice was mutated: first=%d last=%d", samples[0], samples[999])
	}
}

func TestReadRSSKiB(t *testing.T) {
	rss := readRSSKiB()
	if rss <= 0 {
		t.Fatalf("readRSSKiB() = %d, want > 0", rss)
	}
}
