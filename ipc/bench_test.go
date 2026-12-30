package ipc

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/bharathvbcr/gusset"
)

var shmPayloadSizes = []struct {
	name string
	n    int
}{
	{"64B", 64},
	{"4KiB", 4 << 10},
	{"64KiB", 64 << 10},
	{"256KiB", 256 << 10},
	{"1MiB", 1 << 20},
}

func makeBenchPayload(n int) []byte {
	b := make([]byte, n)
	// Byte 0 is 0x00 so the diagnostic engine runs mode 0 (echo) in-process.
	for i := 1; i < n; i++ {
		b[i] = byte((i*31 + 7) & 0xFF)
	}
	return b
}

func startEchoBenchProc(tb testing.TB) *Proc {
	tb.Helper()
	cmd := newWorkerCmd("GUSSET_IPC_TEST_ECHO=1", workerTelIntEnv+"=60000")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	p, err := Start(ctx, cmd)
	if err != nil {
		tb.Fatalf("ipc.Start: %v\nworker stderr:\n%s", err, stderr.String())
	}
	tb.Cleanup(func() { _ = p.Close() })
	return p
}

// TestSHMBenchPayloadRoundTrip verifies that ipc.Proc NewBuffer, CallBuffer,
// and Submit+WaitBuffer preserve exact byte lengths and payload contents across
// 64 B to 1 MiB.
func TestSHMBenchPayloadRoundTrip(t *testing.T) {
	p := startEchoBenchProc(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	for _, tc := range shmPayloadSizes {
		t.Run(tc.name, func(t *testing.T) {
			want := makeBenchPayload(tc.n)

			inBuf, err := p.NewBuffer(tc.n)
			if err != nil {
				t.Fatalf("NewBuffer(%d): %v", tc.n, err)
			}
			defer func() { _ = inBuf.Free() }()
			copy(inBuf.Bytes(), want)

			// CallBuffer round trip.
			outBuf, err := p.CallBuffer(ctx, inBuf)
			if err != nil {
				t.Fatalf("CallBuffer(%s): %v", tc.name, err)
			}
			if got := outBuf.Bytes(); len(got) != tc.n || !bytes.Equal(got, want) {
				_ = outBuf.Free()
				t.Fatalf("CallBuffer(%s) len=%d, want %d (content match=%v)", tc.name, len(got), tc.n, bytes.Equal(got, want))
			}
			if err := outBuf.Free(); err != nil {
				t.Fatalf("CallBuffer(%s) Free: %v", tc.name, err)
			}

			// Submit + WaitBuffer round trip.
			ticket, err := p.Submit(ctx, inBuf)
			if err != nil {
				t.Fatalf("Submit(%s): %v", tc.name, err)
			}
			waitBuf, err := p.WaitBuffer(ctx, ticket)
			if err != nil {
				t.Fatalf("WaitBuffer(%s): %v", tc.name, err)
			}
			if got := waitBuf.Bytes(); len(got) != tc.n || !bytes.Equal(got, want) {
				_ = waitBuf.Free()
				t.Fatalf("WaitBuffer(%s) len=%d, want %d (content match=%v)", tc.name, len(got), tc.n, bytes.Equal(got, want))
			}
			if err := waitBuf.Free(); err != nil {
				t.Fatalf("WaitBuffer(%s) Free: %v", tc.name, err)
			}
		})
	}
}

// BenchmarkProcCallBufferPayloadScaling measures ipc.Proc.CallBuffer with a
// pre-allocated shared-memory input Buffer across 64 B to 1 MiB payloads.
func BenchmarkProcCallBufferPayloadScaling(b *testing.B) {
	p := startEchoBenchProc(b)
	ctx := context.Background()

	for _, tc := range shmPayloadSizes {
		b.Run(tc.name, func(b *testing.B) {
			inBuf, err := p.NewBuffer(tc.n)
			if err != nil {
				b.Fatalf("NewBuffer(%d): %v", tc.n, err)
			}
			defer func() { _ = inBuf.Free() }()
			copy(inBuf.Bytes(), makeBenchPayload(tc.n))

			// Warmup and verify output length before timing.
			warm, err := p.CallBuffer(ctx, inBuf)
			if err != nil {
				b.Fatalf("warmup CallBuffer(%s): %v", tc.name, err)
			}
			if len(warm.Bytes()) != tc.n {
				_ = warm.Free()
				b.Fatalf("warmup CallBuffer(%s) len = %d, want %d", tc.name, len(warm.Bytes()), tc.n)
			}
			_ = warm.Free()

			b.SetBytes(int64(tc.n))
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				out, err := p.CallBuffer(ctx, inBuf)
				if err != nil {
					b.Fatalf("CallBuffer(%s): %v", tc.name, err)
				}
				if len(out.Bytes()) != tc.n {
					_ = out.Free()
					b.Fatalf("CallBuffer(%s) len = %d, want %d", tc.name, len(out.Bytes()), tc.n)
				}
				if err := out.Free(); err != nil {
					b.Fatalf("Free(%s): %v", tc.name, err)
				}
			}
		})
	}
}

// BenchmarkProcAllocCallBufferPayloadScaling measures per-call NewBuffer,
// copy-in, CallBuffer, and Free of both input and output Buffers across 64 B to
// 1 MiB payloads.
func BenchmarkProcAllocCallBufferPayloadScaling(b *testing.B) {
	p := startEchoBenchProc(b)
	ctx := context.Background()

	for _, tc := range shmPayloadSizes {
		b.Run(tc.name, func(b *testing.B) {
			src := makeBenchPayload(tc.n)

			b.SetBytes(int64(tc.n))
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				inBuf, err := p.NewBuffer(tc.n)
				if err != nil {
					b.Fatalf("NewBuffer(%s): %v", tc.name, err)
				}
				copy(inBuf.Bytes(), src)
				out, err := p.CallBuffer(ctx, inBuf)
				if err != nil {
					_ = inBuf.Free()
					b.Fatalf("CallBuffer(%s): %v", tc.name, err)
				}
				if len(out.Bytes()) != tc.n {
					_ = out.Free()
					_ = inBuf.Free()
					b.Fatalf("CallBuffer(%s) len = %d, want %d", tc.name, len(out.Bytes()), tc.n)
				}
				if err := out.Free(); err != nil {
					_ = inBuf.Free()
					b.Fatalf("Free out(%s): %v", tc.name, err)
				}
				if err := inBuf.Free(); err != nil {
					b.Fatalf("Free in(%s): %v", tc.name, err)
				}
			}
		})
	}
}

// BenchmarkProcSubmitWaitBufferPayloadScaling measures ipc.Proc Submit +
// WaitBuffer with a pre-allocated shared-memory input Buffer across 64 B to
// 1 MiB payloads.
func BenchmarkProcSubmitWaitBufferPayloadScaling(b *testing.B) {
	p := startEchoBenchProc(b)
	ctx := context.Background()

	for _, tc := range shmPayloadSizes {
		b.Run(tc.name, func(b *testing.B) {
			inBuf, err := p.NewBuffer(tc.n)
			if err != nil {
				b.Fatalf("NewBuffer(%d): %v", tc.n, err)
			}
			defer func() { _ = inBuf.Free() }()
			copy(inBuf.Bytes(), makeBenchPayload(tc.n))

			b.SetBytes(int64(tc.n))
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				ticket, err := p.Submit(ctx, inBuf)
				if err != nil {
					b.Fatalf("Submit(%s): %v", tc.name, err)
				}
				out, err := p.WaitBuffer(ctx, ticket)
				if err != nil {
					b.Fatalf("WaitBuffer(%s): %v", tc.name, err)
				}
				if len(out.Bytes()) != tc.n {
					_ = out.Free()
					b.Fatalf("WaitBuffer(%s) len = %d, want %d", tc.name, len(out.Bytes()), tc.n)
				}
				if err := out.Free(); err != nil {
					b.Fatalf("Free(%s): %v", tc.name, err)
				}
			}
		})
	}
}

// BenchmarkInProcPayloadScaling measures in-process *gusset.Handle payload
// round trips across the same 64 B to 1 MiB sizes (using NewBuffer + CallBuffer
// so the comparison against ipc.Proc.CallBuffer is symmetric).
func BenchmarkInProcPayloadScaling(b *testing.B) {
	h, err := gusset.Open(gusset.WithPoolSize(2), gusset.WithDiagnosticEngine())
	if err != nil {
		b.Fatalf("gusset.Open: %v", err)
	}
	defer func() { _ = h.Close() }()
	ctx := context.Background()

	for _, tc := range shmPayloadSizes {
		b.Run(tc.name, func(b *testing.B) {
			inBuf, err := h.NewBuffer(tc.n)
			if err != nil {
				b.Fatalf("NewBuffer(%d): %v", tc.n, err)
			}
			defer func() { _ = inBuf.Free() }()
			src := makeBenchPayload(tc.n)
			if err := inBuf.Write(func(dst []byte) error {
				copy(dst, src)
				return nil
			}); err != nil {
				b.Fatalf("Write(%s): %v", tc.name, err)
			}

			b.SetBytes(int64(tc.n))
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				out, err := h.CallBuffer(ctx, inBuf)
				if err != nil {
					b.Fatalf("CallBuffer(%s): %v", tc.name, err)
				}
				var gotLen int
				if err := out.Read(func(view []byte) error {
					gotLen = len(view)
					return nil
				}); err != nil {
					_ = out.Free()
					b.Fatalf("Read(%s): %v", tc.name, err)
				}
				if gotLen != tc.n {
					_ = out.Free()
					b.Fatalf("CallBuffer(%s) len = %d, want %d", tc.name, gotLen, tc.n)
				}
				if err := out.Free(); err != nil {
					b.Fatalf("Free(%s): %v", tc.name, err)
				}
			}
		})
	}
}
