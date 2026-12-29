package isolate

import "github.com/bharathvbcr/gusset/internal/ipccore"

// ErrControlUnsupported is returned by Transport.Ping when the transport has
// no dedicated control channel.
var ErrControlUnsupported = ipccore.ErrControlUnsupported

// Transport abstracts frame I/O and control-channel heartbeats between a host
// Proc and a worker process.
type Transport = ipccore.Transport

type (
	pipeTransport = ipccore.PipeTransport
	streamSrc     = ipccore.StreamSrc
)

var (
	newPipeTransport = ipccore.NewPipeTransport
	detachBufio      = ipccore.DetachBufio
)
