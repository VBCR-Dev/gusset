package isolate

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"syscall"
	"time"

	"github.com/bharathvbcr/gusset"
	"github.com/bharathvbcr/gusset/internal/ipccore"
)

const (
	closeBudget       = ipccore.DefaultIsolateCloseBudget
	protocolDrain     = ipccore.ProtocolDrain
	queuedFrameProbe  = ipccore.QueuedFrameProbe
	cancelSendBudget  = ipccore.CancelSendBudget
	statsQueryTimeout = ipccore.StatsQueryTimeout
)

var errNilCommand = ipccore.ErrNilCommand

// ErrBufferUnsupported is Submit's answer to a *gusset.Buffer.
var ErrBufferUnsupported = errors.New("isolate: *gusset.Buffer input needs a shared-memory transport; pass []byte")

// EnvProtocolFD names the environment variable Start sets for the worker's
// protocol pipe descriptor.
const EnvProtocolFD = "GUSSET_ISOLATE_PROTOCOL_FD"

// EnvControlInFD and EnvControlOutFD name the environment variables Start sets
// for the dedicated control pipe pair carrying heartbeats and AllocStats.
const (
	EnvControlInFD   = "GUSSET_ISOLATE_CTRL_IN_FD"
	EnvControlOutFD  = "GUSSET_ISOLATE_CTRL_OUT_FD"
	envMaxInputBytes = "GUSSET_ISOLATE_MAX_INPUT_BYTES"
)

// ProtocolOut is the worker half's writer for Serve: the protocol pipe Start
// passed this process. Stdout stays the engine's own.
func ProtocolOut() (*os.File, error) {
	v := os.Getenv(EnvProtocolFD)
	fd, err := strconv.Atoi(v)
	if err != nil || fd < 3 {
		return nil, fmt.Errorf("isolate: %s=%q is not a protocol descriptor; was this process started by isolate.Start?", EnvProtocolFD, v)
	}
	f := os.NewFile(uintptr(fd), "gusset-protocol")
	syscall.CloseOnExec(fd)
	return f, nil
}

// ControlPipes opens the worker half of the dedicated control pipe pair passed
// by Start via EnvControlInFD and EnvControlOutFD.
func ControlPipes() (in, out *os.File, ok bool, err error) {
	vin := os.Getenv(EnvControlInFD)
	vout := os.Getenv(EnvControlOutFD)
	if vin == "" && vout == "" {
		return nil, nil, false, nil
	}
	inFD, err := strconv.Atoi(vin)
	if err != nil || inFD < 3 {
		return nil, nil, false, fmt.Errorf("isolate: %s=%q is not a control descriptor", EnvControlInFD, vin)
	}
	outFD, err := strconv.Atoi(vout)
	if err != nil || outFD < 3 {
		return nil, nil, false, fmt.Errorf("isolate: %s=%q is not a control descriptor", EnvControlOutFD, vout)
	}
	syscall.CloseOnExec(inFD)
	syscall.CloseOnExec(outFD)
	_ = syscall.SetNonblock(inFD, true)
	_ = syscall.SetNonblock(outFD, true)
	in = os.NewFile(uintptr(inFD), "gusset-ctrl-in")
	out = os.NewFile(uintptr(outFD), "gusset-ctrl-out")
	return in, out, true, nil
}

// StartOption configures Start.
type StartOption func(*startConfig) error

type startConfig struct {
	maxInput int
}

// WithMaxInputBytes configures the maximum []byte request size accepted by
// Proc.Call and Proc.Submit. n must be in [1, gusset.MaxBufferBytes].
func WithMaxInputBytes(n int) StartOption {
	return func(cfg *startConfig) error {
		if n < 1 || n > gusset.MaxBufferBytes {
			return fmt.Errorf("isolate: MaxInputBytes %d outside [1, %d]", n, gusset.MaxBufferBytes)
		}
		cfg.maxInput = n
		return nil
	}
}

type (
	ticketState = ipccore.TicketState
	result      = ipccore.Result
)

var (
	ownProcessGroup   = ipccore.OwnProcessGroup
	ownedGroup        = ipccore.OwnedGroup
	killTree          = ipccore.KillTree
	heartbeatInterval = ipccore.HeartbeatInterval
	workerExitError   = ipccore.WorkerExitError
	readContext       = ipccore.ReadContext
)

// Proc is the out-of-process Handle backed by internal/ipccore.Proc.
type Proc struct {
	*ipccore.Proc
}

// Start runs cmd as a worker using binary pipe framing and control heartbeats.
func Start(ctx context.Context, cmd *exec.Cmd, opts ...StartOption) (*Proc, error) {
	cfg := startConfig{maxInput: defaultMaxInlineInput}
	for _, opt := range opts {
		if opt != nil {
			if err := opt(&cfg); err != nil {
				return nil, err
			}
		}
	}
	p, err := ipccore.Start(ctx, cmd, ipccore.StartConfig{
		WireFormat:       ipccore.WireBinary,
		ProtocolVersion:  protocolVersion,
		ErrPrefix:        "isolate",
		EnvProtocolFD:    EnvProtocolFD,
		EnvControlInFD:   EnvControlInFD,
		EnvControlOutFD:  EnvControlOutFD,
		EnvMaxInputBytes: envMaxInputBytes,
		MaxInput:         cfg.maxInput,
		CloseBudget:      closeBudget,
		ControlMode:      ipccore.ControlPingPong,
		PartialPoolStall: false,
	})
	if err != nil {
		return nil, err
	}
	return &Proc{Proc: p}, nil
}

func decodeInput(in any) ([]byte, error) {
	switch v := in.(type) {
	case []byte:
		return v, nil
	case nil:
		return nil, nil
	case *gusset.Buffer:
		if v == nil {
			return nil, gusset.ErrNilBuffer
		}
		return nil, ErrBufferUnsupported
	default:
		return nil, errors.New("gusset: input must be []byte or *Buffer")
	}
}

// Call submits in and waits for its result.
func (p *Proc) Call(ctx context.Context, in []byte) ([]byte, error) {
	if p == nil || p.Proc == nil {
		return nil, gusset.ErrNilHandle
	}
	return p.Proc.Call(ctx, in)
}

// Submit sends a job to the worker and returns its ticket.
func (p *Proc) Submit(ctx context.Context, in any) (uint64, error) {
	if p == nil || p.Proc == nil {
		return 0, gusset.ErrNilHandle
	}
	if ctx == nil {
		return 0, gusset.ErrNilContext
	}
	payload, err := decodeInput(in)
	if err != nil {
		return 0, err
	}
	id, _, err := p.Proc.SubmitPrepared(ctx, ipccore.PreparedInput{Inline: payload})
	return id, err
}

func (p *Proc) submitCounted(ctx context.Context, in any) (uint64, bool, error) {
	payload, err := decodeInput(in)
	if err != nil {
		return 0, true, err
	}
	return p.Proc.SubmitPrepared(ctx, ipccore.PreparedInput{Inline: payload})
}

// Wait waits for ticket's result.
func (p *Proc) Wait(ctx context.Context, ticket uint64) ([]byte, error) {
	if p == nil || p.Proc == nil {
		return nil, gusset.ErrNilHandle
	}
	return p.Proc.Wait(ctx, ticket)
}

// Discard gives up ticket's result without cancelling the work.
func (p *Proc) Discard(ticket uint64) error {
	if p == nil || p.Proc == nil {
		return gusset.ErrNilHandle
	}
	return p.Proc.Discard(ticket)
}

// Close ends the worker within closeBudget.
func (p *Proc) Close() error {
	if p == nil || p.Proc == nil {
		return gusset.ErrNilHandle
	}
	return p.Proc.Close()
}

func (p *Proc) close(budget time.Duration) error {
	if p == nil || p.Proc == nil {
		return gusset.ErrNilHandle
	}
	return p.Proc.CloseWithTimeout(budget)
}

// AllocStats returns the worker process's Rust allocator statistics.
func (p *Proc) AllocStats() gusset.AllocStats {
	if p == nil || p.Proc == nil {
		return gusset.AllocStats{}
	}
	return p.Proc.AllocStats()
}
