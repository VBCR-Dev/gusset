package isolate

import (
	"io"
	"os"

	"github.com/bharathvbcr/gusset"
	"github.com/bharathvbcr/gusset/internal/ipccore"
)

var requestContext = ipccore.RequestContext

// Caller is the byte-oriented Handle contract both modes keep: *gusset.Handle
// in process, *Proc out of process.
type Caller = ipccore.Caller

var (
	_ Caller = (*gusset.Handle)(nil)
	_ Caller = (*Proc)(nil)
	_ Caller = (*Supervisor)(nil)
)

// Serve is the worker half. It announces poolSize, then runs each submit
// frame read from r on h and writes its result to w, in completion order.
func Serve(r io.Reader, w io.Writer, h Caller, poolSize int) error {
	var ctrlIn, ctrlOut *os.File
	if in, out, ok, cerr := ControlPipes(); cerr == nil && ok {
		ctrlIn, ctrlOut = in, out
	}
	return ipccore.Serve(r, w, h, poolSize, ipccore.ServeConfig{
		WireFormat:      ipccore.WireBinary,
		ProtocolVersion: protocolVersion,
		ErrPrefix:       "isolate",
		MaxInput:        defaultMaxInlineInput,
		MaxInputEnv:     envMaxInputBytes,
		ControlIn:       ctrlIn,
		ControlOut:      ctrlOut,
		ControlPingPong: ctrlIn != nil && ctrlOut != nil,
	})
}
