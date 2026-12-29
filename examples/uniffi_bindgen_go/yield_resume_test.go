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

	// 1,000 sequential host callbacks (passing nil uses the registered default callback).
	last, err := client.InvokeHostCallbacks(ctx, nil, "seq", 1000)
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
			reply, callErr := client.InvokeHostCallbacks(ctx, nil, key, int32(n))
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
		if _, err := client.InvokeHostCallbacks(ctx, nil, "bench", batch); err != nil {
			b.Fatal(err)
		}
	}
	b.StopTimer()
	nsPerCb := float64(b.Elapsed().Nanoseconds()) / (float64(b.N) * batch)
	b.ReportMetric(nsPerCb, "ns/callback")
}

// Verifies that compound wire types (Vec<u8>, Vec<T>, Option<T>, HashMap<K, V>,
// nested records, and all integer/float primitives) round-trip cleanly between
// Go and the compiled Rust engine.
func TestCompoundTypes_HashPayloadAndTokenizeText(t *testing.T) {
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
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// HashPayload with Salt present and IncludeHex = true.
	salt := "pepper"
	hashResp, err := client.HashPayload(ctx, uniffi.HashRequest{
		Data:       []byte("hello-gusset"),
		Rounds:     3,
		Salt:       &salt,
		IncludeHex: true,
	})
	if err != nil {
		t.Fatalf("HashPayload(with salt): %v", err)
	}
	if len(hashResp.Digest) != 8 {
		t.Fatalf("Digest len = %d, want 8", len(hashResp.Digest))
	}
	if hashResp.Hex == nil || len(*hashResp.Hex) != 16 {
		t.Fatalf("Hex = %v, want 16-char hex string", hashResp.Hex)
	}
	if wantHex := fmt.Sprintf("%016x", hashResp.Checksum); *hashResp.Hex != wantHex {
		t.Fatalf("Hex = %q, want %q", *hashResp.Hex, wantHex)
	}

	// HashPayload with Salt == nil and IncludeHex = false.
	hashRespNoSalt, err := client.HashPayload(ctx, uniffi.HashRequest{
		Data:       []byte("hello-gusset"),
		Rounds:     1,
		Salt:       nil,
		IncludeHex: false,
	})
	if err != nil {
		t.Fatalf("HashPayload(no salt): %v", err)
	}
	if hashRespNoSalt.Hex != nil {
		t.Fatalf("expected nil Hex when IncludeHex=false, got %q", *hashRespNoSalt.Hex)
	}
	if hashRespNoSalt.Checksum == hashResp.Checksum {
		t.Fatalf("expected salted and unsalted checksums to differ")
	}

	// TokenizeText with HashMap<String, f32>, Vec<u32>, and nested NestedMeta record.
	tokResp, err := client.TokenizeText(ctx, uniffi.TokenizeRequest{
		Text:      "Alpha Beta Gamma",
		Lowercase: true,
		Weights: map[string]float32{
			"alpha": 2.5,
			"beta":  1.25,
		},
	})
	if err != nil {
		t.Fatalf("TokenizeText: %v", err)
	}
	if len(tokResp.TokenIds) != 3 {
		t.Fatalf("TokenIds len = %d, want 3", len(tokResp.TokenIds))
	}
	if tokResp.Metadata.Count != 3 {
		t.Fatalf("Metadata.Count = %d, want 3", tokResp.Metadata.Count)
	}
	if tokResp.Metadata.MinByte != int8('a') {
		t.Fatalf("Metadata.MinByte = %d, want %d", tokResp.Metadata.MinByte, int8('a'))
	}
	if tokResp.Metadata.MaxByte != byte('t') {
		t.Fatalf("Metadata.MaxByte = %d, want %d", tokResp.Metadata.MaxByte, byte('t'))
	}
	if tokResp.Metadata.Offset != -3 {
		t.Fatalf("Metadata.Offset = %d, want -3", tokResp.Metadata.Offset)
	}
	wantTags := []string{"alpha:2.50", "beta:1.25"}
	if len(tokResp.Metadata.Tags) != len(wantTags) {
		t.Fatalf("Metadata.Tags = %v, want %v", tokResp.Metadata.Tags, wantTags)
	}
	for i, w := range wantTags {
		if tokResp.Metadata.Tags[i] != w {
			t.Fatalf("Metadata.Tags[%d] = %q, want %q", i, tokResp.Metadata.Tags[i], w)
		}
	}
}

type taggedHostCallback struct {
	tag   string
	calls atomic.Int64
}

func (cb *taggedHostCallback) OnCall(_ context.Context, key string, seq int32) (string, error) {
	cb.calls.Add(1)
	return fmt.Sprintf("[%s]%s:%d", cb.tag, key, seq), nil
}

// Verifies that concurrent calls on the same client can supply distinct per-call
// HostCallback implementations without cross-talk or data races.
func TestPerCallCallbacks_ConcurrentDistinctImplementations(t *testing.T) {
	ensureDefaultEngineRegistered(t)

	h, err := gusset.Open(
		gusset.WithPoolSize(4),
		gusset.WithOpcode(uniffi.DefaultOpcode),
	)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	client := uniffi.NewClient(uniffi.NewGussetTransport(h))
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	const goroutines = 16
	const callsPerGoroutine = 25
	var wg sync.WaitGroup
	errCh := make(chan error, goroutines)

	for g := range goroutines {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			cb := &taggedHostCallback{tag: fmt.Sprintf("cb-%d", id)}
			key := fmt.Sprintf("req-%d", id)
			got, callErr := client.InvokeHostCallbacks(ctx, cb, key, callsPerGoroutine)
			if callErr != nil {
				errCh <- fmt.Errorf("goroutine %d: %w", id, callErr)
				return
			}
			want := fmt.Sprintf("[cb-%d]req-%d:%d", id, id, callsPerGoroutine-1)
			if got != want {
				errCh <- fmt.Errorf("goroutine %d: got %q, want %q", id, got, want)
				return
			}
			if n := cb.calls.Load(); n != callsPerGoroutine {
				errCh <- fmt.Errorf("goroutine %d: callback count = %d, want %d", id, n, callsPerGoroutine)
			}
		}(g)
	}
	wg.Wait()
	close(errCh)

	for callErr := range errCh {
		t.Error(callErr)
	}
}

type failingThenRecoveringCallback struct {
	failSeq int32
}

func (cb *failingThenRecoveringCallback) OnCall(_ context.Context, key string, seq int32) (string, error) {
	if seq == cb.failSeq {
		return "", fmt.Errorf("simulated host failure on seq %d", seq)
	}
	return fmt.Sprintf("ok:%s:%d", key, seq), nil
}

// Verifies that Go callback errors propagate cleanly into Rust as Err(String)
// and that Rust async functions can either propagate them or recover and issue
// subsequent callback turns without poisoning the handle.
func TestHostCallback_ErrorPropagationAndRecovery(t *testing.T) {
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
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// 1. Error propagation: InvokeHostCallbacks uses `?` and returns the error.
	cbFail := &failingThenRecoveringCallback{failSeq: 1}
	_, err = client.InvokeHostCallbacks(ctx, cbFail, "prop", 3)
	if err == nil {
		t.Fatalf("expected error from InvokeHostCallbacks, got nil")
	}
	if errors.Is(err, uniffi.ErrHandlePoisoned) || errors.Is(err, uniffi.ErrEnginePanic) {
		t.Fatalf("callback error must not poison handle, got: %v", err)
	}

	// 2. Recovery: InvokeHostCallbackWithRecovery catches seq=0 error and calls seq=1.
	cbRecover := &failingThenRecoveringCallback{failSeq: 0}
	got, err := client.InvokeHostCallbackWithRecovery(ctx, cbRecover, "rec")
	if err != nil {
		t.Fatalf("InvokeHostCallbackWithRecovery: %v", err)
	}
	if want := "recovered(simulated host failure on seq 0)->ok:fallback:rec:1"; got != want {
		t.Fatalf("InvokeHostCallbackWithRecovery = %q, want %q", got, want)
	}

	// 3. Handle remains completely healthy after callback errors.
	calcResp, err := client.Calculate(ctx, uniffi.CalculateRequest{Op: uniffi.OpAdd, A: 2, B: 3})
	if err != nil {
		t.Fatalf("Calculate after callback error: %v", err)
	}
	if calcResp.Result != 5 {
		t.Fatalf("Calculate result = %v, want 5", calcResp.Result)
	}
}
