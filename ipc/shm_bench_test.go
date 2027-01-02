package ipc

import (
	"context"
	"testing"
	"time"
)

func BenchmarkShmChurn_Proc_CallBuffer_1MiB_Reused(b *testing.B) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	p, err := Start(ctx, newWorkerCmd(workerPoolEnv+"=4"))
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = p.Close() }()

	const payloadSize = 1 << 20
	inBuf, err := p.NewBuffer(payloadSize)
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = inBuf.Free() }()

	data := inBuf.Bytes()
	data[0] = 0 // diagnostic echo mode
	for i := 1; i < len(data); i++ {
		data[i] = byte(i)
	}

	// Warm up pages once before measuring steady-state latency and allocs.
	warm, err := p.CallBuffer(ctx, inBuf)
	if err != nil {
		b.Fatal(err)
	}
	_ = warm.Free()

	callCtx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		outBuf, err := p.CallBuffer(callCtx, inBuf)
		if err != nil {
			b.Fatal(err)
		}
		if len(outBuf.Bytes()) != payloadSize {
			b.Fatalf("got %d bytes, want %d", len(outBuf.Bytes()), payloadSize)
		}
		if err := outBuf.Free(); err != nil {
			b.Fatal(err)
		}
	}
	b.StopTimer()
}

func BenchmarkShmChurn_Proc_CallBuffer_1MiB_Alloc(b *testing.B) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	p, err := Start(ctx, newWorkerCmd(workerPoolEnv+"=4"))
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = p.Close() }()

	const payloadSize = 1 << 20
	// Warm up slab pages once.
	warmIn, err := p.NewBuffer(payloadSize)
	if err != nil {
		b.Fatal(err)
	}
	warmIn.Bytes()[0] = 0
	warmOut, err := p.CallBuffer(ctx, warmIn)
	if err != nil {
		b.Fatal(err)
	}
	_ = warmOut.Free()
	_ = warmIn.Free()

	callCtx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		inBuf, err := p.NewBuffer(payloadSize)
		if err != nil {
			b.Fatal(err)
		}
		inBuf.Bytes()[0] = 0
		outBuf, err := p.CallBuffer(callCtx, inBuf)
		if err != nil {
			_ = inBuf.Free()
			b.Fatal(err)
		}
		if len(outBuf.Bytes()) != payloadSize {
			b.Fatalf("got %d bytes, want %d", len(outBuf.Bytes()), payloadSize)
		}
		_ = outBuf.Free()
		_ = inBuf.Free()
	}
	b.StopTimer()
}

func BenchmarkShmChurn_Proc_Call_64B(b *testing.B) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	p, err := Start(ctx, newWorkerCmd(workerPoolEnv+"=4"))
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = p.Close() }()

	in := make([]byte, 64)
	in[0] = 0 // diagnostic echo mode
	for i := 1; i < len(in); i++ {
		in[i] = byte(i)
	}

	// Warm up once.
	if _, err := p.Call(ctx, in); err != nil {
		b.Fatal(err)
	}

	callCtx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		out, err := p.Call(callCtx, in)
		if err != nil {
			b.Fatal(err)
		}
		if len(out) != len(in) {
			b.Fatalf("got %d bytes, want %d", len(out), len(in))
		}
	}
	b.StopTimer()
}
