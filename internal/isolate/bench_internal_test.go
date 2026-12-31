package isolate

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"log/slog"
	"math/bits"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/bharathvbcr/gusset"
)

// The isolate benchmarks run through the same worker process the tests use:
// TestMain turns this test binary into the worker when workerEnv is set, and
// supHarness.factory builds that command. A benchmark cannot call newHarness,
// which takes a *testing.T, so it builds the harness value directly. factory
// reads none of the fields a *testing.T would fill.
//
// Every figure here includes the pipe round trip to a separate process. The
// gated echo benchmarks (BenchmarkProcCallEcho, BenchmarkSupervisorCallEcho)
// track isolate's own regression baseline independently of BenchmarkCallNoopBare,
// while BenchmarkCrossoverSerial and BenchmarkCrossoverParallel below measure
// the IsolateIPC arm on the identical rs_spin workSizes used by
// bench/seed/go/crossover_test.go so docs/choosing.md compares PureGo, RawCgo,
// SemCgo, Gusset, and IsolateIPC side by side (`make bench-crossover`).

var benchEcho = []byte{0, 0x42}

// BenchmarkProcCallEcho is one Proc.Call round trip: frame out over the pipe,
// the worker's diagnostic echo (mode 0), frame back.
func BenchmarkProcCallEcho(b *testing.B) {
	h := &supHarness{}
	cmd, err := h.factory()
	if err != nil {
		b.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	p, err := Start(ctx, cmd)
	if err != nil {
		b.Fatalf("Start: %v\nworker stderr:\n%s", err, h.stderr[0].String())
	}
	defer func() { _ = p.close(5 * time.Second) }()

	call := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		out, err := p.Call(call, benchEcho)
		if err != nil || !bytes.Equal(out, benchEcho) {
			b.Fatalf("Call = %v, %v", out, err)
		}
	}
}

// startBenchSupervisor starts a supervisor over the test worker with a restart
// budget no run can spend: one restart per iteration, and the window outlasts
// the run. The first Call has returned when it does, so a generation is live.
func startBenchSupervisor(b *testing.B, restarts int) *supHarness {
	b.Helper()
	h := &supHarness{}
	ctx, cancel := context.WithCancel(context.Background())
	s, err := Supervise(ctx, h.factory, Policy{MaxRestarts: restarts, Window: time.Hour})
	if err != nil {
		cancel()
		b.Fatal(err)
	}
	h.s = s
	b.Cleanup(func() {
		_ = s.Close()
		cancel()
	})
	call, stop := context.WithTimeout(context.Background(), 30*time.Second)
	defer stop()
	if out, err := s.Call(call, benchEcho); err != nil || !bytes.Equal(out, benchEcho) {
		b.Fatalf("first Call = %v, %v", out, err)
	}
	return h
}

// BenchmarkSupervisorCallEcho is one Supervisor.Call round trip on a live
// generation: Proc.Call plus the supervisor's generation lookup and ticket
// bookkeeping.
func BenchmarkSupervisorCallEcho(b *testing.B) {
	h := startBenchSupervisor(b, 1)
	call := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		out, err := h.s.Call(call, benchEcho)
		if err != nil || !bytes.Equal(out, benchEcho) {
			b.Fatalf("Call = %v, %v", out, err)
		}
	}
}

// BenchmarkSupervisorRestart is the cost of one restart: SIGKILL the live
// worker, then Call until the replacement answers. The timed region holds the
// kill, the supervisor noticing the death, the new process starting, its
// handshake, and the Call that rode it out.
//
// A Call that lands on the dying generation before the supervisor has retired
// it returns an error and is retried at once; those are reported as
// failed-calls/op rather than hidden, and the run fails if one iteration cannot
// get an answer in 30 s or if one death started more than one process.
func BenchmarkSupervisorRestart(b *testing.B) {
	// Each retirement logs a warning through slog's default logger. Go prints
	// a benchmark's name before running it, so a log line landing in between
	// splits the result row and the recorder cannot parse it.
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.DiscardHandler))
	defer slog.SetDefault(prev)
	h := startBenchSupervisor(b, b.N+8)
	b.ReportAllocs()
	b.ResetTimer()
	failed := 0
	for i := 0; i < b.N; i++ {
		old := pidOf(h.s)
		if old == 0 {
			b.Fatal("no live worker to kill")
		}
		before := h.starts.Load()
		if err := syscall.Kill(old, syscall.SIGKILL); err != nil {
			b.Fatal(err)
		}
		deadline := time.Now().Add(30 * time.Second)
		for {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			out, err := h.s.Call(ctx, benchEcho)
			cancel()
			if err == nil && bytes.Equal(out, benchEcho) && pidOf(h.s) != old {
				break
			}
			if isBudget(err) {
				b.Fatalf("restart budget spent at iteration %d: %v", i, err)
			}
			failed++
			if time.Now().After(deadline) {
				b.Fatalf("no answer after killing %d: %v", old, err)
			}
			runtime.Gosched()
		}
		if got := h.starts.Load(); got != before+1 {
			b.Fatalf("starts %d -> %d after one kill; want exactly one replacement", before, got)
		}
	}
	b.StopTimer()
	b.ReportMetric(float64(failed)/float64(b.N), "failed-calls/op")
}

// BenchmarkProcCallPayloadScaling measures Proc.Call latency and host heap
// allocations across 64 B, 4 KiB, 64 KiB, 256 KiB, and 1 MiB responses
// generated by diagnostic mode 16.
func BenchmarkProcCallPayloadScaling(b *testing.B) {
	sizes := []struct {
		name string
		n    int
	}{
		{"64B", 64},
		{"4KiB", 4 << 10},
		{"64KiB", 64 << 10},
		{"256KiB", 256 << 10},
		{"1MiB", 1 << 20},
	}

	h := &supHarness{}
	cmd, err := h.factory()
	if err != nil {
		b.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	p, err := Start(ctx, cmd)
	if err != nil {
		b.Fatalf("Start: %v\nworker stderr:\n%s", err, h.stderr[0].String())
	}
	defer func() { _ = p.close(5 * time.Second) }()

	call := context.Background()
	for _, tc := range sizes {
		b.Run(tc.name, func(b *testing.B) {
			req := make([]byte, 5)
			req[0] = 16 // diagnostic mode 16: generate u32 LE bytes
			binary.LittleEndian.PutUint32(req[1:5], uint32(tc.n))

			// Warmup and verify response length before timing.
			out, err := p.Call(call, req)
			if err != nil || len(out) != tc.n {
				b.Fatalf("warmup Call(%s) = len %d, %v", tc.name, len(out), err)
			}

			b.SetBytes(int64(tc.n))
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				out, err := p.Call(call, req)
				if err != nil || len(out) != tc.n {
					b.Fatalf("Call(%s) = len %d, %v", fmt.Sprintf("%dB", tc.n), len(out), err)
				}
			}
		})
	}
}

// crossoverWorkSizes mirrors bench/seed/go/crossover_test.go's workSizes so
// IsolateIPC is measured on the exact same rs_spin iteration counts as the
// in-process transports.
var crossoverWorkSizes = []uint32{0, 1_000, 1_450, 10_000, 14_500, 100_000, 1_000_000}

func spinPayload(iters uint32) []byte {
	p := make([]byte, 5)
	p[0] = 11
	binary.LittleEndian.PutUint32(p[1:], iters)
	return p
}

func crossoverWorkLabel(iters uint32) string {
	if iters == 0 {
		return "noop"
	}
	return fmt.Sprintf("%dit", iters)
}

func crossoverPoolSize() int {
	n := min(max(runtime.GOMAXPROCS(0), 1), gusset.MaxPoolSize)
	return n
}

// isolateCPUTimeNS returns parent-process CPU time (user + system) via
// syscall.RUSAGE_SELF. IsolateIPC's cpu-ns/op therefore measures parent-process
// CPU time only and excludes the live worker child process (POSIX
// RUSAGE_CHILDREN only accrues after a child exits and is reaped).
func isolateCPUTimeNS() int64 {
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil {
		return 0
	}
	return ru.Utime.Nano() + ru.Stime.Nano()
}

// expectedSpinChecksum computes the exact rs_spin / diagnostic mode 11
// integer loop checksum so IsolateIPC arms verify result parity inside the
// timed loop just like the in-process crossover baselines.
func expectedSpinChecksum(iters uint64) uint64 {
	var acc uint64
	for i := range iters {
		acc += (i * i) ^ bits.RotateLeft64(acc, 7)
	}
	return acc
}

func verifySpinResult(res []byte, want uint64) error {
	if len(res) != 8 {
		return fmt.Errorf("spin result length = %d, want 8", len(res))
	}
	if got := binary.LittleEndian.Uint64(res); got != want {
		return fmt.Errorf("spin checksum = %#x, want %#x", got, want)
	}
	return nil
}

func startCrossoverProc(b *testing.B, pool int) *Proc {
	b.Helper()
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(),
		workerEnv+"=1",
		workerPoolEnv+"="+strconv.Itoa(pool),
	)
	var stderr lockedBuffer
	cmd.Stderr = &stderr
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	p, err := Start(ctx, cmd)
	if err != nil {
		b.Fatalf("Start: %v\nworker stderr:\n%s", err, stderr.String())
	}
	b.Cleanup(func() { _ = p.close(5 * time.Second) })
	return p
}

// BenchmarkCrossoverSerial measures the out-of-process pipe transports
// (DirectIPC and IsolateIPC) on the same spinPayload work sizes as
// bench/seed/go's serial crossover sweep. Reported cpu-ns/op reflects
// parent-process CPU time (syscall.RUSAGE_SELF).
func BenchmarkCrossoverSerial(b *testing.B) {
	for _, iters := range crossoverWorkSizes {
		name := crossoverWorkLabel(iters)
		b.Run("DirectIPC/"+name, func(b *testing.B) {
			p := startDirectProc(b, 1)
			want := expectedSpinChecksum(uint64(iters))
			warm, err := p.Call(uint64(iters))
			if err != nil {
				b.Fatalf("warm-up Call failed: %v", err)
			}
			if warm != want {
				b.Fatalf("warm-up Call parity mismatch: got %#x, want %#x", warm, want)
			}

			b.ReportAllocs()
			b.ResetTimer()
			startCPU := isolateCPUTimeNS()
			for range b.N {
				got, err := p.Call(uint64(iters))
				if err != nil {
					b.Fatalf("Call failed: %v", err)
				}
				if got != want {
					b.Fatalf("Call parity mismatch: got %#x, want %#x", got, want)
				}
			}
			b.StopTimer()
			b.ReportMetric(float64(isolateCPUTimeNS()-startCPU)/float64(b.N), "cpu-ns/op")
		})

		b.Run("IsolateIPC/"+name, func(b *testing.B) {
			p := startCrossoverProc(b, crossoverPoolSize())
			ctx := context.Background()
			payload := spinPayload(iters)
			want := expectedSpinChecksum(uint64(iters))
			warm, err := p.Call(ctx, payload)
			if err != nil {
				b.Fatalf("warm-up Call failed: %v", err)
			}
			if err := verifySpinResult(warm, want); err != nil {
				b.Fatalf("warm-up Call parity mismatch: %v", err)
			}

			b.ReportAllocs()
			b.ResetTimer()
			startCPU := isolateCPUTimeNS()
			for i := 0; i < b.N; i++ {
				res, err := p.Call(ctx, payload)
				if err != nil {
					b.Fatalf("Call failed: %v", err)
				}
				if len(res) != 8 || binary.LittleEndian.Uint64(res) != want {
					b.Fatalf("Call parity mismatch: %v", verifySpinResult(res, want))
				}
			}
			b.StopTimer()
			b.ReportMetric(float64(isolateCPUTimeNS()-startCPU)/float64(b.N), "cpu-ns/op")
		})
	}
}

// BenchmarkCrossoverParallel measures the out-of-process pipe transports
// (DirectIPC and IsolateIPC) under GOMAXPROCS concurrent callers on the same
// spinPayload work sizes as bench/seed/go's parallel crossover sweep. Reported
// cpu-ns/op reflects parent-process CPU time (syscall.RUSAGE_SELF).
func BenchmarkCrossoverParallel(b *testing.B) {
	for _, iters := range crossoverWorkSizes {
		name := crossoverWorkLabel(iters)
		b.Run("DirectIPC/"+name, func(b *testing.B) {
			p := startDirectProc(b, crossoverPoolSize())
			want := expectedSpinChecksum(uint64(iters))
			warm, err := p.Call(uint64(iters))
			if err != nil {
				b.Fatalf("warm-up Call failed: %v", err)
			}
			if warm != want {
				b.Fatalf("warm-up Call parity mismatch: got %#x, want %#x", warm, want)
			}

			before := gusset.Threads()
			b.ReportAllocs()
			b.ResetTimer()
			startCPU := isolateCPUTimeNS()
			b.RunParallel(func(pb *testing.PB) {
				for pb.Next() {
					got, err := p.Call(uint64(iters))
					if err != nil {
						b.Errorf("Call failed: %v", err)
						return
					}
					if got != want {
						b.Errorf("Call parity mismatch: got %#x, want %#x", got, want)
						return
					}
				}
			})
			b.StopTimer()
			b.ReportMetric(float64(isolateCPUTimeNS()-startCPU)/float64(b.N), "cpu-ns/op")
			b.ReportMetric(float64(gusset.Threads()-before), "Δthreads")
		})

		b.Run("IsolateIPC/"+name, func(b *testing.B) {
			p := startCrossoverProc(b, crossoverPoolSize())
			ctx := context.Background()
			payload := spinPayload(iters)
			want := expectedSpinChecksum(uint64(iters))
			warm, err := p.Call(ctx, payload)
			if err != nil {
				b.Fatalf("warm-up Call failed: %v", err)
			}
			if err := verifySpinResult(warm, want); err != nil {
				b.Fatalf("warm-up Call parity mismatch: %v", err)
			}

			before := gusset.Threads()
			b.ReportAllocs()
			b.ResetTimer()
			startCPU := isolateCPUTimeNS()
			b.RunParallel(func(pb *testing.PB) {
				for pb.Next() {
					res, err := p.Call(ctx, payload)
					if err != nil {
						b.Errorf("Call failed: %v", err)
						return
					}
					if len(res) != 8 || binary.LittleEndian.Uint64(res) != want {
						b.Errorf("Call parity mismatch: %v", verifySpinResult(res, want))
						return
					}
				}
			})
			b.StopTimer()
			b.ReportMetric(float64(isolateCPUTimeNS()-startCPU)/float64(b.N), "cpu-ns/op")
			b.ReportMetric(float64(gusset.Threads()-before), "Δthreads")
		})
	}
}

func stripIsolateBenchCPUSuffix(name string) string {
	idx := strings.LastIndexByte(name, '-')
	if idx < 0 || idx == len(name)-1 {
		return name
	}
	for _, r := range name[idx+1:] {
		if r < '0' || r > '9' {
			return name
		}
	}
	return name[:idx]
}

func TestIsolateCrossoverCPUMetric(t *testing.T) {
	cmd := exec.Command(
		os.Args[0],
		"-test.run=^$",
		"-test.bench=^(BenchmarkCrossoverSerial|BenchmarkCrossoverParallel)/IsolateIPC/noop$",
		"-test.benchtime=1x",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("isolate crossover benchmark failed: %v\n%s", err, out)
	}

	seen := make(map[string]string)
	for _, line := range strings.Split(string(out), "\n") {
		if !strings.HasPrefix(line, "BenchmarkCrossover") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		name := stripIsolateBenchCPUSuffix(fields[0])
		seen[name] = line
		if !strings.Contains(line, "cpu-ns/op") {
			t.Errorf("%s missing cpu-ns/op metric in row: %s", name, line)
		}
	}

	for _, want := range []string{
		"BenchmarkCrossoverSerial/IsolateIPC/noop",
		"BenchmarkCrossoverParallel/IsolateIPC/noop",
	} {
		if _, ok := seen[want]; !ok {
			t.Errorf("missing expected benchmark arm %s\noutput:\n%s", want, out)
		}
	}
}
