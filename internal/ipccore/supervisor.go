package ipccore

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/bharathvbcr/gusset"
)

// SupervisorIDCeiling is the exclusive upper bound on supervisor and proc
// ticket ids (1<<63), preventing wrap onto a live id.
const SupervisorIDCeiling uint64 = 1 << 63

const (
	DefaultStartTimeout = 30 * time.Second
	DefaultStallTimeout = 30 * time.Second
)

// MemoryPolicy bounds worker memory and parked GPU drop threads observed over
// the dedicated control telemetry channel.
type MemoryPolicy struct {
	MaxCombinedBytes uint64
	MaxHostHeapBytes uint64
	MaxVRAMBytes     uint64
	MaxParkedDrops   uint64
	RecycleOnLimit   bool
}

// BreachReason returns a non-empty reason if t violates m.
func (m MemoryPolicy) BreachReason(t Telemetry) string {
	if m.MaxParkedDrops > 0 && t.WgpuDropsParked >= m.MaxParkedDrops {
		return fmt.Sprintf("parked wgpu drops %d >= limit %d", t.WgpuDropsParked, m.MaxParkedDrops)
	}
	if m.MaxHostHeapBytes > 0 && t.HostHeapLiveBytes > m.MaxHostHeapBytes {
		return fmt.Sprintf("host heap %d > limit %d", t.HostHeapLiveBytes, m.MaxHostHeapBytes)
	}
	if m.MaxVRAMBytes > 0 && t.VRAMBytes() > m.MaxVRAMBytes {
		return fmt.Sprintf("gpu vram %d > limit %d", t.VRAMBytes(), m.MaxVRAMBytes)
	}
	if m.MaxCombinedBytes > 0 && t.CombinedBytes() > m.MaxCombinedBytes {
		return fmt.Sprintf("combined memory %d > limit %d", t.CombinedBytes(), m.MaxCombinedBytes)
	}
	return ""
}

// RetireEvent describes a worker generation retirement.
type RetireEvent struct {
	Generation   uint64
	Cause        string
	PID          int
	RestartsLeft int
}

// SupervisorStats is a point-in-time snapshot of supervisor state.
type SupervisorStats struct {
	Generation       uint64
	TotalStarts      uint64
	RestartsInWindow int
	MaxRestarts      int
	CircuitOpen      bool
	LastRetireCause  string
	LastTelemetry    Telemetry
}

// Policy configures a Supervisor's restart budget, liveness bounds, backoff,
// kill timeouts, shared-memory buffer budget, and memory admission/recycling.
type Policy struct {
	MaxRestarts    int
	Window         time.Duration
	StartTimeout   time.Duration
	StallTimeout   time.Duration
	CloseTimeout   time.Duration
	MaxInputBytes  int
	InitialBackoff time.Duration
	MaxBackoff     time.Duration
	BufferBudget   int64
	Memory         MemoryPolicy
	OnTelemetry    func(Telemetry)
	OnRetire       func(RetireEvent)
}

// Factory builds one generation's command.
type Factory func() (*exec.Cmd, error)

// SupervisorConfig carries package-specific wiring (isolate vs ipc) for a
// Supervisor instance.
type SupervisorConfig struct {
	WireFormat           WireFormat
	ProtocolVersion      int
	ErrPrefix            string
	ErrBudgetExhausted   error
	ErrMemoryLimit       error
	ControlMode          ControlMode
	PartialPoolStall     bool
	EnvProtocolFD        string
	EnvControlInFD       string
	EnvControlOutFD      string
	EnvShmDir            string
	EnvMaxInputBytes     string
	EnvTelemetryInterval string
	DefaultCloseBudget   time.Duration
	DefaultMaxInput      int
	Shm                  ShmCleaner
	OwnShm               bool
}

var (
	ErrNilFactory  = errors.New("nil factory")
	ErrZeroPolicy  = errors.New("zero Policy is refused; pass DefaultPolicy or an explicit budget")
	ErrNegRestarts = errors.New("MaxRestarts must not be negative")
	//lint:ignore ST1005 Window is the Policy.Window field name; wrapped with package prefix
	ErrZeroWindow  = errors.New("Window must be positive")
	ErrNegTimeout  = errors.New("StartTimeout, StallTimeout, and CloseTimeout must not be negative")
	ErrBadMaxInput = errors.New("MaxInputBytes must be in [0, gusset.MaxBufferBytes]")
	ErrNegBackoff  = errors.New("InitialBackoff and MaxBackoff must not be negative")
)

var (
	errIsolateTicketSpace = errors.New("isolate: ticket id space exhausted; refusing to wrap onto a live id")
	errIPCTicketSpace     = errors.New("ipc: ticket id space exhausted; refusing to wrap onto a live id")
)

func errTicketSpaceFor(prefix string) error {
	if prefix == "ipc" {
		return errIPCTicketSpace
	}
	return errIsolateTicketSpace
}

// ErrTicketSpaceFor returns the package-scoped ticket-space exhaustion error.
func ErrTicketSpaceFor(prefix string) error {
	return errTicketSpaceFor(prefix)
}

type budgetError struct {
	sentinel error
	poisoned *gusset.Error
}

func (e *budgetError) Error() string   { return e.poisoned.Error() }
func (e *budgetError) Unwrap() []error { return []error{e.sentinel, e.poisoned} }

// BudgetExhausted returns an error matching both sentinel and gusset.ErrPoisoned.
func BudgetExhausted(prefix string, sentinel error, p Policy) error {
	return &budgetError{
		sentinel: sentinel,
		poisoned: &gusset.Error{
			Code: gusset.ErrPoisoned.Code,
			Msg:  fmt.Sprintf("%s: restart budget exhausted (%d restarts in %s)", prefix, p.MaxRestarts, p.Window),
		},
	}
}

// SupervisedRefusal rewrites Proc's "Close it" advice for supervised callers
// while preserving the underlying error chain.
func SupervisedRefusal(err error) error {
	if err == nil || !errors.Is(err, gusset.ErrPoisoned) {
		return err
	}
	msg, advice, found := strings.Cut(err.Error(), "; Close it and")
	if !found || advice == "" {
		return err
	}
	return &RemoteError{Msg: msg + "; the supervisor replaces a retired worker on the next call", Base: err}
}

// Generation is one supervised worker process. Exported for internal tests.
type Generation struct {
	ID             uint64
	Proc           *Proc
	Settled        chan struct{}
	Retired        bool
	ReaderFinished bool
	Refs           int
}

type SupTicket struct {
	Gen   *Generation
	Child uint64
}

type startAttempt struct {
	done    chan struct{}
	g       *Generation
	err     error
	prepaid bool
	backoff time.Duration
}

// Supervisor manages isolated worker generations within Policy.
type Supervisor struct {
	ctx     context.Context
	cancel  context.CancelFunc
	factory Factory
	Policy  Policy
	cfg     SupervisorConfig
	// Now is the restart window clock; overridable in tests before first use.
	Now func() time.Time

	Mu              sync.Mutex
	Live            *Generation
	draining        *Generation
	attempt         *startAttempt
	everAttempted   bool
	prepaid         bool
	plannedRestart  bool
	Restarts        []time.Time
	Stop            bool
	closed          bool
	closeErr        error
	done            chan struct{}
	genSeq          uint64
	totalStarts     uint64
	lastRetireCause string
	lastTelemetry   Telemetry

	Next    uint64
	Tickets map[uint64]SupTicket
	Kept    map[*Generation]struct{}
}

// Supervise validates policy and returns a lazy Supervisor.
func Supervise(ctx context.Context, factory Factory, policy Policy, cfg SupervisorConfig) (*Supervisor, error) {
	prefix := cfg.ErrPrefix
	if prefix == "" {
		prefix = "isolate"
	}
	cfg.ErrPrefix = prefix
	if ctx == nil {
		return nil, gusset.ErrNilContext
	}
	if factory == nil {
		return nil, fmt.Errorf("%s: %w", prefix, ErrNilFactory)
	}
	if policy.MaxRestarts == 0 && policy.Window == 0 && policy.StartTimeout == 0 && policy.StallTimeout == 0 &&
		policy.CloseTimeout == 0 && policy.MaxInputBytes == 0 && policy.InitialBackoff == 0 && policy.MaxBackoff == 0 {
		return nil, fmt.Errorf("%s: %w", prefix, ErrZeroPolicy)
	}
	if policy.MaxRestarts < 0 {
		return nil, fmt.Errorf("%s: %w", prefix, ErrNegRestarts)
	}
	if policy.Window <= 0 {
		return nil, fmt.Errorf("%s: %w", prefix, ErrZeroWindow)
	}
	if policy.StartTimeout < 0 || policy.StallTimeout < 0 || policy.CloseTimeout < 0 {
		return nil, fmt.Errorf("%s: %w", prefix, ErrNegTimeout)
	}
	if policy.MaxInputBytes < 0 || policy.MaxInputBytes > gusset.MaxBufferBytes {
		return nil, fmt.Errorf("%s: %w", prefix, ErrBadMaxInput)
	}
	if policy.InitialBackoff < 0 || policy.MaxBackoff < 0 {
		return nil, fmt.Errorf("%s: %w", prefix, ErrNegBackoff)
	}
	if policy.BufferBudget < 0 {
		return nil, fmt.Errorf("%s: BufferBudget must not be negative", prefix)
	}
	if policy.StartTimeout == 0 {
		policy.StartTimeout = DefaultStartTimeout
	}
	if policy.StallTimeout == 0 {
		policy.StallTimeout = DefaultStallTimeout
	}
	if policy.CloseTimeout == 0 {
		if cfg.DefaultCloseBudget > 0 {
			policy.CloseTimeout = cfg.DefaultCloseBudget
		} else {
			policy.CloseTimeout = DefaultIsolateCloseBudget
		}
	}
	if policy.MaxInputBytes == 0 {
		if cfg.DefaultMaxInput > 0 {
			policy.MaxInputBytes = cfg.DefaultMaxInput
		} else {
			policy.MaxInputBytes = DefaultMaxInlineInput
		}
	}
	ctx, cancel := context.WithCancel(ctx)
	return &Supervisor{
		ctx:     ctx,
		cancel:  cancel,
		factory: factory,
		Policy:  policy,
		cfg:     cfg,
		Now:     time.Now,
		Next:    1,
		Tickets: make(map[uint64]SupTicket),
		Kept:    make(map[*Generation]struct{}),
		done:    make(chan struct{}),
	}, nil
}

// Generation returns the id of the live worker generation, or 0 if none.
func (s *Supervisor) Generation() uint64 {
	if s == nil {
		return 0
	}
	s.Mu.Lock()
	defer s.Mu.Unlock()
	if s.Live != nil && !s.Live.Retired {
		return s.Live.ID
	}
	return 0
}

// Telemetry returns the most recent Telemetry frame from the live worker.
func (s *Supervisor) Telemetry() Telemetry {
	if s == nil {
		return Telemetry{}
	}
	s.Mu.Lock()
	g := s.Live
	last := s.lastTelemetry
	s.Mu.Unlock()
	if g != nil && g.Proc != nil {
		if t := g.Proc.Telemetry(); t.TimestampUnixNano != 0 {
			return t
		}
	}
	return last
}

// AllocStats returns the live worker generation's Rust allocator statistics.
func (s *Supervisor) AllocStats() gusset.AllocStats {
	if s == nil || s.ctx == nil {
		return gusset.AllocStats{}
	}
	s.Mu.Lock()
	g := s.Live
	s.Mu.Unlock()
	if g == nil || g.Proc == nil {
		return gusset.AllocStats{}
	}
	return g.Proc.AllocStats()
}

// Stats returns a point-in-time snapshot of supervisor state.
func (s *Supervisor) Stats() SupervisorStats {
	if s == nil {
		return SupervisorStats{}
	}
	s.Mu.Lock()
	defer s.Mu.Unlock()
	now := s.Now()
	inWin := s.inWindowLocked(now)
	var genID uint64
	t := s.lastTelemetry
	if s.Live != nil && !s.Live.Retired {
		genID = s.Live.ID
		if lt := s.Live.Proc.Telemetry(); lt.TimestampUnixNano != 0 {
			t = lt
		}
	}
	circuitOpen := s.everAttempted && !s.prepaid && !s.plannedRestart && inWin >= s.Policy.MaxRestarts && (s.Live == nil || s.Live.Retired)
	return SupervisorStats{
		Generation:       genID,
		TotalStarts:      s.totalStarts,
		RestartsInWindow: inWin,
		MaxRestarts:      s.Policy.MaxRestarts,
		CircuitOpen:      circuitOpen,
		LastRetireCause:  s.lastRetireCause,
		LastTelemetry:    t,
	}
}

// Recycle proactively retires the live worker generation without charging the
// crash restart budget.
func (s *Supervisor) Recycle(cause string) error {
	if s == nil || s.ctx == nil {
		return gusset.ErrNilHandle
	}
	if cause == "" {
		cause = "proactive recycle"
	}
	s.Mu.Lock()
	if s.closed {
		s.Mu.Unlock()
		return gusset.ErrClosed
	}
	g := s.Live
	s.Mu.Unlock()
	if g == nil {
		return nil
	}
	g.Proc.TriggerRetire(cause, true)
	<-g.Settled
	return nil
}

// Call submits inline bytes and waits for the response bytes.
func (s *Supervisor) Call(ctx context.Context, in []byte) ([]byte, error) {
	if s == nil || s.ctx == nil {
		return nil, gusset.ErrNilHandle
	}
	id, err := s.SubmitPrepared(ctx, func() (PreparedInput, error) {
		if len(in) > s.Policy.MaxInputBytes {
			return PreparedInput{}, gusset.ErrInputTooLarge
		}
		return PreparedInput{Inline: in}, nil
	})
	if err != nil {
		return nil, err
	}
	return s.Wait(ctx, id)
}

// SubmitPrepared ensures a live generation (honouring MemoryPolicy), prepares
// the input, submits to the worker with single-retry on unsent poison, and
// mints a supervisor ticket.
func (s *Supervisor) SubmitPrepared(ctx context.Context, prepare func() (PreparedInput, error)) (uint64, error) {
	if s == nil || s.ctx == nil {
		return 0, gusset.ErrNilHandle
	}
	if ctx == nil {
		return 0, gusset.ErrNilContext
	}
	prep, err := prepare()
	if err != nil {
		return 0, err
	}
	releasePrep := func() {
		if prep.Unpin != nil {
			prep.Unpin()
			prep.Unpin = nil
		}
		if prep.FreeTemp != nil {
			prep.FreeTemp()
			prep.FreeTemp = nil
		}
	}

	g, err := s.ensure(ctx)
	if err != nil {
		releasePrep()
		return 0, err
	}
	if reason := s.Policy.Memory.BreachReason(g.Proc.Telemetry()); reason != "" {
		if s.Policy.Memory.RecycleOnLimit {
			g.Proc.TriggerRetire("memory limit: "+reason, true)
			select {
			case <-g.Settled:
			case <-ctx.Done():
				releasePrep()
				return 0, ctx.Err()
			}
			g, err = s.ensure(ctx)
			if err != nil {
				releasePrep()
				return 0, err
			}
		} else {
			releasePrep()
			return 0, fmt.Errorf("%w: %s", s.cfg.ErrMemoryLimit, reason)
		}
	}
	return s.submitVia(ctx, prep, prepare, g)
}

func (s *Supervisor) SubmitVia(ctx context.Context, prep PreparedInput, prepare func() (PreparedInput, error), g *Generation) (uint64, error) {
	return s.submitVia(ctx, prep, prepare, g)
}

func (s *Supervisor) submitVia(ctx context.Context, prep PreparedInput, prepare func() (PreparedInput, error), g *Generation) (uint64, error) {
	child, unsent, err := g.Proc.SubmitPrepared(ctx, prep)
	if err != nil && unsent && errors.Is(err, gusset.ErrPoisoned) && ctx.Err() == nil {
		var gerr error
		if g, gerr = s.ensure(ctx); gerr != nil {
			return 0, SupervisedRefusal(gerr)
		}
		prep2 := prep
		if prepare != nil {
			var perr error
			prep2, perr = prepare()
			if perr != nil {
				return 0, perr
			}
		}
		child, _, err = g.Proc.SubmitPrepared(ctx, prep2)
	}
	if err != nil {
		return 0, SupervisedRefusal(err)
	}
	s.Mu.Lock()
	if s.closed {
		s.Mu.Unlock()
		_ = g.Proc.Discard(child)
		return 0, gusset.ErrClosed
	}
	id, err := s.mintLocked()
	if err != nil {
		s.Mu.Unlock()
		_ = g.Proc.Discard(child)
		return 0, err
	}
	s.Tickets[id] = SupTicket{Gen: g, Child: child}
	g.Refs++
	s.Mu.Unlock()
	return id, nil
}

// WaitRaw waits for a supervisor ticket and returns its raw Result.
func (s *Supervisor) WaitRaw(ctx context.Context, ticket uint64) (Result, error) {
	if s == nil || s.ctx == nil {
		return Result{}, gusset.ErrNilHandle
	}
	if ctx == nil {
		return Result{}, gusset.ErrNilContext
	}
	s.Mu.Lock()
	if s.closed {
		s.Mu.Unlock()
		return Result{}, gusset.ErrClosed
	}
	ref, ok := s.Tickets[ticket]
	s.Mu.Unlock()
	if !ok {
		return Result{}, gusset.ErrUnknownTicket
	}
	res, err := ref.Gen.Proc.WaitRaw(ctx, ref.Child)
	if LocalBusy(err) {
		return res, err
	}
	s.forget(ticket)
	if err != nil {
		return Result{}, SupervisedRefusal(err)
	}
	res.Err = SupervisedRefusal(res.Err)
	return res, nil
}

// Wait waits for a supervisor ticket and returns its inline response bytes.
func (s *Supervisor) Wait(ctx context.Context, ticket uint64) ([]byte, error) {
	res, err := s.WaitRaw(ctx, ticket)
	if err != nil {
		return nil, err
	}
	return res.Out, res.Err
}

// Discard gives up a supervisor ticket and its child ticket.
func (s *Supervisor) Discard(ticket uint64) error {
	if s == nil || s.ctx == nil {
		return gusset.ErrNilHandle
	}
	s.Mu.Lock()
	if s.closed {
		s.Mu.Unlock()
		return gusset.ErrClosed
	}
	ref, ok := s.Tickets[ticket]
	s.Mu.Unlock()
	if !ok {
		return gusset.ErrUnknownTicket
	}
	err := ref.Gen.Proc.Discard(ref.Child)
	if LocalBusy(err) {
		return err
	}
	s.forget(ticket)
	return err
}

// Close latches do-not-restart, cancels any in-progress Start, closes all
// live and kept generations, and closes the shared-memory pool if owned.
func (s *Supervisor) Close() error {
	if s == nil || s.ctx == nil {
		return gusset.ErrNilHandle
	}
	s.Mu.Lock()
	if s.closed {
		done := s.done
		s.Mu.Unlock()
		<-done
		return s.closeErr
	}
	s.closed = true
	s.Stop = true
	att := s.attempt
	s.Mu.Unlock()

	s.cancel()
	if att != nil {
		<-att.done
	}

	s.Mu.Lock()
	gens := s.snapshotLocked()
	s.Live = nil
	s.draining = nil
	s.Kept = nil
	s.Tickets = nil
	s.Mu.Unlock()

	var err error
	seen := map[*Proc]struct{}{}
	for _, g := range gens {
		if g == nil || g.Proc == nil {
			continue
		}
		if _, ok := seen[g.Proc]; ok {
			continue
		}
		seen[g.Proc] = struct{}{}
		if cerr := g.Proc.CloseWithTimeout(s.Policy.CloseTimeout); cerr != nil && err == nil {
			err = cerr
		}
	}
	if s.cfg.OwnShm && s.cfg.Shm != nil {
		s.cfg.Shm.Close()
	}

	s.Mu.Lock()
	s.closeErr = err
	close(s.done)
	s.Mu.Unlock()
	return err
}

func (s *Supervisor) snapshotLocked() []*Generation {
	seen := map[*Generation]struct{}{}
	out := make([]*Generation, 0, len(s.Kept)+2)
	add := func(g *Generation) {
		if g == nil {
			return
		}
		if _, ok := seen[g]; ok {
			return
		}
		seen[g] = struct{}{}
		out = append(out, g)
	}
	add(s.Live)
	add(s.draining)
	for g := range s.Kept {
		add(g)
	}
	return out
}

func (s *Supervisor) Ensure(ctx context.Context) (*Generation, error) {
	return s.ensure(ctx)
}

func (s *Supervisor) ensure(ctx context.Context) (*Generation, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	for {
		s.Mu.Lock()
		if s.closed || s.Stop {
			s.Mu.Unlock()
			return nil, gusset.ErrClosed
		}
		if err := s.ctx.Err(); err != nil {
			s.Mu.Unlock()
			return nil, err
		}
		if g := s.Live; g != nil && !g.Retired && g.Proc.Usable() {
			s.Mu.Unlock()
			return g, nil
		}
		if att := s.attempt; att != nil {
			s.Mu.Unlock()
			return s.waitAttempt(ctx, att)
		}
		if g := s.Live; g != nil && !g.Retired {
			settled := g.Settled
			s.Mu.Unlock()
			select {
			case <-settled:
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		if d := s.draining; d != nil {
			settled := d.Settled
			s.Mu.Unlock()
			select {
			case <-settled:
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		now := s.Now()
		inWindow := s.inWindowLocked(now)
		if s.everAttempted && !s.prepaid && !s.plannedRestart && inWindow >= s.Policy.MaxRestarts {
			err := BudgetExhausted(s.cfg.ErrPrefix, s.cfg.ErrBudgetExhausted, s.Policy)
			s.Mu.Unlock()
			return nil, err
		}
		att := s.beginAttemptLocked(inWindow)
		s.Mu.Unlock()
		go s.finishAttempt(att)
		return s.waitAttempt(ctx, att)
	}
}

func (s *Supervisor) waitAttempt(ctx context.Context, att *startAttempt) (*Generation, error) {
	select {
	case <-att.done:
		if att.err != nil {
			return nil, att.err
		}
		if att.g == nil {
			return nil, fmt.Errorf("%s: start produced no worker", s.cfg.ErrPrefix)
		}
		return att.g, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (p Policy) BackoffDelay(inWindow int) time.Duration {
	return p.backoffDelay(inWindow)
}

func (p Policy) backoffDelay(inWindow int) time.Duration {
	if p.InitialBackoff <= 0 || inWindow <= 0 {
		return 0
	}
	capDelay := p.MaxBackoff
	if capDelay == 0 {
		capDelay = p.InitialBackoff
	}
	delay := p.InitialBackoff
	if delay >= capDelay {
		return capDelay
	}
	for step := 1; step < inWindow; step++ {
		if delay > math.MaxInt64/2 {
			return capDelay
		}
		delay *= 2
		if delay >= capDelay {
			return capDelay
		}
	}
	return delay
}

func (s *Supervisor) beginAttemptLocked(inWindow int) *startAttempt {
	var delay time.Duration
	if s.everAttempted && !s.plannedRestart && s.Policy.InitialBackoff > 0 {
		delay = s.Policy.backoffDelay(inWindow)
	}
	att := &startAttempt{
		done:    make(chan struct{}),
		prepaid: s.prepaid,
		backoff: delay,
	}
	s.prepaid = false
	s.plannedRestart = false
	s.attempt = att
	s.everAttempted = true
	return att
}

func (s *Supervisor) callFactory() (cmd *exec.Cmd, err error) {
	defer func() {
		if r := recover(); r != nil {
			cmd = nil
			err = fmt.Errorf("%s: factory panicked: %v", s.cfg.ErrPrefix, r)
		}
	}()
	return s.factory()
}

func (s *Supervisor) finishAttempt(att *startAttempt) {
	if s.blocked() {
		s.finishStart(att, nil, s.currentStopErr(), false)
		return
	}
	if att.backoff > 0 {
		timer := time.NewTimer(att.backoff)
		select {
		case <-timer.C:
		case <-s.ctx.Done():
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			s.finishStart(att, nil, s.currentStopErr(), false)
			return
		}
		if s.blocked() {
			s.finishStart(att, nil, s.currentStopErr(), false)
			return
		}
	}
	cmd, err := s.callFactory()
	if err == nil && cmd == nil {
		err = fmt.Errorf("%s: factory returned no command", s.cfg.ErrPrefix)
	}
	if err != nil {
		s.finishStart(att, nil, err, true)
		return
	}
	if s.blocked() {
		s.finishStart(att, nil, s.currentStopErr(), false)
		return
	}

	s.Mu.Lock()
	genID := s.genSeq + 1
	s.Mu.Unlock()

	var (
		pRef   *Proc
		pRefMu sync.Mutex
		onTel  func(Telemetry)
	)
	if s.cfg.ControlMode == ControlTelemetry {
		onTel = func(t Telemetry) {
			if t.Generation == 0 {
				t.Generation = genID
			}
			s.Mu.Lock()
			s.lastTelemetry = t
			s.Mu.Unlock()
			if s.Policy.OnTelemetry != nil {
				s.Policy.OnTelemetry(t)
			}
			if s.Policy.Memory.RecycleOnLimit {
				if reason := s.Policy.Memory.BreachReason(t); reason != "" {
					pRefMu.Lock()
					p := pRef
					pRefMu.Unlock()
					if p != nil {
						p.TriggerRetire("memory limit: "+reason, true)
					}
				}
			}
		}
	}

	notice := make(chan struct{}, 1)
	sctx, cancel := context.WithTimeout(s.ctx, s.Policy.StartTimeout)
	p, err := Start(sctx, cmd, StartConfig{
		WireFormat:           s.cfg.WireFormat,
		ProtocolVersion:      s.cfg.ProtocolVersion,
		ErrPrefix:            s.cfg.ErrPrefix,
		EnvProtocolFD:        s.cfg.EnvProtocolFD,
		EnvControlInFD:       s.cfg.EnvControlInFD,
		EnvControlOutFD:      s.cfg.EnvControlOutFD,
		EnvShmDir:            s.cfg.EnvShmDir,
		EnvMaxInputBytes:     s.cfg.EnvMaxInputBytes,
		EnvTelemetryInterval: s.cfg.EnvTelemetryInterval,
		MaxInput:             s.Policy.MaxInputBytes,
		CloseBudget:          s.Policy.CloseTimeout,
		ControlMode:          s.cfg.ControlMode,
		PartialPoolStall:     s.cfg.PartialPoolStall,
		Retire:               notice,
		Stall:                s.Policy.StallTimeout,
		Shm:                  s.cfg.Shm,
		OwnShm:               false,
		OnTelemetry:          onTel,
	})
	cancel()
	if err != nil {
		s.finishStart(att, nil, err, true)
		return
	}
	pRefMu.Lock()
	pRef = p
	pRefMu.Unlock()

	s.Mu.Lock()
	if s.Stop || s.ctx.Err() != nil {
		if s.attempt == att {
			s.attempt = nil
		}
		s.Mu.Unlock()
		_ = p.CloseWithTimeout(s.Policy.CloseTimeout)
		s.finishStart(att, nil, s.currentStopErr(), false)
		return
	}
	s.genSeq++
	s.totalStarts++
	g := &Generation{ID: s.genSeq, Proc: p, Settled: make(chan struct{})}
	s.Live = g
	s.Kept[g] = struct{}{}
	if s.attempt == att {
		s.attempt = nil
	}
	att.g = g
	s.Mu.Unlock()
	close(att.done)
	go s.watch(g)
}

func (s *Supervisor) finishStart(att *startAttempt, g *Generation, err error, spend bool) {
	s.Mu.Lock()
	if s.attempt == att {
		s.attempt = nil
	}
	if spend && !att.prepaid && err != nil && !s.Stop && s.ctx.Err() == nil {
		s.noteRestartLocked(s.Now())
	}
	if g != nil {
		att.g = g
	}
	att.err = err
	s.Mu.Unlock()
	close(att.done)
}

func (s *Supervisor) blocked() bool {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	return s.Stop || s.ctx.Err() != nil
}

func (s *Supervisor) currentStopErr() error {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	if s.closed || s.Stop {
		return gusset.ErrClosed
	}
	if err := s.ctx.Err(); err != nil {
		return err
	}
	return gusset.ErrClosed
}

func (s *Supervisor) watch(g *Generation) {
	cause, planned := awaitRetire(g.Proc)
	s.retire(g, cause, planned)
}

func awaitRetire(p *Proc) (string, bool) {
	select {
	case <-p.Retire:
		return p.RetireInfo()
	case <-p.ProcExited:
		select {
		case <-p.Retire:
			return p.RetireInfo()
		default:
			return exitCause(p), false
		}
	}
}

func exitCause(p *Proc) string {
	p.Mu.Lock()
	err := p.WaitErr
	p.Mu.Unlock()
	if err == nil {
		return "child exited"
	}
	return "child exited: " + err.Error()
}

func (s *Supervisor) retire(g *Generation, cause string, planned bool) {
	s.Mu.Lock()
	if g.Retired {
		s.Mu.Unlock()
		return
	}
	if s.Stop {
		g.Retired = true
		if s.Live == g {
			s.Live = nil
		}
		s.Mu.Unlock()
		close(g.Settled)
		return
	}
	g.Retired = true
	if s.Live == g {
		s.Live = nil
	}
	now := s.Now()
	var left int
	if planned {
		// Planned recycles (Supervisor.Recycle, MemoryPolicy.RecycleOnLimit)
		// do not consume the crash restart budget.
		inWin := s.inWindowLocked(now)
		left = max(s.Policy.MaxRestarts-inWin, 0)
		s.plannedRestart = true
	} else {
		projected := s.inWindowLocked(now) + 1
		s.noteRestartLocked(now)
		left = max(s.Policy.MaxRestarts-projected, 0)
		s.prepaid = projected <= s.Policy.MaxRestarts
	}
	pid := 0
	if g.Proc.Cmd != nil && g.Proc.Cmd.Process != nil {
		pid = g.Proc.Cmd.Process.Pid
	}
	s.draining = g
	s.lastRetireCause = cause
	s.Mu.Unlock()

	slog.Warn(s.cfg.ErrPrefix+": worker generation retired",
		"generation", g.ID,
		"cause", cause,
		"planned", planned,
		"pid", pid,
		"restarts_left", left,
	)
	if s.Policy.OnRetire != nil {
		s.Policy.OnRetire(RetireEvent{
			Generation:   g.ID,
			Cause:        cause,
			PID:          pid,
			RestartsLeft: left,
		})
	}
	defer close(g.Settled)

	g.Proc.KillTree()
	<-g.Proc.ReaderDone
	g.Proc.CloseStdin()
	g.Proc.CleanupWorkerShm()

	s.Mu.Lock()
	g.ReaderFinished = true
	if s.draining == g {
		s.draining = nil
	}
	s.maybeDropLocked(g)
	s.Mu.Unlock()
}

func (s *Supervisor) InWindowLocked(now time.Time) int {
	return s.inWindowLocked(now)
}

func (s *Supervisor) inWindowLocked(now time.Time) int {
	n := 0
	for _, ts := range s.Restarts {
		if now.Sub(ts) < s.Policy.Window {
			n++
		}
	}
	return n
}

func (s *Supervisor) noteRestartLocked(now time.Time) {
	fresh := make([]time.Time, 0, len(s.Restarts)+1)
	for _, ts := range s.Restarts {
		if now.Sub(ts) < s.Policy.Window {
			fresh = append(fresh, ts)
		}
	}
	s.Restarts = append(fresh, now)
}

func (s *Supervisor) mintLocked() (uint64, error) {
	if s.Next == 0 || s.Next >= SupervisorIDCeiling {
		return 0, errTicketSpaceFor(s.cfg.ErrPrefix)
	}
	id := s.Next
	s.Next++
	return id, nil
}

func (s *Supervisor) forget(id uint64) {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	ref, ok := s.Tickets[id]
	if !ok {
		return
	}
	delete(s.Tickets, id)
	if ref.Gen != nil && ref.Gen.Refs > 0 {
		ref.Gen.Refs--
	}
	if ref.Gen != nil {
		s.maybeDropLocked(ref.Gen)
	}
}

func (s *Supervisor) maybeDropLocked(g *Generation) {
	if g == nil || !g.Retired || !g.ReaderFinished || g.Refs > 0 {
		return
	}
	delete(s.Kept, g)
}
