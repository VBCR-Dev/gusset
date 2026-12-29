package gusset

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"math"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

// logDrainerBufSize matches Rust's 64 KiB LOG_RING_CAPACITY so a single
// DrainLogs call can empty the entire ring without per-poll heap allocations.
const logDrainerBufSize = 65536

const (
	// defaultMaxDrainBytes bounds a single Flush/FlushContext/Close drain to
	// one 64 KiB snapshot matching Rust's LOG_RING_CAPACITY.
	defaultMaxDrainBytes = logDrainerBufSize
	// defaultMaxDrainRounds bounds a single default drain to one snapshot round.
	defaultMaxDrainRounds = 1
)

var logChunkPool = sync.Pool{
	New: func() any {
		b := make([]byte, logDrainerBufSize)
		return &b
	},
}

// LogDrainerOption configures [LogDrainer] draining budgets.
type LogDrainerOption func(*logDrainerConfig)

type logDrainerConfig struct {
	maxDrainBytes     int
	maxDrainBytesSet  bool
	maxDrainRounds    int
	maxDrainRoundsSet bool
}

// WithMaxDrainBytes sets the maximum number of bytes a single [LogDrainer.Flush],
// [LogDrainer.FlushContext], [LogDrainer.Close], or [LogDrainer.CloseContext]
// call may drain from the Rust log ring.
//
// Non-positive values (n <= 0) are clamped to the default bounded 64 KiB
// snapshot budget so callers cannot reintroduce an unbounded drain loop.
func WithMaxDrainBytes(n int) LogDrainerOption {
	return func(c *logDrainerConfig) {
		if n <= 0 {
			c.maxDrainBytes = defaultMaxDrainBytes
			c.maxDrainBytesSet = false
			return
		}
		c.maxDrainBytes = n
		c.maxDrainBytesSet = true
	}
}

// WithMaxDrainRounds sets the maximum number of drain iterations a single
// [LogDrainer.Flush], [LogDrainer.FlushContext], [LogDrainer.Close], or
// [LogDrainer.CloseContext] call may perform.
//
// Non-positive values (n <= 0) are clamped to the default single-round snapshot
// budget so callers cannot reintroduce an unbounded drain loop.
func WithMaxDrainRounds(n int) LogDrainerOption {
	return func(c *logDrainerConfig) {
		if n <= 0 {
			c.maxDrainRounds = defaultMaxDrainRounds
			c.maxDrainRoundsSet = false
			return
		}
		c.maxDrainRounds = n
		c.maxDrainRoundsSet = true
	}
}

// optUint64 decodes an optional JSON uint64 without allocating a heap pointer.
type optUint64 struct {
	v   uint64
	set bool
}

func (o *optUint64) UnmarshalJSON(b []byte) error {
	if bytes.Equal(b, []byte("null")) {
		o.v, o.set = 0, false
		return nil
	}
	v, err := strconv.ParseUint(string(b), 10, 64)
	if err != nil {
		return err
	}
	o.v, o.set = v, true
	return nil
}

// optUint32 decodes an optional JSON uint32 without allocating a heap pointer.
type optUint32 struct {
	v   uint32
	set bool
}

func (o *optUint32) UnmarshalJSON(b []byte) error {
	if bytes.Equal(b, []byte("null")) {
		o.v, o.set = 0, false
		return nil
	}
	v, err := strconv.ParseUint(string(b), 10, 32)
	if err != nil {
		return err
	}
	o.v, o.set = uint32(v), true
	return nil
}

type rustLogRecord struct {
	TsNS     int64     `json:"ts_ns"`
	Level    string    `json:"level"`
	Msg      string    `json:"msg"`
	TraceID  string    `json:"trace_id"`
	SpanID   string    `json:"span_id"`
	HandleID optUint64 `json:"handle_id"`
	Opcode   optUint32 `json:"opcode"`
	Ticket   optUint64 `json:"ticket"`
}

// LogDrainer polls Gusset's Rust log ring using a fixed reusable buffer,
// parses JSONL records emitted by the runtime, and forwards structured
// [slog.Record] entries to a caller-supplied [slog.Handler].
//
// Plain-text or truncated lines that are not valid JSON objects are forwarded
// cleanly as raw messages at [slog.LevelInfo].
type LogDrainer struct {
	handler slog.Handler
	drainFn func([]byte) int

	maxDrainBytes  int
	maxDrainRounds int

	mu  sync.Mutex
	buf []byte

	stopCh       chan struct{}
	stopOnce     sync.Once
	doneCh       chan struct{}
	finalFlushed atomic.Bool
	closed       atomic.Bool
}

// NewLogDrainer creates a [LogDrainer] that forwards drained Rust diagnostics
// to handler. If handler is nil, slog.Default().Handler() is used.
//
// When interval > 0, a background goroutine polls [DrainLogs] on that cadence
// until [LogDrainer.Close] or [LogDrainer.CloseContext] is called. When
// interval <= 0, no background goroutine is started and callers drive draining
// via [LogDrainer.Flush], [LogDrainer.FlushContext], [LogDrainer.Close], and
// [LogDrainer.CloseContext].
//
// Optional [LogDrainerOption] values bound each drain call. When omitted, each
// drain defaults to a single 64 KiB snapshot matching Rust's LOG_RING_CAPACITY.
func NewLogDrainer(handler slog.Handler, interval time.Duration, opts ...LogDrainerOption) *LogDrainer {
	return newLogDrainer(handler, interval, DrainLogs, opts...)
}

func newLogDrainer(handler slog.Handler, interval time.Duration, drainFn func([]byte) int, opts ...LogDrainerOption) *LogDrainer {
	if handler == nil {
		handler = slog.Default().Handler()
	}
	if drainFn == nil {
		drainFn = DrainLogs
	}
	var cfg logDrainerConfig
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}

	var maxBytes, maxRounds int
	switch {
	case !cfg.maxDrainBytesSet && !cfg.maxDrainRoundsSet:
		maxBytes = defaultMaxDrainBytes
		maxRounds = defaultMaxDrainRounds
	case cfg.maxDrainBytesSet && !cfg.maxDrainRoundsSet:
		maxBytes = cfg.maxDrainBytes
		// Every non-empty drain round consumes at least 1 byte, so capping
		// rounds at maxBytes preserves termination without cutting off small
		// chunks before maxBytes is reached.
		maxRounds = cfg.maxDrainBytes
	case !cfg.maxDrainBytesSet && cfg.maxDrainRoundsSet:
		maxRounds = cfg.maxDrainRounds
		if maxRounds > math.MaxInt/logDrainerBufSize {
			maxBytes = math.MaxInt
		} else {
			maxBytes = maxRounds * logDrainerBufSize
		}
	default:
		maxBytes = cfg.maxDrainBytes
		maxRounds = cfg.maxDrainRounds
	}

	d := &LogDrainer{
		handler:        handler,
		drainFn:        drainFn,
		maxDrainBytes:  maxBytes,
		maxDrainRounds: maxRounds,
		buf:            make([]byte, logDrainerBufSize),
		stopCh:         make(chan struct{}),
	}
	if interval > 0 {
		d.doneCh = make(chan struct{})
		go d.run(interval)
	}
	return d
}

func (d *LogDrainer) signalStop() {
	d.stopOnce.Do(func() {
		close(d.stopCh)
	})
}

func (d *LogDrainer) run(interval time.Duration) {
	defer close(d.doneCh)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			_, _ = d.flush(context.Background(), true)
		case <-d.stopCh:
			return
		}
	}
}

// Flush drains buffered lines from the Rust log ring up to the configured
// drain budget (defaulting to a single 64 KiB snapshot) and forwards them to
// the configured [slog.Handler]. It returns the number of log lines emitted.
//
// When the ring is empty, Flush performs zero heap allocations.
func (d *LogDrainer) Flush() int {
	n, _ := d.FlushContext(context.Background())
	return n
}

// FlushContext drains buffered lines from the Rust log ring up to the
// configured drain budget, until ctx expires, or until the drainer is closed.
// It passes ctx to the configured [slog.Handler] and returns the number of log
// lines emitted along with any context error that interrupted draining.
//
// When the ring is empty, FlushContext performs zero heap allocations.
func (d *LogDrainer) FlushContext(ctx context.Context) (int, error) {
	if d == nil {
		return 0, nil
	}
	if ctx == nil {
		return 0, ErrNilContext
	}
	return d.flush(ctx, true)
}

func (d *LogDrainer) flush(ctx context.Context, honorStop bool) (int, error) {
	total := 0
	bytesDrained := 0
	for rounds := 0; rounds < d.maxDrainRounds && bytesDrained < d.maxDrainBytes; rounds++ {
		if err := ctx.Err(); err != nil {
			return total, err
		}
		if honorStop {
			select {
			case <-d.stopCh:
				return total, nil
			default:
			}
		}

		readCap := min(len(d.buf), d.maxDrainBytes-bytesDrained)

		d.mu.Lock()
		n := d.drainFn(d.buf[:readCap])
		if n <= 0 {
			d.mu.Unlock()
			return total, nil
		}
		if n > readCap {
			n = readCap
		}
		bp := logChunkPool.Get().(*[]byte)
		copy((*bp)[:n], d.buf[:n])
		d.mu.Unlock()

		bytesDrained += n
		total += d.emitPooledChunk(ctx, bp, n)
	}
	return total, nil
}

func (d *LogDrainer) emitPooledChunk(ctx context.Context, bp *[]byte, n int) int {
	defer logChunkPool.Put(bp)
	return d.emitChunk(ctx, (*bp)[:n])
}

func (d *LogDrainer) emitChunk(ctx context.Context, chunk []byte) int {
	emitted := 0
	for len(chunk) > 0 {
		var line []byte
		if idx := bytes.IndexByte(chunk, '\n'); idx >= 0 {
			line = chunk[:idx]
			chunk = chunk[idx+1:]
		} else {
			line = chunk
			chunk = nil
		}
		if len(line) > 0 && line[len(line)-1] == '\r' {
			line = line[:len(line)-1]
		}
		if len(line) == 0 {
			continue
		}
		d.emitLine(ctx, line)
		emitted++
	}
	return emitted
}

func (d *LogDrainer) emitLine(ctx context.Context, line []byte) {
	if line[0] == '{' {
		var entry rustLogRecord
		if err := json.Unmarshal(line, &entry); err == nil {
			level := parseRustLogLevel(entry.Level)
			if !d.handler.Enabled(ctx, level) {
				return
			}
			ts := time.Now()
			if entry.TsNS > 0 {
				ts = time.Unix(0, entry.TsNS)
			}
			rec := slog.NewRecord(ts, level, entry.Msg, 0)
			var attrs [5]slog.Attr
			n := 0
			if entry.TraceID != "" {
				attrs[n] = slog.String("trace_id", entry.TraceID)
				n++
			}
			if entry.SpanID != "" {
				attrs[n] = slog.String("span_id", entry.SpanID)
				n++
			}
			if entry.HandleID.set {
				attrs[n] = slog.Uint64("handle_id", entry.HandleID.v)
				n++
			}
			if entry.Opcode.set {
				attrs[n] = slog.Uint64("opcode", uint64(entry.Opcode.v))
				n++
			}
			if entry.Ticket.set {
				attrs[n] = slog.Uint64("ticket", entry.Ticket.v)
				n++
			}
			if n > 0 {
				rec.AddAttrs(attrs[:n]...)
			}
			_ = d.handler.Handle(ctx, rec)
			return
		}
	}

	if !d.handler.Enabled(ctx, slog.LevelInfo) {
		return
	}
	rec := slog.NewRecord(time.Now(), slog.LevelInfo, string(line), 0)
	_ = d.handler.Handle(ctx, rec)
}

func parseRustLogLevel(s string) slog.Level {
	switch s {
	case "DEBUG":
		return slog.LevelDebug
	case "INFO":
		return slog.LevelInfo
	case "WARN", "WARNING":
		return slog.LevelWarn
	case "ERROR":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

// Close stops the background polling goroutine (if any) and flushes remaining
// buffered log records up to the configured drain budget. Calling Close more
// than once is safe.
func (d *LogDrainer) Close() error {
	return d.CloseContext(context.Background())
}

// CloseContext stops the background polling goroutine (if any) and performs a
// final bounded drain of remaining buffered log records, returning ctx.Err()
// if ctx expires before the background goroutine exits or the final drain
// finishes. Calling CloseContext or [LogDrainer.Close] more than once is safe.
func (d *LogDrainer) CloseContext(ctx context.Context) error {
	if d == nil {
		return nil
	}
	if ctx == nil {
		return ErrNilContext
	}
	if d.closed.Load() {
		return nil
	}

	d.signalStop()

	if d.doneCh != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
		select {
		case <-d.doneCh:
		case <-ctx.Done():
			select {
			case <-d.doneCh:
			default:
				return ctx.Err()
			}
		}
	}

	if err := ctx.Err(); err != nil {
		return err
	}

	if d.finalFlushed.CompareAndSwap(false, true) {
		if _, err := d.flush(ctx, false); err != nil {
			return err
		}
		d.closed.Store(true)
	}
	return nil
}
