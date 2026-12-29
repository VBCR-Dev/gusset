package ipc

import (
	"context"
	"fmt"
	"io"
	"os"
	"strconv"
	"syscall"
	"time"

	"github.com/bharathvbcr/gusset"
	"github.com/bharathvbcr/gusset/internal/ipccore"
)

// EnvProtocolFD names the environment variable Start sets for the worker's
// response pipe descriptor. Stdout stays the engine's own.
const EnvProtocolFD = "GUSSET_IPC_PROTOCOL_FD"

// EnvControlFD names the environment variable Start sets for the worker's
// dedicated control/telemetry pipe descriptor. Control frames never share the
// blocking data pipe.
const EnvControlFD = "GUSSET_IPC_CONTROL_FD"

const envTelemetryInterval = "GUSSET_IPC_TELEMETRY_INTERVAL_NS"

// Caller is the byte-oriented Handle contract shared by in-process
// *gusset.Handle, out-of-process *Proc, and supervised *Supervisor.
type Caller = ipccore.Caller

// BufferCaller is the shared-memory Buffer contract implemented by *Proc and
// *Supervisor for zero-copy large tensor payloads.
type BufferCaller interface {
	Caller
	NewBuffer(n int) (*Buffer, error)
	CallBuffer(ctx context.Context, in *Buffer) (*Buffer, error)
	WaitBuffer(ctx context.Context, ticket uint64) (*Buffer, error)
}

var (
	_ Caller       = (*gusset.Handle)(nil)
	_ Caller       = (*Proc)(nil)
	_ Caller       = (*Supervisor)(nil)
	_ BufferCaller = (*Proc)(nil)
	_ BufferCaller = (*Supervisor)(nil)
)

// ProtocolOut returns the worker's response pipe opened from EnvProtocolFD
// with CLOEXEC set so grandchild execs cannot hold the pipe open.
func ProtocolOut() (*os.File, error) {
	v := os.Getenv(EnvProtocolFD)
	fd, err := strconv.Atoi(v)
	if err != nil || fd < 3 {
		return nil, fmt.Errorf("ipc: %s=%q is not a protocol descriptor; was this process started by ipc.Start?", EnvProtocolFD, v)
	}
	f := os.NewFile(uintptr(fd), "gusset-ipc-protocol")
	syscall.CloseOnExec(fd)
	return f, nil
}

// ControlOut returns the worker's dedicated control/telemetry pipe opened from
// EnvControlFD with CLOEXEC set. Returns (nil, nil) if EnvControlFD is unset.
func ControlOut() (*os.File, error) {
	v := os.Getenv(EnvControlFD)
	if v == "" {
		return nil, nil
	}
	fd, err := strconv.Atoi(v)
	if err != nil || fd < 3 {
		return nil, fmt.Errorf("ipc: %s=%q is not a control descriptor", EnvControlFD, v)
	}
	f := os.NewFile(uintptr(fd), "gusset-ipc-control")
	syscall.CloseOnExec(fd)
	return f, nil
}

// ServeOptions configures optional worker features for ServeWithOptions.
type ServeOptions struct {
	// ControlOut is the dedicated control pipe for periodic Telemetry frames.
	// If nil, no telemetry frames are written.
	ControlOut io.Writer
	// Telemetry collects a point-in-time memory snapshot for this worker.
	// When nil and ControlOut is non-nil, gusset.Stats() is reported.
	Telemetry func() Telemetry
	// TelemetryInterval is how often Telemetry is written to ControlOut.
	// Zero defaults to 200ms (or a shorter host-requested watchdog cadence).
	TelemetryInterval time.Duration
	// ShmDir is the host-owned directory for shared-memory segments.
	// Empty defaults to os.Getenv(EnvShmDir).
	ShmDir string
	// Generation tags emitted Telemetry frames with this worker's generation.
	Generation uint64
}

// Serve runs the worker loop with default options (reading EnvShmDir and
// EnvControlFD automatically when present).
func Serve(r io.Reader, w io.Writer, h Caller, poolSize int) error {
	ctrl, err := ControlOut()
	if err != nil {
		return err
	}
	if ctrl != nil {
		defer func() { _ = ctrl.Close() }()
	}
	return ServeWithOptions(r, w, h, poolSize, ServeOptions{
		ControlOut: ctrl,
		ShmDir:     ShmDir(),
	})
}

// ServeWithOptions runs the worker loop. It announces poolSize, enforces
// fail-closed protocol bounds, dispatches requests concurrently on h,
// transfers large payloads via ShmDir, and streams periodic Telemetry frames
// on ControlOut independently of the data pipe w.
func ServeWithOptions(r io.Reader, w io.Writer, h Caller, poolSize int, opts ServeOptions) error {
	shmDir := opts.ShmDir
	if shmDir == "" {
		shmDir = ShmDir()
	}
	cfg := ipccore.ServeConfig{
		WireFormat:           ipccore.WireJSON,
		ProtocolVersion:      protocolVersion,
		ErrPrefix:            "ipc",
		MaxInput:             maxInlineInput,
		ControlOut:           opts.ControlOut,
		Telemetry:            opts.Telemetry,
		TelemetryInterval:    opts.TelemetryInterval,
		TelemetryIntervalEnv: envTelemetryInterval,
		Generation:           opts.Generation,
		ReadShm: func(ref *ipccore.ShmRef) ([]byte, error) {
			return workerReadShm(shmDir, ref)
		},
	}
	if shmDir != "" {
		cfg.WriteShm = func(pid int, seq uint64, out []byte) (*ipccore.ShmRef, error) {
			return workerWriteShm(shmDir, pid, seq, out)
		}
	}
	return ipccore.Serve(r, w, h, poolSize, cfg)
}
