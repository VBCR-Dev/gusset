// Package ipccore is the consolidated out-of-process transport, framing,
// worker loop, and supervision engine shared by package ipc and
// internal/isolate.
package ipccore

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"

	"github.com/bharathvbcr/gusset"
	"github.com/bharathvbcr/gusset/internal/ffi"
)

// WireFormat selects the framing codec for a Transport or Serve loop.
type WireFormat uint8

const (
	// WireBinary uses compact length-prefixed binary frames (used by internal/isolate).
	WireBinary WireFormat = iota
	// WireJSON uses length-prefixed JSON frames (used by package ipc).
	WireJSON
)

const (
	OpHello     = "hello"
	OpSubmit    = "submit"
	OpCancel    = "cancel"
	OpTelemetry = "telemetry"
)

// Binary wire opcodes.
const (
	wireReqSubmit  uint8 = 1
	wireReqCancel  uint8 = 2
	wireReqUnknown uint8 = 0xFF

	wireRespHello   uint8 = 1
	wireRespResult  uint8 = 2
	wireRespUnknown uint8 = 0xFF

	wireCtrlPing uint8 = 1
	wireCtrlPong uint8 = 2
)

// Binary wire flag bits.
const (
	reqFlagOpcode uint8 = 1 << 0
	reqFlagTrace  uint8 = 1 << 1
	reqFlagHasIn  uint8 = 1 << 2

	respFlagHasErr uint8 = 1 << 0
	respFlagHasOut uint8 = 1 << 1
)

// InProcInlineLimit is the in-process copy limit (R16) enforced by
// *gusset.Handle. Serve promotes larger []byte inputs into a *gusset.Buffer on
// the worker side before submitting them to the handle.
const InProcInlineLimit = gusset.MaxInlineBytes

// DefaultMaxInlineInput is the default maximum []byte request payload accepted
// over binary pipes.
const DefaultMaxInlineInput = 4 << 20

// Frame bounds.
const (
	MaxFrameOverhead     = 64 << 10
	MaxRequestFrame      = gusset.MaxBufferBytes + MaxFrameOverhead
	MaxResponseFrame     = gusset.MaxBufferBytes + MaxFrameOverhead
	MaxJSONRequestFrame  = 64 << 10
	MaxJSONResponseFrame = gusset.MaxBufferBytes/3*4 + 64<<10
	MaxControlFrame      = 4 << 10
	MaxJSONControlFrame  = 64 << 10

	directAllocLimit = 4 << 20
	smallWriteBuf    = 4096
)

// ShmRef names a shared-memory payload file relative to the host-owned shm
// directory. Base filenames only; path separators are refused.
type ShmRef struct {
	File string `json:"file"`
	Len  int    `json:"len"`
}

// Request is one host-to-worker protocol frame.
type Request struct {
	Op         string    `json:"op"`
	ID         uint64    `json:"id,omitempty"`
	In         []byte    `json:"in,omitempty"`
	Shm        *ShmRef   `json:"shm,omitempty"`
	TimeoutNS  uint64    `json:"timeout_ns,omitempty"`
	Opcode     *uint32   `json:"opcode,omitempty"`
	Trace      *[24]byte `json:"trace,omitempty"`
	TraceFlags uint8     `json:"trace_flags,omitempty"`
}

// Response is one worker-to-host protocol frame.
type Response struct {
	Op       string     `json:"op,omitempty"`
	ID       uint64     `json:"id,omitempty"`
	Out      []byte     `json:"out,omitempty"`
	Shm      *ShmRef    `json:"shm,omitempty"`
	Err      *WireError `json:"err,omitempty"`
	Version  int        `json:"version,omitempty"`
	PoolSize int        `json:"pool_size,omitempty"`
}

// Telemetry is one periodic memory and liveness snapshot streamed from the
// worker over the dedicated control pipe.
type Telemetry struct {
	Op                string `json:"op,omitempty"`
	Generation        uint64 `json:"generation,omitempty"`
	TimestampUnixNano int64  `json:"ts_ns,omitempty"`

	HostHeapLiveBytes uint64 `json:"host_heap_live_bytes,omitempty"`
	HostHeapPeakBytes uint64 `json:"host_heap_peak_bytes,omitempty"`

	MetalAllocatedBytes             uint64 `json:"metal_allocated_bytes,omitempty"`
	MetalPeakAllocatedBytes         uint64 `json:"metal_peak_allocated_bytes,omitempty"`
	MetalRecommendedWorkingSetBytes uint64 `json:"metal_recommended_working_set_bytes,omitempty"`
	MetalPoolCacheBytes             uint64 `json:"metal_pool_cache_bytes,omitempty"`

	WgpuReservedBytes  uint64 `json:"wgpu_reserved_bytes,omitempty"`
	WgpuPoolCacheBytes uint64 `json:"wgpu_pool_cache_bytes,omitempty"`
	WgpuDropsParked    uint64 `json:"wgpu_drops_parked,omitempty"`
	WgpuDropsTimedOut  uint64 `json:"wgpu_drops_timed_out,omitempty"`

	ActiveSessions uint32 `json:"active_sessions,omitempty"`
}

// VRAMBytes returns combined observed GPU device residency (Metal allocated +
// wgpu reserved), saturating on overflow.
func (t Telemetry) VRAMBytes() uint64 {
	return satAddU64(t.MetalAllocatedBytes, t.WgpuReservedBytes)
}

// CombinedBytes returns combined host heap live bytes plus observed GPU device
// residency (Metal allocated + wgpu reserved), saturating on overflow.
func (t Telemetry) CombinedBytes() uint64 {
	return satAddU64(t.HostHeapLiveBytes, t.VRAMBytes())
}

func satAddU64(a, b uint64) uint64 {
	if a > math.MaxUint64-b {
		return math.MaxUint64
	}
	return a + b
}

// CtrlPing is a control-channel heartbeat request.
type CtrlPing struct {
	Seq uint64
}

// CtrlPong is a control-channel heartbeat response carrying AllocStats and
// stuck-cancel age.
type CtrlPong struct {
	Seq                uint64
	LiveBytes          uint64
	PeakBytes          uint64
	AllocCount         uint64
	DeviceLiveBytes    uint64
	UnifiedDeviceBytes uint64
	OldestCancelledNS  uint64
}

// WireError carries a worker-side error across the process boundary while
// preserving its errors.Is targets, *gusset.Error fields, FFIKind, and
// DomainCode.
type WireError struct {
	Code       int      `json:"code,omitempty"`
	FFIKind    uint32   `json:"ffi_kind,omitempty"`
	DomainCode uint32   `json:"domain_code,omitempty"`
	Msg        string   `json:"msg"`
	File       string   `json:"file,omitempty"`
	Line       int      `json:"line,omitempty"`
	Kind       string   `json:"kind,omitempty"`
	Sentinels  []string `json:"sentinels,omitempty"`
}

const (
	KindFFI                = ""
	KindClosed             = "closed"
	KindShutdown           = "shutdown"
	KindShutdownIncomplete = "shutdown_incomplete"
	KindDeadline           = "deadline"
	KindCanceled           = "canceled"
	KindOther              = "other"
)

const (
	wireKindFFI                uint8 = 0
	wireKindClosed             uint8 = 1
	wireKindShutdown           uint8 = 2
	wireKindDeadline           uint8 = 3
	wireKindCanceled           uint8 = 4
	wireKindOther              uint8 = 5
	wireKindShutdownIncomplete uint8 = 6
)

func kindToWire(kind string) uint8 {
	switch kind {
	case KindFFI:
		return wireKindFFI
	case KindClosed:
		return wireKindClosed
	case KindShutdown:
		return wireKindShutdown
	case KindShutdownIncomplete:
		return wireKindShutdownIncomplete
	case KindDeadline:
		return wireKindDeadline
	case KindCanceled:
		return wireKindCanceled
	default:
		return wireKindOther
	}
}

func wireToKind(b uint8) string {
	switch b {
	case wireKindFFI:
		return KindFFI
	case wireKindClosed:
		return KindClosed
	case wireKindShutdown:
		return KindShutdown
	case wireKindShutdownIncomplete:
		return KindShutdownIncomplete
	case wireKindDeadline:
		return KindDeadline
	case wireKindCanceled:
		return KindCanceled
	default:
		return KindOther
	}
}

type sentinelEntry struct {
	tag string
	err error
}

// wireSentinels lists every exported gusset and context sentinel preserved
// across the wire in a fixed deterministic order.
var wireSentinels = []sentinelEntry{
	{tag: KindClosed, err: gusset.ErrClosed},
	{tag: KindShutdown, err: gusset.ErrShutdown},
	{tag: KindShutdownIncomplete, err: gusset.ErrShutdownIncomplete},
	{tag: "nil_handle", err: gusset.ErrNilHandle},
	{tag: "nil_context", err: gusset.ErrNilContext},
	{tag: "nil_buffer", err: gusset.ErrNilBuffer},
	{tag: "input_too_large", err: gusset.ErrInputTooLarge},
	{tag: "unknown_ticket", err: gusset.ErrUnknownTicket},
	{tag: "ticket_busy", err: gusset.ErrTicketBusy},
	{tag: "too_many_uncollected", err: gusset.ErrTooManyUncollected},
	{tag: "buffer_budget", err: gusset.ErrBufferBudget},
	{tag: "buffer_sealed", err: gusset.ErrBufferSealed},
	{tag: "buffer_in_flight", err: gusset.ErrBufferInFlight},
	{tag: "opcode_not_allowed", err: gusset.ErrOpcodeNotAllowed},
	{tag: KindDeadline, err: context.DeadlineExceeded},
	{tag: KindCanceled, err: context.Canceled},
}

var sentinelByTag = func() map[string]error {
	m := make(map[string]error, len(wireSentinels))
	for _, s := range wireSentinels {
		m[s.tag] = s.err
	}
	return m
}()

// EncodeError marshals err into a WireError preserving *gusset.Error fields,
// FFIKind, DomainCode, and every matched sentinel.
func EncodeError(err error) *WireError {
	if err == nil {
		return nil
	}
	var sentinels []string
	for _, s := range wireSentinels {
		if errors.Is(err, s.err) {
			sentinels = append(sentinels, s.tag)
		}
	}
	if fe, ok := errors.AsType[*gusset.Error](err); ok {
		return &WireError{
			Code:       fe.Code,
			FFIKind:    ffi.ErrorKind(fe),
			DomainCode: fe.DomainCode,
			Msg:        fe.Msg,
			File:       fe.File,
			Line:       fe.Line,
			Kind:       KindFFI,
			Sentinels:  sentinels,
		}
	}
	kind := KindOther
	switch {
	case errors.Is(err, gusset.ErrClosed):
		kind = KindClosed
	case errors.Is(err, gusset.ErrShutdownIncomplete):
		kind = KindShutdownIncomplete
	case errors.Is(err, gusset.ErrShutdown):
		kind = KindShutdown
	case errors.Is(err, context.DeadlineExceeded):
		kind = KindDeadline
	case errors.Is(err, context.Canceled):
		kind = KindCanceled
	}
	return &WireError{Msg: err.Error(), Kind: kind, Sentinels: sentinels}
}

// Decode reconstructs the host-side error with all matched sentinels and
// *gusset.Error metadata.
func (w *WireError) Decode() error {
	if w == nil {
		return nil
	}
	var matched []error
	appendUnique := func(target error) {
		if target == nil {
			return
		}
		if slices.Contains(matched, target) {
			return
		}
		matched = append(matched, target)
	}
	for _, tag := range w.Sentinels {
		appendUnique(sentinelByTag[tag])
	}

	if w.Kind == KindFFI {
		fe := ffi.NewError(w.Code, w.FFIKind, w.Msg, w.File, w.Line)
		fe.DomainCode = w.DomainCode
		// FFIKind already matches a cancelled job's sentinel; only outer causes
		// need the multi-error wrapper.
		matched = slices.DeleteFunc(matched, func(s error) bool { return errors.Is(fe, s) })
		if len(matched) == 0 {
			return fe
		}
		errs := make([]error, 0, 1+len(matched))
		errs = append(errs, fe)
		errs = append(errs, matched...)
		return &RemoteMultiError{Msg: fe.Error(), Errs: errs}
	}

	var kindBase error
	switch w.Kind {
	case KindClosed:
		kindBase = gusset.ErrClosed
	case KindShutdown:
		kindBase = gusset.ErrShutdown
	case KindShutdownIncomplete:
		kindBase = gusset.ErrShutdownIncomplete
	case KindDeadline:
		kindBase = context.DeadlineExceeded
	case KindCanceled:
		kindBase = context.Canceled
	}
	if len(matched) == 0 {
		if kindBase != nil {
			return &RemoteError{Msg: w.Msg, Base: kindBase}
		}
		return &RemoteError{Msg: w.Msg}
	}
	appendUnique(kindBase)
	return &RemoteMultiError{Msg: w.Msg, Errs: matched}
}

// RemoteError keeps the worker's text and one underlying cause.
type RemoteError struct {
	Msg  string
	Base error
}

func (e *RemoteError) Error() string { return e.Msg }
func (e *RemoteError) Unwrap() error { return e.Base }

// RemoteMultiError keeps the worker's text and every cause matched on the worker.
type RemoteMultiError struct {
	Msg  string
	Errs []error
}

func (e *RemoteMultiError) Error() string   { return e.Msg }
func (e *RemoteMultiError) Unwrap() []error { return e.Errs }

// LocalBusy reports whether err is Proc's own refusal (another goroutine
// waiting on the ticket), as opposed to a worker-returned wrapped ErrTicketBusy.
func LocalBusy(err error) bool { return err == gusset.ErrTicketBusy }

// FrameError is an incomplete frame read before an error or deadline.
type FrameError struct {
	Err      error
	Consumed []byte
}

func (e *FrameError) Error() string { return e.Err.Error() }
func (e *FrameError) Unwrap() error { return e.Err }

// WriteJSONFrame writes v as a 4-byte big-endian length followed by a JSON body.
func WriteJSONFrame(w io.Writer, v any, limit int) error {
	body, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if len(body) > limit {
		return fmt.Errorf("ipc: frame of %d bytes exceeds the %d-byte limit", len(body), limit)
	}
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], uint32(len(body)))
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	_, err = w.Write(body)
	return err
}

// ReadJSONFrame reads one length-prefixed JSON frame into v.
func ReadJSONFrame(r *bufio.Reader, limit int, v any) error {
	var hdr [4]byte
	n, err := io.ReadFull(r, hdr[:])
	if err != nil {
		if n > 0 {
			return &FrameError{Err: err, Consumed: append([]byte(nil), hdr[:n]...)}
		}
		return err
	}
	length := binary.BigEndian.Uint32(hdr[:])
	if uint64(length) > uint64(limit) {
		return fmt.Errorf("ipc: frame of %d bytes exceeds the %d-byte limit", length, limit)
	}
	body, _, rerr := readExactPayload(r, int(length))
	if rerr != nil {
		return makeFrameError(rerr, hdr[:], body)
	}
	return json.Unmarshal(body, v)
}

// WriteFrame writes a binary request or response frame prefixed by its 4-byte
// big-endian body length.
func WriteFrame(w io.Writer, v any, limit int) error {
	switch m := v.(type) {
	case *Request:
		return WriteRequest(w, m, limit)
	case *Response:
		return WriteResponse(w, m, limit)
	default:
		return fmt.Errorf("isolate: unsupported frame type %T", v)
	}
}

// ReadFrame reads one binary request or response frame into v.
func ReadFrame(r *bufio.Reader, limit int, v any) error {
	switch m := v.(type) {
	case *Request:
		return ReadRequest(r, limit, m)
	case *Response:
		return ReadResponse(r, limit, m)
	default:
		return fmt.Errorf("isolate: unsupported frame type %T", v)
	}
}

func WriteRequest(w io.Writer, req *Request, limit int) error {
	return WriteRequestBuf(w, req, limit, nil)
}

func WriteRequestBuf(w io.Writer, req *Request, limit int, scratch []byte) error {
	switch req.Op {
	case OpCancel:
		const bodyLen = 1 + 8
		if bodyLen > limit {
			return fmt.Errorf("isolate: frame of %d bytes exceeds the %d-byte limit", bodyLen, limit)
		}
		var buf []byte
		if len(scratch) >= 4+bodyLen {
			buf = scratch[:4+bodyLen]
		} else {
			var tmp [4 + bodyLen]byte
			buf = tmp[:]
		}
		binary.BigEndian.PutUint32(buf[0:4], bodyLen)
		buf[4] = wireReqCancel
		binary.BigEndian.PutUint64(buf[5:13], req.ID)
		_, err := w.Write(buf)
		return err

	case OpSubmit:
		hdrLen := 1 + 1 + 8 + 8 // op, flags, id, timeoutNS
		var flags uint8
		if req.Opcode != nil {
			flags |= reqFlagOpcode
			hdrLen += 4
		}
		if req.Trace != nil {
			flags |= reqFlagTrace
			hdrLen += 25
		}
		if req.In != nil {
			flags |= reqFlagHasIn
		}
		bodyLen := hdrLen + len(req.In)
		if bodyLen > limit {
			return fmt.Errorf("isolate: frame of %d bytes exceeds the %d-byte limit", bodyLen, limit)
		}

		if len(req.In) <= smallWriteBuf {
			var buf []byte
			if len(scratch) >= 4+47+smallWriteBuf {
				buf = scratch
			} else {
				var tmp [4 + 47 + smallWriteBuf]byte
				buf = tmp[:]
			}
			n := encodeSubmitHeader(buf, uint32(bodyLen), flags, req)
			n += copy(buf[n:], req.In)
			_, err := w.Write(buf[:n])
			return err
		}
		var hdr []byte
		if len(scratch) >= 4+47 {
			hdr = scratch[:4+47]
		} else {
			var tmp [4 + 47]byte
			hdr = tmp[:]
		}
		n := encodeSubmitHeader(hdr, uint32(bodyLen), flags, req)
		if _, err := w.Write(hdr[:n]); err != nil {
			return err
		}
		if len(req.In) > 0 {
			_, err := w.Write(req.In)
			return err
		}
		return nil

	default:
		const bodyLen = 1
		if bodyLen > limit {
			return fmt.Errorf("isolate: frame of %d bytes exceeds the %d-byte limit", bodyLen, limit)
		}
		var buf []byte
		if len(scratch) >= 5 {
			buf = scratch[:5]
		} else {
			var tmp [5]byte
			buf = tmp[:]
		}
		binary.BigEndian.PutUint32(buf[0:4], bodyLen)
		buf[4] = wireReqUnknown
		_, err := w.Write(buf)
		return err
	}
}

func encodeSubmitHeader(dst []byte, bodyLen uint32, flags uint8, req *Request) int {
	binary.BigEndian.PutUint32(dst[0:4], bodyLen)
	dst[4] = wireReqSubmit
	dst[5] = flags
	binary.BigEndian.PutUint64(dst[6:14], req.ID)
	binary.BigEndian.PutUint64(dst[14:22], req.TimeoutNS)
	pos := 22
	if req.Opcode != nil {
		binary.BigEndian.PutUint32(dst[pos:pos+4], *req.Opcode)
		pos += 4
	}
	if req.Trace != nil {
		copy(dst[pos:pos+24], req.Trace[:])
		pos += 24
		dst[pos] = req.TraceFlags
		pos++
	}
	return pos
}

func WriteResponse(w io.Writer, resp *Response, limit int) error {
	if resp.Op == OpHello {
		const bodyLen = 1 + 4 + 4
		if bodyLen > limit {
			return fmt.Errorf("isolate: frame of %d bytes exceeds the %d-byte limit", bodyLen, limit)
		}
		var buf [4 + bodyLen]byte
		binary.BigEndian.PutUint32(buf[0:4], bodyLen)
		buf[4] = wireRespHello
		binary.BigEndian.PutUint32(buf[5:9], uint32(resp.Version))
		binary.BigEndian.PutUint32(buf[9:13], uint32(resp.PoolSize))
		_, err := w.Write(buf[:])
		return err
	}
	if resp.Op != "" {
		bodyLen := 1 + 4 + 4 + len(resp.Op)
		if bodyLen > limit {
			return fmt.Errorf("isolate: frame of %d bytes exceeds the %d-byte limit", bodyLen, limit)
		}
		buf := make([]byte, 4+bodyLen)
		binary.BigEndian.PutUint32(buf[0:4], uint32(bodyLen))
		buf[4] = wireRespUnknown
		binary.BigEndian.PutUint32(buf[5:9], uint32(resp.Version))
		binary.BigEndian.PutUint32(buf[9:13], uint32(resp.PoolSize))
		copy(buf[13:], resp.Op)
		_, err := w.Write(buf)
		return err
	}

	var flags uint8
	errLen := 0
	if resp.Err != nil {
		flags |= respFlagHasErr
		errLen = 1 + 4 + 4 + 4 + 4 + 4 + len(resp.Err.Msg) + 4 + len(resp.Err.File) + 2
		for _, tag := range resp.Err.Sentinels {
			errLen += 2 + len(tag)
		}
	}
	if resp.Out != nil {
		flags |= respFlagHasOut
	}
	hdrLen := 1 + 1 + 8 + errLen
	bodyLen := hdrLen + len(resp.Out)
	if bodyLen > limit {
		return fmt.Errorf("isolate: frame of %d bytes exceeds the %d-byte limit", bodyLen, limit)
	}

	if resp.Err == nil {
		if len(resp.Out) <= smallWriteBuf {
			var buf [4 + 10 + smallWriteBuf]byte
			binary.BigEndian.PutUint32(buf[0:4], uint32(bodyLen))
			buf[4] = wireRespResult
			buf[5] = flags
			binary.BigEndian.PutUint64(buf[6:14], resp.ID)
			n := 14 + copy(buf[14:], resp.Out)
			_, err := w.Write(buf[:n])
			return err
		}
		var hdr [14]byte
		binary.BigEndian.PutUint32(hdr[0:4], uint32(bodyLen))
		hdr[4] = wireRespResult
		hdr[5] = flags
		binary.BigEndian.PutUint64(hdr[6:14], resp.ID)
		if _, err := w.Write(hdr[:]); err != nil {
			return err
		}
		if len(resp.Out) > 0 {
			_, err := w.Write(resp.Out)
			return err
		}
		return nil
	}

	meta := make([]byte, 4+hdrLen)
	binary.BigEndian.PutUint32(meta[0:4], uint32(bodyLen))
	meta[4] = wireRespResult
	meta[5] = flags
	binary.BigEndian.PutUint64(meta[6:14], resp.ID)
	pos := 14
	meta[pos] = kindToWire(resp.Err.Kind)
	pos++
	binary.BigEndian.PutUint32(meta[pos:pos+4], uint32(int32(resp.Err.Code)))
	pos += 4
	binary.BigEndian.PutUint32(meta[pos:pos+4], resp.Err.FFIKind)
	pos += 4
	binary.BigEndian.PutUint32(meta[pos:pos+4], resp.Err.DomainCode)
	pos += 4
	binary.BigEndian.PutUint32(meta[pos:pos+4], uint32(int32(resp.Err.Line)))
	pos += 4
	binary.BigEndian.PutUint32(meta[pos:pos+4], uint32(len(resp.Err.Msg)))
	pos += 4
	pos += copy(meta[pos:], resp.Err.Msg)
	binary.BigEndian.PutUint32(meta[pos:pos+4], uint32(len(resp.Err.File)))
	pos += 4
	pos += copy(meta[pos:], resp.Err.File)
	binary.BigEndian.PutUint16(meta[pos:pos+2], uint16(len(resp.Err.Sentinels)))
	pos += 2
	for _, tag := range resp.Err.Sentinels {
		binary.BigEndian.PutUint16(meta[pos:pos+2], uint16(len(tag)))
		pos += 2
		pos += copy(meta[pos:], tag)
	}
	if _, err := w.Write(meta); err != nil {
		return err
	}
	if len(resp.Out) > 0 {
		_, err := w.Write(resp.Out)
		return err
	}
	return nil
}

func readFrameLengthBuf(r *bufio.Reader, limit int, hdr []byte) (int, error) {
	n, rerr := io.ReadFull(r, hdr[:4])
	if rerr != nil {
		if n > 0 {
			return 0, &FrameError{Err: rerr, Consumed: append([]byte(nil), hdr[:n]...)}
		}
		return 0, rerr
	}
	u := binary.BigEndian.Uint32(hdr[:4])
	if uint64(u) > uint64(limit) {
		return 0, fmt.Errorf("isolate: frame of %d bytes exceeds the %d-byte limit", u, limit)
	}
	if u == 0 {
		return 0, errors.New("isolate: empty frame")
	}
	return int(u), nil
}

func readFrameLength(r *bufio.Reader, limit int) (hdr [4]byte, length int, err error) {
	length, err = readFrameLengthBuf(r, limit, hdr[:])
	return hdr, length, err
}

func readFullStrict(r io.Reader, buf []byte) (int, error) {
	total := 0
	for total < len(buf) {
		n, err := r.Read(buf[total:])
		total += n
		if err != nil {
			if err == io.EOF && total == len(buf) {
				return total, nil
			}
			return total, err
		}
	}
	return total, nil
}

func readExactPayload(r *bufio.Reader, n int) ([]byte, int, error) {
	if n == 0 {
		return nil, 0, nil
	}
	if n <= directAllocLimit {
		buf := make([]byte, n)
		got, err := readFullStrict(r, buf)
		if err != nil {
			return buf[:got], got, err
		}
		return buf, got, nil
	}
	const initChunk = 64 << 10
	buf := make([]byte, 0, initChunk)
	rem := n
	for rem > 0 {
		step := cap(buf) - len(buf)
		if step == 0 {
			nextCap := min(cap(buf)*2, n)
			grown := make([]byte, len(buf), nextCap)
			copy(grown, buf)
			buf = grown
			step = cap(buf) - len(buf)
		}
		step = min(step, rem)
		start := len(buf)
		got, err := readFullStrict(r, buf[start:start+step])
		buf = buf[:start+got]
		rem -= got
		if err != nil {
			return buf, len(buf), err
		}
	}
	return buf, len(buf), nil
}

func makeFrameError(err error, parts ...[]byte) error {
	if err == io.EOF {
		err = io.ErrUnexpectedEOF
	}
	total := 0
	for _, p := range parts {
		total += len(p)
	}
	consumed := make([]byte, 0, total)
	for _, p := range parts {
		consumed = append(consumed, p...)
	}
	return &FrameError{Err: err, Consumed: consumed}
}

func ReadRequest(r *bufio.Reader, limit int, req *Request) error {
	*req = Request{}
	hdr, length, err := readFrameLength(r, limit)
	if err != nil {
		return err
	}
	var opBuf [1]byte
	if n, rerr := readFullStrict(r, opBuf[:]); rerr != nil {
		return makeFrameError(rerr, hdr[:], opBuf[:n])
	}
	switch opBuf[0] {
	case wireReqCancel:
		if length != 9 {
			return fmt.Errorf("isolate: cancel frame length %d, want 9", length)
		}
		var idBuf [8]byte
		if n, rerr := readFullStrict(r, idBuf[:]); rerr != nil {
			return makeFrameError(rerr, hdr[:], opBuf[:], idBuf[:n])
		}
		req.Op = OpCancel
		req.ID = binary.BigEndian.Uint64(idBuf[:])
		return nil

	case wireReqSubmit:
		if length < 18 {
			return fmt.Errorf("isolate: submit frame length %d too short", length)
		}
		var fixed [17]byte
		if n, rerr := readFullStrict(r, fixed[:]); rerr != nil {
			return makeFrameError(rerr, hdr[:], opBuf[:], fixed[:n])
		}
		flags := fixed[0]
		id := binary.BigEndian.Uint64(fixed[1:9])
		timeoutNS := binary.BigEndian.Uint64(fixed[9:17])
		rem := length - 18

		var optBuf [29]byte
		optLen := 0
		if flags&reqFlagOpcode != 0 {
			optLen += 4
		}
		if flags&reqFlagTrace != 0 {
			optLen += 25
		}
		if rem < optLen {
			return fmt.Errorf("isolate: submit frame truncated in optional header (%d < %d)", rem, optLen)
		}
		var opcode *uint32
		var trace *[24]byte
		var traceFlags uint8
		if optLen > 0 {
			if n, rerr := readFullStrict(r, optBuf[:optLen]); rerr != nil {
				return makeFrameError(rerr, hdr[:], opBuf[:], fixed[:], optBuf[:n])
			}
			pos := 0
			if flags&reqFlagOpcode != 0 {
				op := binary.BigEndian.Uint32(optBuf[pos : pos+4])
				opcode = &op
				pos += 4
			}
			if flags&reqFlagTrace != 0 {
				var tr [24]byte
				copy(tr[:], optBuf[pos:pos+24])
				trace = &tr
				traceFlags = optBuf[pos+24]
			}
			rem -= optLen
		}
		var in []byte
		if rem > 0 {
			payload, _, rerr := readExactPayload(r, rem)
			if rerr != nil {
				return makeFrameError(rerr, hdr[:], opBuf[:], fixed[:], optBuf[:optLen], payload)
			}
			in = payload
		} else if flags&reqFlagHasIn != 0 {
			in = []byte{}
		}
		req.Op = OpSubmit
		req.ID = id
		req.TimeoutNS = timeoutNS
		req.Opcode = opcode
		req.Trace = trace
		req.TraceFlags = traceFlags
		req.In = in
		return nil

	default:
		rem := length - 1
		if rem > 0 {
			discard, _, rerr := readExactPayload(r, rem)
			if rerr != nil {
				return makeFrameError(rerr, hdr[:], opBuf[:], discard)
			}
		}
		req.Op = fmt.Sprintf("unknown(%d)", opBuf[0])
		return nil
	}
}

func ReadResponse(r *bufio.Reader, limit int, resp *Response) error {
	var scratch [14]byte
	return ReadResponseBuf(r, limit, resp, &scratch)
}

func ReadResponseBuf(r *bufio.Reader, limit int, resp *Response, scratch *[14]byte) error {
	*resp = Response{}
	hdr := scratch[0:4]
	length, err := readFrameLengthBuf(r, limit, hdr)
	if err != nil {
		return err
	}
	opBuf := scratch[4:5]
	if n, rerr := readFullStrict(r, opBuf); rerr != nil {
		return makeFrameError(rerr, hdr, opBuf[:n])
	}
	switch opBuf[0] {
	case wireRespHello:
		if length != 9 {
			return fmt.Errorf("isolate: hello frame length %d, want 9", length)
		}
		body := scratch[5:13]
		if n, rerr := readFullStrict(r, body); rerr != nil {
			return makeFrameError(rerr, hdr, opBuf, body[:n])
		}
		resp.Op = OpHello
		resp.Version = int(binary.BigEndian.Uint32(body[0:4]))
		resp.PoolSize = int(binary.BigEndian.Uint32(body[4:8]))
		return nil

	case wireRespResult:
		if length < 10 {
			return fmt.Errorf("isolate: result frame length %d too short", length)
		}
		fixed := scratch[5:14]
		if n, rerr := readFullStrict(r, fixed); rerr != nil {
			return makeFrameError(rerr, hdr, opBuf, fixed[:n])
		}
		flags := fixed[0]
		id := binary.BigEndian.Uint64(fixed[1:9])
		rem := length - 10

		if flags&respFlagHasErr == 0 {
			var out []byte
			if rem > 0 {
				payload, _, rerr := readExactPayload(r, rem)
				if rerr != nil {
					return makeFrameError(rerr, hdr, opBuf, fixed, payload)
				}
				out = payload
			} else if flags&respFlagHasOut != 0 {
				out = []byte{}
			}
			resp.ID = id
			resp.Out = out
			return nil
		}

		rest, _, rerr := readExactPayload(r, rem)
		if rerr != nil {
			return makeFrameError(rerr, hdr, opBuf, fixed, rest)
		}
		if len(rest) < 27 {
			return fmt.Errorf("isolate: error response truncated (%d bytes)", len(rest))
		}
		kind := wireToKind(rest[0])
		code := int(int32(binary.BigEndian.Uint32(rest[1:5])))
		ffiKind := binary.BigEndian.Uint32(rest[5:9])
		domainCode := binary.BigEndian.Uint32(rest[9:13])
		line := int(int32(binary.BigEndian.Uint32(rest[13:17])))
		msgLen := int(binary.BigEndian.Uint32(rest[17:21]))
		pos := 21
		if len(rest)-pos < msgLen+4 {
			return fmt.Errorf("isolate: error message truncated")
		}
		msg := string(rest[pos : pos+msgLen])
		pos += msgLen
		fileLen := int(binary.BigEndian.Uint32(rest[pos : pos+4]))
		pos += 4
		if len(rest)-pos < fileLen+2 {
			return fmt.Errorf("isolate: error file truncated")
		}
		file := string(rest[pos : pos+fileLen])
		pos += fileLen
		sentCount := int(binary.BigEndian.Uint16(rest[pos : pos+2]))
		pos += 2
		var sentinels []string
		if sentCount > 0 {
			sentinels = make([]string, 0, sentCount)
			for range sentCount {
				if len(rest)-pos < 2 {
					return fmt.Errorf("isolate: error sentinel length truncated")
				}
				tagLen := int(binary.BigEndian.Uint16(rest[pos : pos+2]))
				pos += 2
				if len(rest)-pos < tagLen {
					return fmt.Errorf("isolate: error sentinel truncated")
				}
				sentinels = append(sentinels, string(rest[pos:pos+tagLen]))
				pos += tagLen
			}
		}
		resp.ID = id
		resp.Err = &WireError{
			Code:       code,
			FFIKind:    ffiKind,
			DomainCode: domainCode,
			Msg:        msg,
			File:       file,
			Line:       line,
			Kind:       kind,
			Sentinels:  sentinels,
		}
		if pos < len(rest) {
			resp.Out = append([]byte(nil), rest[pos:]...)
		} else if flags&respFlagHasOut != 0 {
			resp.Out = []byte{}
		}
		return nil

	case wireRespUnknown:
		if length < 9 {
			return fmt.Errorf("isolate: unknown-op response frame length %d too short", length)
		}
		body := scratch[5:13]
		if n, rerr := readFullStrict(r, body); rerr != nil {
			return makeFrameError(rerr, hdr, opBuf, body[:n])
		}
		version := int(binary.BigEndian.Uint32(body[0:4]))
		poolSize := int(binary.BigEndian.Uint32(body[4:8]))
		var op string
		if rem := length - 9; rem > 0 {
			name, _, rerr := readExactPayload(r, rem)
			if rerr != nil {
				return makeFrameError(rerr, hdr, opBuf, body, name)
			}
			op = string(name)
		}
		resp.Version = version
		resp.PoolSize = poolSize
		resp.Op = op
		return nil

	default:
		if length-1 > 0 {
			_, _, rerr := readExactPayload(r, length-1)
			if rerr != nil {
				return makeFrameError(rerr, hdr, opBuf)
			}
		}
		return fmt.Errorf("isolate: unknown response frame op %d", opBuf[0])
	}
}

func WriteControlPing(w io.Writer, ping CtrlPing) error {
	const bodyLen = 1 + 8
	var buf [4 + bodyLen]byte
	binary.BigEndian.PutUint32(buf[0:4], bodyLen)
	buf[4] = wireCtrlPing
	binary.BigEndian.PutUint64(buf[5:13], ping.Seq)
	_, err := w.Write(buf[:])
	return err
}

func ReadControlPing(r *bufio.Reader) (CtrlPing, error) {
	_, length, err := readFrameLength(r, MaxControlFrame)
	if err != nil {
		return CtrlPing{}, err
	}
	if length != 9 {
		return CtrlPing{}, fmt.Errorf("isolate: control ping length %d, want 9", length)
	}
	var body [9]byte
	if _, err := io.ReadFull(r, body[:]); err != nil {
		if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		return CtrlPing{}, err
	}
	if body[0] != wireCtrlPing {
		return CtrlPing{}, fmt.Errorf("isolate: unexpected control request op %d", body[0])
	}
	return CtrlPing{Seq: binary.BigEndian.Uint64(body[1:9])}, nil
}

func WriteControlPong(w io.Writer, pong CtrlPong) error {
	const bodyLen = 1 + 8*7
	var buf [4 + bodyLen]byte
	binary.BigEndian.PutUint32(buf[0:4], bodyLen)
	buf[4] = wireCtrlPong
	binary.BigEndian.PutUint64(buf[5:13], pong.Seq)
	binary.BigEndian.PutUint64(buf[13:21], pong.LiveBytes)
	binary.BigEndian.PutUint64(buf[21:29], pong.PeakBytes)
	binary.BigEndian.PutUint64(buf[29:37], pong.AllocCount)
	binary.BigEndian.PutUint64(buf[37:45], pong.DeviceLiveBytes)
	binary.BigEndian.PutUint64(buf[45:53], pong.UnifiedDeviceBytes)
	binary.BigEndian.PutUint64(buf[53:61], pong.OldestCancelledNS)
	_, err := w.Write(buf[:])
	return err
}

func ReadControlPong(r *bufio.Reader) (CtrlPong, error) {
	_, length, err := readFrameLength(r, MaxControlFrame)
	if err != nil {
		return CtrlPong{}, err
	}
	if length != 57 {
		return CtrlPong{}, fmt.Errorf("isolate: control pong length %d, want 57", length)
	}
	var body [57]byte
	if _, err := io.ReadFull(r, body[:]); err != nil {
		if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		return CtrlPong{}, err
	}
	if body[0] != wireCtrlPong {
		return CtrlPong{}, fmt.Errorf("isolate: unexpected control response op %d", body[0])
	}
	return CtrlPong{
		Seq:                binary.BigEndian.Uint64(body[1:9]),
		LiveBytes:          binary.BigEndian.Uint64(body[9:17]),
		PeakBytes:          binary.BigEndian.Uint64(body[17:25]),
		AllocCount:         binary.BigEndian.Uint64(body[25:33]),
		DeviceLiveBytes:    binary.BigEndian.Uint64(body[33:41]),
		UnifiedDeviceBytes: binary.BigEndian.Uint64(body[41:49]),
		OldestCancelledNS:  binary.BigEndian.Uint64(body[49:57]),
	}, nil
}
