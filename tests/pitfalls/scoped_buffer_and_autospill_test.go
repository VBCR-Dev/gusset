package pitfalls_test

import (
	"bytes"
	"context"
	"errors"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/gusset"
	"github.com/bharathvbcr/gusset/internal/hostprobe"
	"github.com/bharathvbcr/gusset/tests/internal/livebytes"
)

// TestPitfall_ScopedBufferReadWriteRacingClose exercises concurrent Buffer.Read
// and Buffer.Write racing Handle.Close under -race and GOGC=1.
//
// Buffer.Bytes released cgoMu and b.mu before returning a raw Rust slice, so a
// concurrent Handle.Close could free the backing memory mid-read/write unless
// adopters maintained a process-global RWMutex. Scoped Read/Write hold
// cgoMu.RLock and b.mu across the callback and keep the *Buffer alive.
func TestPitfall_ScopedBufferReadWriteRacingClose(t *testing.T) {
	for iter := range 20 {
		h, err := gusset.Open(gusset.WithPoolSize(2), gusset.WithDiagnosticEngine())
		if err != nil {
			t.Fatalf("iter %d: Open failed: %v", iter, err)
		}

		const bufSize = 8192
		buf, err := h.NewBuffer(bufSize)
		if err != nil {
			_ = h.Close()
			t.Fatalf("iter %d: NewBuffer failed: %v", iter, err)
		}

		if err := buf.Write(func(dst []byte) error {
			for i := range dst {
				dst[i] = byte(i ^ iter)
			}
			return nil
		}); err != nil {
			_ = buf.Free()
			_ = h.Close()
			t.Fatalf("iter %d: initial Write failed: %v", iter, err)
		}

		var wg sync.WaitGroup
		start := make(chan struct{})

		for g := range 4 {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				<-start
				for i := range 50 {
					var err error
					if id%2 == 0 {
						err = buf.Read(func(src []byte) error {
							if len(src) != bufSize {
								t.Errorf("Read got len %d, want %d", len(src), bufSize)
							}
							var sum byte
							for j := 0; j < len(src); j += 64 {
								sum ^= src[j]
							}
							_ = sum
							return nil
						})
					} else {
						err = buf.Write(func(dst []byte) error {
							if len(dst) != bufSize {
								t.Errorf("Write got len %d, want %d", len(dst), bufSize)
							}
							for j := 0; j < len(dst); j += 64 {
								dst[j] = byte(id + i)
							}
							return nil
						})
					}
					if err != nil {
						if !errors.Is(err, gusset.ErrClosed) {
							t.Errorf("iter %d goroutine %d: unexpected error %v", iter, id, err)
						}
						return
					}
					runtime.Gosched()
				}
			}(g)
		}

		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			runtime.Gosched()
			if err := h.Close(); err != nil {
				t.Errorf("iter %d: Close failed: %v", iter, err)
			}
		}()

		close(start)
		wg.Wait()

		// After Close, both Read and Write must fail with ErrClosed without invoking fn.
		called := false
		if err := buf.Read(func([]byte) error { called = true; return nil }); !errors.Is(err, gusset.ErrClosed) {
			t.Fatalf("iter %d: Read after Close = %v, want ErrClosed", iter, err)
		}
		if err := buf.Write(func([]byte) error { called = true; return nil }); !errors.Is(err, gusset.ErrClosed) {
			t.Fatalf("iter %d: Write after Close = %v, want ErrClosed", iter, err)
		}
		if called {
			t.Fatalf("iter %d: callback invoked after Close", iter)
		}
		_ = buf.Free()
	}
}

// TestPitfall_ScopedBufferEdgeCases checks nil receiver, nil callback, freed
// buffer, callback error propagation, and Go-heap (id == 0) buffer views.
func TestPitfall_ScopedBufferEdgeCases(t *testing.T) {
	var nilBuf *gusset.Buffer
	if err := nilBuf.Read(func([]byte) error { return nil }); !errors.Is(err, gusset.ErrNilBuffer) {
		t.Fatalf("nil Buffer.Read = %v, want ErrNilBuffer", err)
	}
	if err := nilBuf.Write(func([]byte) error { return nil }); !errors.Is(err, gusset.ErrNilBuffer) {
		t.Fatalf("nil Buffer.Write = %v, want ErrNilBuffer", err)
	}

	h, err := gusset.Open(gusset.WithPoolSize(2), gusset.WithDiagnosticEngine())
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer h.Close()

	buf, err := h.NewBuffer(64)
	if err != nil {
		t.Fatalf("NewBuffer failed: %v", err)
	}

	if err := buf.Read(nil); !errors.Is(err, gusset.ErrBadArg) {
		t.Fatalf("Read(nil) = %v, want ErrBadArg", err)
	}
	if err := buf.Write(nil); !errors.Is(err, gusset.ErrBadArg) {
		t.Fatalf("Write(nil) = %v, want ErrBadArg", err)
	}

	sentinel := errors.New("callback boom")
	if err := buf.Write(func([]byte) error { return sentinel }); !errors.Is(err, sentinel) {
		t.Fatalf("Write error propagation = %v, want %v", err, sentinel)
	}
	if err := buf.Read(func([]byte) error { return sentinel }); !errors.Is(err, sentinel) {
		t.Fatalf("Read error propagation = %v, want %v", err, sentinel)
	}

	// Go-heap result buffer (ID() == 0).
	ctx := context.Background()
	ticket, err := h.Submit(ctx, []byte{0, 1, 2, 3})
	if err != nil {
		t.Fatalf("Submit failed: %v", err)
	}
	heapBuf, err := h.WaitBuffer(ctx, ticket)
	if err != nil {
		t.Fatalf("WaitBuffer failed: %v", err)
	}
	if heapBuf.ID() != 0 {
		t.Fatalf("expected id-0 Go-heap buffer, got id %d", heapBuf.ID())
	}
	var got []byte
	if err := heapBuf.Read(func(src []byte) error {
		got = append([]byte(nil), src...)
		return nil
	}); err != nil {
		t.Fatalf("heapBuf.Read failed: %v", err)
	}
	if !bytes.Equal(got, []byte{0, 1, 2, 3}) {
		t.Fatalf("heapBuf.Read got %v, want [0 1 2 3]", got)
	}
	if err := heapBuf.Free(); err != nil {
		t.Fatalf("heapBuf.Free failed: %v", err)
	}
	if err := heapBuf.Read(func([]byte) error { return nil }); err == nil {
		t.Fatal("heapBuf.Read after Free must fail")
	}

	if err := buf.Free(); err != nil {
		t.Fatalf("buf.Free failed: %v", err)
	}
	if err := buf.Read(func([]byte) error { return nil }); err == nil {
		t.Fatal("buf.Read after Free must fail")
	}
	if err := buf.Write(func([]byte) error { return nil }); err == nil {
		t.Fatal("buf.Write after Free must fail")
	}
}

// TestPitfall_BufferCallbackPanicReleasesLocks panics inside each callback, as
// a handler with its own recover would survive, then needs both locks the
// accessor held: Free takes the buffer's and Close takes cgoMu exclusively.
func TestPitfall_BufferCallbackPanicReleasesLocks(t *testing.T) {
	for _, tc := range []struct {
		name string
		call func(*gusset.Buffer, func([]byte) error) error
	}{
		{"Read", (*gusset.Buffer).Read},
		{"Write", (*gusset.Buffer).Write},
		{"View", (*gusset.Buffer).View},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, err := gusset.Open(gusset.WithPoolSize(1), gusset.WithDiagnosticEngine())
			if err != nil {
				t.Fatalf("Open failed: %v", err)
			}
			buf, err := h.NewBuffer(64)
			if err != nil {
				t.Fatalf("NewBuffer failed: %v", err)
			}
			func() {
				defer func() {
					if r := recover(); r != "callback boom" {
						t.Errorf("recovered %v, want the callback's panic", r)
					}
				}()
				_ = tc.call(buf, func([]byte) error { panic("callback boom") })
			}()

			done := make(chan error, 1)
			go func() { done <- errors.Join(buf.Free(), h.Close()) }()
			select {
			case err := <-done:
				if err != nil {
					t.Fatalf("Free and Close after the panic: %v", err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("Free or Close blocked: the callback's panic left a lock held")
			}
		})
	}
}

// TestPitfall_BufferWriteInFlightReturnsErrBufferInFlight verifies that writing
// to a *Buffer while a job submitted with it is in flight returns
// ErrBufferInFlight, while Buffer.Read remains allowed and Buffer.Write
// succeeds again once all in-flight jobs finish.
func TestPitfall_BufferWriteInFlightReturnsErrBufferInFlight(t *testing.T) {
	h, err := gusset.Open(gusset.WithPoolSize(2), gusset.WithDiagnosticEngine())
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer h.Close()

	buf, err := h.NewBuffer(8192)
	if err != nil {
		t.Fatalf("NewBuffer failed: %v", err)
	}
	defer buf.Free()

	// Mode 9 sleeps 150ms without checking cancellation, then echoes the suffix.
	if err := buf.Write(func(dst []byte) error {
		dst[0] = 9
		dst[1] = 15 // 150ms
		dst[2] = 0  // mode 0 echo
		dst[3] = 0xAB
		return nil
	}); err != nil {
		t.Fatalf("initial Write failed: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Submit two concurrent jobs sharing the same input buffer.
	t1, err := h.Submit(ctx, buf)
	if err != nil {
		t.Fatalf("Submit 1 failed: %v", err)
	}
	t2, err := h.Submit(ctx, buf)
	if err != nil {
		t.Fatalf("Submit 2 failed: %v", err)
	}

	// While in flight: Write must return ErrBufferInFlight without invoking fn.
	writeCalled := atomic.Bool{}
	if err := buf.Write(func([]byte) error {
		writeCalled.Store(true)
		return nil
	}); !errors.Is(err, gusset.ErrBufferInFlight) {
		t.Fatalf("Write while in-flight = %v, want ErrBufferInFlight", err)
	}
	if writeCalled.Load() {
		t.Fatal("Write callback was invoked while buffer was in flight")
	}

	// While in flight: Read must succeed.
	var magic byte
	if err := buf.Read(func(src []byte) error {
		magic = src[3]
		return nil
	}); err != nil {
		t.Fatalf("Read while in-flight failed: %v", err)
	}
	if magic != 0xAB {
		t.Fatalf("Read while in-flight got 0x%x, want 0xAB", magic)
	}

	// Wait for both jobs to complete.
	if _, err := h.Wait(ctx, t1); err != nil {
		t.Fatalf("Wait 1 failed: %v", err)
	}
	if _, err := h.Wait(ctx, t2); err != nil {
		t.Fatalf("Wait 2 failed: %v", err)
	}

	// Once both jobs have completed, Write must succeed again.
	if err := buf.Write(func(dst []byte) error {
		dst[0] = 0 // mode 0: echo
		dst[3] = 0xCD
		return nil
	}); err != nil {
		t.Fatalf("Write after completion failed: %v", err)
	}

	// Also verify a Rust buffer returned by WaitBuffer (id != 0) is pinned
	// when re-submitted as input.
	outBuf, err := h.CallBuffer(ctx, buf)
	if err != nil {
		t.Fatalf("CallBuffer failed: %v", err)
	}
	defer outBuf.Free()
	if outBuf.ID() == 0 {
		t.Fatalf("expected Rust-backed WaitBuffer output (id != 0), got 0")
	}
	if err := outBuf.Write(func(dst []byte) error {
		dst[0] = 9
		dst[1] = 15 // 150ms
		dst[2] = 0
		dst[3] = 0xEF
		return nil
	}); err != nil {
		t.Fatalf("outBuf.Write before Submit failed: %v", err)
	}
	t3, err := h.Submit(ctx, outBuf)
	if err != nil {
		t.Fatalf("Submit(outBuf) failed: %v", err)
	}
	if err := outBuf.Write(func([]byte) error { return nil }); !errors.Is(err, gusset.ErrBufferInFlight) {
		t.Fatalf("outBuf.Write while in-flight = %v, want ErrBufferInFlight", err)
	}
	if _, err := h.Wait(ctx, t3); err != nil {
		t.Fatalf("Wait(t3) failed: %v", err)
	}
	if err := outBuf.Write(func(dst []byte) error {
		dst[3] = 0x12
		return nil
	}); err != nil {
		t.Fatalf("outBuf.Write after completion failed: %v", err)
	}
}

// TestPitfall_BufferWriteFrozenAfterAbandonedWait covers the wait that gives up:
// the ticket is spent, but the engine still reads the input buffer, so Write
// stays refused until the job really ends (R16).
//
// The deadline also cancels the job. One that a loaded host has not started by
// then never runs and rightly gives its buffer back early, so an early Write is
// a breach only if the observer says the engine ran; otherwise try again.
func TestPitfall_BufferWriteFrozenAfterAbandonedWait(t *testing.T) {
	const engineRuns = 1500 * time.Millisecond
	for range 5 {
		if writeFrozenAfterAbandonedWait(t, engineRuns) {
			return
		}
	}
	hostprobe.Skip(t, "the host never ran the %v job while Write was tried", engineRuns)
}

// writeFrozenAfterAbandonedWait makes one attempt and reports whether Write was
// refused while the engine ran.
func writeFrozenAfterAbandonedWait(t *testing.T, engineRuns time.Duration) bool {
	t.Helper()
	ended := make(chan gusset.CallStats, 1)
	h, err := gusset.Open(gusset.WithPoolSize(1), gusset.WithDiagnosticEngine(),
		gusset.WithCallObserver(func(st gusset.CallStats) { ended <- st }))
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer h.Close()
	buf, err := h.NewBuffer(8192)
	if err != nil {
		t.Fatalf("NewBuffer failed: %v", err)
	}
	defer buf.Free()
	if err := buf.Write(func(dst []byte) error {
		copy(dst, nonCoop(engineRuns))
		return nil
	}); err != nil {
		t.Fatalf("Write before Submit failed: %v", err)
	}

	// If the engine runs at all, it runs until at least engineRuns after this.
	start := time.Now()
	ticket, err := h.Submit(context.Background(), buf)
	if err != nil {
		t.Fatalf("Submit failed: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := h.Wait(ctx, ticket); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Wait = %v after %v, want DeadlineExceeded", err, time.Since(start))
	}

	refused := false
	var elapsed time.Duration
	for {
		err := buf.Write(func([]byte) error { return nil })
		elapsed = time.Since(start)
		if err == nil {
			break
		}
		if !errors.Is(err, gusset.ErrBufferInFlight) {
			t.Fatalf("Write after the abandoned Wait = %v, want ErrBufferInFlight", err)
		}
		refused = true
		if elapsed > 30*time.Second {
			t.Fatal("Write still refused long after the job ended")
		}
		time.Sleep(10 * time.Millisecond)
	}

	var st gusset.CallStats
	select {
	case st = <-ended:
	case <-time.After(30 * time.Second):
		t.Fatalf("Write allowed %v after Submit, and the job's completion never arrived", elapsed)
	}
	if !st.TelemetryAvailable {
		t.Fatalf("no worker telemetry for the job (%+v), so whether it ran is unknown", st)
	}
	if st.ExecDuration < engineRuns/2 {
		t.Logf("the job was cancelled before it started (ran %v); trying again", st.ExecDuration)
		return false
	}
	if elapsed < engineRuns {
		t.Fatalf("Write allowed %v after Submit, while the engine read the buffer for %v", elapsed, st.ExecDuration)
	}
	return refused
}

// TestPitfall_AutoSpillCallOver4KiB verifies that Handle.Call automatically
// spills inputs above 4,096 bytes (up to MaxBufferBytes) without leaking Rust
// memory and respecting WithBufferBudget and ErrPoisoned, while Handle.Submit
// still refuses raw slices above 4,096 bytes with ErrInputTooLarge.
func TestPitfall_AutoSpillCallOver4KiB(t *testing.T) {
	baseLive := livebytes.Quiesce(t)

	h, err := gusset.Open(gusset.WithPoolSize(2), gusset.WithDiagnosticEngine())
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer h.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	for _, size := range []int{4097, 64 * 1024} {
		in := make([]byte, size)
		for i := range in {
			in[i] = byte(i)
		}
		in[0] = 0 // mode 0: echo

		got, err := h.Call(ctx, in)
		if err != nil {
			t.Fatalf("Call(%d bytes) failed: %v", size, err)
		}
		if !bytes.Equal(got, in) {
			t.Fatalf("Call(%d bytes) returned mismatched bytes (len %d)", size, len(got))
		}

		// Handle.Submit must still refuse raw []byte above 4,096 bytes.
		if _, err := h.Submit(ctx, in); !errors.Is(err, gusset.ErrInputTooLarge) {
			t.Fatalf("Submit(%d bytes) = %v, want ErrInputTooLarge", size, err)
		}
	}

	// Verify temporary spill buffers were explicitly freed (no GC needed).
	if finalLive, ok := livebytes.Settle(baseLive); !ok {
		t.Fatalf("Rust LiveBytes leaked after auto-spill Calls: baseline=%d final=%d", baseLive, finalLive)
	}

	// Verify WithBufferBudget is enforced and released on auto-spill Call.
	budgeted, err := gusset.Open(
		gusset.WithPoolSize(2),
		gusset.WithDiagnosticEngine(),
		gusset.WithBufferBudget(8192),
	)
	if err != nil {
		t.Fatalf("Open(WithBufferBudget) failed: %v", err)
	}
	defer budgeted.Close()

	tooBig := make([]byte, 8193)
	tooBig[0] = 0
	if _, err := budgeted.Call(ctx, tooBig); !errors.Is(err, gusset.ErrBufferBudget) {
		t.Fatalf("Call over budget = %v, want ErrBufferBudget", err)
	}

	fits := make([]byte, 4097)
	fits[0] = 0
	for i := range 4 {
		got, err := budgeted.Call(ctx, fits)
		if err != nil {
			t.Fatalf("budgeted Call iter %d failed (budget leak?): %v", i, err)
		}
		if len(got) != len(fits) {
			t.Fatalf("budgeted Call iter %d got len %d, want %d", i, len(got), len(fits))
		}
	}

	// With the whole budget held elsewhere, only a Call that has to spill is
	// refused: inline input does not touch the budget.
	held, err := budgeted.NewBuffer(8192)
	if err != nil {
		t.Fatalf("NewBuffer(whole budget) after spilled Calls = %v (budget leak?)", err)
	}
	if _, err := budgeted.Call(ctx, fits); !errors.Is(err, gusset.ErrBufferBudget) {
		t.Fatalf("spilled Call with the budget held = %v, want ErrBufferBudget", err)
	}
	if got, err := budgeted.Call(ctx, fits[:4096]); err != nil || len(got) != 4096 {
		t.Fatalf("inline Call with the budget held = (%d bytes, %v), want success", len(got), err)
	}
	if err := held.Free(); err != nil {
		t.Fatalf("Free: %v", err)
	}

	// The spill path makes the same argument checks as the inline one.
	var nilHandle *gusset.Handle
	if _, err := nilHandle.Call(ctx, fits); !errors.Is(err, gusset.ErrNilHandle) {
		t.Fatalf("nil handle, spilled Call = %v, want ErrNilHandle", err)
	}
	//lint:ignore SA1012 a nil context is the input under test
	if _, err := budgeted.Call(nil, fits); !errors.Is(err, gusset.ErrNilContext) {
		t.Fatalf("nil context, spilled Call = %v, want ErrNilContext", err)
	}

	// Verify ErrPoisoned is enforced on auto-spill Call.
	poisoned, err := gusset.Open(gusset.WithPoolSize(1), gusset.WithDiagnosticEngine())
	if err != nil {
		t.Fatalf("Open(poisoned) failed: %v", err)
	}
	defer poisoned.Close()

	if _, err := poisoned.Call(ctx, []byte{1}); !errors.Is(err, gusset.ErrPanic) {
		t.Fatalf("expected ErrPanic to poison handle, got %v", err)
	}
	if _, err := poisoned.Call(ctx, fits); !errors.Is(err, gusset.ErrPoisoned) {
		t.Fatalf("auto-spill Call on poisoned handle = %v, want ErrPoisoned", err)
	}
}

// TestPitfall_SubmitWaitsForActiveBufferCallback proves Handle.Submit blocks
// until an in-progress Buffer.Write or Buffer.View callback completes, for both
// Rust-owned (id != 0) and Go-heap (id == 0) buffers. Without buf.mu in
// submitPrepared, Submit handed the buffer to Rust while the callback was still
// mutating it.
func TestPitfall_SubmitWaitsForActiveBufferCallback(t *testing.T) {
	h, err := gusset.Open(gusset.WithPoolSize(2), gusset.WithDiagnosticEngine())
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer h.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	for _, bufCase := range []struct {
		name   string
		size   int
		wantID bool
	}{
		{"rust_owned_8192", 8192, true},
		{"go_heap_64", 64, false},
	} {
		for _, cbCase := range []struct {
			name string
			call func(*gusset.Buffer, func([]byte) error) error
		}{
			{"Write", (*gusset.Buffer).Write},
			{"View", (*gusset.Buffer).View},
		} {
			t.Run(bufCase.name+"/"+cbCase.name, func(t *testing.T) {
				var buf *gusset.Buffer
				if bufCase.wantID {
					b, err := h.NewBuffer(bufCase.size)
					if err != nil {
						t.Fatalf("NewBuffer(%d) failed: %v", bufCase.size, err)
					}
					buf = b
				} else {
					in, err := h.NewBuffer(bufCase.size)
					if err != nil {
						t.Fatalf("NewBuffer(%d) failed: %v", bufCase.size, err)
					}
					b, err := h.CallBuffer(ctx, in)
					_ = in.Free()
					if err != nil {
						t.Fatalf("CallBuffer(%d) failed: %v", bufCase.size, err)
					}
					buf = b
				}
				defer buf.Free()

				if gotID := buf.ID() != 0; gotID != bufCase.wantID {
					t.Fatalf("buf.ID() = %d (non-zero=%v), want non-zero=%v", buf.ID(), gotID, bufCase.wantID)
				}

				inside := make(chan struct{})
				release := make(chan struct{})
				cbDone := make(chan error, 1)
				go func() {
					cbDone <- cbCase.call(buf, func(dst []byte) error {
						dst[0] = 0 // mode 0: echo
						for i := 1; i < len(dst); i++ {
							dst[i] = 0x11
						}
						close(inside)
						<-release
						for i := 1; i < len(dst); i++ {
							dst[i] = 0x22
						}
						return nil
					})
				}()

				<-inside

				type submitRes struct {
					ticket uint64
					err    error
				}
				submitted := make(chan submitRes, 1)
				go func() {
					ticket, err := h.Submit(ctx, buf)
					submitted <- submitRes{ticket: ticket, err: err}
				}()

				select {
				case res := <-submitted:
					close(release)
					<-cbDone
					if res.err == nil {
						_, _ = h.Wait(ctx, res.ticket)
					}
					t.Fatalf("Submit returned (ticket=%d, err=%v) while %s callback was still running", res.ticket, res.err, cbCase.name)
				case <-time.After(50 * time.Millisecond):
				}

				close(release)
				if err := <-cbDone; err != nil {
					t.Fatalf("%s callback failed: %v", cbCase.name, err)
				}
				res := <-submitted
				if res.err != nil {
					t.Fatalf("Submit failed after %s callback finished: %v", cbCase.name, res.err)
				}
				out, err := h.Wait(ctx, res.ticket)
				if err != nil {
					t.Fatalf("Wait failed: %v", err)
				}
				if len(out) != bufCase.size || out[0] != 0 {
					t.Fatalf("unexpected echo header: len=%d first=%#x", len(out), out[0])
				}
				for i := 1; i < len(out); i++ {
					if out[i] != 0x22 {
						t.Fatalf("echo byte[%d] = %#x, want 0x22 (Submit read stale or torn bytes)", i, out[i])
					}
				}
			})
		}
	}
}

// TestPitfall_BufferWriteRacesSubmit races Buffer.Write against Handle.Submit
// and Handle.CallBuffer under -race for both Rust-owned (id != 0) and Go-heap
// (id == 0) buffers. Write must return only nil or ErrBufferInFlight, and every
// echoed payload must be a uniform pattern with no torn reads.
func TestPitfall_BufferWriteRacesSubmit(t *testing.T) {
	h, err := gusset.Open(gusset.WithPoolSize(4), gusset.WithDiagnosticEngine())
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer h.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	for _, bufCase := range []struct {
		name   string
		size   int
		wantID bool
	}{
		{"rust_owned_8192", 8192, true},
		{"go_heap_64", 64, false},
	} {
		t.Run(bufCase.name, func(t *testing.T) {
			var buf *gusset.Buffer
			if bufCase.wantID {
				b, err := h.NewBuffer(bufCase.size)
				if err != nil {
					t.Fatalf("NewBuffer(%d) failed: %v", bufCase.size, err)
				}
				buf = b
			} else {
				in, err := h.NewBuffer(bufCase.size)
				if err != nil {
					t.Fatalf("NewBuffer(%d) failed: %v", bufCase.size, err)
				}
				b, err := h.CallBuffer(ctx, in)
				_ = in.Free()
				if err != nil {
					t.Fatalf("CallBuffer(%d) failed: %v", bufCase.size, err)
				}
				buf = b
			}
			defer buf.Free()

			if gotID := buf.ID() != 0; gotID != bufCase.wantID {
				t.Fatalf("buf.ID() = %d (non-zero=%v), want non-zero=%v", buf.ID(), gotID, bufCase.wantID)
			}

			if err := buf.Write(func(dst []byte) error {
				dst[0] = 0
				for i := 1; i < len(dst); i++ {
					dst[i] = 1
				}
				return nil
			}); err != nil {
				t.Fatalf("initial Write failed: %v", err)
			}

			var stop atomic.Bool
			var wg sync.WaitGroup
			defer func() {
				stop.Store(true)
				wg.Wait()
			}()
			for g := range 2 {
				wg.Go(func() {
					var seq byte = byte(g*100 + 2)
					for !stop.Load() {
						pat := seq
						if pat == 0 {
							pat = 1
						}
						seq++
						err := buf.Write(func(dst []byte) error {
							dst[0] = 0
							for i := 1; i < len(dst); i++ {
								dst[i] = pat
							}
							return nil
						})
						if err != nil && !errors.Is(err, gusset.ErrBufferInFlight) {
							t.Errorf("Write returned unexpected error: %v", err)
							return
						}
						runtime.Gosched()
					}
				})
			}

			checkUniform := func(label string, out []byte) {
				if len(out) != bufCase.size {
					t.Fatalf("%s: len = %d, want %d", label, len(out), bufCase.size)
				}
				if out[0] != 0 {
					t.Fatalf("%s: mode byte = %#x, want 0", label, out[0])
				}
				want := out[1]
				if want == 0 {
					t.Fatalf("%s: pattern byte = 0, want non-zero", label)
				}
				for i := 2; i < len(out); i++ {
					if out[i] != want {
						t.Fatalf("%s: torn read at byte %d: got %#x, want %#x", label, i, out[i], want)
					}
				}
			}

			for i := range 100 {
				if i%2 == 0 {
					ticket, err := h.Submit(ctx, buf)
					if err != nil {
						stop.Store(true)
						wg.Wait()
						t.Fatalf("iter %d: Submit failed: %v", i, err)
					}
					out, err := h.Wait(ctx, ticket)
					if err != nil {
						stop.Store(true)
						wg.Wait()
						t.Fatalf("iter %d: Wait failed: %v", i, err)
					}
					checkUniform("Submit+Wait", out)
				} else {
					outBuf, err := h.CallBuffer(ctx, buf)
					if err != nil {
						stop.Store(true)
						wg.Wait()
						t.Fatalf("iter %d: CallBuffer failed: %v", i, err)
					}
					readErr := outBuf.Read(func(src []byte) error {
						checkUniform("CallBuffer", src)
						return nil
					})
					_ = outBuf.Free()
					if readErr != nil {
						stop.Store(true)
						wg.Wait()
						t.Fatalf("iter %d: outBuf.Read failed: %v", i, readErr)
					}
				}
			}

			stop.Store(true)
			wg.Wait()
		})
	}
}
