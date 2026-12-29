package isolate

import (
	"context"
	"errors"
	"time"

	"github.com/bharathvbcr/gusset"
	"github.com/bharathvbcr/gusset/internal/ipccore"
)

const (
	supervisorIDCeiling = ipccore.SupervisorIDCeiling
	defaultStartTimeout = ipccore.DefaultStartTimeout
	defaultStallTimeout = ipccore.DefaultStallTimeout
)

// Policy configures a Supervisor's restart budget, liveness bounds, max input
// size, and exponential restart backoff.
type Policy struct {
	MaxRestarts    int
	Window         time.Duration
	StartTimeout   time.Duration
	StallTimeout   time.Duration
	MaxInputBytes  int
	InitialBackoff time.Duration
	MaxBackoff     time.Duration
}

// DefaultPolicy is 3 restarts inside one minute.
var DefaultPolicy = Policy{MaxRestarts: 3, Window: time.Minute}

// ErrBudgetExhausted is returned when the supervisor's restart budget is spent.
var ErrBudgetExhausted = errors.New("isolate: restart budget exhausted")

var (
	errTicketSpace = ipccore.ErrTicketSpaceFor("isolate")
	errNilFactory  = ipccore.ErrNilFactory
	errZeroPolicy  = ipccore.ErrZeroPolicy
	errNegRestarts = ipccore.ErrNegRestarts
	errZeroWindow  = ipccore.ErrZeroWindow
	errNegTimeout  = ipccore.ErrNegTimeout
	errBadMaxInput = ipccore.ErrBadMaxInput
	errNegBackoff  = ipccore.ErrNegBackoff

	supervisedRefusal = ipccore.SupervisedRefusal
)

type generation = ipccore.Generation

func budgetExhausted(p Policy) error {
	return ipccore.BudgetExhausted("isolate", ErrBudgetExhausted, ipccore.Policy{
		MaxRestarts: p.MaxRestarts,
		Window:      p.Window,
	})
}

func (p Policy) backoffDelay(inWindow int) time.Duration {
	return (ipccore.Policy{
		InitialBackoff: p.InitialBackoff,
		MaxBackoff:     p.MaxBackoff,
	}).BackoffDelay(inWindow)
}

// Factory builds one generation's command.
type Factory = ipccore.Factory

// Supervisor manages isolated worker generations within Policy.
type Supervisor struct {
	*ipccore.Supervisor
}

// Supervise returns a supervisor that starts nothing until the first Call or Submit.
func Supervise(ctx context.Context, factory Factory, policy Policy) (*Supervisor, error) {
	core, err := ipccore.Supervise(ctx, factory, ipccore.Policy{
		MaxRestarts:    policy.MaxRestarts,
		Window:         policy.Window,
		StartTimeout:   policy.StartTimeout,
		StallTimeout:   policy.StallTimeout,
		MaxInputBytes:  policy.MaxInputBytes,
		InitialBackoff: policy.InitialBackoff,
		MaxBackoff:     policy.MaxBackoff,
	}, ipccore.SupervisorConfig{
		WireFormat:         ipccore.WireBinary,
		ProtocolVersion:    protocolVersion,
		ErrPrefix:          "isolate",
		ErrBudgetExhausted: ErrBudgetExhausted,
		ControlMode:        ipccore.ControlPingPong,
		PartialPoolStall:   false,
		EnvProtocolFD:      EnvProtocolFD,
		EnvControlInFD:     EnvControlInFD,
		EnvControlOutFD:    EnvControlOutFD,
		EnvMaxInputBytes:   envMaxInputBytes,
		DefaultCloseBudget: closeBudget,
		DefaultMaxInput:    defaultMaxInlineInput,
	})
	if err != nil {
		return nil, err
	}
	return &Supervisor{Supervisor: core}, nil
}

// Call submits in and waits.
func (s *Supervisor) Call(ctx context.Context, in []byte) ([]byte, error) {
	if s == nil || s.Supervisor == nil {
		return nil, gusset.ErrNilHandle
	}
	return s.Supervisor.Call(ctx, in)
}

// Submit sends one job to the live worker generation.
func (s *Supervisor) Submit(ctx context.Context, in any) (uint64, error) {
	if s == nil || s.Supervisor == nil {
		return 0, gusset.ErrNilHandle
	}
	if ctx == nil {
		return 0, gusset.ErrNilContext
	}
	payload, err := decodeInput(in)
	if err != nil {
		return 0, err
	}
	if len(payload) > s.Policy.MaxInputBytes {
		return 0, gusset.ErrInputTooLarge
	}
	return s.Supervisor.SubmitPrepared(ctx, func() (ipccore.PreparedInput, error) {
		return ipccore.PreparedInput{Inline: payload}, nil
	})
}

func (s *Supervisor) submitVia(ctx context.Context, in any, g *generation) (uint64, error) {
	payload, err := decodeInput(in)
	if err != nil {
		return 0, err
	}
	return s.Supervisor.SubmitVia(ctx, ipccore.PreparedInput{Inline: payload}, nil, g)
}

// Wait waits for the supervisor ticket.
func (s *Supervisor) Wait(ctx context.Context, ticket uint64) ([]byte, error) {
	if s == nil || s.Supervisor == nil {
		return nil, gusset.ErrNilHandle
	}
	return s.Supervisor.Wait(ctx, ticket)
}

// Discard gives up the supervisor ticket and its child ticket.
func (s *Supervisor) Discard(ticket uint64) error {
	if s == nil || s.Supervisor == nil {
		return gusset.ErrNilHandle
	}
	return s.Supervisor.Discard(ticket)
}

// Close closes the supervisor and all live/kept generations.
func (s *Supervisor) Close() error {
	if s == nil || s.Supervisor == nil {
		return gusset.ErrNilHandle
	}
	return s.Supervisor.Close()
}

// AllocStats returns the live worker generation's Rust allocator statistics.
func (s *Supervisor) AllocStats() gusset.AllocStats {
	if s == nil || s.Supervisor == nil {
		return gusset.AllocStats{}
	}
	return s.Supervisor.AllocStats()
}
