package ipc

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"github.com/bharathvbcr/gusset"
	"github.com/bharathvbcr/gusset/internal/ffi"
	"github.com/bharathvbcr/gusset/internal/wirecheck"
)

func TestRingLayout_AlignmentAndSize(t *testing.T) {
	if unsafe.Sizeof(ringHeader{}) != ringHeaderSize {
		t.Fatalf("ringHeader size = %d, want %d", unsafe.Sizeof(ringHeader{}), ringHeaderSize)
	}
	if unsafe.Sizeof(reqSlot{}) != ringSlotSize {
		t.Fatalf("reqSlot size = %d, want %d", unsafe.Sizeof(reqSlot{}), ringSlotSize)
	}
	if unsafe.Sizeof(respSlot{}) != ringSlotSize {
		t.Fatalf("respSlot size = %d, want %d", unsafe.Sizeof(respSlot{}), ringSlotSize)
	}
	if unsafe.Sizeof(freeSlot{}) != ringFreeSize {
		t.Fatalf("freeSlot size = %d, want %d", unsafe.Sizeof(freeSlot{}), ringFreeSize)
	}
	var h ringHeader
	for _, tc := range []struct {
		name string
		off  uintptr
	}{
		{"reqHead", unsafe.Offsetof(h.reqHead)},
		{"hostClosed", unsafe.Offsetof(h.hostClosed)},
		{"reqTail", unsafe.Offsetof(h.reqTail)},
		{"workerSleeping", unsafe.Offsetof(h.workerSleeping)},
		{"respHead", unsafe.Offsetof(h.respHead)},
		{"workerClosed", unsafe.Offsetof(h.workerClosed)},
		{"respTail", unsafe.Offsetof(h.respTail)},
		{"hostSleeping", unsafe.Offsetof(h.hostSleeping)},
		{"freeHead", unsafe.Offsetof(h.freeHead)},
		{"freeTail", unsafe.Offsetof(h.freeTail)},
	} {
		if tc.off%8 != 0 {
			t.Errorf("%s offset %d is not 8-byte aligned", tc.name, tc.off)
		}
	}
}

func TestRingError_BinaryCodecParity(t *testing.T) {
	hopRing := func(t *testing.T, err error) error {
		t.Helper()
		var slot respSlot
		encodeRingError(&slot, err)
		return decodeRingError(&slot)
	}
	wirecheck.Sentinels(t, "../testdata/public_api.txt", hopRing)
	wirecheck.HostOnly(t, "ErrBudgetExhausted", "ErrMemoryLimit")

	for _, code := range []uint32{0, 1, math.MaxUint32} {
		in := &gusset.Error{Code: gusset.ErrGeneric.Code, DomainCode: code, Msg: "engine", File: "e.rs", Line: 42}
		got, ok := errors.AsType[*gusset.Error](hopRing(t, fmt.Errorf("%w: %w", gusset.ErrShutdown, in)))
		if !ok || got.Code != in.Code || got.DomainCode != code || got.Msg != in.Msg || got.File != in.File || got.Line != in.Line {
			t.Fatalf("binary ring error round-trip mismatch: got %+v, want %+v", got, in)
		}
	}

	// Verify runtime FFI kinds survive binary encoding.
	for _, tc := range []struct {
		name string
		err  error
		want error
	}{
		{"canceled", ffi.NewError(ffi.FFI_ERR, ffi.FFI_KIND_CANCELED, "cancelled: Explicit", "", 0), context.Canceled},
		{"deadline", ffi.NewError(ffi.FFI_ERR, ffi.FFI_KIND_DEADLINE_EXCEEDED, "cancelled: DeadlineExceeded", "", 0), context.DeadlineExceeded},
		{"shutdown", ffi.NewError(ffi.FFI_ERR, ffi.FFI_KIND_SHUTDOWN, "cancelled: Shutdown", "", 0), gusset.ErrShutdown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := hopRing(t, tc.err)
			if !errors.Is(got, tc.want) {
				t.Fatalf("errors.Is(%v, %v) = false", got, tc.want)
			}
		})
	}
}

// TestRing_PayloadSizesAndWraparoundConcurrency verifies 64 B, 4 KiB, 64 KiB,
// 1 MiB, and 8 MiB payloads with concurrent callers saturating poolSize and
// wrapping the 2048-slot ring multiple times over >= 10,000 calls.
func TestRing_PayloadSizesAndWraparoundConcurrency(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	const poolSize = 4
	p, err := Start(ctx, newWorkerCmd(fmt.Sprintf("%s=%d", workerPoolEnv, poolSize)))
	if err != nil {
		t.Fatal(err)
	}
	shmDir := p.shm.dir
	t.Cleanup(func() { _ = p.Close() })

	// 1. Verify exact echo across all required payload sizes: 64 B, 4 KiB, 64 KiB, 1 MiB, 8 MiB.
	sizes := []int{64, 4 << 10, 64 << 10, 1 << 20, 8 << 20}
	for _, sz := range sizes {
		t.Run(fmt.Sprintf("size_%d", sz), func(t *testing.T) {
			if sz <= maxInlineInput {
				in := make([]byte, sz)
				in[0] = 0 // diagnostic echo
				for i := 1; i < sz; i++ {
					in[i] = byte((i*17 + sz) & 0xff)
				}
				out, err := p.Call(ctx, in)
				if err != nil {
					t.Fatalf("Call(%d): %v", sz, err)
				}
				if !bytes.Equal(out, in) {
					t.Fatalf("Call(%d) payload mismatch (got len %d)", sz, len(out))
				}
				return
			}
			buf, err := p.NewBuffer(sz)
			if err != nil {
				t.Fatalf("NewBuffer(%d): %v", sz, err)
			}
			defer func() { _ = buf.Free() }()
			in := buf.Bytes()
			in[0] = 0 // diagnostic echo
			in[1] = byte(sz >> 16)
			in[sz/2] = 0xA5
			in[sz-1] = 0x5A

			outBuf, err := p.CallBuffer(ctx, buf)
			if err != nil {
				t.Fatalf("CallBuffer(%d): %v", sz, err)
			}
			defer func() { _ = outBuf.Free() }()
			got := outBuf.Bytes()
			if len(got) != sz || got[0] != 0 || got[1] != byte(sz>>16) || got[sz/2] != 0xA5 || got[sz-1] != 0x5A {
				t.Fatalf("CallBuffer(%d) mismatch (len=%d)", sz, len(got))
			}
		})
	}

	// 2. Concurrent ring wraparound over 10,000+ calls saturating poolSize.
	const (
		callers        = 16 // 4x poolSize to saturate bulkhead
		callsPerCaller = 640
		totalCalls     = callers * callsPerCaller // 10,240 calls (> 5x ring wraparound)
	)
	var (
		wg       sync.WaitGroup
		errCount atomic.Int64
		firstErr atomic.Value
	)
	recordErr := func(err error) {
		errCount.Add(1)
		firstErr.CompareAndSwap(nil, err)
	}

	for g := range callers {
		wg.Add(1)
		go func(gid int) {
			defer wg.Done()
			small := make([]byte, 64)
			for i := range callsPerCaller {
				if i%64 == 0 {
					// Mix 64 KiB slab calls into the concurrent stream.
					buf, err := p.NewBuffer(64 << 10)
					if err != nil {
						recordErr(fmt.Errorf("caller %d iter %d NewBuffer: %w", gid, i, err))
						return
					}
					d := buf.Bytes()
					d[0] = 0
					d[1] = byte(gid)
					d[2] = byte(i)
					d[len(d)-1] = byte(gid ^ i)
					out, err := p.CallBuffer(ctx, buf)
					if err != nil {
						_ = buf.Free()
						recordErr(fmt.Errorf("caller %d iter %d CallBuffer: %w", gid, i, err))
						return
					}
					od := out.Bytes()
					if len(od) != 64<<10 || od[1] != byte(gid) || od[2] != byte(i) || od[len(od)-1] != byte(gid^i) {
						_ = out.Free()
						_ = buf.Free()
						recordErr(fmt.Errorf("caller %d iter %d CallBuffer mismatch", gid, i))
						return
					}
					_ = out.Free()
					_ = buf.Free()
					continue
				}
				small[0] = 0
				small[1] = byte(gid)
				small[2] = byte(i)
				small[63] = byte(gid ^ i)
				out, err := p.Call(ctx, small)
				if err != nil {
					recordErr(fmt.Errorf("caller %d iter %d Call: %w", gid, i, err))
					return
				}
				if len(out) != 64 || out[1] != byte(gid) || out[2] != byte(i) || out[63] != byte(gid^i) {
					recordErr(fmt.Errorf("caller %d iter %d Call mismatch", gid, i))
					return
				}
			}
		}(g)
	}
	wg.Wait()
	if n := errCount.Load(); n > 0 {
		t.Fatalf("%d errors across %d concurrent calls; first: %v", n, totalCalls, firstErr.Load())
	}

	if err := p.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := os.Stat(shmDir); !os.IsNotExist(err) {
		t.Fatalf("shmDir %q still exists after Close: %v", shmDir, err)
	}
}

// TestRing_SigkillDuringActiveWrites verifies that SIGKILLing a worker during
// active ring writes never hangs host Wait, WaitBuffer, or Close, preserves
// previously returned *ipc.Buffer slices without corruption, and leaves zero
// leaked shm files after Close().
func TestRing_SigkillDuringActiveWrites(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	p, err := Start(ctx, newWorkerCmd(workerPoolEnv+"=4"))
	if err != nil {
		t.Fatal(err)
	}
	shmDir := p.shm.dir

	// Obtain a large *ipc.Buffer from the worker BEFORE killing it, and keep
	// it live across the crash and Close to prove it is neither corrupted nor
	// unmapped prematurely.
	inBuf, err := p.NewBuffer(256 << 10)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = inBuf.Free() }()
	inBytes := inBuf.Bytes()
	inBytes[0] = 0
	for i := 1; i < len(inBytes); i++ {
		inBytes[i] = byte((i*13 + 5) & 0xff)
	}
	keptOut, err := p.CallBuffer(ctx, inBuf)
	if err != nil {
		t.Fatalf("initial CallBuffer: %v", err)
	}
	defer func() { _ = keptOut.Free() }()
	expectedKept := append([]byte(nil), keptOut.Bytes()...)

	// Flood concurrent Wait and WaitBuffer calls while killing the worker with SIGKILL.
	var wg sync.WaitGroup
	stopFlood := make(chan struct{})
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			reqBuf, berr := p.NewBuffer(64 << 10)
			if berr != nil {
				return
			}
			defer func() { _ = reqBuf.Free() }()
			reqBuf.Bytes()[0] = 0
			for {
				select {
				case <-stopFlood:
					return
				default:
				}
				if out, cerr := p.CallBuffer(ctx, reqBuf); cerr == nil {
					_ = out.Free()
				} else {
					return
				}
			}
		}()
	}

	// Let active ring writes run briefly, then SIGKILL the worker directly.
	time.Sleep(15 * time.Millisecond)
	if p.cmd != nil && p.cmd.Process != nil {
		_ = syscall.Kill(p.cmd.Process.Pid, syscall.SIGKILL)
	}
	close(stopFlood)

	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("active callers hung after worker SIGKILL")
	}

	// Subsequent Wait/Call must fail promptly with ErrPoisoned.
	if _, err := p.Call(ctx, []byte{0, 1}); !errors.Is(err, gusset.ErrPoisoned) {
		t.Fatalf("post-SIGKILL Call err = %v, want ErrPoisoned", err)
	}

	// Close must complete promptly and remove the entire shm directory.
	closeDone := make(chan error, 1)
	go func() { closeDone <- p.Close() }()
	select {
	case err := <-closeDone:
		if err != nil {
			t.Fatalf("Close after SIGKILL: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Close hung after worker SIGKILL")
	}

	if _, err := os.Stat(shmDir); !os.IsNotExist(err) {
		t.Fatalf("shmDir %q leaked after Close: %v", shmDir, err)
	}

	// Previously returned *ipc.Buffer must still be intact and readable!
	if !bytes.Equal(keptOut.Bytes(), expectedKept) {
		t.Fatal("previously returned *ipc.Buffer was corrupted after worker SIGKILL and Close")
	}
	if err := keptOut.Free(); err != nil {
		t.Fatalf("keptOut.Free after Close: %v", err)
	}
}

// TestRunRequestRing_ZeroWorkerPayloadAllocs verifies that runRequestRing reads
// request payloads directly from the pre-mapped host slab into gusset.Buffer
// and writes outBuf.Read directly into the response slab with zero intermediate
// Go []byte payload allocations.
func TestRunRequestRing_ZeroWorkerPayloadAllocs(t *testing.T) {
	h, err := gusset.Open(gusset.WithPoolSize(2), gusset.WithDiagnosticEngine())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = h.Close() }()

	pool, err := newShmPool(0)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.close()

	ring, err := createShmRing(pool.dir, "ring-alloc-test.shm")
	if err != nil {
		t.Fatal(err)
	}
	defer ring.close(true)

	rslab, err := createRespSlab(pool.dir, "w-slab-alloc-test.shm", ring)
	if err != nil {
		t.Fatal(err)
	}
	defer rslab.detachRing()

	arenaCache, err := openWorkerArenaCache(pool.dir)
	if err != nil {
		t.Fatal(err)
	}
	defer arenaCache.close()

	wRespSlab, err := openWorkerRespSlab(pool.dir, "w-slab-alloc-test.shm", ring)
	if err != nil {
		t.Fatal(err)
	}
	defer wRespSlab.close()

	const payloadSize = 1 << 20
	inBuf, err := pool.allocBuffer(payloadSize)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = inBuf.Free() }()
	inBuf.Bytes()[0] = 0

	var shmSeq atomic.Uint64
	var lastSlot respSlot
	publish := func(fn func(*respSlot)) {
		fn(&lastSlot)
		if lastSlot.flags&respFlagHasSlab != 0 && lastSlot.slabArena == 0 {
			rslab.returnBlock(lastSlot.slabOffset, sizeToOrder(int(lastSlot.slabLen)))
		}
	}

	meta := ringReqMeta{
		ticketID:   1,
		flags:      reqFlagHasSlab,
		slabArena:  inBuf.arena,
		slabOffset: inBuf.offset,
		slabLen:    payloadSize,
	}

	bufPool := newWorkerBufCache()
	defer bufPool.freeAll()

	// Warm up once.
	runRequestRing(context.Background(), h, pool.dir, os.Getpid(), &shmSeq, arenaCache, wRespSlab, bufPool, &meta, publish)
	if lastSlot.status != respStatusOK || lastSlot.slabLen != payloadSize {
		t.Fatalf("warmup failed: status=%d len=%d", lastSlot.status, lastSlot.slabLen)
	}

	// Measure total bytes allocated on the Go heap per 1 MiB runRequestRing call.
	// Any intermediate 1 MiB Go []byte copy would show up as >= 1,048,576 B/op.
	res := testing.Benchmark(func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			runRequestRing(context.Background(), h, pool.dir, os.Getpid(), &shmSeq, arenaCache, wRespSlab, bufPool, &meta, publish)
		}
	})
	t.Logf("runRequestRing(1 MiB): %d ns/op, %d B/op, %d allocs/op", res.NsPerOp(), res.AllocedBytesPerOp(), res.AllocsPerOp())
	if res.AllocedBytesPerOp() >= 4096 {
		t.Fatalf("runRequestRing allocated %d B/op (%d allocs/op) for 1 MiB payload, expected 0 payload bytes (< 4096 B/op)", res.AllocedBytesPerOp(), res.AllocsPerOp())
	}
}
