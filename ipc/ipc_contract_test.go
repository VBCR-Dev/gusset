package ipc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/bharathvbcr/gusset"
	"github.com/bharathvbcr/gusset/internal/ipccore"
)

// TestRetainedShmTicketSurvivesWorkerCrash verifies Defect 1: a completed
// large-payload (>4 KiB) ticket stored on a worker generation remains readable
// via WaitBuffer even after the worker is SIGKILLed and CleanupWorkerShm runs.
func TestRetainedShmTicketSurvivesWorkerCrash(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	retired := make(chan RetireEvent, 4)
	sup, err := Supervise(ctx, func() (*exec.Cmd, error) {
		return newWorkerCmd("GUSSET_IPC_TEST_ECHO=1"), nil
	}, Policy{
		MaxRestarts:  3,
		Window:       time.Minute,
		StartTimeout: 5 * time.Second,
		StallTimeout: 5 * time.Second,
		OnRetire:     func(ev RetireEvent) { retired <- ev },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sup.Close() }()

	const payloadSize = 64 * 1024
	want := bytes.Repeat([]byte{0xA5, 0x5A, 0x3C, 0xC3}, payloadSize/4)
	inBuf, err := sup.NewBuffer(payloadSize)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = inBuf.Free() }()
	if err := inBuf.Write(func(dst []byte) error {
		copy(dst, want)
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	ticket, err := sup.Submit(ctx, inBuf)
	if err != nil {
		t.Fatal(err)
	}

	// Wait until the worker's response frame has been read and stored in
	// Proc.Tickets (uncollected) before killing the worker.
	sup.core.Mu.Lock()
	ref := sup.core.Tickets[ticket]
	genProc := ref.Gen.Proc
	childID := ref.Child
	pid := genProc.Cmd.Process.Pid
	sup.core.Mu.Unlock()

	var shmFile string
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		genProc.Mu.Lock()
		tk := genProc.Tickets[childID]
		if tk != nil && tk.Res != nil {
			if tk.Res.ShmRef != nil {
				shmFile = tk.Res.ShmRef.File
			}
			genProc.Mu.Unlock()
			break
		}
		genProc.Mu.Unlock()
		time.Sleep(5 * time.Millisecond)
	}
	if shmFile == "" {
		t.Fatal("expected completed large-payload ticket to store an SHM response file")
	}

	// Kill the worker and wait for retirement + CleanupWorkerShm to finish.
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	select {
	case <-retired:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for worker retirement after SIGKILL")
	}
	select {
	case <-ref.Gen.Settled:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for retired generation to settle")
	}

	// WaitBuffer MUST still succeed without ENOENT and return the exact bytes.
	outBuf, err := sup.WaitBuffer(ctx, ticket)
	if err != nil {
		t.Fatalf("WaitBuffer on retained post-crash SHM ticket failed: %v", err)
	}
	var got []byte
	if err := outBuf.Read(func(src []byte) error {
		got = append([]byte(nil), src...)
		return nil
	}); err != nil {
		t.Fatalf("outBuf.Read: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("WaitBuffer payload mismatch: got %d bytes, want %d bytes", len(got), len(want))
	}
	if err := outBuf.Free(); err != nil {
		t.Fatalf("outBuf.Free: %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(sup.shm.Dir(), shmFile)); !os.IsNotExist(statErr) {
		t.Fatalf("expected SHM file %s to be unlinked after WaitBuffer+Free, stat err=%v", shmFile, statErr)
	}
}

// TestPlannedRecycleDoesNotExhaustRestartBudget verifies Defect 2: planned
// recycles (Supervisor.Recycle and MemoryPolicy.RecycleOnLimit) do not spend
// fault-restart budget or trip CircuitOpen, while real crashes still do.
func TestPlannedRecycleDoesNotExhaustRestartBudget(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	telFile := filepath.Join(t.TempDir(), "telemetry.json")
	sup, err := Supervise(ctx, func() (*exec.Cmd, error) {
		return newWorkerCmd(
			"GUSSET_IPC_TEST_ECHO=1",
			workerTelFileEnv+"="+telFile,
			workerTelIntEnv+"=30",
		), nil
	}, Policy{
		MaxRestarts:  2,
		Window:       time.Minute,
		StartTimeout: 5 * time.Second,
		StallTimeout: 5 * time.Second,
		Memory: MemoryPolicy{
			MaxHostHeapBytes: 100 << 20,
			RecycleOnLimit:   true,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sup.Close() }()

	// 1. Run 5 proactive Supervisor.Recycle cycles (> MaxRestarts=2).
	for i := range 5 {
		if _, err := sup.Call(ctx, []byte("ping")); err != nil {
			t.Fatalf("Call before recycle %d: %v", i, err)
		}
		if err := sup.Recycle("proactive"); err != nil {
			t.Fatalf("Recycle %d: %v", i, err)
		}
	}
	if _, err := sup.Call(ctx, []byte("after-recycles")); err != nil {
		t.Fatalf("Call after 5 recycles failed: %v", err)
	}
	st := sup.Stats()
	if st.CircuitOpen {
		t.Fatalf("CircuitOpen = true after 5 planned recycles; want false (stats=%+v)", st)
	}
	if st.RestartsInWindow != 0 {
		t.Fatalf("RestartsInWindow = %d after 5 planned recycles; want 0", st.RestartsInWindow)
	}

	// 2. Trigger a MemoryPolicy RecycleOnLimit recycle via telemetry breach.
	genBeforeMem := sup.Generation()
	raw, _ := json.Marshal(Telemetry{HostHeapLiveBytes: 200 << 20})
	if err := os.WriteFile(telFile, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if sup.Generation() == 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	_ = os.Remove(telFile)
	if _, err := sup.Call(ctx, []byte("after-mem-recycle")); err != nil {
		t.Fatalf("Call after MemoryPolicy recycle failed: %v", err)
	}
	if sup.Generation() <= genBeforeMem {
		t.Fatalf("expected generation to advance past %d after memory recycle, got %d", genBeforeMem, sup.Generation())
	}
	st = sup.Stats()
	if st.CircuitOpen || st.RestartsInWindow != 0 {
		t.Fatalf("MemoryPolicy recycle spent fault budget: stats=%+v", st)
	}

	// 3. Real crashes (SIGKILL) MUST still spend budget and open the circuit.
	for range 3 {
		_, _ = sup.Call(ctx, []byte{faultKillByte})
		time.Sleep(50 * time.Millisecond)
	}
	_, err = sup.Call(ctx, []byte("after-crashes"))
	if !errors.Is(err, ErrBudgetExhausted) {
		t.Fatalf("expected ErrBudgetExhausted after real crashes, got %v", err)
	}
	if !sup.Stats().CircuitOpen {
		t.Fatal("expected CircuitOpen = true after real crashes exhausted MaxRestarts")
	}
}

// TestControlPipeWatchdogRetiresStoppedWorker verifies Defect 3a: a SIGSTOPped
// ipc worker is retired within StallTimeout by the control-pipe read-deadline
// watchdog and transparently replaced on the next Call.
func TestControlPipeWatchdogRetiresStoppedWorker(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	retired := make(chan RetireEvent, 4)
	sup, err := Supervise(ctx, func() (*exec.Cmd, error) {
		return newWorkerCmd("GUSSET_IPC_TEST_ECHO=1", workerTelIntEnv+"=40"), nil
	}, Policy{
		MaxRestarts:  3,
		Window:       time.Minute,
		StartTimeout: 5 * time.Second,
		StallTimeout: 300 * time.Millisecond,
		OnRetire:     func(ev RetireEvent) { retired <- ev },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sup.Close() }()

	if _, err := sup.Call(ctx, []byte("warm")); err != nil {
		t.Fatalf("warm Call: %v", err)
	}
	sup.core.Mu.Lock()
	pid := sup.core.Live.Proc.Cmd.Process.Pid
	sup.core.Mu.Unlock()

	if err := syscall.Kill(pid, syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = syscall.Kill(pid, syscall.SIGCONT)
		_ = syscall.Kill(pid, syscall.SIGKILL)
	})

	start := time.Now()
	select {
	case ev := <-retired:
		if ev.Cause != "unresponsive" {
			t.Fatalf("retire cause = %q; want %q", ev.Cause, "unresponsive")
		}
		if elapsed := time.Since(start); elapsed > 3*time.Second {
			t.Fatalf("SIGSTOP retirement took %v; expected near StallTimeout", elapsed)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for control-pipe watchdog to retire SIGSTOPped worker")
	}

	out, err := sup.Call(ctx, []byte("recovered"))
	if err != nil {
		t.Fatalf("Call on replacement generation failed: %v", err)
	}
	if string(out) != "recovered" {
		t.Fatalf("got %q, want %q", out, "recovered")
	}
	if sup.Generation() < 2 {
		t.Fatalf("expected generation >= 2 after recovery, got %d", sup.Generation())
	}
}

// TestPartialPoolStallRetiresWedgedWorker verifies Defect 3b: with poolSize=2
// and 1 cancelled wedged ticket (leaving 1 permit free) and zero frame
// progress, ipc's partial-pool stall detector retires the worker within
// StallTimeout.
func TestPartialPoolStallRetiresWedgedWorker(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	retired := make(chan RetireEvent, 4)
	sup, err := Supervise(ctx, func() (*exec.Cmd, error) {
		return newWorkerCmd(
			"GUSSET_IPC_TEST_ECHO=1",
			workerPoolEnv+"=2",
			workerWedgeMsEnv+"=30000",
			workerTelIntEnv+"=50",
		), nil
	}, Policy{
		MaxRestarts:  3,
		Window:       time.Minute,
		StartTimeout: 5 * time.Second,
		StallTimeout: 300 * time.Millisecond,
		OnRetire:     func(ev RetireEvent) { retired <- ev },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sup.Close() }()

	wctx, wcancel := context.WithTimeout(ctx, 50*time.Millisecond)
	_, err = sup.Call(wctx, []byte{faultWedgeByte})
	wcancel()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("wedged Call err = %v; want DeadlineExceeded", err)
	}

	select {
	case ev := <-retired:
		if ev.Cause != "unresponsive" {
			t.Fatalf("retire cause = %q; want %q", ev.Cause, "unresponsive")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for partial-pool stall retirement")
	}
}

// TestPartialPoolHealthyTrafficDoesNotFalseRetire is the counter-test for
// partial-pool stall detection: with poolSize=2 and 1 cancelled ticket,
// continuous healthy completions on slot 2 advance Proc.Frames and prevent
// false retirement over 2x StallTimeout.
func TestPartialPoolHealthyTrafficDoesNotFalseRetire(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	var retired atomic.Int32
	sup, err := Supervise(ctx, func() (*exec.Cmd, error) {
		return newWorkerCmd(
			"GUSSET_IPC_TEST_ECHO=1",
			workerPoolEnv+"=2",
			workerWedgeMsEnv+"=30000",
			workerTelIntEnv+"=50",
		), nil
	}, Policy{
		MaxRestarts:  3,
		Window:       time.Minute,
		StartTimeout: 5 * time.Second,
		StallTimeout: 350 * time.Millisecond,
		OnRetire:     func(RetireEvent) { retired.Add(1) },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sup.Close() }()

	// Wedge slot 1 and cancel its Wait so slot 1 is a cancelled ticket.
	wctx, wcancel := context.WithTimeout(ctx, 40*time.Millisecond)
	_, err = sup.Call(wctx, []byte{faultWedgeByte})
	wcancel()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("wedged Call err = %v; want DeadlineExceeded", err)
	}

	// Keep sending healthy traffic on slot 2 for > 2x StallTimeout.
	end := time.Now().Add(750 * time.Millisecond)
	for time.Now().Before(end) {
		out, err := sup.Call(ctx, []byte("healthy"))
		if err != nil {
			t.Fatalf("healthy Call on slot 2 failed: %v", err)
		}
		if string(out) != "healthy" {
			t.Fatalf("got %q, want %q", out, "healthy")
		}
		time.Sleep(50 * time.Millisecond)
	}
	if retired.Load() != 0 || sup.Generation() != 1 {
		t.Fatalf("false retirement occurred: retired=%d generation=%d", retired.Load(), sup.Generation())
	}
}

// TestServeRejectsMalformedFramesFailClosed verifies Defect 4: ServeWithOptions
// fails closed on req.ID == 0, len(req.In) > maxInput, duplicate req.ID, and
// len(cancels) >= poolSize.
func TestServeRejectsMalformedFramesFailClosed(t *testing.T) {
	runCase := func(t *testing.T, pool int, send func(w io.Writer)) error {
		t.Helper()
		pr, pw := io.Pipe()
		var outBuf bytes.Buffer
		done := make(chan error, 1)
		// Blocking caller keeps submitted requests in flight until cancelled.
		caller := &blockingServeCaller{started: make(chan uint64, 4)}
		go func() {
			done <- ServeWithOptions(pr, &outBuf, caller, pool, ServeOptions{})
		}()
		send(pw)
		_ = pw.Close()
		select {
		case err := <-done:
			return err
		case <-time.After(3 * time.Second):
			t.Fatal("ServeWithOptions did not exit")
			return nil
		}
	}

	t.Run("zero_id", func(t *testing.T) {
		err := runCase(t, 2, func(w io.Writer) {
			_ = ipccore.WriteJSONFrame(w, &ipccore.Request{Op: ipccore.OpSubmit, ID: 0, In: []byte("a")}, ipccore.MaxJSONRequestFrame)
		})
		if err == nil || !strings.Contains(err.Error(), "id 0") {
			t.Fatalf("got err=%v; want submit id 0 error", err)
		}
	})

	t.Run("oversized_inline", func(t *testing.T) {
		err := runCase(t, 2, func(w io.Writer) {
			big := make([]byte, ipccore.InProcInlineLimit+1)
			_ = ipccore.WriteJSONFrame(w, &ipccore.Request{Op: ipccore.OpSubmit, ID: 1, In: big}, ipccore.MaxJSONRequestFrame)
		})
		if err == nil || !strings.Contains(err.Error(), "exceeds") {
			t.Fatalf("got err=%v; want inline input exceeds limit error", err)
		}
	})

	t.Run("duplicate_id", func(t *testing.T) {
		err := runCase(t, 2, func(w io.Writer) {
			_ = ipccore.WriteJSONFrame(w, &ipccore.Request{Op: ipccore.OpSubmit, ID: 7, In: []byte("a")}, ipccore.MaxJSONRequestFrame)
			_ = ipccore.WriteJSONFrame(w, &ipccore.Request{Op: ipccore.OpSubmit, ID: 7, In: []byte("b")}, ipccore.MaxJSONRequestFrame)
		})
		if err == nil || !strings.Contains(err.Error(), "duplicate") {
			t.Fatalf("got err=%v; want duplicate in-flight id error", err)
		}
	})

	t.Run("pool_overflow", func(t *testing.T) {
		err := runCase(t, 1, func(w io.Writer) {
			_ = ipccore.WriteJSONFrame(w, &ipccore.Request{Op: ipccore.OpSubmit, ID: 1, In: []byte("a")}, ipccore.MaxJSONRequestFrame)
			_ = ipccore.WriteJSONFrame(w, &ipccore.Request{Op: ipccore.OpSubmit, ID: 2, In: []byte("b")}, ipccore.MaxJSONRequestFrame)
		})
		if err == nil || !strings.Contains(err.Error(), "exceed pool size") {
			t.Fatalf("got err=%v; want pool size overflow error", err)
		}
	})
}

type blockingServeCaller struct {
	started chan uint64
}

func (b *blockingServeCaller) Call(ctx context.Context, in []byte) ([]byte, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func (b *blockingServeCaller) Submit(ctx context.Context, in any) (uint64, error) {
	select {
	case b.started <- 1:
	default:
	}
	<-ctx.Done()
	return 0, ctx.Err()
}

func (b *blockingServeCaller) Wait(ctx context.Context, ticket uint64) ([]byte, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func (b *blockingServeCaller) Discard(ticket uint64) error { return nil }
func (b *blockingServeCaller) Close() error                { return nil }

// TestBufferReadWriteLockSafetyAndInFlightGuard verifies Requirement 7:
// (*Buffer).Read and (*Buffer).Write are race-free under concurrent Free() and
// Write returns gusset.ErrBufferInFlight while the buffer is submitted in flight.
func TestBufferReadWriteLockSafetyAndInFlightGuard(t *testing.T) {
	pool, err := newShmPool(1 << 20)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	// 1. Concurrent Read/Write vs Free under -race.
	buf, err := pool.allocBuffer(4096)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 200 {
				_ = buf.Read(func(src []byte) error {
					_ = len(src)
					return nil
				})
			}
		})
		wg.Go(func() {
			for range 200 {
				_ = buf.Write(func(dst []byte) error {
					if len(dst) > 0 {
						dst[0] = 1
					}
					return nil
				})
			}
		})
	}
	time.Sleep(5 * time.Millisecond)
	if err := buf.Free(); err != nil {
		t.Fatalf("buf.Free: %v", err)
	}
	wg.Wait()
	if err := buf.Read(func([]byte) error { return nil }); err == nil || !strings.Contains(err.Error(), "freed") {
		t.Fatalf("Read after Free = %v; want freed error", err)
	}
	if err := buf.Write(func([]byte) error { return nil }); err == nil || !strings.Contains(err.Error(), "freed") {
		t.Fatalf("Write after Free = %v; want freed error", err)
	}

	// 2. Write returns ErrBufferInFlight while submitted in flight, then succeeds after completion.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	p, err := Start(ctx, newWorkerCmd("GUSSET_IPC_TEST_ECHO=1", workerWedgeMsEnv+"=250"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()

	inBuf, err := p.NewBuffer(8192)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = inBuf.Free() }()
	if err := inBuf.Write(func(dst []byte) error {
		dst[0] = faultWedgeByte
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	ticket, err := p.Submit(ctx, inBuf)
	if err != nil {
		t.Fatal(err)
	}
	if err := inBuf.Write(func(dst []byte) error {
		dst[1] = 0x99
		return nil
	}); !errors.Is(err, gusset.ErrBufferInFlight) {
		t.Fatalf("Write while in flight = %v; want ErrBufferInFlight", err)
	}
	_, _ = p.Wait(ctx, ticket)
	if err := inBuf.Write(func(dst []byte) error {
		dst[1] = 0x42
		return nil
	}); err != nil {
		t.Fatalf("Write after completion failed: %v", err)
	}
}

// BenchmarkIPCSHM64K measures 64 KiB shared-memory round-trips through ipc.Proc.
func BenchmarkIPCSHM64K(b *testing.B) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	p, err := Start(ctx, newWorkerCmd("GUSSET_IPC_TEST_ECHO=1"))
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = p.Close() }()

	const size = 64 * 1024
	inBuf, err := p.NewBuffer(size)
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = inBuf.Free() }()
	if err := inBuf.Write(func(dst []byte) error {
		for i := range dst {
			dst[i] = byte(i)
		}
		return nil
	}); err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		tk, err := p.Submit(ctx, inBuf)
		if err != nil {
			b.Fatal(err)
		}
		outBuf, err := p.WaitBuffer(ctx, tk)
		if err != nil {
			b.Fatal(err)
		}
		if err := outBuf.Free(); err != nil {
			b.Fatal(err)
		}
	}
}
