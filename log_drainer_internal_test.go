package gusset

import (
	"context"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type capturedRecord struct {
	Time  time.Time
	Level slog.Level
	Msg   string
	Attrs map[string]slog.Value
}

type captureHandler struct {
	mu       sync.Mutex
	minLevel slog.Level
	records  []capturedRecord
}

func newCaptureHandler(minLevel slog.Level) *captureHandler {
	return &captureHandler{minLevel: minLevel}
}

func (h *captureHandler) Enabled(_ context.Context, lvl slog.Level) bool {
	return lvl >= h.minLevel
}

func (h *captureHandler) Handle(_ context.Context, r slog.Record) error {
	attrs := make(map[string]slog.Value, r.NumAttrs())
	r.Attrs(func(a slog.Attr) bool {
		attrs[a.Key] = a.Value
		return true
	})
	h.mu.Lock()
	h.records = append(h.records, capturedRecord{
		Time:  r.Time,
		Level: r.Level,
		Msg:   r.Message,
		Attrs: attrs,
	})
	h.mu.Unlock()
	return nil
}

func (h *captureHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *captureHandler) WithGroup(string) slog.Handler      { return h }

func (h *captureHandler) snapshot() []capturedRecord {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]capturedRecord, len(h.records))
	copy(out, h.records)
	return out
}

func drainRingClean() {
	buf := make([]byte, logDrainerBufSize)
	for DrainLogs(buf) > 0 {
	}
}

func TestWithTraceExtractor_EndToEndAndFallback(t *testing.T) {
	drainRingClean()

	type customKey struct{}
	wantTID := [16]byte{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09, 0x0a, 0x0b, 0x0c, 0x0d, 0x0e, 0x0f, 0x10}
	wantSID := [8]byte{0xaa, 0xbb, 0xcc, 0xdd, 0x11, 0x22, 0x33, 0x44}

	h, err := Open(
		WithPoolSize(2),
		WithDiagnosticEngine(),
		WithTraceExtractor(func(ctx context.Context) ([16]byte, [8]byte, bool) {
			v, ok := ctx.Value(customKey{}).(struct {
				tid [16]byte
				sid [8]byte
			})
			return v.tid, v.sid, ok
		}),
	)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	capH := newCaptureHandler(slog.LevelDebug)
	drainer := NewLogDrainer(capH, 0)
	defer drainer.Close()

	// 1. Extractor populates TraceID and SpanID without SpanContextKey.
	ctx := context.WithValue(context.Background(), customKey{}, struct {
		tid [16]byte
		sid [8]byte
	}{tid: wantTID, sid: wantSID})
	if _, err := h.Call(ctx, []byte{14, 1}); err != nil {
		t.Fatalf("Call mode 14: %v", err)
	}
	if n := drainer.Flush(); n == 0 {
		t.Fatalf("expected at least 1 drained log record")
	}

	recs := capH.snapshot()
	found := false
	wantTIDHex := hex.EncodeToString(wantTID[:])
	wantSIDHex := hex.EncodeToString(wantSID[:])
	for _, r := range recs {
		if r.Msg != "worker log event 0" {
			continue
		}
		found = true
		if r.Level != slog.LevelInfo {
			t.Errorf("level = %v, want INFO", r.Level)
		}
		if r.Time.IsZero() {
			t.Errorf("expected non-zero timestamp")
		}
		if got := r.Attrs["trace_id"].String(); got != wantTIDHex {
			t.Errorf("trace_id = %q, want %q", got, wantTIDHex)
		}
		if got := r.Attrs["span_id"].String(); got != wantSIDHex {
			t.Errorf("span_id = %q, want %q", got, wantSIDHex)
		}
		if hid, ok := r.Attrs["handle_id"]; !ok || hid.Uint64() == 0 {
			t.Errorf("expected non-zero handle_id, got %v (present=%v)", hid, ok)
		}
		if op, ok := r.Attrs["opcode"]; !ok || op.Uint64() != 0 {
			t.Errorf("expected opcode=0, got %v (present=%v)", op, ok)
		}
		if tkt, ok := r.Attrs["ticket"]; !ok || tkt.Uint64() == 0 {
			t.Errorf("expected non-zero ticket, got %v (present=%v)", tkt, ok)
		}
	}
	if !found {
		t.Fatalf("did not observe structured worker log event 0 in %+v", recs)
	}

	// 2. When extractor returns false, fall back to SpanContextKey.
	fallbackTID := [16]byte{0xfe, 0xed, 0xfa, 0xce}
	fallbackCtx := context.WithValue(context.Background(), SpanContextKey, testSpanCarrier{trace: fallbackTID})
	hdr, err := callHeaderIDs(fallbackCtx, 0, 0, nil, h.state.traceExtractor)
	if err != nil {
		t.Fatalf("callHeaderIDs fallback: %v", err)
	}
	if hdr.TraceID != fallbackTID || hdr.SpanID != ([8]byte{0xfe}) {
		t.Fatalf("fallback header = (%x, %x), want (%x, %x)", hdr.TraceID, hdr.SpanID, fallbackTID, [8]byte{0xfe})
	}
}

func TestWithTraceExtractor_PanicDoesNotLeakPermit(t *testing.T) {
	shouldPanic := true
	h, err := Open(
		WithPoolSize(1),
		WithDiagnosticEngine(),
		WithTraceExtractor(func(context.Context) ([16]byte, [8]byte, bool) {
			if shouldPanic {
				panic("extractor exploded")
			}
			return [16]byte{1}, [8]byte{2}, true
		}),
	)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	_, err = h.Call(context.Background(), []byte{0, 7})
	if err == nil || !strings.Contains(err.Error(), "trace extractor panicked: extractor exploded") {
		t.Fatalf("expected extractor panic error, got: %v", err)
	}

	// Pool size is 1; if the panicking extractor leaked a permit, this call
	// will time out instead of completing immediately.
	shouldPanic = false
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := h.Call(ctx, []byte{0, 7})
	if err != nil || len(out) != 2 || out[1] != 7 {
		t.Fatalf("Call after panicking extractor: out=%v err=%v (permit leaked?)", out, err)
	}
}

func TestLogDrainer_LiveTickerAndCloseFlush(t *testing.T) {
	drainRingClean()

	h, err := Open(WithPoolSize(1), WithDiagnosticEngine())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	capH := newCaptureHandler(slog.LevelDebug)
	drainer := NewLogDrainer(capH, 10*time.Millisecond)

	if _, err := h.Call(context.Background(), []byte{14, 3}); err != nil {
		t.Fatalf("Call mode 14: %v", err)
	}

	// Wait for background ticker to deliver live records.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if len(capH.snapshot()) >= 3 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := len(capH.snapshot()); got < 3 {
		t.Fatalf("expected live ticker to deliver >= 3 records, got %d", got)
	}

	// Emit one more event and rely on Close() to flush remaining buffered records.
	if _, err := h.Call(context.Background(), []byte{14, 2}); err != nil {
		t.Fatalf("Call mode 14 second burst: %v", err)
	}
	if err := drainer.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	// Second Close is idempotent.
	if err := drainer.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}

	if got := len(capH.snapshot()); got < 5 {
		t.Fatalf("expected Close to flush remaining records (>= 5 total), got %d", got)
	}
}

func TestLogDrainer_PlainTextAndLevelFallback(t *testing.T) {
	chunks := []string{
		strings.Join([]string{
			`{"ts_ns":1700000000000000000,"level":"DEBUG","msg":"dbg"}`,
			`{"ts_ns":1700000000000000001,"level":"INFO","msg":"inf","opcode":0}`,
			`{"ts_ns":1700000000000000002,"level":"WARN","msg":"wrn","handle_id":4,"ticket":9}`,
			`{"ts_ns":1700000000000000003,"level":"ERROR","msg":"err","trace_id":"0102","span_id":"0304"}`,
			`plain text diagnostic line`,
			`{truncated json line without closing brace`,
			``,
		}, "\n") + "\n",
	}
	idx := 0
	fakeDrain := func(buf []byte) int {
		if idx >= len(chunks) {
			return 0
		}
		n := copy(buf, chunks[idx])
		idx++
		return n
	}

	capH := newCaptureHandler(slog.LevelDebug)
	drainer := newLogDrainer(capH, 0, fakeDrain)
	defer drainer.Close()

	if n := drainer.Flush(); n != 6 {
		t.Fatalf("Flush() = %d, want 6", n)
	}
	recs := capH.snapshot()
	if len(recs) != 6 {
		t.Fatalf("captured %d records, want 6", len(recs))
	}

	wantLevels := []slog.Level{
		slog.LevelDebug,
		slog.LevelInfo,
		slog.LevelWarn,
		slog.LevelError,
		slog.LevelInfo,
		slog.LevelInfo,
	}
	wantMsgs := []string{
		"dbg",
		"inf",
		"wrn",
		"err",
		"plain text diagnostic line",
		"{truncated json line without closing brace",
	}
	for i := range recs {
		if recs[i].Level != wantLevels[i] {
			t.Errorf("rec[%d].Level = %v, want %v", i, recs[i].Level, wantLevels[i])
		}
		if recs[i].Msg != wantMsgs[i] {
			t.Errorf("rec[%d].Msg = %q, want %q", i, recs[i].Msg, wantMsgs[i])
		}
	}
	if op, ok := recs[1].Attrs["opcode"]; !ok || op.Uint64() != 0 {
		t.Errorf("rec[1] opcode = %v (ok=%v), want 0", op, ok)
	}
	if recs[2].Attrs["handle_id"].Uint64() != 4 || recs[2].Attrs["ticket"].Uint64() != 9 {
		t.Errorf("rec[2] attrs = %+v, want handle_id=4 ticket=9", recs[2].Attrs)
	}
	if recs[3].Attrs["trace_id"].String() != "0102" || recs[3].Attrs["span_id"].String() != "0304" {
		t.Errorf("rec[3] attrs = %+v, want trace_id=0102 span_id=0304", recs[3].Attrs)
	}
}

type callbackHandler struct {
	enabledFn func(context.Context, slog.Level) bool
	handleFn  func(context.Context, slog.Record) error
}

func (h *callbackHandler) Enabled(ctx context.Context, lvl slog.Level) bool {
	if h.enabledFn != nil {
		return h.enabledFn(ctx, lvl)
	}
	return true
}

func (h *callbackHandler) Handle(ctx context.Context, r slog.Record) error {
	if h.handleFn != nil {
		return h.handleFn(ctx, r)
	}
	return nil
}

func (h *callbackHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *callbackHandler) WithGroup(string) slog.Handler      { return h }

func TestLogDrainer_BudgetOptionsAndClamping(t *testing.T) {
	line := `{"ts_ns":1700000000000000000,"level":"INFO","msg":"tick"}` + "\n"

	t.Run("default single 64 KiB snapshot", func(t *testing.T) {
		var calls atomic.Int32
		fakeDrain := func(buf []byte) int {
			calls.Add(1)
			return copy(buf, line)
		}
		capH := newCaptureHandler(slog.LevelDebug)
		d := newLogDrainer(capH, 0, fakeDrain)
		defer d.Close()

		if n := d.Flush(); n != 1 {
			t.Fatalf("Flush() = %d, want 1", n)
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("drainFn called %d times, want 1", got)
		}
	})

	t.Run("WithMaxDrainRounds bounds rounds", func(t *testing.T) {
		var calls atomic.Int32
		fakeDrain := func(buf []byte) int {
			calls.Add(1)
			return copy(buf, line)
		}
		capH := newCaptureHandler(slog.LevelDebug)
		d := newLogDrainer(capH, 0, fakeDrain, WithMaxDrainRounds(3))
		defer d.Close()

		if n := d.Flush(); n != 3 {
			t.Fatalf("Flush() = %d, want 3", n)
		}
		if got := calls.Load(); got != 3 {
			t.Fatalf("drainFn called %d times, want 3", got)
		}
	})

	t.Run("WithMaxDrainBytes bounds bytes below and above 64 KiB", func(t *testing.T) {
		// Below 64 KiB: 2.5 lines budget should cap slice length passed to drainFn.
		budget := len(line)*2 + 10
		var calls atomic.Int32
		var totalBytes atomic.Int64
		fakeDrain := func(buf []byte) int {
			calls.Add(1)
			if len(buf) > budget {
				t.Errorf("drainFn len(buf) = %d, exceeds budget %d", len(buf), budget)
			}
			n := copy(buf, line)
			totalBytes.Add(int64(n))
			return n
		}
		capH := newCaptureHandler(slog.LevelDebug)
		d := newLogDrainer(capH, 0, fakeDrain, WithMaxDrainBytes(budget))
		defer d.Close()

		d.Flush()
		if got := totalBytes.Load(); got > int64(budget) {
			t.Fatalf("drained %d bytes, want <= %d", got, budget)
		}
		if calls.Load() < 2 {
			t.Fatalf("expected at least 2 drain rounds to reach byte budget, got %d", calls.Load())
		}

		// Above 64 KiB: 100 KiB budget should perform 2 rounds (64 KiB + 36 KiB).
		const bigBudget = 100 * 1024
		var bigCalls atomic.Int32
		var bigBytes atomic.Int64
		bigLine := strings.Repeat("a", 63) + "\n"
		bigChunk := strings.Repeat(bigLine, 1024) // 64 KiB
		bigDrain := func(buf []byte) int {
			bigCalls.Add(1)
			n := copy(buf, bigChunk)
			bigBytes.Add(int64(n))
			return n
		}
		d2 := newLogDrainer(slog.DiscardHandler, 0, bigDrain, WithMaxDrainBytes(bigBudget))
		defer d2.Close()

		d2.Flush()
		if got := bigBytes.Load(); got != bigBudget {
			t.Fatalf("drained %d bytes, want %d", got, bigBudget)
		}
		if got := bigCalls.Load(); got != 2 {
			t.Fatalf("bigDrain called %d times, want 2", got)
		}
	})

	t.Run("WithMaxDrainBytes and WithMaxDrainRounds combined", func(t *testing.T) {
		var calls atomic.Int32
		fakeDrain := func(buf []byte) int {
			calls.Add(1)
			return copy(buf, line)
		}
		d := newLogDrainer(slog.DiscardHandler, 0, fakeDrain, WithMaxDrainBytes(10*len(line)), WithMaxDrainRounds(2))
		defer d.Close()

		if n := d.Flush(); n != 2 {
			t.Fatalf("Flush() = %d, want 2", n)
		}
		if got := calls.Load(); got != 2 {
			t.Fatalf("drainFn called %d times, want 2", got)
		}
	})

	t.Run("non-positive budgets clamp to safe bounded defaults and nil option ignored", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			opts []LogDrainerOption
		}{
			{"zero bytes", []LogDrainerOption{WithMaxDrainBytes(0)}},
			{"negative bytes", []LogDrainerOption{WithMaxDrainBytes(-100)}},
			{"zero rounds", []LogDrainerOption{WithMaxDrainRounds(0)}},
			{"negative rounds", []LogDrainerOption{WithMaxDrainRounds(-5)}},
			{"nil option", []LogDrainerOption{nil}},
			{"override positive with non-positive", []LogDrainerOption{WithMaxDrainRounds(10), WithMaxDrainRounds(0)}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var calls atomic.Int32
				fakeDrain := func(buf []byte) int {
					calls.Add(1)
					return copy(buf, line)
				}
				d := newLogDrainer(slog.DiscardHandler, 0, fakeDrain, tc.opts...)
				defer d.Close()

				if n := d.Flush(); n != 1 {
					t.Fatalf("Flush() = %d, want 1", n)
				}
				if got := calls.Load(); got != 1 {
					t.Fatalf("drainFn called %d times, want 1", got)
				}
			})
		}
	})

	t.Run("nil receiver and nil context handling", func(t *testing.T) {
		var nilDrainer *LogDrainer
		if n := nilDrainer.Flush(); n != 0 {
			t.Fatalf("nil.Flush() = %d, want 0", n)
		}
		if n, err := nilDrainer.FlushContext(context.Background()); n != 0 || err != nil {
			t.Fatalf("nil.FlushContext() = (%d, %v), want (0, nil)", n, err)
		}
		if err := nilDrainer.Close(); err != nil {
			t.Fatalf("nil.Close() = %v, want nil", err)
		}
		if err := nilDrainer.CloseContext(context.Background()); err != nil {
			t.Fatalf("nil.CloseContext() = %v, want nil", err)
		}

		d := newLogDrainer(slog.DiscardHandler, 0, func([]byte) int { return 0 })
		defer d.Close()
		var nilCtx context.Context
		if _, err := d.FlushContext(nilCtx); !errors.Is(err, ErrNilContext) {
			t.Fatalf("FlushContext(nil) err = %v, want ErrNilContext", err)
		}
		if err := d.CloseContext(nilCtx); !errors.Is(err, ErrNilContext) {
			t.Fatalf("CloseContext(nil) err = %v, want ErrNilContext", err)
		}
	})
}

func TestLogDrainer_ContextCancellationAndPropagation(t *testing.T) {
	t.Run("pre-canceled FlushContext aborts before draining", func(t *testing.T) {
		var calls atomic.Int32
		d := newLogDrainer(slog.DiscardHandler, 0, func(buf []byte) int {
			calls.Add(1)
			return copy(buf, "hello\n")
		}, WithMaxDrainRounds(5))
		defer d.Close()

		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		n, err := d.FlushContext(ctx)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("FlushContext(canceled) err = %v, want context.Canceled", err)
		}
		if n != 0 || calls.Load() != 0 {
			t.Fatalf("expected 0 lines and 0 drain calls, got lines=%d calls=%d", n, calls.Load())
		}
	})

	t.Run("caller context propagated to handler and mid-flush cancel stops next round", func(t *testing.T) {
		type ctxKey struct{}
		ctx, cancel := context.WithCancel(context.WithValue(context.Background(), ctxKey{}, "req-42"))
		defer cancel()

		var enabledVals []string
		var handleVals []string
		var mu sync.Mutex
		h := &callbackHandler{
			enabledFn: func(c context.Context, _ slog.Level) bool {
				mu.Lock()
				if v, ok := c.Value(ctxKey{}).(string); ok {
					enabledVals = append(enabledVals, v)
				}
				mu.Unlock()
				return true
			},
			handleFn: func(c context.Context, _ slog.Record) error {
				mu.Lock()
				if v, ok := c.Value(ctxKey{}).(string); ok {
					handleVals = append(handleVals, v)
				}
				mu.Unlock()
				cancel()
				return nil
			},
		}

		var calls atomic.Int32
		d := newLogDrainer(h, 0, func(buf []byte) int {
			calls.Add(1)
			return copy(buf, `{"level":"INFO","msg":"one"}`+"\nplain two\n")
		}, WithMaxDrainRounds(10))
		defer d.Close()

		n, err := d.FlushContext(ctx)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("FlushContext err = %v, want context.Canceled", err)
		}
		if n != 2 {
			t.Fatalf("emitted = %d, want 2 (round 1 lines)", n)
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("drainFn called %d times, want 1", got)
		}
		if len(enabledVals) != 2 || len(handleVals) != 2 {
			t.Fatalf("expected caller ctx propagated to Enabled (%v) and Handle (%v)", enabledVals, handleVals)
		}
		for i := range handleVals {
			if enabledVals[i] != "req-42" || handleVals[i] != "req-42" {
				t.Fatalf("unexpected ctx values at %d: enabled=%q handle=%q", i, enabledVals[i], handleVals[i])
			}
		}
	})

	t.Run("CloseContext aborts wait on doneCh when ctx expires and remains idempotent", func(t *testing.T) {
		inHandler := make(chan struct{})
		releaseHandler := make(chan struct{})
		var entered atomic.Bool

		h := &callbackHandler{
			handleFn: func(context.Context, slog.Record) error {
				if entered.CompareAndSwap(false, true) {
					close(inHandler)
					<-releaseHandler
				}
				return nil
			},
		}

		var remaining atomic.Int32
		remaining.Store(2)
		d := newLogDrainer(h, 5*time.Millisecond, func(buf []byte) int {
			if remaining.Add(-1) < 0 {
				return 0
			}
			return copy(buf, `{"level":"INFO","msg":"blocking"}`+"\n")
		})

		select {
		case <-inHandler:
		case <-time.After(2 * time.Second):
			close(releaseHandler)
			t.Fatal("background ticker did not invoke handler in time")
		}

		// CloseContext with an expiring deadline must return promptly with DeadlineExceeded.
		shortCtx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		start := time.Now()
		err := d.CloseContext(shortCtx)
		elapsed := time.Since(start)
		if !errors.Is(err, context.DeadlineExceeded) {
			close(releaseHandler)
			t.Fatalf("CloseContext(shortCtx) err = %v, want context.DeadlineExceeded", err)
		}
		if elapsed > 250*time.Millisecond {
			close(releaseHandler)
			t.Fatalf("CloseContext took %v, expected prompt abort", elapsed)
		}

		// Unblock the ticker handler and finish Close cleanly; repeated Close/CloseContext are idempotent.
		close(releaseHandler)
		if err := d.Close(); err != nil {
			t.Fatalf("Close after unblock: %v", err)
		}
		if err := d.Close(); err != nil {
			t.Fatalf("second Close: %v", err)
		}
		if err := d.CloseContext(context.Background()); err != nil {
			t.Fatalf("CloseContext after Close: %v", err)
		}
	})

	t.Run("CloseContext aborts final drain when ctx expires between rounds", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var handled atomic.Int32
		h := &callbackHandler{
			handleFn: func(context.Context, slog.Record) error {
				if handled.Add(1) == 1 {
					cancel()
				}
				return nil
			},
		}
		d := newLogDrainer(h, 0, func(buf []byte) int {
			return copy(buf, `{"level":"INFO","msg":"final"}`+"\n")
		}, WithMaxDrainRounds(10))

		err := d.CloseContext(ctx)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("CloseContext err = %v, want context.Canceled", err)
		}
		if got := handled.Load(); got != 1 {
			t.Fatalf("handled = %d, want 1", got)
		}
	})
}

func TestLogDrainer_ContinuousMockLoggingNoLivelock(t *testing.T) {
	const trials = 5
	chunk := strings.Repeat(`{"ts_ns":1700000000000000000,"level":"INFO","msg":"continuous mock log"}`+"\n", 16)

	for trial := range trials {
		fakeDrain := func(buf []byte) int {
			return copy(buf, chunk)
		}

		d := newLogDrainer(slog.DiscardHandler, 5*time.Millisecond, fakeDrain)

		start := time.Now()
		if n := d.Flush(); n == 0 {
			_ = d.Close()
			t.Fatalf("trial %d: Flush() drained 0 lines", trial)
		}
		if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
			_ = d.Close()
			t.Fatalf("trial %d: Flush() took %v (possible livelock)", trial, elapsed)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		start = time.Now()
		if n, err := d.FlushContext(ctx); err != nil || n == 0 {
			cancel()
			_ = d.Close()
			t.Fatalf("trial %d: FlushContext() = (%d, %v), want (>0, nil)", trial, n, err)
		}
		cancel()
		if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
			_ = d.Close()
			t.Fatalf("trial %d: FlushContext() took %v (possible livelock)", trial, elapsed)
		}

		closeCtx, closeCancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		start = time.Now()
		if err := d.CloseContext(closeCtx); err != nil {
			closeCancel()
			t.Fatalf("trial %d: CloseContext() err = %v", trial, err)
		}
		closeCancel()
		if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
			t.Fatalf("trial %d: CloseContext() took %v (possible livelock)", trial, elapsed)
		}

		// Also verify plain Close() terminates promptly under continuous mock logging.
		d2 := newLogDrainer(slog.DiscardHandler, 5*time.Millisecond, fakeDrain)
		start = time.Now()
		if err := d2.Close(); err != nil {
			t.Fatalf("trial %d: Close() err = %v", trial, err)
		}
		if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
			t.Fatalf("trial %d: Close() took %v (possible livelock)", trial, elapsed)
		}
	}
}

func TestLogDrainer_ContinuousLiveRustLoggingNoLivelock(t *testing.T) {
	drainRingClean()

	h, err := Open(WithPoolSize(2), WithDiagnosticEngine())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	stopEmit := make(chan struct{})
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			payload := []byte{14, 16}
			for {
				select {
				case <-stopEmit:
					return
				default:
					_, _ = h.Call(context.Background(), payload)
				}
			}
		}()
	}
	defer func() {
		close(stopEmit)
		wg.Wait()
		drainRingClean()
	}()

	// Let producers populate the ring.
	time.Sleep(15 * time.Millisecond)

	const trials = 5
	for trial := range trials {
		d := NewLogDrainer(slog.DiscardHandler, 5*time.Millisecond)

		start := time.Now()
		_ = d.Flush()
		if elapsed := time.Since(start); elapsed > 300*time.Millisecond {
			_ = d.Close()
			t.Fatalf("trial %d: live Flush() took %v (possible livelock)", trial, elapsed)
		}

		flushCtx, flushCancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		start = time.Now()
		if _, err := d.FlushContext(flushCtx); err != nil {
			flushCancel()
			_ = d.Close()
			t.Fatalf("trial %d: live FlushContext() err = %v", trial, err)
		}
		flushCancel()
		if elapsed := time.Since(start); elapsed > 300*time.Millisecond {
			_ = d.Close()
			t.Fatalf("trial %d: live FlushContext() took %v (possible livelock)", trial, elapsed)
		}

		closeCtx, closeCancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		start = time.Now()
		if err := d.CloseContext(closeCtx); err != nil {
			closeCancel()
			t.Fatalf("trial %d: live CloseContext() err = %v", trial, err)
		}
		closeCancel()
		if elapsed := time.Since(start); elapsed > 300*time.Millisecond {
			t.Fatalf("trial %d: live CloseContext() took %v (possible livelock)", trial, elapsed)
		}

		d2 := NewLogDrainer(slog.DiscardHandler, 5*time.Millisecond)
		start = time.Now()
		if err := d2.Close(); err != nil {
			t.Fatalf("trial %d: live Close() err = %v", trial, err)
		}
		if elapsed := time.Since(start); elapsed > 300*time.Millisecond {
			t.Fatalf("trial %d: live Close() took %v (possible livelock)", trial, elapsed)
		}
	}
}

func TestLogDrainer_ReentrantFlushAndCloseNoDeadlock(t *testing.T) {
	runWithTimeout := func(t *testing.T, name string, fn func()) {
		t.Helper()
		done := make(chan struct{})
		go func() {
			defer close(done)
			fn()
		}()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatalf("%s deadlocked (> 2s)", name)
		}
	}

	t.Run("reentrant Flush inside Handle", func(t *testing.T) {
		runWithTimeout(t, "reentrant Flush", func() {
			var drainer *LogDrainer
			var reentered atomic.Bool
			var remaining atomic.Int32
			remaining.Store(2)

			h := &callbackHandler{
				handleFn: func(context.Context, slog.Record) error {
					if reentered.CompareAndSwap(false, true) {
						drainer.Flush()
					}
					return nil
				},
			}
			drainer = newLogDrainer(h, 0, func(buf []byte) int {
				if remaining.Add(-1) < 0 {
					return 0
				}
				return copy(buf, `{"level":"INFO","msg":"reenter-flush"}`+"\n")
			})
			defer drainer.Close()

			if n := drainer.Flush(); n != 1 {
				t.Errorf("outer Flush() = %d, want 1", n)
			}
			if !reentered.Load() {
				t.Errorf("expected handler to re-enter Flush")
			}
		})
	})

	t.Run("reentrant FlushContext inside Handle", func(t *testing.T) {
		runWithTimeout(t, "reentrant FlushContext", func() {
			var drainer *LogDrainer
			var reentered atomic.Bool
			var remaining atomic.Int32
			remaining.Store(2)

			h := &callbackHandler{
				handleFn: func(ctx context.Context, _ slog.Record) error {
					if reentered.CompareAndSwap(false, true) {
						if _, err := drainer.FlushContext(ctx); err != nil {
							t.Errorf("inner FlushContext err = %v", err)
						}
					}
					return nil
				},
			}
			drainer = newLogDrainer(h, 0, func(buf []byte) int {
				if remaining.Add(-1) < 0 {
					return 0
				}
				return copy(buf, `{"level":"INFO","msg":"reenter-flushctx"}`+"\n")
			})
			defer drainer.Close()

			if n, err := drainer.FlushContext(context.Background()); err != nil || n != 1 {
				t.Errorf("outer FlushContext() = (%d, %v), want (1, nil)", n, err)
			}
			if !reentered.Load() {
				t.Errorf("expected handler to re-enter FlushContext")
			}
		})
	})

	t.Run("reentrant Close inside Handle during Flush", func(t *testing.T) {
		runWithTimeout(t, "reentrant Close during Flush", func() {
			var drainer *LogDrainer
			var reentered atomic.Bool
			var remaining atomic.Int32
			remaining.Store(2)

			h := &callbackHandler{
				handleFn: func(context.Context, slog.Record) error {
					if reentered.CompareAndSwap(false, true) {
						if err := drainer.Close(); err != nil {
							t.Errorf("inner Close err = %v", err)
						}
					}
					return nil
				},
			}
			drainer = newLogDrainer(h, 0, func(buf []byte) int {
				if remaining.Add(-1) < 0 {
					return 0
				}
				return copy(buf, `{"level":"INFO","msg":"reenter-close"}`+"\n")
			})

			drainer.Flush()
			if !reentered.Load() {
				t.Errorf("expected handler to re-enter Close")
			}
		})
	})

	t.Run("reentrant CloseContext inside Handle during CloseContext", func(t *testing.T) {
		runWithTimeout(t, "reentrant CloseContext during CloseContext", func() {
			var drainer *LogDrainer
			var reentered atomic.Bool
			var remaining atomic.Int32
			remaining.Store(2)

			h := &callbackHandler{
				handleFn: func(ctx context.Context, _ slog.Record) error {
					if reentered.CompareAndSwap(false, true) {
						if err := drainer.CloseContext(ctx); err != nil {
							t.Errorf("inner CloseContext err = %v", err)
						}
					}
					return nil
				},
			}
			drainer = newLogDrainer(h, 0, func(buf []byte) int {
				if remaining.Add(-1) < 0 {
					return 0
				}
				return copy(buf, `{"level":"INFO","msg":"reenter-closectx"}`+"\n")
			})

			if err := drainer.CloseContext(context.Background()); err != nil {
				t.Errorf("outer CloseContext err = %v", err)
			}
			if !reentered.Load() {
				t.Errorf("expected handler to re-enter CloseContext")
			}
		})
	})
}

var drainBenchSink int

// BenchmarkDrainLogsEmpty verifies that polling an empty Rust log ring with
// LogDrainer.Flush allocates 0 B/op and 0 allocs/op.
func BenchmarkDrainLogsEmpty(b *testing.B) {
	drainRingClean()
	d := NewLogDrainer(slog.DiscardHandler, 0)
	defer d.Close()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		drainBenchSink = d.Flush()
	}
}

// BenchmarkDrainLogsBurst compares LogDrainer.Flush (reusing its fixed 64 KiB
// buffer) against the 64 KiB per-poll slice allocation pattern from GoSree on
// bursts of 100 structured Rust log events.
func BenchmarkDrainLogsBurst(b *testing.B) {
	drainRingClean()
	h, err := Open(
		WithPoolSize(1),
		WithDiagnosticEngine(),
		WithTraceExtractor(func(context.Context) ([16]byte, [8]byte, bool) {
			return [16]byte{1, 2, 3, 4}, [8]byte{5, 6, 7, 8}, true
		}),
	)
	if err != nil {
		b.Fatal(err)
	}
	defer h.Close()

	ctx := context.Background()
	burstPayload := []byte{14, 100}

	b.Run("LogDrainer", func(b *testing.B) {
		d := NewLogDrainer(slog.DiscardHandler, 0)
		defer d.Close()

		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			b.StopTimer()
			if _, err := h.Call(ctx, burstPayload); err != nil {
				b.Fatal(err)
			}
			b.StartTimer()
			drainBenchSink = d.Flush()
		}
	})

	b.Run("PerPoll64KiBSlice", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			b.StopTimer()
			if _, err := h.Call(ctx, burstPayload); err != nil {
				b.Fatal(err)
			}
			b.StartTimer()
			total := 0
			for {
				buf := make([]byte, 65536)
				n := DrainLogs(buf)
				if n == 0 {
					break
				}
				_, _ = io.Discard.Write(buf[:n])
				total += n
			}
			drainBenchSink = total
		}
	})
}
