package ipccore

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bharathvbcr/gusset"
)

// Caller is the byte-oriented Handle contract shared by in-process
// *gusset.Handle, out-of-process *Proc, and supervised *Supervisor.
type Caller interface {
	Call(ctx context.Context, in []byte) ([]byte, error)
	Submit(ctx context.Context, in any) (uint64, error)
	Wait(ctx context.Context, ticket uint64) ([]byte, error)
	Discard(ticket uint64) error
	Close() error
}

type bufferAllocator interface {
	NewBuffer(n int) (*gusset.Buffer, error)
}

type bufferWaiter interface {
	WaitBuffer(ctx context.Context, ticket uint64) (*gusset.Buffer, error)
}

type ticketCanceller interface {
	Cancel(ticket uint64) error
}

const defaultTelemetryInterval = 200 * time.Millisecond

// ServeConfig configures Serve for either binary isolate mode or JSON+SHM ipc mode.
type ServeConfig struct {
	WireFormat           WireFormat
	ProtocolVersion      int
	ErrPrefix            string
	MaxInput             int
	MaxInputEnv          string
	ControlIn            *os.File
	ControlOut           io.Writer
	ControlPingPong      bool
	Telemetry            func() Telemetry
	TelemetryInterval    time.Duration
	TelemetryIntervalEnv string
	Generation           uint64
	ReadShm              func(ref *ShmRef) ([]byte, error)
	WriteShm             func(pid int, seq uint64, out []byte) (*ShmRef, error)
}

// Serve runs the worker loop. It announces poolSize, enforces fail-closed
// request bounds (req.ID == 0, len(req.In) > maxInput, duplicate in-flight ID,
// and len(cancels) >= poolSize), dispatches requests concurrently on h, and
// runs the configured control channel loop (ping/pong or telemetry).
func Serve(r io.Reader, w io.Writer, h Caller, poolSize int, cfg ServeConfig) error {
	prefix := cfg.ErrPrefix
	if prefix == "" {
		prefix = "isolate"
	}
	if poolSize < 1 || poolSize > gusset.MaxPoolSize {
		return fmt.Errorf("%s: pool size %d outside [1, %d]", prefix, poolSize, gusset.MaxPoolSize)
	}

	reqLimit := MaxRequestFrame
	respLimit := MaxResponseFrame
	if cfg.WireFormat == WireJSON {
		reqLimit = MaxJSONRequestFrame
		respLimit = MaxJSONResponseFrame
	}

	var wmu sync.Mutex
	send := func(resp *Response) error {
		wmu.Lock()
		defer wmu.Unlock()
		if cfg.WireFormat == WireJSON {
			return WriteJSONFrame(w, resp, respLimit)
		}
		return WriteResponse(w, resp, respLimit)
	}
	if err := send(&Response{Op: OpHello, Version: cfg.ProtocolVersion, PoolSize: poolSize}); err != nil {
		return err
	}

	serveCtx, serveCancel := context.WithCancel(context.Background())
	defer serveCancel()

	var (
		mu          sync.Mutex
		cancels     = make(map[uint64]context.CancelFunc)
		cancelledAt = make(map[uint64]time.Time)
		wg          sync.WaitGroup
		sendErr     error
		shmSeq      atomic.Uint64
		pid         = os.Getpid()
	)

	// Start dedicated control channel loop if configured.
	var (
		ctrlDone      chan struct{}
		closeCtrl     func()
		telemetryStop chan struct{}
		telemetryDone chan struct{}
	)
	if cfg.ControlPingPong && cfg.ControlIn != nil && cfg.ControlOut != nil {
		ctrlDone = make(chan struct{})
		var ctrlOnce sync.Once
		ctrlOutCloser, _ := cfg.ControlOut.(io.Closer)
		closeCtrl = func() {
			ctrlOnce.Do(func() {
				_ = cfg.ControlIn.Close()
				if ctrlOutCloser != nil {
					_ = ctrlOutCloser.Close()
				}
			})
		}
		go func() {
			defer close(ctrlDone)
			defer closeCtrl()
			cbr := bufio.NewReader(cfg.ControlIn)
			for {
				ping, perr := ReadControlPing(cbr)
				if perr != nil {
					return
				}
				var oldestNS uint64
				now := time.Now()
				mu.Lock()
				for _, ts := range cancelledAt {
					if d := now.Sub(ts); d > 0 && uint64(d.Nanoseconds()) > oldestNS {
						oldestNS = uint64(d.Nanoseconds())
					}
				}
				mu.Unlock()
				st := gusset.Stats()
				pong := CtrlPong{
					Seq:                ping.Seq,
					LiveBytes:          st.LiveBytes,
					PeakBytes:          st.PeakBytes,
					AllocCount:         st.AllocCount,
					DeviceLiveBytes:    st.DeviceLiveBytes,
					UnifiedDeviceBytes: st.UnifiedDeviceBytes,
					OldestCancelledNS:  oldestNS,
				}
				if werr := WriteControlPong(cfg.ControlOut, pong); werr != nil {
					return
				}
			}
		}()
	} else if !cfg.ControlPingPong && cfg.ControlOut != nil {
		interval := cfg.TelemetryInterval
		if interval <= 0 && cfg.TelemetryIntervalEnv != "" {
			if v := os.Getenv(cfg.TelemetryIntervalEnv); v != "" {
				if ns, err := strconv.ParseInt(v, 10, 64); err == nil && ns > 0 {
					interval = time.Duration(ns)
				}
			}
		}
		if interval <= 0 {
			interval = defaultTelemetryInterval
		}
		collect := cfg.Telemetry
		if collect == nil {
			collect = func() Telemetry {
				st := gusset.Stats()
				return Telemetry{
					HostHeapLiveBytes: st.LiveBytes,
					HostHeapPeakBytes: st.PeakBytes,
				}
			}
		}
		telemetryStop = make(chan struct{})
		telemetryDone = make(chan struct{})
		go func() {
			defer close(telemetryDone)
			emit := func() bool {
				t := collect()
				t.Op = OpTelemetry
				if t.Generation == 0 {
					t.Generation = cfg.Generation
				}
				if t.TimestampUnixNano == 0 {
					t.TimestampUnixNano = time.Now().UnixNano()
				}
				return WriteJSONFrame(cfg.ControlOut, &t, MaxJSONControlFrame) == nil
			}
			if !emit() {
				return
			}
			ticker := time.NewTicker(interval)
			defer ticker.Stop()
			for {
				select {
				case <-telemetryStop:
					return
				case <-ticker.C:
					if !emit() {
						return
					}
				}
			}
		}()
	}

	stop := func() {
		if closeCtrl != nil {
			closeCtrl()
		}
		if telemetryStop != nil {
			close(telemetryStop)
			<-telemetryDone
			telemetryStop = nil
		}
		serveCancel()
		mu.Lock()
		for _, cancel := range cancels {
			cancel()
		}
		mu.Unlock()
		wg.Wait()
		if ctrlDone != nil {
			<-ctrlDone
		}
	}

	maxInput := cfg.MaxInput
	if maxInput <= 0 {
		if cfg.WireFormat == WireJSON {
			maxInput = InProcInlineLimit
		} else {
			maxInput = DefaultMaxInlineInput
		}
	}
	if cfg.MaxInputEnv != "" {
		if v := os.Getenv(cfg.MaxInputEnv); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n >= 1 && n <= gusset.MaxBufferBytes {
				maxInput = n
			}
		}
	}

	br := bufio.NewReader(r)
	for {
		var req Request
		var err error
		if cfg.WireFormat == WireJSON {
			err = ReadJSONFrame(br, reqLimit, &req)
		} else {
			err = ReadRequest(br, reqLimit, &req)
		}
		if err != nil {
			stop()
			if errors.Is(err, io.EOF) {
				return sendErr
			}
			return err
		}
		switch req.Op {
		case OpSubmit:
			if req.ID == 0 {
				stop()
				return fmt.Errorf("%s: submit id 0 is invalid", prefix)
			}
			if len(req.In) > maxInput {
				stop()
				return fmt.Errorf("%s: inline input of %d bytes exceeds the %d-byte limit", prefix, len(req.In), maxInput)
			}
			mu.Lock()
			if _, dup := cancels[req.ID]; dup {
				mu.Unlock()
				stop()
				return fmt.Errorf("%s: duplicate in-flight id %d", prefix, req.ID)
			}
			if len(cancels) >= poolSize {
				mu.Unlock()
				stop()
				return fmt.Errorf("%s: in-flight submits exceed pool size %d", prefix, poolSize)
			}
			ctx, cancel := RequestContext(req)
			cancels[req.ID] = cancel
			mu.Unlock()

			reqCopy := req
			wg.Go(func() {
				cleanup := func() {
					mu.Lock()
					delete(cancels, reqCopy.ID)
					delete(cancelledAt, reqCopy.ID)
					mu.Unlock()
					cancel()
				}
				var werr error
				if cfg.WriteShm != nil || reqCopy.Shm != nil {
					werr = runAndSendShm(serveCtx, ctx, h, &reqCopy, cfg.ReadShm, cfg.WriteShm, pid, &shmSeq, send, cleanup)
				} else {
					werr = runAndSend(serveCtx, ctx, h, reqCopy.ID, reqCopy.In, send, cleanup)
				}
				if werr != nil {
					mu.Lock()
					sendErr = errors.Join(sendErr, werr)
					mu.Unlock()
				}
			})
		case OpCancel:
			mu.Lock()
			if cancel, ok := cancels[req.ID]; ok {
				cancel()
				if _, already := cancelledAt[req.ID]; !already {
					cancelledAt[req.ID] = time.Now()
				}
			}
			mu.Unlock()
		default:
			stop()
			return fmt.Errorf("%s: unknown op %q", prefix, req.Op)
		}
	}
}

func runAndSend(serveCtx, ctx context.Context, h Caller, id uint64, in []byte, send func(*Response) error, cleanup func()) error {
	var submitArg any = in
	if len(in) > InProcInlineLimit {
		if ba, ok := h.(bufferAllocator); ok {
			buf, err := ba.NewBuffer(len(in))
			if err != nil {
				cleanup()
				return send(&Response{ID: id, Err: EncodeError(err)})
			}
			defer func() { _ = buf.Free() }()
			if werr := buf.Write(func(dst []byte) error {
				copy(dst, in)
				return nil
			}); werr != nil {
				cleanup()
				return send(&Response{ID: id, Err: EncodeError(werr)})
			}
			submitArg = buf
		}
	}
	ticket, err := h.Submit(ctx, submitArg)
	if err != nil {
		cleanup()
		return send(&Response{ID: id, Err: EncodeError(err)})
	}
	waitCtx := ctx
	if tc, ok := h.(ticketCanceller); ok {
		waitCtx = serveCtx
		stopAfter := context.AfterFunc(ctx, func() {
			_ = tc.Cancel(ticket)
		})
		defer stopAfter()
	}
	if bw, ok := h.(bufferWaiter); ok {
		outBuf, werr := bw.WaitBuffer(waitCtx, ticket)
		cleanup()
		if werr != nil {
			return send(&Response{ID: id, Err: EncodeError(werr)})
		}
		if outBuf != nil {
			defer func() { _ = outBuf.Free() }()
			return outBuf.Read(func(out []byte) error {
				return send(&Response{ID: id, Out: out})
			})
		}
		return send(&Response{ID: id})
	}
	out, werr := h.Wait(waitCtx, ticket)
	cleanup()
	return send(&Response{ID: id, Out: out, Err: EncodeError(werr)})
}

func runAndSendShm(
	serveCtx, ctx context.Context,
	h Caller,
	req *Request,
	readShm func(*ShmRef) ([]byte, error),
	writeShm func(int, uint64, []byte) (*ShmRef, error),
	pid int,
	shmSeq *atomic.Uint64,
	send func(*Response) error,
	cleanup func(),
) error {
	payload := req.In
	if req.Shm != nil {
		if readShm == nil {
			cleanup()
			return send(&Response{ID: req.ID, Err: EncodeError(errors.New("ipc: worker received shm request without shm reader"))})
		}
		var err error
		payload, err = readShm(req.Shm)
		if err != nil {
			cleanup()
			return send(&Response{ID: req.ID, Err: EncodeError(err)})
		}
	}

	var submitArg any = payload
	var inBuf *gusset.Buffer
	if len(payload) > InProcInlineLimit {
		if ba, ok := h.(bufferAllocator); ok {
			buf, err := ba.NewBuffer(len(payload))
			if err != nil {
				cleanup()
				return send(&Response{ID: req.ID, Err: EncodeError(err)})
			}
			inBuf = buf
			defer func() { _ = inBuf.Free() }()
			if werr := buf.Write(func(dst []byte) error {
				if len(dst) < len(payload) {
					return errors.New("ipc: worker buffer view is short")
				}
				copy(dst, payload)
				return nil
			}); werr != nil {
				cleanup()
				return send(&Response{ID: req.ID, Err: EncodeError(werr)})
			}
			submitArg = buf
		}
	}

	ticket, err := h.Submit(ctx, submitArg)
	if err != nil {
		cleanup()
		return send(&Response{ID: req.ID, Err: EncodeError(err)})
	}
	waitCtx := ctx
	if tc, ok := h.(ticketCanceller); ok {
		waitCtx = serveCtx
		stopAfter := context.AfterFunc(ctx, func() {
			_ = tc.Cancel(ticket)
		})
		defer stopAfter()
	}

	var out []byte
	var werr error
	if bw, ok := h.(bufferWaiter); ok && len(payload) > InProcInlineLimit {
		outBuf, err := bw.WaitBuffer(waitCtx, ticket)
		runtime.KeepAlive(inBuf)
		cleanup()
		if err != nil {
			return send(&Response{ID: req.ID, Err: EncodeError(err)})
		}
		if outBuf != nil {
			defer func() { _ = outBuf.Free() }()
			werr = outBuf.Read(func(view []byte) error {
				out = make([]byte, len(view))
				copy(out, view)
				return nil
			})
		}
	} else {
		out, werr = h.Wait(waitCtx, ticket)
		runtime.KeepAlive(inBuf)
		cleanup()
	}

	resp := Response{ID: req.ID, Err: EncodeError(werr)}
	if werr == nil {
		if len(out) > InProcInlineLimit && writeShm != nil {
			ref, serr := writeShm(pid, shmSeq.Add(1), out)
			if serr != nil {
				resp.Err = EncodeError(serr)
			} else {
				resp.Shm = ref
			}
		} else {
			resp.Out = out
		}
	}
	return send(&resp)
}

// wireTrace is a TraceFlagsCarrier rebuilt from a request's trace fields.
type wireTrace struct {
	ids   [24]byte
	flags byte
}

func (t wireTrace) TraceID() (id [16]byte) { copy(id[:], t.ids[:16]); return id }
func (t wireTrace) SpanID() (id [8]byte)   { copy(id[:], t.ids[16:]); return id }
func (t wireTrace) TraceFlags() byte       { return t.flags }

func RequestContext(req Request) (context.Context, context.CancelFunc) {
	ctx := context.Background()
	if req.Opcode != nil {
		ctx = gusset.ContextWithOpcode(ctx, *req.Opcode)
	}
	if req.Trace != nil {
		ctx = context.WithValue(ctx, gusset.SpanContextKey, wireTrace{ids: *req.Trace, flags: req.TraceFlags})
	}
	if req.TimeoutNS > 0 {
		return context.WithTimeout(ctx, time.Duration(min(req.TimeoutNS, uint64(1<<63-1))))
	}
	return context.WithCancel(ctx)
}
