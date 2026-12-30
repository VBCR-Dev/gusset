package adversarial_test

import (
	"context"
	"math"
	"os"
	"os/exec"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bharathvbcr/gusset"
	"github.com/bharathvbcr/gusset/internal/loadharness"
)

// runBenchSubprocess invokes this test binary for benchPattern with -benchtime=1x
// and returns the raw stdout/stderr output.
func runBenchSubprocess(t *testing.T, benchPattern string) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	cmd := exec.Command(exe,
		"-test.run=^$",
		"-test.bench="+benchPattern,
		"-test.benchtime=1x",
		"-test.count=1",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("benchmark %s failed: %v\n%s", benchPattern, err, string(out))
	}
	return string(out)
}

// parseBenchMetrics finds the benchmark line whose name starts with prefix and
// returns a map of metric unit -> float64 value.
func parseBenchMetrics(t *testing.T, output, prefix string) map[string]float64 {
	t.Helper()
	for line := range strings.SplitSeq(output, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 4 || !strings.HasPrefix(fields[0], prefix) {
			continue
		}
		metrics := make(map[string]float64)
		for i := 2; i+1 < len(fields); i += 2 {
			v, err := strconv.ParseFloat(fields[i], 64)
			if err != nil {
				continue
			}
			metrics[fields[i+1]] = v
		}
		return metrics
	}
	t.Fatalf("benchmark line with prefix %q not found in output:\n%s", prefix, output)
	return nil
}

func TestMemLimitGC_SustainsOccupancyAndDifferentiatesLimit(t *testing.T) {
	// 1. Verify live Rust ring occupancy lowers AdviseMemoryLimit well below
	// StaticMemoryLimit (128 MiB).
	prev := debug.SetMemoryLimit(memLimitTotalBudget)
	defer debug.SetMemoryLimit(prev)

	h, err := gusset.Open(gusset.WithPoolSize(2), gusset.WithDiagnosticEngine())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	ring := make([]*gusset.Buffer, memLimitRustRingSlots)
	defer func() {
		for _, buf := range ring {
			if buf != nil {
				_ = buf.Free()
			}
		}
	}()
	for i := range ring {
		buf, err := h.NewBuffer(memLimitRustBufBytes)
		if err != nil {
			t.Fatalf("NewBuffer[%d]: %v", i, err)
		}
		ring[i] = buf
	}

	live := gusset.Stats().LiveBytes
	const minRequiredLive = 64 << 20
	if live < minRequiredLive {
		t.Fatalf("live Rust bytes = %d, want >= %d (50%% of 128 MiB budget)", live, minRequiredLive)
	}

	gusset.AdviseMemoryLimit(memLimitTotalBudget)
	advisedLimit := debug.SetMemoryLimit(-1)
	if advisedLimit >= memLimitTotalBudget-minRequiredLive+1 {
		t.Fatalf("AdviseMemoryLimit left GOMEMLIMIT at %d, want <= %d (differentiated from StaticMemoryLimit %d)",
			advisedLimit, memLimitTotalBudget-minRequiredLive, memLimitTotalBudget)
	}

	// 2. Verify BenchmarkAdversarialMemLimitGC reports >= 64 MiB rust-live-bytes
	// and cpu-ns/op for both arms.
	out := runBenchSubprocess(t, "^BenchmarkAdversarialMemLimitGC$")
	for _, arm := range []string{
		"BenchmarkAdversarialMemLimitGC/AdviseMemoryLimit",
		"BenchmarkAdversarialMemLimitGC/StaticMemoryLimit",
	} {
		m := parseBenchMetrics(t, out, arm)
		if got := m["rust-live-bytes"]; got < minRequiredLive {
			t.Errorf("%s rust-live-bytes = %.0f, want >= %d", arm, got, minRequiredLive)
		}
		if _, ok := m["cpu-ns/op"]; !ok {
			t.Errorf("%s missing cpu-ns/op metric in:\n%s", arm, out)
		}
	}
}

func TestRecordOutcomeLatency_ExcludesErroredSlots(t *testing.T) {
	hist := loadharness.NewHistogram()
	var mu sync.Mutex

	// Valid samples: 1_000..5_000 ns.
	for i := int64(1); i <= 5; i++ {
		recordOutcomeLatency(&mu, hist, loadharness.RequestOutcome{
			LatencyNS: i * 1000,
			Succeeded: true,
		}, true)
	}
	// Errored outcomes with poison zero and extreme latencies must be ignored.
	recordOutcomeLatency(&mu, hist, loadharness.RequestOutcome{
		LatencyNS:       0,
		UnexpectedError: true,
	}, true)
	recordOutcomeLatency(&mu, hist, loadharness.RequestOutcome{
		LatencyNS:       999_999_999,
		UnexpectedError: true,
	}, true)
	recordOutcomeLatency(&mu, hist, loadharness.RequestOutcome{
		LatencyNS: 0,
		Succeeded: false,
	}, true)

	if got := hist.Count(); got != 5 {
		t.Fatalf("Count() = %d, want 5 (errored slots must be excluded)", got)
	}
	if got := hist.Min(); got != 1000 {
		t.Errorf("Min() = %d, want 1000 (zero error slot leaked)", got)
	}
	if got := hist.Max(); got != 5000 {
		t.Errorf("Max() = %d, want 5000 (errored outlier leaked)", got)
	}

	// Deadline storm mode (requireSucceeded=false) keeps expected timeouts but
	// still excludes UnexpectedError.
	stormHist := loadharness.NewHistogram()
	recordOutcomeLatency(&mu, stormHist, loadharness.RequestOutcome{
		LatencyNS:        20_000,
		DeadlineExceeded: true,
	}, false)
	recordOutcomeLatency(&mu, stormHist, loadharness.RequestOutcome{
		LatencyNS:       0,
		UnexpectedError: true,
	}, false)
	if got := stormHist.Count(); got != 1 || stormHist.Min() != 20_000 {
		t.Fatalf("storm histogram count=%d min=%d, want count=1 min=20000", got, stormHist.Min())
	}
}

func TestOpenLoopPacer_CapturesQueueingFromScheduledAt(t *testing.T) {
	var serverMu sync.Mutex
	var histMu sync.Mutex
	hist := loadharness.NewHistogram()

	loadharness.RunPacer(context.Background(), loadharness.PacerConfig{
		Mode:        "open",
		Schedule:    loadharness.ScheduleConstant,
		RateRPS:     300,
		MaxInflight: 64,
		MaxRequests: 20,
	}, func(_ context.Context, _ int, _ uint64, _ time.Time) loadharness.RequestOutcome {
		serverMu.Lock()
		time.Sleep(10 * time.Millisecond)
		serverMu.Unlock()
		return loadharness.RequestOutcome{Succeeded: true}
	}, loadharness.PacerHooks{
		OnOutcome: func(out loadharness.RequestOutcome) {
			recordOutcomeLatency(&histMu, hist, out, true)
		},
	})

	if got := hist.Count(); got != 20 {
		t.Fatalf("recorded %d samples, want 20", got)
	}
	p99 := time.Duration(hist.Percentile(0.99))
	if p99 < 80*time.Millisecond {
		t.Fatalf("open-loop p99 = %v, want >= 80ms (queueing delay from scheduledAt)", p99)
	}
}

// TestOpenLoopRun_CountsDropsAndChargesCompletedCalls schedules 10 arrivals
// against a cap of 2 and holds both admitted calls until the other 8 have been
// dropped, so the split does not depend on timing.
func TestOpenLoopRun_CountsDropsAndChargesCompletedCalls(t *testing.T) {
	const arrivals, maxInflight = 10, 2
	r := newOpenLoopRun()
	err := r.run(context.Background(), loadharness.PacerConfig{
		Mode:        "open",
		Schedule:    loadharness.ScheduleConstant,
		RateRPS:     100_000,
		MaxInflight: maxInflight,
		MaxRequests: arrivals,
	}, true, func(ctx context.Context, _ int, _ uint64, _ time.Time) loadharness.RequestOutcome {
		for r.dropped.Load() < arrivals-maxInflight {
			if ctx.Err() != nil { // the pacer gave up draining: drops went uncounted
				return loadharness.RequestOutcome{UnexpectedError: true}
			}
			time.Sleep(100 * time.Microsecond)
		}
		return loadharness.RequestOutcome{Succeeded: true}
	})
	if err != nil {
		t.Fatal(err)
	}
	if c, d := r.completed.Load(), r.dropped.Load(); c != maxInflight || d != arrivals-maxInflight {
		t.Fatalf("completed=%d dropped=%d, want %d and %d", c, d, maxInflight, arrivals-maxInflight)
	}

	r.wallNS, r.cpuNS, r.mallocs, r.allocBytes = 1000, 600, 40, 800
	m := r.metrics()
	for unit, want := range map[string]float64{
		"ns/op": 500, "cpu-ns/op": 300, "allocs/op": 20, "B/op": 400, "drop-ratio": 0.8,
	} {
		if got := m[unit]; got != want {
			t.Errorf("%s = %v, want %v (per completed call)", unit, got, want)
		}
	}
}

func TestTailLatency_SubprocessIsolationAndMetrics(t *testing.T) {
	if loadharness.IsIsolatedSubprocess(tailLatencyChildEnvKey) {
		return
	}
	res64, err := loadharness.RunIsolatedBenchmark(
		context.Background(),
		tailLatencyChildEnvKey,
		tailLatencyResultEnvKey,
		"^BenchmarkAdversarialTailLatency$/^conc64$",
		1,
	)
	if err != nil {
		t.Fatalf("RunIsolatedBenchmark(conc64): %v", err)
	}
	res256, err := loadharness.RunIsolatedBenchmark(
		context.Background(),
		tailLatencyChildEnvKey,
		tailLatencyResultEnvKey,
		"^BenchmarkAdversarialTailLatency$/^conc256$",
		1,
	)
	if err != nil {
		t.Fatalf("RunIsolatedBenchmark(conc256): %v", err)
	}

	parentPID := os.Getpid()
	if res64.PID == 0 || res64.PID == parentPID {
		t.Errorf("conc64 PID = %d, want fresh subprocess != parent %d", res64.PID, parentPID)
	}
	if res256.PID == 0 || res256.PID == parentPID {
		t.Errorf("conc256 PID = %d, want fresh subprocess != parent %d", res256.PID, parentPID)
	}
	if res64.PID == res256.PID {
		t.Errorf("conc64 and conc256 shared PID %d; peak-threads requires distinct subprocesses", res64.PID)
	}
	for name, res := range map[string]loadharness.SubprocessResult{"conc64": res64, "conc256": res256} {
		for _, unit := range []string{"p50-ns", "p95-ns", "p99-ns", "p99.9-ns", "ns/op", "cpu-ns/op", "allocs/op", "B/op", "drop-ratio", "peak-threads", "concurrency"} {
			if _, ok := res.Metrics[unit]; !ok {
				t.Errorf("%s missing metric %q", name, unit)
			}
		}
		if res.Metrics["peak-threads"] <= 0 {
			t.Errorf("%s peak-threads = %v, want > 0", name, res.Metrics["peak-threads"])
		}
	}
}

func TestLargePayload_ByteAccountingAndPreallocArm(t *testing.T) {
	out := runBenchSubprocess(t, "^BenchmarkAdversarialLargePayload$/^(RoundTrip|RoundTripPrealloc|Mode16Allocated|ChunkedStream)$/1MiB$")
	const oneMiB = float64(1 << 20)

	cases := []struct {
		arm       string
		wantBytes float64
	}{
		{arm: "BenchmarkAdversarialLargePayload/RoundTrip/1MiB", wantBytes: 2 * oneMiB},
		{arm: "BenchmarkAdversarialLargePayload/RoundTripPrealloc/1MiB", wantBytes: 2 * oneMiB},
		{arm: "BenchmarkAdversarialLargePayload/Mode16Allocated/1MiB", wantBytes: oneMiB},
		{arm: "BenchmarkAdversarialLargePayload/ChunkedStream/1MiB", wantBytes: 2 * oneMiB},
	}

	for _, tc := range cases {
		m := parseBenchMetrics(t, out, tc.arm)
		nsPerOp, okNS := m["ns/op"]
		mbPerSec, okMB := m["MB/s"]
		if !okNS || !okMB || nsPerOp <= 0 || mbPerSec <= 0 {
			t.Fatalf("%s missing ns/op or MB/s: %+v\n%s", tc.arm, m, out)
		}
		if _, ok := m["cpu-ns/op"]; !ok {
			t.Errorf("%s missing cpu-ns/op", tc.arm)
		}
		// Go testing prints MB/s as decimal megabytes (1e6 bytes/s):
		// bytesPerOp = MB/s * 1e6 * (ns/op / 1e9) = MB/s * ns/op / 1e3.
		gotBytes := mbPerSec * nsPerOp / 1e3
		relErr := math.Abs(gotBytes-tc.wantBytes) / tc.wantBytes
		if relErr > 0.02 {
			t.Errorf("%s implied bytes/op = %.0f, want %.0f (relErr=%.4f)", tc.arm, gotBytes, tc.wantBytes, relErr)
		}
	}
}

func TestDeadlineStormAndPanicFirewall_ReportCPUNsPerOp(t *testing.T) {
	stormOut := runBenchSubprocess(t, "^BenchmarkAdversarialDeadlineStorm$")
	for _, arm := range []string{
		"BenchmarkAdversarialDeadlineStorm/CooperativeMode5",
		"BenchmarkAdversarialDeadlineStorm/NonCooperativeMode9",
	} {
		m := parseBenchMetrics(t, stormOut, arm)
		for _, unit := range []string{"cpu-ns/op", "drop-ratio"} {
			if _, ok := m[unit]; !ok {
				t.Errorf("%s missing %s in:\n%s", arm, unit, stormOut)
			}
		}
	}

	panicOut := runBenchSubprocess(t, "^BenchmarkAdversarialPanicFirewall$/^Mode1Plain$")
	m := parseBenchMetrics(t, panicOut, "BenchmarkAdversarialPanicFirewall/Mode1Plain")
	if _, ok := m["cpu-ns/op"]; !ok {
		t.Errorf("BenchmarkAdversarialPanicFirewall/Mode1Plain missing cpu-ns/op in:\n%s", panicOut)
	}
}
