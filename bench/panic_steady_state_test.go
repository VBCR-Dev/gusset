package bench_test

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/bharathvbcr/gusset"
)

var seed256GussetPanicsOnce sync.Once

// seed256GussetPanics triggers 256 caught Rust panics through Gusset handles
// (each handle is poisoned by the panic and immediately closed) so steady-state
// benchmarks run past the former 256-slot global panic-table threshold.
func seed256GussetPanics(b *testing.B) {
	b.Helper()
	seed256GussetPanicsOnce.Do(func() {
		ctx := context.Background()
		panicPayload := []byte{1} // diagnostic mode 1: panic("intentional panic")
		for i := range 256 {
			h, err := gusset.Open(gusset.WithPoolSize(1), gusset.WithDiagnosticEngine())
			if err != nil {
				b.Fatalf("seed panic %d: Open failed: %v", i, err)
			}
			_, err = h.Call(ctx, panicPayload)
			if !errors.Is(err, gusset.ErrPanic) {
				_ = h.Close()
				b.Fatalf("seed panic %d: expected ErrPanic, got %v", i, err)
			}
			if err := h.Close(); err != nil {
				b.Fatalf("seed panic %d: Close failed: %v", i, err)
			}
		}
	})
}

// BenchmarkPanicSteadyState compares end-to-end BufferAllocFree, CallNoop, and
// SubmitWait latency on a fresh process versus after 256 Gusset panics.
func BenchmarkPanicSteadyState(b *testing.B) {
	runBufferAllocFree := func(b *testing.B) {
		h, err := gusset.Open(gusset.WithPoolSize(2), gusset.WithDiagnosticEngine())
		if err != nil {
			b.Fatalf("Open failed: %v", err)
		}
		defer h.Close()

		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			buf, err := h.NewBuffer(64)
			if err != nil {
				b.Fatalf("NewBuffer failed: %v", err)
			}
			if err := buf.Free(); err != nil {
				b.Fatalf("Free failed: %v", err)
			}
		}
	}

	runCallNoop := func(b *testing.B) {
		h, err := gusset.Open(gusset.WithPoolSize(4), gusset.WithDiagnosticEngine())
		if err != nil {
			b.Fatalf("Open failed: %v", err)
		}
		defer h.Close()

		ctx := context.Background()
		payload := []byte{0}

		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			res, err := h.Call(ctx, payload)
			if err != nil {
				b.Fatalf("Call failed: %v", err)
			}
			if len(res) != 1 || res[0] != 0 {
				b.Fatalf("Call parity mismatch: %v", verifyNoopEcho(res))
			}
		}
	}

	runSubmitWait := func(b *testing.B) {
		h, err := gusset.Open(gusset.WithPoolSize(4), gusset.WithDiagnosticEngine())
		if err != nil {
			b.Fatalf("Open failed: %v", err)
		}
		defer h.Close()

		ctx := context.Background()
		payload := []byte{0}

		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			ticket, err := h.Submit(ctx, payload)
			if err != nil {
				b.Fatalf("Submit failed: %v", err)
			}
			res, err := h.Wait(ctx, ticket)
			if err != nil {
				b.Fatalf("Wait failed: %v", err)
			}
			if len(res) != 1 || res[0] != 0 {
				b.Fatalf("Wait parity mismatch: %v", verifyNoopEcho(res))
			}
		}
	}

	b.Run("Fresh/BufferAllocFree", runBufferAllocFree)
	b.Run("Fresh/CallNoop", runCallNoop)
	b.Run("Fresh/SubmitWait", runSubmitWait)

	b.Run("After256Panics/BufferAllocFree", func(b *testing.B) {
		seed256GussetPanics(b)
		runBufferAllocFree(b)
	})
	b.Run("After256Panics/CallNoop", func(b *testing.B) {
		seed256GussetPanics(b)
		runCallNoop(b)
	})
	b.Run("After256Panics/SubmitWait", func(b *testing.B) {
		seed256GussetPanics(b)
		runSubmitWait(b)
	})
}
