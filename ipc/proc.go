package ipc

import (
	"context"
	"errors"
	"os/exec"
	"runtime"
	"time"

	"github.com/bharathvbcr/gusset"
	"github.com/bharathvbcr/gusset/internal/ipccore"
)

// StartOptions configures an individual *Proc started via StartWithOptions.
type StartOptions struct {
	// BufferBudget caps live host-allocated *Buffer bytes for this Proc.
	// Zero means unlimited.
	BufferBudget int64
	// CloseTimeout bounds Proc.Close before SIGKILLing the worker group.
	// Zero defaults to 5s.
	CloseTimeout time.Duration
	// OnTelemetry is called whenever a Telemetry frame arrives on the control pipe.
	OnTelemetry func(Telemetry)
}

// Proc is the out-of-process Handle: the Caller and BufferCaller contract
// served by a worker subprocess running Serve/ServeWithOptions.
type Proc struct {
	core *ipccore.Proc
	shm  *shmPool
}

// Start runs cmd as an isolated worker with default StartOptions.
func Start(ctx context.Context, cmd *exec.Cmd) (*Proc, error) {
	return StartWithOptions(ctx, cmd, StartOptions{})
}

// StartWithOptions runs cmd as an isolated worker with explicit options.
func StartWithOptions(ctx context.Context, cmd *exec.Cmd, opts StartOptions) (*Proc, error) {
	pool, err := newShmPool(opts.BufferBudget)
	if err != nil {
		return nil, err
	}
	closeBudget := opts.CloseTimeout
	if closeBudget <= 0 {
		closeBudget = ipccore.DefaultIPCCloseBudget
	}
	core, err := ipccore.Start(ctx, cmd, ipccore.StartConfig{
		WireFormat:           ipccore.WireJSON,
		ProtocolVersion:      protocolVersion,
		ErrPrefix:            "ipc",
		EnvProtocolFD:        EnvProtocolFD,
		EnvControlOutFD:      EnvControlFD,
		EnvShmDir:            EnvShmDir,
		EnvTelemetryInterval: envTelemetryInterval,
		MaxInput:             maxInlineInput,
		CloseBudget:          closeBudget,
		ControlMode:          ipccore.ControlTelemetry,
		PartialPoolStall:     true,
		Shm:                  pool,
		OwnShm:               true,
		OnTelemetry:          opts.OnTelemetry,
	})
	if err != nil {
		pool.Close()
		return nil, err
	}
	return &Proc{core: core, shm: pool}, nil
}

// Telemetry returns the most recent memory telemetry snapshot received from the
// worker over the dedicated control pipe.
func (p *Proc) Telemetry() Telemetry {
	if p == nil || p.core == nil {
		return Telemetry{}
	}
	return p.core.Telemetry()
}

// NewBuffer allocates a host-owned shared-memory *Buffer of size n.
func (p *Proc) NewBuffer(n int) (*Buffer, error) {
	if p == nil || p.core == nil {
		return nil, gusset.ErrNilHandle
	}
	if err := p.core.Refusal(); err != nil {
		return nil, err
	}
	if p.shm == nil {
		return nil, errors.New("ipc: shared-memory pool is not configured")
	}
	return p.shm.allocBuffer(n)
}

// Call submits in (<= 4 KiB) and waits for its result.
func (p *Proc) Call(ctx context.Context, in []byte) ([]byte, error) {
	if p == nil || p.core == nil {
		return nil, gusset.ErrNilHandle
	}
	if ctx == nil {
		return nil, gusset.ErrNilContext
	}
	ticket, err := p.Submit(ctx, in)
	if err != nil {
		return nil, err
	}
	return p.Wait(ctx, ticket)
}

// CallBuffer submits a shared-memory *Buffer and returns the response as a
// shared-memory *Buffer (zero base64 JSON copying for large payloads).
func (p *Proc) CallBuffer(ctx context.Context, in *Buffer) (*Buffer, error) {
	if p == nil || p.core == nil {
		return nil, gusset.ErrNilHandle
	}
	if ctx == nil {
		return nil, gusset.ErrNilContext
	}
	if in == nil {
		return nil, gusset.ErrNilBuffer
	}
	ticket, err := p.Submit(ctx, in)
	if err != nil {
		return nil, err
	}
	out, err := p.WaitBuffer(ctx, ticket)
	runtime.KeepAlive(in)
	return out, err
}

// Submit sends a job to the worker and returns its ticket.
// in may be []byte (<= 4096 bytes), nil, *ipc.Buffer, or *gusset.Buffer.
func (p *Proc) Submit(ctx context.Context, in any) (uint64, error) {
	if p == nil || p.core == nil {
		return 0, gusset.ErrNilHandle
	}
	if ctx == nil {
		return 0, gusset.ErrNilContext
	}
	prep, err := prepareInput(p.shm, in)
	if err != nil {
		return 0, err
	}
	id, _, err := p.core.SubmitPrepared(ctx, prep)
	return id, err
}

// Wait waits for ticket's result and returns its bytes.
func (p *Proc) Wait(ctx context.Context, ticket uint64) ([]byte, error) {
	if p == nil || p.core == nil {
		return nil, gusset.ErrNilHandle
	}
	r, err := p.core.WaitRaw(ctx, ticket)
	if err != nil {
		return nil, err
	}
	return decodeResultBytes(p.shm, r)
}

// WaitBuffer waits for ticket's result and returns it as a *Buffer (mapped
// directly from shared memory when large, or Go-heap backed when small).
func (p *Proc) WaitBuffer(ctx context.Context, ticket uint64) (*Buffer, error) {
	if p == nil || p.core == nil {
		return nil, gusset.ErrNilHandle
	}
	r, err := p.core.WaitRaw(ctx, ticket)
	if err != nil {
		return nil, err
	}
	return decodeResultBuffer(p.shm, r)
}

// Discard gives up ticket's result without cancelling the work.
func (p *Proc) Discard(ticket uint64) error {
	if p == nil || p.core == nil {
		return gusset.ErrNilHandle
	}
	return p.core.Discard(ticket)
}

// Close ends the worker using the configured CloseTimeout (default 5s). If the
// worker does not exit within the budget, its process group is SIGKILLed.
func (p *Proc) Close() error {
	if p == nil || p.core == nil {
		return gusset.ErrNilHandle
	}
	return p.core.Close()
}

// CloseWithTimeout ends the worker, SIGKILLing its process group if it has not
// exited within budget.
func (p *Proc) CloseWithTimeout(budget time.Duration) error {
	if p == nil || p.core == nil {
		return gusset.ErrNilHandle
	}
	if budget <= 0 {
		budget = ipccore.DefaultIPCCloseBudget
	}
	return p.core.CloseWithTimeout(budget)
}

func prepareInput(shm *shmPool, in any) (ipccore.PreparedInput, error) {
	switch v := in.(type) {
	case nil:
		return ipccore.PreparedInput{}, nil
	case []byte:
		if len(v) > maxInlineInput {
			return ipccore.PreparedInput{}, gusset.ErrInputTooLarge
		}
		return ipccore.PreparedInput{Inline: v}, nil
	case *Buffer:
		if v == nil {
			return ipccore.PreparedInput{}, gusset.ErrNilBuffer
		}
		v.mu.Lock()
		if v.freed.Load() {
			v.mu.Unlock()
			return ipccore.PreparedInput{}, gusset.ErrNilBuffer
		}
		if v.file != "" && shm != nil && v.pool == shm {
			ref := &ipccore.ShmRef{File: v.file, Len: len(v.data)}
			v.inFlight.Add(1)
			v.mu.Unlock()
			return ipccore.PreparedInput{
				Shm:   ref,
				Unpin: func() { v.inFlight.Add(-1) },
			}, nil
		}
		data := append([]byte(nil), v.data...)
		v.mu.Unlock()
		if len(data) <= maxInlineInput {
			return ipccore.PreparedInput{Inline: data}, nil
		}
		if shm == nil {
			return ipccore.PreparedInput{}, gusset.ErrInputTooLarge
		}
		tb, err := shm.adoptBytes(data)
		if err != nil {
			return ipccore.PreparedInput{}, err
		}
		return ipccore.PreparedInput{
			Shm:      &ipccore.ShmRef{File: tb.file, Len: len(data)},
			FreeTemp: func() { _ = tb.Free() },
		}, nil
	case *gusset.Buffer:
		if v == nil {
			return ipccore.PreparedInput{}, gusset.ErrNilBuffer
		}
		var prep ipccore.PreparedInput
		seen := false
		rerr := v.Read(func(data []byte) error {
			if data == nil {
				return nil
			}
			seen = true
			if len(data) <= maxInlineInput {
				prep.Inline = append([]byte(nil), data...)
				return nil
			}
			if shm == nil {
				return gusset.ErrInputTooLarge
			}
			tb, err := shm.adoptBytes(data)
			if err != nil {
				return err
			}
			prep.Shm = &ipccore.ShmRef{File: tb.file, Len: len(data)}
			prep.FreeTemp = func() { _ = tb.Free() }
			return nil
		})
		if !seen {
			return ipccore.PreparedInput{}, gusset.ErrNilBuffer
		}
		if rerr != nil {
			return ipccore.PreparedInput{}, rerr
		}
		return prep, nil
	default:
		return ipccore.PreparedInput{}, errors.New("gusset: input must be []byte or *Buffer")
	}
}

func decodeResultBytes(shm *shmPool, r ipccore.Result) ([]byte, error) {
	if r.Err != nil {
		return nil, r.Err
	}
	if r.ShmRef != nil {
		if shm == nil {
			return nil, errors.New("ipc: received shm response without shm pool")
		}
		return shm.readWorkerShmBytes(r.ShmRef)
	}
	return r.Out, nil
}

func decodeResultBuffer(shm *shmPool, r ipccore.Result) (*Buffer, error) {
	if r.Err != nil {
		return nil, r.Err
	}
	if r.ShmRef != nil {
		if shm == nil {
			return nil, errors.New("ipc: received shm response without shm pool")
		}
		return shm.openWorkerShm(r.ShmRef)
	}
	return newHeapBuffer(r.Out), nil
}
