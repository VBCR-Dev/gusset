package ipc

import (
	"context"
	"errors"
	"runtime"
	"time"

	"github.com/bharathvbcr/gusset"
	"github.com/bharathvbcr/gusset/internal/ipccore"
)

// MemoryPolicy bounds worker memory and parked GPU drop threads observed over
// the supervisor's dedicated control telemetry channel.
type MemoryPolicy = ipccore.MemoryPolicy

// RetireEvent describes a worker generation retirement for caller observability
// and session recovery decisions.
type RetireEvent = ipccore.RetireEvent

// SupervisorStats is a point-in-time snapshot of supervisor state.
type SupervisorStats = ipccore.SupervisorStats

// Policy configures a Supervisor's restart budget, liveness bounds, kill
// timeouts, shared-memory buffer budget, and memory admission/recycling rules.
type Policy struct {
	MaxRestarts  int
	Window       time.Duration
	StartTimeout time.Duration
	StallTimeout time.Duration
	// CloseTimeout bounds Proc.Close before SIGKILLing the worker process group.
	// Zero defaults to 5s.
	CloseTimeout time.Duration
	// BufferBudget caps live host-allocated shared-memory *Buffer bytes.
	// Zero means unlimited; negative values are refused.
	BufferBudget int64
	// Memory configures telemetry-driven memory admission and proactive recycling.
	Memory MemoryPolicy
	// OnTelemetry is invoked whenever a live worker emits a Telemetry frame.
	OnTelemetry func(Telemetry)
	// OnRetire is invoked whenever a worker generation is retired.
	OnRetire func(RetireEvent)
}

// DefaultPolicy is 3 restarts inside one minute. A zero Policy is refused.
var DefaultPolicy = Policy{MaxRestarts: 3, Window: time.Minute}

// ErrBudgetExhausted is returned when the supervisor's restart budget is spent
// (circuit breaker open). It also matches gusset.ErrPoisoned via errors.Is.
var ErrBudgetExhausted = errors.New("ipc: restart budget exhausted")

// ErrMemoryLimit is returned when a worker's telemetry exceeds Policy.Memory
// limits and RecycleOnLimit is false.
var ErrMemoryLimit = errors.New("ipc: worker memory limit exceeded")

// Factory builds one worker generation's command. Each call returns a fresh
// *exec.Cmd. Start replaces EnvProtocolFD, EnvControlFD, and EnvShmDir.
type Factory = ipccore.Factory

// Supervisor manages isolated worker generations within Policy, providing the
// same Caller and BufferCaller contract as an in-process *gusset.Handle.
type Supervisor struct {
	core *ipccore.Supervisor
	shm  *shmPool
}

// Supervise returns a supervisor that starts nothing until the first Call,
// Submit, or CallBuffer.
func Supervise(ctx context.Context, factory Factory, policy Policy) (*Supervisor, error) {
	if policy.BufferBudget < 0 {
		return nil, errors.New("ipc: BufferBudget must not be negative")
	}
	shm, err := newShmPool(policy.BufferBudget)
	if err != nil {
		return nil, err
	}
	core, err := ipccore.Supervise(ctx, factory, ipccore.Policy{
		MaxRestarts:  policy.MaxRestarts,
		Window:       policy.Window,
		StartTimeout: policy.StartTimeout,
		StallTimeout: policy.StallTimeout,
		CloseTimeout: policy.CloseTimeout,
		BufferBudget: policy.BufferBudget,
		Memory:       policy.Memory,
		OnTelemetry:  policy.OnTelemetry,
		OnRetire:     policy.OnRetire,
	}, ipccore.SupervisorConfig{
		WireFormat:           ipccore.WireJSON,
		ProtocolVersion:      protocolVersion,
		ErrPrefix:            "ipc",
		ErrBudgetExhausted:   ErrBudgetExhausted,
		ErrMemoryLimit:       ErrMemoryLimit,
		ControlMode:          ipccore.ControlTelemetry,
		PartialPoolStall:     true,
		EnvProtocolFD:        EnvProtocolFD,
		EnvControlOutFD:      EnvControlFD,
		EnvShmDir:            EnvShmDir,
		EnvTelemetryInterval: envTelemetryInterval,
		DefaultCloseBudget:   ipccore.DefaultIPCCloseBudget,
		DefaultMaxInput:      maxInlineInput,
		Shm:                  shm,
		OwnShm:               true,
	})
	if err != nil {
		shm.Close()
		return nil, err
	}
	return &Supervisor{core: core, shm: shm}, nil
}

// Generation returns the monotonically increasing id of the currently live
// worker generation, or 0 if no worker is live.
func (s *Supervisor) Generation() uint64 {
	if s == nil || s.core == nil {
		return 0
	}
	return s.core.Generation()
}

// Telemetry returns the most recent Telemetry frame received from the live
// worker (or the last observed telemetry if the worker was just retired).
func (s *Supervisor) Telemetry() Telemetry {
	if s == nil || s.core == nil {
		return Telemetry{}
	}
	return s.core.Telemetry()
}

// Stats returns a point-in-time snapshot of supervisor state and restart budget.
func (s *Supervisor) Stats() SupervisorStats {
	if s == nil || s.core == nil {
		return SupervisorStats{}
	}
	return s.core.Stats()
}

// Recycle proactively retires the live worker generation (SIGKILLing its
// process group) so the next call spawns a fresh generation without consuming
// the crash restart budget.
func (s *Supervisor) Recycle(cause string) error {
	if s == nil || s.core == nil {
		return gusset.ErrNilHandle
	}
	return s.core.Recycle(cause)
}

// NewBuffer allocates a host-owned shared-memory *Buffer of size n, counted
// against Policy.BufferBudget. Valid across worker restarts until Free or Close.
func (s *Supervisor) NewBuffer(n int) (*Buffer, error) {
	if s == nil || s.core == nil {
		return nil, gusset.ErrNilHandle
	}
	return s.shm.allocBuffer(n)
}

// Call submits in (<= 4 KiB) and waits for its result.
func (s *Supervisor) Call(ctx context.Context, in []byte) ([]byte, error) {
	if s == nil || s.core == nil {
		return nil, gusset.ErrNilHandle
	}
	id, err := s.Submit(ctx, in)
	if err != nil {
		return nil, err
	}
	return s.Wait(ctx, id)
}

// CallBuffer submits a shared-memory *Buffer and returns the response as a
// shared-memory *Buffer.
func (s *Supervisor) CallBuffer(ctx context.Context, in *Buffer) (*Buffer, error) {
	if s == nil || s.core == nil {
		return nil, gusset.ErrNilHandle
	}
	if ctx == nil {
		return nil, gusset.ErrNilContext
	}
	if in == nil {
		return nil, gusset.ErrNilBuffer
	}
	id, err := s.Submit(ctx, in)
	if err != nil {
		return nil, err
	}
	out, err := s.WaitBuffer(ctx, id)
	runtime.KeepAlive(in)
	return out, err
}

// Submit sends one job to the live worker generation. in may be []byte
// (<= 4096 bytes), nil, *ipc.Buffer, or *gusset.Buffer.
func (s *Supervisor) Submit(ctx context.Context, in any) (uint64, error) {
	if s == nil || s.core == nil {
		return 0, gusset.ErrNilHandle
	}
	return s.core.SubmitPrepared(ctx, func() (ipccore.PreparedInput, error) {
		return prepareInput(s.shm, in)
	})
}

// Wait waits for the supervisor ticket and returns its response bytes.
func (s *Supervisor) Wait(ctx context.Context, ticket uint64) ([]byte, error) {
	if s == nil || s.core == nil {
		return nil, gusset.ErrNilHandle
	}
	res, err := s.core.WaitRaw(ctx, ticket)
	if err != nil {
		return nil, err
	}
	return decodeResultBytes(s.shm, res)
}

// WaitBuffer waits for the supervisor ticket and returns its response as a
// shared-memory *Buffer (or heap *Buffer for small outputs).
func (s *Supervisor) WaitBuffer(ctx context.Context, ticket uint64) (*Buffer, error) {
	if s == nil || s.core == nil {
		return nil, gusset.ErrNilHandle
	}
	res, err := s.core.WaitRaw(ctx, ticket)
	if err != nil {
		return nil, err
	}
	return decodeResultBuffer(s.shm, res)
}

// Discard gives up the supervisor ticket and the child ticket under it.
func (s *Supervisor) Discard(ticket uint64) error {
	if s == nil || s.core == nil {
		return gusset.ErrNilHandle
	}
	return s.core.Discard(ticket)
}

// Close latches do-not-restart, cancels any in-progress Start, closes the live
// generation and any retired generations still held, and removes the
// supervisor's shared-memory directory.
func (s *Supervisor) Close() error {
	if s == nil || s.core == nil {
		return gusset.ErrNilHandle
	}
	return s.core.Close()
}
