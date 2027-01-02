//go:build gusset_uniffi_engine

//lint:file-ignore SA1019 Buffer.Bytes is deprecated in favor of Read/Write; kept for backward-compatibility tests.

package uniffi_bindgen_go_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/gusset"
	uniffi "github.com/bharathvbcr/gusset/examples/uniffi_bindgen_go"
)

var defaultEngineOnce sync.Once
var defaultEngineErr error

func ensureDefaultEngineRegistered(tb testing.TB) {
	tb.Helper()
	defaultEngineOnce.Do(func() {
		defaultEngineErr = uniffi.RegisterDefaultEngine()
	})
	if defaultEngineErr != nil {
		tb.Fatalf("RegisterDefaultEngine: %v", defaultEngineErr)
	}
}

type testHostCallback struct {
	sleep time.Duration
	calls atomic.Int64
}

func (cb *testHostCallback) OnCall(ctx context.Context, key string, seq int32) (string, error) {
	cb.calls.Add(1)
	if cb.sleep > 0 {
		timer := time.NewTimer(cb.sleep)
		select {
		case <-ctx.Done():
			timer.Stop()
			return "", ctx.Err()
		case <-timer.C:
		}
	}
	return fmt.Sprintf("%s:%d", key, seq), nil
}

// Verifies 1,000 sequential and 1,000 concurrent Go callback_interface host
// callbacks across a 4-worker pool with Go-side sleeps execute without
// deadlocking or parking Rust worker threads.
func TestYieldResume_HostCallbacks_SequentialAndConcurrent(t *testing.T) {
	ensureDefaultEngineRegistered(t)

	h, err := gusset.Open(
		gusset.WithPoolSize(4),
		gusset.WithOpcode(uniffi.DefaultOpcode),
	)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	tr := uniffi.NewGussetTransport(h)
	client := uniffi.NewClient(tr)

	cb := &testHostCallback{sleep: 50 * time.Microsecond}
	if err := client.RegisterHostCallback(cb); err != nil {
		t.Fatalf("RegisterHostCallback: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// 1,000 sequential host callbacks.
	last, err := client.InvokeHostCallbacks(ctx, "seq", 1000)
	if err != nil {
		t.Fatalf("sequential InvokeHostCallbacks(1000): %v", err)
	}
	if last != "seq:999" {
		t.Fatalf("sequential last reply = %q, want %q", last, "seq:999")
	}
	if got := cb.calls.Load(); got != 1000 {
		t.Fatalf("sequential callback count = %d, want 1000", got)
	}

	// 1,000 concurrent host callbacks across 16 goroutines (4x the 4-worker pool)
	// with Go-side sleeps: if workers were parked during Go callbacks, 16 callers
	// with 4 workers would stall or deadlock.
	cb.calls.Store(0)
	cb.sleep = 200 * time.Microsecond

	const goroutines = 16
	const totalCalls = 1000
	var wg sync.WaitGroup
	errCh := make(chan error, goroutines)

	for g := range goroutines {
		count := totalCalls / goroutines
		if g < totalCalls%goroutines {
			count++
		}
		wg.Add(1)
		go func(id, n int) {
			defer wg.Done()
			key := fmt.Sprintf("g%d", id)
			reply, callErr := client.InvokeHostCallbacks(ctx, key, int32(n))
			if callErr != nil {
				errCh <- fmt.Errorf("goroutine %d: %w", id, callErr)
				return
			}
			want := fmt.Sprintf("%s:%d", key, n-1)
			if reply != want {
				errCh <- fmt.Errorf("goroutine %d: got %q, want %q", id, reply, want)
			}
		}(g, count)
	}
	wg.Wait()
	close(errCh)

	for callErr := range errCh {
		t.Error(callErr)
	}
	if got := cb.calls.Load(); got != totalCalls {
		t.Fatalf("concurrent callback count = %d, want %d", got, totalCalls)
	}
}

// Verifies that cancelling a Go context mid-stream sends Cancel(token), drops
// the Rust continuation entry, and returns gusset_alloc_stats live bytes to baseline.
func TestYieldResume_MidStreamCancelDropsContinuationAndReleasesMemory(t *testing.T) {
	ensureDefaultEngineRegistered(t)

	h, err := gusset.Open(
		gusset.WithPoolSize(2),
		gusset.WithOpcode(uniffi.DefaultOpcode),
	)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	client := uniffi.NewClient(uniffi.NewGussetTransport(h))

	const retainedBytes = 256 * 1024
	baseline := gusset.Stats().LiveBytes

	streamCtx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var observedMidStream uint64
	chunks := 0
	err = client.StreamWithRetainedState(streamCtx, 512*1024, 16*1024, retainedBytes, func(chunk []byte) error {
		chunks++
		observedMidStream = gusset.Stats().LiveBytes
		if chunks == 1 {
			cancel()
		}
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("mid-stream cancel: got err=%v, want context.Canceled", err)
	}
	if chunks != 1 {
		t.Fatalf("expected cancellation after 1 chunk, got %d chunks", chunks)
	}
	if observedMidStream < baseline+retainedBytes {
		t.Fatalf("expected live bytes mid-stream >= %d (baseline %d + retained %d), got %d",
			baseline+retainedBytes, baseline, retainedBytes, observedMidStream)
	}

	after := gusset.Stats().LiveBytes
	if after != baseline {
		t.Fatalf("live bytes after mid-stream cancel = %d, want baseline %d (leaked %d bytes)",
			after, baseline, int64(after)-int64(baseline))
	}
}

// Verifies that a panic during a resumed continuation turn triggers catch_unwind,
// poisons the handle, and cleans up all live continuations for that handle.
func TestYieldResume_PanicOnResumePoisonsHandleAndClearsContinuations(t *testing.T) {
	ensureDefaultEngineRegistered(t)

	h, err := gusset.Open(
		gusset.WithPoolSize(2),
		gusset.WithOpcode(uniffi.DefaultOpcode),
	)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	client := uniffi.NewClient(uniffi.NewGussetTransport(h))
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	const retainedBytes = 256 * 1024
	baseline := gusset.Stats().LiveBytes

	// Hold a second continuation live on the same handle while PanicOnResume runs.
	firstChunkSeen := make(chan struct{})
	releasePaused := make(chan struct{})
	pausedDone := make(chan error, 1)

	go func() {
		pausedDone <- client.StreamWithRetainedState(ctx, 512*1024, 16*1024, retainedBytes, func(_ []byte) error {
			select {
			case <-firstChunkSeen:
			default:
				close(firstChunkSeen)
			}
			<-releasePaused
			return nil
		})
	}()

	<-firstChunkSeen
	if live := gusset.Stats().LiveBytes; live < baseline+retainedBytes {
		t.Fatalf("expected retained continuation live bytes >= %d, got %d", baseline+retainedBytes, live)
	}

	var panicChunks int
	err = client.PanicOnResume(ctx, func(chunk []byte) error {
		panicChunks++
		if string(chunk) != "first-chunk" {
			t.Errorf("unexpected first chunk %q", string(chunk))
		}
		return nil
	})
	if !errors.Is(err, uniffi.ErrEnginePanic) {
		t.Fatalf("PanicOnResume: got %v, want ErrEnginePanic", err)
	}
	if panicChunks != 1 {
		t.Fatalf("PanicOnResume: delivered %d chunks before panic, want 1", panicChunks)
	}

	// Unblock the paused goroutine; its next resume must fail with ErrHandlePoisoned.
	close(releasePaused)
	if pausedErr := <-pausedDone; !errors.Is(pausedErr, uniffi.ErrHandlePoisoned) {
		t.Fatalf("paused stream after poison: got %v, want ErrHandlePoisoned", pausedErr)
	}

	// All live continuations on the poisoned handle must have been dropped.
	if after := gusset.Stats().LiveBytes; after != baseline {
		t.Fatalf("live bytes after handle poison = %d, want baseline %d", after, baseline)
	}

	// Subsequent calls on the poisoned handle must report ErrHandlePoisoned.
	if _, err := client.Calculate(ctx, uniffi.CalculateRequest{Op: uniffi.OpAdd, A: 1, B: 2}); !errors.Is(err, uniffi.ErrHandlePoisoned) {
		t.Fatalf("call on poisoned handle: got %v, want ErrHandlePoisoned", err)
	}
}

// Verifies that yield-resume streaming of 1 MiB in 64 KiB chunks reduces peak
// Rust buffer allocation by >= 60% relative to single-shot Handle.CallBuffer.
func TestYieldResume_Stream1MiBReducesPeakBufferAllocation(t *testing.T) {
	ensureDefaultEngineRegistered(t)

	h, err := gusset.Open(
		gusset.WithPoolSize(2),
		gusset.WithOpcode(uniffi.DefaultOpcode),
	)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	client := uniffi.NewClient(uniffi.NewGussetTransport(h))
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	const totalBytes = 1024 * 1024
	const chunkSize = 64 * 1024

	// 1. Measure streaming live peak delta while validating every byte.
	streamBaseline := gusset.Stats().LiveBytes
	var streamPeakDelta uint64
	var received int
	err = client.StreamBytes(ctx, totalBytes, chunkSize, func(chunk []byte) error {
		if live := gusset.Stats().LiveBytes; live > streamBaseline {
			if delta := live - streamBaseline; delta > streamPeakDelta {
				streamPeakDelta = delta
			}
		}
		for i, b := range chunk {
			want := byte((received + i) & 0xFF)
			if b != want {
				return fmt.Errorf("byte %d = %d, want %d", received+i, b, want)
			}
		}
		received += len(chunk)
		return nil
	})
	if err != nil {
		t.Fatalf("StreamBytes(1 MiB, 64 KiB): %v", err)
	}
	if received != totalBytes {
		t.Fatalf("StreamBytes received %d bytes, want %d", received, totalBytes)
	}

	// 2. Measure single-shot CallBuffer peak allocation for the same 1 MiB payload.
	// Use Handle.CallBuffer directly so we can observe LiveBytes while the 1 MiB
	// result buffer is held before Free().
	req := uniffi.NewWriter(8)
	req.WriteUint8(uniffi.FrameReqCall)
	req.WriteUint8(uniffi.FnSingleShotBytes)
	req.WriteInt32(totalBytes)

	inBuf, err := h.NewBuffer(len(req.Bytes()))
	if err != nil {
		t.Fatalf("NewBuffer: %v", err)
	}
	copy(inBuf.Bytes(), req.Bytes())

	singleBaseline := gusset.Stats().LiveBytes
	outBuf, err := h.CallBuffer(ctx, inBuf)
	_ = inBuf.Free()
	if err != nil {
		t.Fatalf("CallBuffer single-shot 1 MiB: %v", err)
	}
	singlePeakDelta := gusset.Stats().LiveBytes - singleBaseline
	if len(outBuf.Bytes()) < totalBytes {
		_ = outBuf.Free()
		t.Fatalf("single-shot returned %d bytes, want >= %d", len(outBuf.Bytes()), totalBytes)
	}
	_ = outBuf.Free()

	if singlePeakDelta == 0 {
		t.Fatalf("expected nonzero single-shot peak buffer delta")
	}
	reduction := 1.0 - float64(streamPeakDelta)/float64(singlePeakDelta)
	t.Logf("1 MiB peak Rust buffer allocation: streaming=%d B, single-shot=%d B, reduction=%.1f%%",
		streamPeakDelta, singlePeakDelta, reduction*100)

	if reduction < 0.60 {
		t.Fatalf("peak buffer reduction = %.1f%%, want >= 60.0%% (streaming=%d B, single-shot=%d B)",
			reduction*100, streamPeakDelta, singlePeakDelta)
	}
}

func BenchmarkYieldResumeStream(b *testing.B) {
	ensureDefaultEngineRegistered(b)

	h, err := gusset.Open(
		gusset.WithPoolSize(2),
		gusset.WithOpcode(uniffi.DefaultOpcode),
	)
	if err != nil {
		b.Fatalf("Open: %v", err)
	}
	defer h.Close()

	client := uniffi.NewClient(uniffi.NewGussetTransport(h))
	ctx := context.Background()

	cases := []struct {
		name       string
		totalBytes int32
		chunkSize  int32
	}{
		{"64KiB_16KiB", 64 * 1024, 16 * 1024},
		{"256KiB_64KiB", 256 * 1024, 64 * 1024},
		{"1MiB_64KiB", 1024 * 1024, 64 * 1024},
	}

	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			b.SetBytes(int64(tc.totalBytes))
			chunksPerIter := float64(tc.totalBytes) / float64(tc.chunkSize)
			b.ResetTimer()
			for b.Loop() {
				if err := client.StreamBytes(ctx, tc.totalBytes, tc.chunkSize, func(_ []byte) error {
					return nil
				}); err != nil {
					b.Fatal(err)
				}
			}
			b.StopTimer()
			nsPerChunk := float64(b.Elapsed().Nanoseconds()) / (float64(b.N) * chunksPerIter)
			b.ReportMetric(nsPerChunk, "ns/chunk")
		})
	}
}

func BenchmarkSingleShotCallBuffer(b *testing.B) {
	ensureDefaultEngineRegistered(b)

	h, err := gusset.Open(
		gusset.WithPoolSize(2),
		gusset.WithOpcode(uniffi.DefaultOpcode),
	)
	if err != nil {
		b.Fatalf("Open: %v", err)
	}
	defer h.Close()

	client := uniffi.NewClient(uniffi.NewGussetTransport(h))
	ctx := context.Background()

	sizes := []struct {
		name  string
		bytes int32
	}{
		{"64KiB", 64 * 1024},
		{"256KiB", 256 * 1024},
		{"1MiB", 1024 * 1024},
	}

	for _, tc := range sizes {
		b.Run(tc.name, func(b *testing.B) {
			b.SetBytes(int64(tc.bytes))
			b.ResetTimer()
			for b.Loop() {
				out, err := client.SingleShotBytes(ctx, tc.bytes)
				if err != nil {
					b.Fatal(err)
				}
				if len(out) != int(tc.bytes) {
					b.Fatalf("len=%d, want %d", len(out), tc.bytes)
				}
			}
		})
	}
}

func BenchmarkHostCallbackRoundTrip(b *testing.B) {
	ensureDefaultEngineRegistered(b)

	h, err := gusset.Open(
		gusset.WithPoolSize(2),
		gusset.WithOpcode(uniffi.DefaultOpcode),
	)
	if err != nil {
		b.Fatalf("Open: %v", err)
	}
	defer h.Close()

	client := uniffi.NewClient(uniffi.NewGussetTransport(h))
	if err := client.RegisterHostCallback(&testHostCallback{}); err != nil {
		b.Fatalf("RegisterHostCallback: %v", err)
	}

	ctx := context.Background()
	const batch = 10
	b.ResetTimer()
	for b.Loop() {
		if _, err := client.InvokeHostCallbacks(ctx, "bench", batch); err != nil {
			b.Fatal(err)
		}
	}
	b.StopTimer()
	nsPerCb := float64(b.Elapsed().Nanoseconds()) / (float64(b.N) * batch)
	b.ReportMetric(nsPerCb, "ns/callback")
}

// Experiment 1a: 1,000 timed-out StreamWithRetainedState calls must neither
// exhaust the per-handle continuation limit nor leak Rust memory or live
// continuations.
func TestYieldResume_Experiment1a_1000TimedOutStreamsZeroLeak(t *testing.T) {
	ensureDefaultEngineRegistered(t)

	h, err := gusset.Open(
		gusset.WithPoolSize(2),
		gusset.WithOpcode(uniffi.DefaultOpcode),
		gusset.WithMaxContinuations(16),
		gusset.WithContinuationTTL(5*time.Second),
	)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	client := uniffi.NewClient(uniffi.NewGussetTransport(h))

	// Warm up one call so any one-time lazy allocations are in baseline.
	if _, err := client.Calculate(context.Background(), uniffi.CalculateRequest{Op: uniffi.OpAdd, A: 1, B: 2}); err != nil {
		t.Fatalf("warmup Calculate: %v", err)
	}
	baselineBytes := gusset.Stats().LiveBytes
	baselineCont := gusset.Stats().LiveContinuations

	const iterations = 1000
	for i := range iterations {
		// Alternate very tight deadlines (triggering mid-turn cancellation in Rust)
		// with immediate chunk-1 cancellations (triggering Go direct cancel).
		if i%2 == 0 {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Microsecond)
			err = client.StreamWithRetainedState(ctx, 256*1024, 16*1024, 32*1024, func(_ []byte) error {
				return nil
			})
			cancel()
		} else {
			ctx, cancel := context.WithCancel(context.Background())
			err = client.StreamWithRetainedState(ctx, 256*1024, 16*1024, 32*1024, func(_ []byte) error {
				cancel()
				return nil
			})
			cancel()
		}
		if err != nil && !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
			t.Fatalf("iteration %d: unexpected error (possible continuation exhaustion): %v", i, err)
		}
	}

	// Wait for any abandoned worker turns to drain before asserting baseline.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		st := gusset.Stats()
		if st.LiveContinuations == baselineCont && st.LiveBytes == baselineBytes {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	st := gusset.Stats()
	if st.LiveContinuations != baselineCont {
		t.Fatalf("LiveContinuations after %d timed-out streams = %d, want %d",
			iterations, st.LiveContinuations, baselineCont)
	}
	if st.LiveBytes != baselineBytes {
		t.Fatalf("LiveBytes after %d timed-out streams = %d, want baseline %d (delta %d)",
			iterations, st.LiveBytes, baselineBytes, int64(st.LiveBytes)-int64(baselineBytes))
	}
}

// Experiment 1b: Saturating a 2-worker pool with 300ms ExecuteSlowJob calls
// must not stall Handle.CancelContinuation or CallFramed cancellation.
func TestYieldResume_Experiment1b_DirectCancelUnderSaturatedPool(t *testing.T) {
	ensureDefaultEngineRegistered(t)

	h, err := gusset.Open(
		gusset.WithPoolSize(2),
		gusset.WithOpcode(uniffi.DefaultOpcode),
	)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	client := uniffi.NewClient(uniffi.NewGussetTransport(h))
	baselineCont := gusset.Stats().LiveContinuations
	baselineBytes := gusset.Stats().LiveBytes

	// Hold one stream suspended at chunk 1 (its worker is immediately returned to the pool).
	streamCtx, streamCancel := context.WithCancel(context.Background())
	defer streamCancel()

	chunkSeen := make(chan struct{})
	releaseChunk := make(chan struct{})
	streamDone := make(chan error, 1)
	go func() {
		streamDone <- client.StreamWithRetainedState(streamCtx, 512*1024, 16*1024, 128*1024, func(_ []byte) error {
			close(chunkSeen)
			<-releaseChunk
			return nil
		})
	}()

	<-chunkSeen
	if got := gusset.Stats().LiveContinuations; got != baselineCont+1 {
		t.Fatalf("LiveContinuations while suspended = %d, want %d", got, baselineCont+1)
	}

	// Saturate both workers of the 2-worker pool with 300ms ExecuteSlowJob calls.
	var slowWG sync.WaitGroup
	slowErrs := make(chan error, 2)
	for range 2 {
		slowWG.Add(1)
		go func() {
			defer slowWG.Done()
			_, slowErr := client.ExecuteSlowJob(context.Background(), 300*time.Millisecond)
			if slowErr != nil {
				slowErrs <- slowErr
			}
		}()
	}
	// Give both slow jobs a moment to occupy both worker threads.
	time.Sleep(30 * time.Millisecond)

	// Measure direct Handle.CancelContinuation latency while pool is saturated.
	directStart := time.Now()
	if err := h.CancelContinuation(0); err != nil {
		t.Fatalf("direct Handle.CancelContinuation(0): %v", err)
	}
	directElapsed := time.Since(directStart)
	if directElapsed >= time.Millisecond {
		t.Fatalf("direct Handle.CancelContinuation under saturated pool took %v, want < 1ms", directElapsed)
	}

	// Now cancel the suspended stream while both workers remain saturated.
	streamCancel()
	cancelStart := time.Now()
	close(releaseChunk)
	streamErr := <-streamDone
	cancelElapsed := time.Since(cancelStart)

	if !errors.Is(streamErr, context.Canceled) {
		t.Fatalf("cancelled stream err = %v, want context.Canceled", streamErr)
	}
	if cancelElapsed >= 50*time.Millisecond {
		t.Fatalf("stream cancel under 300ms saturated pool took %v, want < 50ms", cancelElapsed)
	}
	if got := gusset.Stats().LiveContinuations; got != baselineCont {
		t.Fatalf("LiveContinuations immediately after cancel = %d, want %d", got, baselineCont)
	}

	slowWG.Wait()
	close(slowErrs)
	for slowErr := range slowErrs {
		t.Fatalf("ExecuteSlowJob failed: %v", slowErr)
	}

	if got := gusset.Stats().LiveBytes; got != baselineBytes {
		t.Fatalf("LiveBytes after drain = %d, want baseline %d", got, baselineBytes)
	}
}

// Experiment 1c: Concurrent Handle.Close() while onChunk is running must never
// cause a use-after-free or deadlock (verified under go test -race).
func TestYieldResume_Experiment1c_ConcurrentCloseDuringOnChunk(t *testing.T) {
	ensureDefaultEngineRegistered(t)

	for iter := range 20 {
		h, err := gusset.Open(
			gusset.WithPoolSize(2),
			gusset.WithOpcode(uniffi.DefaultOpcode),
		)
		if err != nil {
			t.Fatalf("iter %d: Open: %v", iter, err)
		}
		client := uniffi.NewClient(uniffi.NewGussetTransport(h))

		closeStarted := make(chan struct{})
		closeDone := make(chan error, 1)
		streamDone := make(chan error, 1)
		var closeOnce sync.Once

		go func() {
			streamDone <- client.StreamBytes(context.Background(), 512*1024, 16*1024, func(chunk []byte) error {
				closeOnce.Do(func() {
					close(closeStarted)
					go func() {
						closeDone <- h.Close()
					}()
				})
				// Hold and read every byte of chunk while Handle.Close() runs concurrently.
				time.Sleep(2 * time.Millisecond)
				var checksum byte
				for _, b := range chunk {
					checksum ^= b
				}
				_ = checksum
				return nil
			})
		}()

		select {
		case <-closeStarted:
		case <-time.After(5 * time.Second):
			_ = h.Close()
			t.Fatalf("iter %d: timed out waiting for onChunk", iter)
		}

		select {
		case closeErr := <-closeDone:
			if closeErr != nil {
				t.Fatalf("iter %d: Handle.Close returned %v", iter, closeErr)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("iter %d: deadlock waiting for Handle.Close during onChunk", iter)
		}

		select {
		case streamErr := <-streamDone:
			if streamErr != nil && !errors.Is(streamErr, uniffi.ErrTransportClosed) && !errors.Is(streamErr, gusset.ErrClosed) {
				t.Fatalf("iter %d: unexpected stream error: %v", iter, streamErr)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("iter %d: deadlock waiting for StreamBytes after Handle.Close", iter)
		}
	}
}

func BenchmarkCallFramed_ChunkCopy_16KiB(b *testing.B) {
	ensureDefaultEngineRegistered(b)

	h, err := gusset.Open(
		gusset.WithPoolSize(2),
		gusset.WithOpcode(uniffi.DefaultOpcode),
	)
	if err != nil {
		b.Fatalf("Open: %v", err)
	}
	defer h.Close()

	client := uniffi.NewClient(uniffi.NewGussetTransport(h))
	ctx := context.Background()
	const totalBytes = 256 * 1024
	const chunkSize = 16 * 1024
	const chunksPerCall = totalBytes / chunkSize

	b.ReportAllocs()
	b.SetBytes(totalBytes)
	b.ResetTimer()
	for b.Loop() {
		if err := client.StreamBytes(ctx, totalBytes, chunkSize, func(_ []byte) error {
			return nil
		}); err != nil {
			b.Fatal(err)
		}
	}
	b.StopTimer()
	nsPerChunk := float64(b.Elapsed().Nanoseconds()) / (float64(b.N) * chunksPerCall)
	b.ReportMetric(nsPerChunk, "ns/chunk")
}

func BenchmarkCancelContinuation_DirectABI(b *testing.B) {
	ensureDefaultEngineRegistered(b)

	h, err := gusset.Open(
		gusset.WithPoolSize(2),
		gusset.WithOpcode(uniffi.DefaultOpcode),
	)
	if err != nil {
		b.Fatalf("Open: %v", err)
	}
	defer h.Close()

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if err := h.CancelContinuation(1); err != nil {
			b.Fatal(err)
		}
	}
}
