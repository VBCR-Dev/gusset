package adversarial_test

import (
	"context"
	"encoding/binary"
	"fmt"
	"testing"
	"time"

	"github.com/bharathvbcr/gusset"
	"github.com/bharathvbcr/gusset/internal/loadharness"
)

// BenchmarkAdversarialLargePayload measures 1 MiB to 64 MiB round-trip,
// pre-allocated round-trip, Rust-allocated (mode 16), and chunked streaming
// transfers via NewBuffer, Submit, and WaitBuffer. Reports throughput (MB/s via
// b.SetBytes), allocations, cpu-ns/op, and per-transfer latency percentiles.
//
// The echo arms (RoundTrip, RoundTripPrealloc, ChunkedStream) count the bytes of
// both directions, Mode16Allocated only the output. Earlier versions counted one
// direction everywhere, so their echo MB/s is half of what the same speed reports
// here; compare ns/op across that change, not MB/s.
func BenchmarkAdversarialLargePayload(b *testing.B) {
	sizes := []struct {
		name  string
		bytes int
	}{
		{name: "1MiB", bytes: 1 << 20},
		{name: "4MiB", bytes: 4 << 20},
		{name: "16MiB", bytes: 16 << 20},
		{name: "64MiB", bytes: 64 << 20},
	}

	ps := min(poolSize(), 4)

	for _, sz := range sizes {
		b.Run("RoundTrip/"+sz.name, func(b *testing.B) {
			h, err := gusset.Open(gusset.WithPoolSize(ps), gusset.WithDiagnosticEngine())
			if err != nil {
				b.Fatalf("Open failed: %v", err)
			}
			defer h.Close()

			ctx := context.Background()
			hist := loadharness.NewHistogram()

			b.SetBytes(int64(2 * sz.bytes))
			b.ReportAllocs()
			b.ResetTimer()
			cpuStart := loadharness.CPUTimeNS()
			for i := 0; i < b.N; i++ {
				start := time.Now()
				inBuf, err := h.NewBuffer(sz.bytes)
				if err != nil {
					b.Fatalf("NewBuffer(%d) failed: %v", sz.bytes, err)
				}
				if err := fillEcho(inBuf, byte(i)); err != nil {
					_ = inBuf.Free()
					b.Fatalf("Buffer.Write failed: %v", err)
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
				if n, tail, err := lengthAndTail(outBuf); err != nil || n != sz.bytes || tail != byte(i) {
					_ = outBuf.Free()
					_ = inBuf.Free()
					b.Fatalf("echo mismatch: got len %d (err=%v)", n, err)
				}
				_ = outBuf.Free()
				_ = inBuf.Free()
				hist.Record(time.Since(start).Nanoseconds())
			}
			b.StopTimer()
			reportHistogramPercentiles(b, hist)
			reportCPUTime(b, cpuStart)
		})

		b.Run("RoundTripPrealloc/"+sz.name, func(b *testing.B) {
			h, err := gusset.Open(gusset.WithPoolSize(ps), gusset.WithDiagnosticEngine())
			if err != nil {
				b.Fatalf("Open failed: %v", err)
			}
			defer h.Close()

			const sentinel byte = 0x5A
			inBuf, err := h.NewBuffer(sz.bytes)
			if err != nil {
				b.Fatalf("NewBuffer(%d) failed: %v", sz.bytes, err)
			}
			defer inBuf.Free()
			if err := fillEcho(inBuf, sentinel); err != nil {
				b.Fatalf("Buffer.Write failed: %v", err)
			}

			ctx := context.Background()
			hist := loadharness.NewHistogram()

			b.SetBytes(int64(2 * sz.bytes))
			b.ReportAllocs()
			b.ResetTimer()
			cpuStart := loadharness.CPUTimeNS()
			for i := 0; i < b.N; i++ {
				start := time.Now()
				ticket, err := h.Submit(ctx, inBuf)
				if err != nil {
					b.Fatalf("Submit failed: %v", err)
				}
				outBuf, err := h.WaitBuffer(ctx, ticket)
				if err != nil {
					b.Fatalf("WaitBuffer failed: %v", err)
				}
				if n, tail, err := lengthAndTail(outBuf); err != nil || n != sz.bytes || tail != sentinel {
					_ = outBuf.Free()
					b.Fatalf("echo mismatch: got len %d tail=%#x (err=%v)", n, tail, err)
				}
				_ = outBuf.Free()
				hist.Record(time.Since(start).Nanoseconds())
			}
			b.StopTimer()
			reportHistogramPercentiles(b, hist)
			reportCPUTime(b, cpuStart)
		})

		b.Run("Mode16Allocated/"+sz.name, func(b *testing.B) {
			h, err := gusset.Open(gusset.WithPoolSize(ps), gusset.WithDiagnosticEngine())
			if err != nil {
				b.Fatalf("Open failed: %v", err)
			}
			defer h.Close()

			ctx := context.Background()
			req := make([]byte, 6)
			req[0] = 16 // diagnostic mode 16: BufferAlloc chunked output
			binary.LittleEndian.PutUint32(req[1:5], uint32(sz.bytes))
			req[5] = 0x5A

			hist := loadharness.NewHistogram()

			b.SetBytes(int64(sz.bytes))
			b.ReportAllocs()
			b.ResetTimer()
			cpuStart := loadharness.CPUTimeNS()
			for i := 0; i < b.N; i++ {
				start := time.Now()
				ticket, err := h.Submit(ctx, req)
				if err != nil {
					b.Fatalf("Submit failed: %v", err)
				}
				outBuf, err := h.WaitBuffer(ctx, ticket)
				if err != nil {
					b.Fatalf("WaitBuffer failed: %v", err)
				}
				if n, _, err := lengthAndTail(outBuf); err != nil || n != sz.bytes {
					_ = outBuf.Free()
					b.Fatalf("mode 16 output length = %d, want %d (err=%v)", n, sz.bytes, err)
				}
				_ = outBuf.Free()
				hist.Record(time.Since(start).Nanoseconds())
			}
			b.StopTimer()
			reportHistogramPercentiles(b, hist)
			reportCPUTime(b, cpuStart)
		})

		b.Run(fmt.Sprintf("ChunkedStream/%s", sz.name), func(b *testing.B) {
			const chunkSize = 1 << 20 // 1 MiB chunks
			chunks := sz.bytes / chunkSize

			h, err := gusset.Open(gusset.WithPoolSize(ps), gusset.WithDiagnosticEngine())
			if err != nil {
				b.Fatalf("Open failed: %v", err)
			}
			defer h.Close()

			ctx := context.Background()
			hist := loadharness.NewHistogram()

			b.SetBytes(int64(2 * sz.bytes))
			b.ReportAllocs()
			b.ResetTimer()
			cpuStart := loadharness.CPUTimeNS()
			for i := 0; i < b.N; i++ {
				start := time.Now()
				for c := range chunks {
					inBuf, err := h.NewBuffer(chunkSize)
					if err != nil {
						b.Fatalf("NewBuffer(%d) failed: %v", chunkSize, err)
					}
					if err := fillEcho(inBuf, byte(c)); err != nil {
						_ = inBuf.Free()
						b.Fatalf("Buffer.Write chunk %d failed: %v", c, err)
					}

					ticket, err := h.Submit(ctx, inBuf)
					if err != nil {
						_ = inBuf.Free()
						b.Fatalf("Submit chunk %d failed: %v", c, err)
					}
					outBuf, err := h.WaitBuffer(ctx, ticket)
					if err != nil {
						_ = inBuf.Free()
						b.Fatalf("WaitBuffer chunk %d failed: %v", c, err)
					}
					if n, _, err := lengthAndTail(outBuf); err != nil || n != chunkSize {
						_ = outBuf.Free()
						_ = inBuf.Free()
						b.Fatalf("chunk %d length = %d, want %d (err=%v)", c, n, chunkSize, err)
					}
					_ = outBuf.Free()
					_ = inBuf.Free()
				}
				hist.Record(time.Since(start).Nanoseconds())
			}
			b.StopTimer()
			reportHistogramPercentiles(b, hist)
			reportCPUTime(b, cpuStart)
		})
	}
}

// fillEcho makes buf a diagnostic mode 0 (echo) request ending in tail.
func fillEcho(buf *gusset.Buffer, tail byte) error {
	return buf.Write(func(p []byte) error {
		p[0] = 0
		p[len(p)-1] = tail
		return nil
	})
}

// lengthAndTail returns buf's length and last byte.
func lengthAndTail(buf *gusset.Buffer) (n int, tail byte, err error) {
	err = buf.Read(func(p []byte) error {
		if n = len(p); n > 0 {
			tail = p[n-1]
		}
		return nil
	})
	return n, tail, err
}
