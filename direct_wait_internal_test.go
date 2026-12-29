package gusset

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestDirectWait_SerialHappyPathAndAllOutcomes(t *testing.T) {
	var observed atomic.Int32
	h, err := Open(
		WithPoolSize(4),
		WithDiagnosticEngine(),
		WithCallObserver(func(CallStats) { observed.Add(1) }),
	)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	if !h.state.ring.Attached() || h.state.tr == nil {
		t.Fatal("expected attached ring and shared ticketReader")
	}

	ctx := context.Background()
	beforeGen := h.state.directGen.Load()

	// 1. Small inline echo via Call.
	in := []byte{0, 1, 2, 3, 4, 5}
	out, err := h.Call(ctx, in)
	if err != nil {
		t.Fatalf("inline Call: %v", err)
	}
	if !bytes.Equal(out, in) {
		t.Fatalf("inline Call = %x, want %x", out, in)
	}

	// 2. Large (>4 KiB) auto-spill via CallBytes (bare ticket + ffi.TakeCopy + takeID).
	large := make([]byte, 8192)
	large[0] = 0
	for i := 1; i < len(large); i++ {
		large[i] = byte(i*3 + 7)
	}
	outLarge, err := h.CallBytes(ctx, large)
	if err != nil {
		t.Fatalf("large CallBytes: %v", err)
	}
	if !bytes.Equal(outLarge, large) {
		t.Fatalf("large CallBytes mismatch (len %d vs %d)", len(outLarge), len(large))
	}

	// 3. CallBuffer zero-copy round trip.
	bufIn, err := h.NewBuffer(8192)
	if err != nil {
		t.Fatalf("NewBuffer: %v", err)
	}
	copy(bufIn.Bytes(), large)
	bufOut, err := h.CallBuffer(ctx, bufIn)
	_ = bufIn.Free()
	if err != nil {
		t.Fatalf("CallBuffer: %v", err)
	}
	if !bytes.Equal(bufOut.Bytes(), large) {
		_ = bufOut.Free()
		t.Fatal("CallBuffer payload mismatch")
	}
	_ = bufOut.Free()

	// 4. Engine error (diagnostic mode 4).
	if _, err := h.Call(ctx, []byte{4, 'e', 'r', 'r'}); err == nil {
		t.Fatal("mode 4 engine error returned nil")
	}

	if gotGen := h.state.directGen.Load(); gotGen <= beforeGen {
		t.Fatalf("directGen did not advance (%d -> %d); direct waiter was not used", beforeGen, gotGen)
	}
	if got := observed.Load(); got != 4 {
		t.Fatalf("observer called %d times, want 4", got)
	}
	if got := len(h.state.sem); got != 0 {
		t.Fatalf("leaked %d permits", got)
	}
	if got := h.state.inFlightRust.Load(); got != 0 {
		t.Fatalf("inFlightRust = %d, want 0", got)
	}
}

func TestDirectWait_RapidSerialToParallelTransitions(t *testing.T) {
	for _, policy := range []SpinPolicy{SpinBalanced, SpinLowCPU} {
		h, err := Open(
			WithPoolSize(4),
			WithSpinPolicy(policy),
			WithDiagnosticEngine(),
		)
		if err != nil {
			t.Fatalf("Open(policy=%d): %v", policy, err)
		}

		ctx := context.Background()
		spinMedium := make([]byte, 5)
		spinMedium[0] = 11
		binary.LittleEndian.PutUint32(spinMedium[1:], 300_000)

		for round := range 10 {
			// Serial phase: lone caller should acquire direct ownership.
			genBefore := h.state.directGen.Load()
			for i := range 5 {
				in := []byte{0, byte(round), byte(i)}
				out, err := h.Call(ctx, in)
				if err != nil {
					_ = h.Close()
					t.Fatalf("policy=%d round=%d serial %d: %v", policy, round, i, err)
				}
				if !bytes.Equal(out, in) {
					_ = h.Close()
					t.Fatalf("policy=%d round=%d serial %d: mismatch", policy, round, i)
				}
			}
			if h.state.directGen.Load() <= genBefore {
				_ = h.Close()
				t.Fatalf("policy=%d round=%d: directGen did not advance during serial phase", policy, round)
			}

			// Start a lone parked direct call, then immediately slam it with parallel callers.
			var wg sync.WaitGroup
			errs := make(chan error, 16)
			wg.Add(1)
			go func() {
				defer wg.Done()
				if _, err := h.Call(ctx, spinMedium); err != nil {
					errs <- err
				}
			}()
			// Give the first caller a brief moment to enter waitDirect, then burst.
			time.Sleep(100 * time.Microsecond)
			for g := range 8 {
				wg.Add(1)
				go func(id int) {
					defer wg.Done()
					for j := range 15 {
						in := []byte{0, byte(id), byte(j), byte(round)}
						out, err := h.Call(ctx, in)
						if err != nil {
							errs <- err
							return
						}
						if !bytes.Equal(out, in) {
							errs <- errors.New("payload mismatch in parallel burst")
							return
						}
					}
				}(g)
			}
			wg.Wait()
			close(errs)
			for err := range errs {
				_ = h.Close()
				t.Fatalf("policy=%d round=%d parallel burst: %v", policy, round, err)
			}
		}

		if got := len(h.state.sem); got != 0 {
			_ = h.Close()
			t.Fatalf("policy=%d: leaked %d permits", policy, got)
		}
		if got := h.state.inFlightRust.Load(); got != 0 {
			_ = h.Close()
			t.Fatalf("policy=%d: inFlightRust = %d, want 0", policy, got)
		}
		if err := h.Close(); err != nil {
			t.Fatalf("policy=%d Close: %v", policy, err)
		}
	}
}

func TestDirectWait_MidWaitContextCancellation(t *testing.T) {
	for _, tc := range []struct {
		name    string
		payload []byte
	}{
		{"cooperative_mode5", []byte{5, 200}},  // 2s cooperative sleep
		{"noncooperative_mode9", []byte{9, 5}}, // 50ms non-cooperative sleep
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, err := Open(
				WithPoolSize(1),
				WithSpinPolicy(SpinLowCPU), // force immediate park in waitRingDirect
				WithDiagnosticEngine(),
			)
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			defer h.Close()

			for i := range 5 {
				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Millisecond)
				start := time.Now()
				_, err := h.Call(ctx, tc.payload)
				elapsed := time.Since(start)
				cancel()
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("rep %d: err = %v, want context.DeadlineExceeded", i, err)
				}
				if elapsed > 40*time.Millisecond {
					t.Fatalf("rep %d: Call took %v after 3ms deadline; direct wait stalled", i, elapsed)
				}
				// Wait for the abandoned permit to be reclaimed by drainPipe before next rep.
				eventually(t, "abandoned permit reclaimed", func() bool {
					return len(h.state.sem) == 0 && h.state.inFlightRust.Load() == 0
				})
			}
		})
	}
}

func TestDirectWait_ConcurrentCloseDoesNotStall(t *testing.T) {
	for i := range 8 {
		h, err := Open(
			WithPoolSize(1),
			WithSpinPolicy(SpinLowCPU), // park directly on pipe
			WithDiagnosticEngine(),
		)
		if err != nil {
			t.Fatalf("rep %d Open: %v", i, err)
		}

		// Mode 9 with 50ms non-cooperative sleep: Close will take ~50ms to join the worker,
		// but the direct-waiting caller must return ErrClosed immediately via beginStop().
		callDone := make(chan struct {
			err error
			dur time.Duration
		}, 1)
		go func() {
			t0 := time.Now()
			_, err := h.Call(context.Background(), []byte{9, 5})
			callDone <- struct {
				err error
				dur time.Duration
			}{err, time.Since(t0)}
		}()

		eventually(t, "direct waiter active", func() bool {
			return h.state.ringOwner.Load() == ringOwnerDirect
		})

		closeStart := time.Now()
		closeDone := make(chan error, 1)
		go func() { closeDone <- h.Close() }()

		res := <-callDone
		closeWait := time.Since(closeStart)
		if !errors.Is(res.err, ErrClosed) {
			<-closeDone
			t.Fatalf("rep %d: Call returned %v, want ErrClosed", i, res.err)
		}
		if closeWait > 35*time.Millisecond {
			<-closeDone
			t.Fatalf("rep %d: direct waiter took %v after Close began; stalled behind worker join", i, closeWait)
		}
		if err := <-closeDone; err != nil {
			t.Fatalf("rep %d: Close: %v", i, err)
		}
		if got := len(h.state.sem); got != 0 {
			t.Fatalf("rep %d: leaked %d permits after Close", i, got)
		}
	}
}

func TestDirectWait_EnginePanicPoisonsHandle(t *testing.T) {
	h, err := Open(WithPoolSize(2), WithDiagnosticEngine())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	// Warm up into direct mode.
	if _, err := h.Call(context.Background(), []byte{0, 42}); err != nil {
		t.Fatalf("warm Call: %v", err)
	}

	// Diagnostic mode 1 triggers a Rust panic.
	_, err = h.Call(context.Background(), []byte{1})
	if !errors.Is(err, ErrPanic) {
		t.Fatalf("panic Call err = %v, want ErrPanic", err)
	}
	if !h.state.poisoned.Load() {
		t.Fatal("handle was not latched poisoned after panic in waitDirect")
	}
	if got := len(h.state.sem); got != 0 {
		t.Fatalf("leaked %d permits after panic", got)
	}
	if _, err := h.Call(context.Background(), []byte{0}); !errors.Is(err, ErrPoisoned) {
		t.Fatalf("post-panic Call err = %v, want ErrPoisoned", err)
	}
}

func TestDirectWait_ZeroExtraAllocations(t *testing.T) {
	for _, policy := range []SpinPolicy{SpinBalanced, SpinLowCPU} {
		h, err := Open(WithPoolSize(2), WithSpinPolicy(policy), WithDiagnosticEngine())
		if err != nil {
			t.Fatalf("Open(policy=%d): %v", policy, err)
		}
		ctx := context.Background()
		in := []byte{0}
		for range 50 {
			if _, err := h.Call(ctx, in); err != nil {
				_ = h.Close()
				t.Fatalf("warm Call: %v", err)
			}
		}
		allocs := testing.AllocsPerRun(500, func() {
			if _, err := h.Call(ctx, in); err != nil {
				t.Fatal(err)
			}
		})
		_ = h.Close()
		if allocs > 1.05 {
			t.Fatalf("policy=%d Call made %.2f allocs/op, want <= 1", policy, allocs)
		}
	}
}
