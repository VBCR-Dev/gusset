// Package isolate is the Phase 4 out-of-process crash-isolation runtime spike
// (docs/ipc.md). It is a thin compatibility wrapper over internal/ipccore using
// binary pipe framing (protocolVersion = 2) and bidirectional control
// heartbeats, keeping inline-only inputs (returning ErrBufferUnsupported for
// *gusset.Buffer).
package isolate

import "github.com/bharathvbcr/gusset/internal/ipccore"

const (
	protocolVersion = 2

	opHello  = ipccore.OpHello
	opSubmit = ipccore.OpSubmit
	opCancel = ipccore.OpCancel

	inProcInlineLimit     = ipccore.InProcInlineLimit
	defaultMaxInlineInput = ipccore.DefaultMaxInlineInput
	maxInlineInput        = ipccore.DefaultMaxInlineInput
	maxFrameOverhead      = ipccore.MaxFrameOverhead
	maxRequestFrame       = ipccore.MaxRequestFrame
	maxResponseFrame      = ipccore.MaxResponseFrame
	maxControlFrame       = ipccore.MaxControlFrame

	kindFFI                = ipccore.KindFFI
	kindClosed             = ipccore.KindClosed
	kindShutdown           = ipccore.KindShutdown
	kindShutdownIncomplete = ipccore.KindShutdownIncomplete
	kindDeadline           = ipccore.KindDeadline
	kindCanceled           = ipccore.KindCanceled
	kindOther              = ipccore.KindOther
)

type (
	request          = ipccore.Request
	response         = ipccore.Response
	ctrlPing         = ipccore.CtrlPing
	ctrlPong         = ipccore.CtrlPong
	wireError        = ipccore.WireError
	remoteError      = ipccore.RemoteError
	remoteMultiError = ipccore.RemoteMultiError
	frameError       = ipccore.FrameError
)

var (
	encodeError      = ipccore.EncodeError
	localBusy        = ipccore.LocalBusy
	writeFrame       = ipccore.WriteFrame
	readFrame        = ipccore.ReadFrame
	writeRequest     = ipccore.WriteRequest
	writeRequestBuf  = ipccore.WriteRequestBuf
	readRequest      = ipccore.ReadRequest
	writeResponse    = ipccore.WriteResponse
	readResponse     = ipccore.ReadResponse
	readResponseBuf  = ipccore.ReadResponseBuf
	writeControlPing = ipccore.WriteControlPing
	readControlPing  = ipccore.ReadControlPing
	writeControlPong = ipccore.WriteControlPong
	readControlPong  = ipccore.ReadControlPong
)
