package ipccore

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/bharathvbcr/gusset"
	"github.com/bharathvbcr/gusset/internal/callctx"
	"github.com/bharathvbcr/gusset/internal/traceextract"
)

// ControlMode selects how a Proc uses its dedicated control pipe(s).
type ControlMode uint8

const (
	// ControlNone disables the dedicated control pipe.
	ControlNone ControlMode = iota
	// ControlPingPong uses a bidirectional control pipe pair for heartbeats
	// and on-demand AllocStats queries (internal/isolate).
	ControlPingPong
	// ControlTelemetry uses a unidirectional worker-to-host control pipe
	// streaming periodic Telemetry JSON frames with a read-deadline watchdog (ipc).
	ControlTelemetry
)

const (
	DefaultIsolateCloseBudget = 30 * time.Second
	DefaultIPCCloseBudget     = 5 * time.Second

	waitDelay         = 500 * time.Millisecond
	ProtocolDrain     = 200 * time.Millisecond
	QueuedFrameProbe  = 50 * time.Millisecond
	CancelSendBudget  = time.Second
	StatsQueryTimeout = 200 * time.Millisecond
)

var (
	errProcClosed error = &RemoteError{Msg: "gusset: handle closed", Base: gusset.ErrClosed}
	ErrNilCommand       = errors.New("nil command")
)

// ShmCleaner is the minimal host-side shared-memory pool interface needed by
// Proc for retained-ticket cleanup, discarded result removal, and pool teardown.
type ShmCleaner interface {
	Dir() string
	CleanupWorkerFiles(prefix string, keep map[string]struct{})
	RemoveFile(name string)
	Close()
}

// PreparedInput carries an already-validated submission payload (inline bytes
// or shared-memory reference) along with optional release callbacks invoked
// once the ticket finishes, fails to send, or the Proc dies/closes.
type PreparedInput struct {
	Inline   []byte
	Shm      *ShmRef
	Unpin    func()
	FreeTemp func()
}

// Result is one raw ticket completion stored or delivered by Proc.
type Result struct {
	Out    []byte
	ShmRef *ShmRef
	Err    error
}

// TicketState tracks one in-flight or completed-uncollected ticket.
// Fields are exported for internal white-box tests.
type TicketState struct {
	Res       *Result
	Waiter    chan Result
	Abandoned bool
	Cancelled bool
	unpin     func()
	freeTemp  func()
}

func (t *TicketState) releaseInput() (unpin, freeTemp func()) {
	unpin, freeTemp = t.unpin, t.freeTemp
	t.unpin = nil
	t.freeTemp = nil
	return unpin, freeTemp
}

// StartConfig configures Start for either internal/isolate or package ipc.
type StartConfig struct {
	WireFormat           WireFormat
	ProtocolVersion      int
	ErrPrefix            string
	EnvProtocolFD        string
	EnvControlInFD       string
	EnvControlOutFD      string
	EnvShmDir            string
	EnvMaxInputBytes     string
	EnvTelemetryInterval string
	MaxInput             int
	CloseBudget          time.Duration
	ControlMode          ControlMode
	PartialPoolStall     bool
	Retire               chan struct{}
	Stall                time.Duration
	Shm                  ShmCleaner
	OwnShm               bool
	OnTelemetry          func(Telemetry)
	TraceExtractor       traceextract.Extractor
}

// Proc is the consolidated out-of-process Handle shared by package ipc and
// internal/isolate.
type Proc struct {
	Cmd       *exec.Cmd
	Transport Transport
	ctrlRd    *os.File // used only in ControlTelemetry mode
	MaxInput  int
	errPrefix string
	Sem       chan struct{}

	shm     ShmCleaner
	ownShm  bool
	wPrefix string

	Mu       sync.Mutex
	Next     uint64
	Tickets  map[uint64]*TicketState
	Closed   bool
	Poisoned bool
	Dead     error
	WaitErr  error

	Frames atomic.Uint64

	ReaderDone  chan struct{}
	ProcExited  chan struct{}
	CloseDone   chan struct{}
	closeErr    error
	closeBudget time.Duration

	// Bidirectional control-channel state (ControlPingPong).
	CtrlStop     chan struct{}
	ctrlStopOnce sync.Once
	CtrlDone     chan struct{}
	statsReq     chan chan gusset.AllocStats
	statsMu      sync.Mutex
	lastStats    gusset.AllocStats

	// Unidirectional telemetry state (ControlTelemetry).
	controlDone chan struct{}
	telemetryMu sync.RWMutex
	telemetry   Telemetry
	onTelemetry func(Telemetry)

	// Supervisor retirement signal.
	Retire        chan struct{}
	RetireSent    bool
	retireCause   string
	retirePlanned bool

	pgid int

	Stall            time.Duration
	PartialPoolStall bool
	StallArmed       bool
	StallTimer       *time.Timer

	// Test seams (used by internal/isolate white-box tests).
	KillGate       atomic.Pointer[func()]
	SendFailGate   atomic.Pointer[func()]
	TraceExtractor traceextract.Extractor
}

// Start launches cmd, performs the versioned hello handshake, and starts the
// background reaper, protocol reader, and control-channel goroutines.
func Start(ctx context.Context, cmd *exec.Cmd, cfg StartConfig) (*Proc, error) {
	prefix := cfg.ErrPrefix
	if prefix == "" {
		prefix = "isolate"
	}
	if ctx == nil {
		return nil, gusset.ErrNilContext
	}
	if cmd == nil {
		return nil, fmt.Errorf("%s: %w", prefix, ErrNilCommand)
	}
	closeBudget := cfg.CloseBudget
	if closeBudget <= 0 {
		closeBudget = DefaultIsolateCloseBudget
	}
	maxInput := cfg.MaxInput
	if maxInput <= 0 {
		maxInput = DefaultMaxInlineInput
	}

	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdin, ok := stdinPipe.(*os.File)
	if !ok {
		_ = stdinPipe.Close()
		return nil, fmt.Errorf("%s: stdin pipe is %T, want *os.File", prefix, stdinPipe)
	}
	rd, wr, err := os.Pipe()
	if err != nil {
		_ = stdin.Close()
		return nil, err
	}

	var (
		ctrlChildRd *os.File
		ctrlHostWr  *os.File
		ctrlHostRd  *os.File
		ctrlChildWr *os.File
	)
	closePipes := func() {
		for _, f := range []*os.File{ctrlChildRd, ctrlHostWr, ctrlHostRd, ctrlChildWr, rd, wr, stdin} {
			if f != nil {
				_ = f.Close()
			}
		}
	}

	switch cfg.ControlMode {
	case ControlPingPong:
		ctrlChildRd, ctrlHostWr, err = os.Pipe()
		if err != nil {
			closePipes()
			return nil, err
		}
		ctrlHostRd, ctrlChildWr, err = os.Pipe()
		if err != nil {
			closePipes()
			return nil, err
		}
	case ControlTelemetry:
		ctrlHostRd, ctrlChildWr, err = os.Pipe()
		if err != nil {
			closePipes()
			return nil, err
		}
	}

	if cmd.Env == nil {
		cmd.Env = os.Environ()
	}
	protoFD := 3 + len(cmd.ExtraFiles)
	cmd.Env = ReplaceEnv(cmd.Env, cfg.EnvProtocolFD, strconv.Itoa(protoFD))
	cmd.ExtraFiles = append(cmd.ExtraFiles, wr)

	switch cfg.ControlMode {
	case ControlPingPong:
		ctrlInFD := 3 + len(cmd.ExtraFiles)
		ctrlOutFD := ctrlInFD + 1
		cmd.Env = ReplaceEnv(cmd.Env, cfg.EnvControlInFD, strconv.Itoa(ctrlInFD))
		cmd.Env = ReplaceEnv(cmd.Env, cfg.EnvControlOutFD, strconv.Itoa(ctrlOutFD))
		cmd.ExtraFiles = append(cmd.ExtraFiles, ctrlChildRd, ctrlChildWr)
	case ControlTelemetry:
		ctrlFD := 3 + len(cmd.ExtraFiles)
		cmd.Env = ReplaceEnv(cmd.Env, cfg.EnvControlOutFD, strconv.Itoa(ctrlFD))
		cmd.ExtraFiles = append(cmd.ExtraFiles, ctrlChildWr)
		if cfg.EnvTelemetryInterval != "" && cfg.Retire != nil && cfg.Stall > 0 {
			interval := min(HeartbeatInterval(cfg.Stall), defaultTelemetryInterval)
			cmd.Env = ReplaceEnv(cmd.Env, cfg.EnvTelemetryInterval, strconv.FormatInt(interval.Nanoseconds(), 10))
		}
	}
	if cfg.EnvMaxInputBytes != "" {
		cmd.Env = ReplaceEnv(cmd.Env, cfg.EnvMaxInputBytes, strconv.Itoa(maxInput))
	}
	if cfg.Shm != nil && cfg.EnvShmDir != "" {
		cmd.Env = ReplaceEnv(cmd.Env, cfg.EnvShmDir, cfg.Shm.Dir())
	}
	if cmd.WaitDelay == 0 {
		cmd.WaitDelay = waitDelay
	}
	OwnProcessGroup(cmd)
	err = cmd.Start()
	_ = wr.Close()
	if ctrlChildRd != nil {
		_ = ctrlChildRd.Close()
	}
	if ctrlChildWr != nil {
		_ = ctrlChildWr.Close()
	}
	if err != nil {
		if ctrlHostRd != nil {
			_ = ctrlHostRd.Close()
		}
		if ctrlHostWr != nil {
			_ = ctrlHostWr.Close()
		}
		_ = rd.Close()
		_ = stdin.Close()
		return nil, err
	}

	br := bufio.NewReader(rd)
	hello := make(chan error, 1)
	var h Response
	go func() {
		if cfg.WireFormat == WireJSON {
			hello <- ReadJSONFrame(br, MaxJSONResponseFrame, &h)
		} else {
			hello <- ReadResponse(br, MaxResponseFrame, &h)
		}
	}()
	select {
	case err = <-hello:
	case <-ctx.Done():
		err = ctx.Err()
	}
	if err == nil && (h.Op != OpHello || h.Version != cfg.ProtocolVersion) {
		err = fmt.Errorf("%s: worker announced op %q version %d, want %q version %d", prefix, h.Op, h.Version, OpHello, cfg.ProtocolVersion)
	}
	if err == nil && (h.PoolSize < 1 || h.PoolSize > gusset.MaxPoolSize) {
		err = fmt.Errorf("%s: worker announced pool size %d outside [1, %d]", prefix, h.PoolSize, gusset.MaxPoolSize)
	}
	pgid := OwnedGroup(cmd)
	if err != nil {
		KillTree(cmd, pgid)
		if ctrlHostRd != nil {
			_ = ctrlHostRd.Close()
		}
		if ctrlHostWr != nil {
			_ = ctrlHostWr.Close()
		}
		_ = rd.Close()
		_ = stdin.Close()
		_ = cmd.Wait()
		return nil, fmt.Errorf("%s: worker handshake: %w", prefix, err)
	}

	wPrefix := ""
	if cmd.Process != nil {
		wPrefix = fmt.Sprintf("w-%d-", cmd.Process.Pid)
	}

	var trCtrlWr, trCtrlRd *os.File
	if cfg.ControlMode == ControlPingPong {
		trCtrlWr = ctrlHostWr
		trCtrlRd = ctrlHostRd
	}
	tr := NewPipeTransportWithFormat(stdin, rd, br, trCtrlWr, trCtrlRd, cfg.WireFormat)

	p := &Proc{
		Cmd:              cmd,
		Transport:        tr,
		MaxInput:         maxInput,
		errPrefix:        prefix,
		Sem:              make(chan struct{}, h.PoolSize),
		shm:              cfg.Shm,
		ownShm:           cfg.OwnShm,
		wPrefix:          wPrefix,
		Tickets:          make(map[uint64]*TicketState),
		ReaderDone:       make(chan struct{}),
		ProcExited:       make(chan struct{}),
		CloseDone:        make(chan struct{}),
		closeBudget:      closeBudget,
		Retire:           cfg.Retire,
		Stall:            cfg.Stall,
		PartialPoolStall: cfg.PartialPoolStall,
		pgid:             pgid,
		onTelemetry:      cfg.OnTelemetry,
		TraceExtractor:   cfg.TraceExtractor,
	}

	go p.waitProc()
	switch cfg.ControlMode {
	case ControlPingPong:
		p.CtrlStop = make(chan struct{})
		p.CtrlDone = make(chan struct{})
		p.statsReq = make(chan chan gusset.AllocStats)
		go p.controlLoop()
	case ControlTelemetry:
		p.ctrlRd = ctrlHostRd
		p.controlDone = make(chan struct{})
		go p.readControl()
	}
	go p.read()
	return p, nil
}

// Telemetry returns the most recent telemetry snapshot received over the
// dedicated control pipe.
func (p *Proc) Telemetry() Telemetry {
	if p == nil {
		return Telemetry{}
	}
	p.telemetryMu.RLock()
	defer p.telemetryMu.RUnlock()
	return p.telemetry
}

// readControl reads periodic Telemetry frames from the dedicated control pipe
// in ControlTelemetry mode. When supervised with Stall > 0, it arms a read
// deadline of Stall before each frame so a frozen (SIGSTOP) worker retires
// automatically as "unresponsive".
func (p *Proc) readControl() {
	defer close(p.controlDone)
	defer func() { _ = p.ctrlRd.Close() }()
	br := bufio.NewReader(p.ctrlRd)
	supervised := p.Retire != nil && p.Stall > 0
	for {
		if supervised {
			_ = p.ctrlRd.SetReadDeadline(time.Now().Add(p.Stall))
		}
		var t Telemetry
		if err := ReadJSONFrame(br, MaxJSONControlFrame, &t); err != nil {
			if supervised && errors.Is(err, os.ErrDeadlineExceeded) {
				p.Mu.Lock()
				if !p.Closed && p.Dead == nil && !p.Exited() {
					p.NotifyRetireLocked("unresponsive")
				}
				p.Mu.Unlock()
			}
			return
		}
		if t.Op != "" && t.Op != OpTelemetry {
			continue
		}
		p.telemetryMu.Lock()
		p.telemetry = t
		p.telemetryMu.Unlock()
		if p.onTelemetry != nil {
			p.onTelemetry(t)
		}
	}
}

func (p *Proc) stopControl() {
	if p.CtrlStop != nil {
		p.ctrlStopOnce.Do(func() { close(p.CtrlStop) })
	}
	if p.Transport != nil {
		_ = p.Transport.CloseControl()
	}
	if p.ctrlRd != nil {
		_ = p.ctrlRd.Close()
	}
}

func (p *Proc) setLastStats(st gusset.AllocStats) {
	p.statsMu.Lock()
	p.lastStats = st
	p.statsMu.Unlock()
}

func (p *Proc) getLastStats() gusset.AllocStats {
	p.statsMu.Lock()
	defer p.statsMu.Unlock()
	return p.lastStats
}

func (p *Proc) controlLoop() {
	defer close(p.CtrlDone)
	if p.Transport == nil || !p.Transport.HasControl() {
		return
	}
	loopCtx, loopCancel := context.WithCancel(context.Background())
	defer loopCancel()
	go func() {
		select {
		case <-p.CtrlStop:
			loopCancel()
		case <-loopCtx.Done():
		}
	}()

	supervised := p.Retire != nil && p.Stall > 0
	var seq uint64
	doPing := func() (CtrlPong, error) {
		seq++
		pctx := loopCtx
		if supervised {
			var cancel context.CancelFunc
			pctx, cancel = context.WithTimeout(loopCtx, p.Stall)
			defer cancel()
		}
		pong, err := p.Transport.Ping(pctx, seq)
		if err == nil {
			p.setLastStats(gusset.AllocStats{
				LiveBytes:          pong.LiveBytes,
				PeakBytes:          pong.PeakBytes,
				AllocCount:         pong.AllocCount,
				DeviceLiveBytes:    pong.DeviceLiveBytes,
				UnifiedDeviceBytes: pong.UnifiedDeviceBytes,
			})
		}
		return pong, err
	}

	var tickC <-chan time.Time
	if supervised {
		ticker := time.NewTicker(HeartbeatInterval(p.Stall))
		defer ticker.Stop()
		tickC = ticker.C
	}

	for {
		var reply chan gusset.AllocStats
		select {
		case <-p.CtrlStop:
			return
		case reply = <-p.statsReq:
		case <-tickC:
		}
		pong, err := doPing()
		if loopCtx.Err() != nil {
			return
		}
		if reply != nil {
			reply <- p.getLastStats()
		}
		if supervised && (err != nil || pong.OldestCancelledNS >= uint64(p.Stall)) {
			p.Mu.Lock()
			if !p.Closed && p.Dead == nil && !p.Exited() {
				p.NotifyRetireLocked("unresponsive")
			}
			p.Mu.Unlock()
			return
		}
	}
}

// HeartbeatInterval is a quarter of the stall bound, between 15 ms and 1 s and
// never longer than the bound itself.
func HeartbeatInterval(stall time.Duration) time.Duration {
	return min(max(stall/4, 15*time.Millisecond), time.Second, stall)
}

// AllocStats returns the worker process's Rust allocator statistics queried
// over the bidirectional control channel.
func (p *Proc) AllocStats() gusset.AllocStats {
	if p == nil {
		return gusset.AllocStats{}
	}
	p.Mu.Lock()
	inactive := p.Closed || p.Dead != nil || p.Exited()
	p.Mu.Unlock()
	if inactive {
		return gusset.AllocStats{}
	}
	if p.Transport == nil || !p.Transport.HasControl() || p.statsReq == nil || p.CtrlDone == nil {
		return p.getLastStats()
	}
	timer := time.NewTimer(StatsQueryTimeout)
	defer timer.Stop()
	reply := make(chan gusset.AllocStats, 1)
	select {
	case p.statsReq <- reply:
	case <-p.CtrlDone:
		return gusset.AllocStats{}
	case <-timer.C:
		return p.getLastStats()
	}
	select {
	case st := <-reply:
		return st
	case <-p.CtrlDone:
		return gusset.AllocStats{}
	case <-timer.C:
		return p.getLastStats()
	}
}

func (p *Proc) WaitProc() { p.waitProc() }

func (p *Proc) waitProc() {
	err := p.Cmd.Wait()
	p.Mu.Lock()
	p.WaitErr = err
	p.Mu.Unlock()
	close(p.ProcExited)

	seen := p.Frames.Load()
	timer := time.NewTimer(ProtocolDrain)
	defer timer.Stop()
	for {
		select {
		case <-p.ReaderDone:
			p.CleanupWorkerShm()
			return
		case <-timer.C:
		}
		if n := p.Frames.Load(); n != seen {
			seen = n
			timer.Reset(ProtocolDrain)
			continue
		}
		_ = p.Transport.UnblockRecv()
		<-p.ReaderDone
		p.CleanupWorkerShm()
		return
	}
}

// CleanupWorkerShm removes leftover worker-created shm files while preserving
// any files still referenced by uncollected completed tickets.
func (p *Proc) CleanupWorkerShm() {
	if p == nil || p.shm == nil || p.wPrefix == "" {
		return
	}
	var keep map[string]struct{}
	p.Mu.Lock()
	if !p.Closed {
		for _, t := range p.Tickets {
			if t.Res != nil && t.Res.ShmRef != nil && !t.Abandoned {
				if keep == nil {
					keep = make(map[string]struct{})
				}
				keep[t.Res.ShmRef.File] = struct{}{}
			}
		}
	}
	p.Mu.Unlock()
	p.shm.CleanupWorkerFiles(p.wPrefix, keep)
}

func (p *Proc) ReadLoop() { p.read() }

func (p *Proc) read() {
	var cause error
	var resp Response
	for {
		err := p.Transport.Recv(&resp)
		if err != nil {
			cause = err
			p.killIfAlive()
			break
		}
		if !p.deliver(resp) {
			cause = fmt.Errorf("%s: worker answered unknown id %d", p.errPrefix, resp.ID)
			p.killIfAlive()
			break
		}
		p.Frames.Add(1)
	}
	p.stopControl()
	_ = p.Transport.Close()
	if p.CtrlDone != nil {
		<-p.CtrlDone
	}
	if p.controlDone != nil {
		<-p.controlDone
	}
	<-p.ProcExited

	var cleanupFns []func()
	var dropShms []string
	p.Mu.Lock()
	p.StopStallLocked()
	waitErr := p.WaitErr
	if !p.Closed {
		p.Dead = WorkerExitError(cause, waitErr)
	}
	for id, t := range p.Tickets {
		if unpin, freeTemp := t.releaseInput(); unpin != nil || freeTemp != nil {
			if unpin != nil {
				cleanupFns = append(cleanupFns, unpin)
			}
			if freeTemp != nil {
				cleanupFns = append(cleanupFns, freeTemp)
			}
		}
		if t.Waiter != nil {
			err := p.Dead
			if err == nil {
				err = errProcClosed
			}
			t.Waiter <- Result{Err: err}
		}
		if t.Res != nil && !t.Abandoned && !p.Closed {
			continue
		}
		if t.Res != nil && t.Res.ShmRef != nil {
			dropShms = append(dropShms, t.Res.ShmRef.File)
		}
		delete(p.Tickets, id)
	}
	p.Mu.Unlock()
	for _, fn := range cleanupFns {
		fn()
	}
	if p.shm != nil {
		for _, f := range dropShms {
			p.shm.RemoveFile(f)
		}
	}
	close(p.ReaderDone)
}

func (p *Proc) Exited() bool {
	if p.ProcExited == nil {
		return false
	}
	select {
	case <-p.ProcExited:
		return true
	default:
		return false
	}
}

func (p *Proc) killIfAlive() {
	if gate := p.KillGate.Load(); gate != nil {
		(*gate)()
	}
	if !p.Exited() {
		p.KillTree()
	}
}

// OwnProcessGroup places cmd in its own process group (Setpgid).
func OwnProcessGroup(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	if cmd.SysProcAttr.Setsid || cmd.SysProcAttr.Pgid != 0 {
		return
	}
	cmd.SysProcAttr.Setpgid = true
}

// OwnedGroup returns cmd's process group id when safe to signal, or 0.
func OwnedGroup(cmd *exec.Cmd) int {
	if cmd.Process == nil || cmd.SysProcAttr == nil {
		return 0
	}
	if !cmd.SysProcAttr.Setsid && !(cmd.SysProcAttr.Setpgid && cmd.SysProcAttr.Pgid == 0) {
		return 0
	}
	pid := cmd.Process.Pid
	if pid <= 1 || pid == syscall.Getpgrp() {
		return 0
	}
	return pid
}

// KillTree sends SIGKILL to the worker process group (when owned) and leader.
func KillTree(cmd *exec.Cmd, pgid int) {
	if pgid > 1 && pgid != syscall.Getpgrp() {
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
	}
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}

func (p *Proc) KillTree() {
	KillTree(p.Cmd, p.pgid)
}

// WorkerExitError constructs the poisoned error reported on worker death.
func WorkerExitError(cause, waitErr error) error {
	state := "exited"
	if waitErr != nil {
		state = waitErr.Error()
	}
	msg := "worker process " + state
	if cause != nil && !errors.Is(cause, io.EOF) {
		msg += " (" + cause.Error() + ")"
	}
	return &gusset.Error{
		Code: gusset.ErrPoisoned.Code,
		Msg:  msg + "; Close it and start a new worker",
	}
}

func (p *Proc) deliver(resp Response) bool {
	var (
		unpin    func()
		freeTemp func()
		dropShm  string
	)
	p.Mu.Lock()
	t, ok := p.Tickets[resp.ID]
	if !ok || t.Res != nil {
		p.Mu.Unlock()
		return false
	}
	<-p.Sem
	unpin, freeTemp = t.releaseInput()
	res := Result{Out: resp.Out, ShmRef: resp.Shm}
	if resp.Err != nil {
		res.Err = resp.Err.Decode()
		if errors.Is(res.Err, gusset.ErrPanic) || errors.Is(res.Err, gusset.ErrPoisoned) {
			p.Poisoned = true
			p.NotifyRetireLocked("engine poison")
		}
	}
	switch {
	case t.Abandoned:
		if res.ShmRef != nil {
			dropShm = res.ShmRef.File
		}
		delete(p.Tickets, resp.ID)
	case t.Waiter != nil:
		t.Waiter <- res
		delete(p.Tickets, resp.ID)
	default:
		t.Res = &res
	}
	p.Mu.Unlock()
	if unpin != nil {
		unpin()
	}
	if freeTemp != nil {
		freeTemp()
	}
	if dropShm != "" && p.shm != nil {
		p.shm.RemoveFile(dropShm)
	}
	return true
}

func (p *Proc) inputLimit() int {
	if p.MaxInput > 0 {
		return p.MaxInput
	}
	return DefaultMaxInlineInput
}

// Call submits inline bytes in and waits for the result bytes.
func (p *Proc) Call(ctx context.Context, in []byte) ([]byte, error) {
	if p == nil || p.Sem == nil {
		return nil, gusset.ErrNilHandle
	}
	if ctx == nil {
		return nil, gusset.ErrNilContext
	}
	ticket, _, err := p.SubmitPrepared(ctx, PreparedInput{Inline: in})
	if err != nil {
		return nil, err
	}
	return p.Wait(ctx, ticket)
}

// SubmitPrepared sends a pre-validated PreparedInput and returns
// (ticket, unsent, err). unsent is true iff nothing was written to the worker.
func (p *Proc) SubmitPrepared(ctx context.Context, in PreparedInput) (id uint64, unsent bool, err error) {
	release := func() {
		if in.Unpin != nil {
			in.Unpin()
			in.Unpin = nil
		}
		if in.FreeTemp != nil {
			in.FreeTemp()
			in.FreeTemp = nil
		}
	}
	if p == nil || p.Sem == nil {
		release()
		return 0, true, gusset.ErrNilHandle
	}
	if ctx == nil {
		release()
		return 0, true, gusset.ErrNilContext
	}
	if err := p.Refusal(); err != nil {
		release()
		return 0, true, err
	}
	if len(in.Inline) > p.inputLimit() {
		release()
		return 0, true, gusset.ErrInputTooLarge
	}
	req := Request{Op: OpSubmit, In: in.Inline, Shm: in.Shm}
	if err := ReadContext(ctx, &req, p.TraceExtractor); err != nil {
		release()
		return 0, true, err
	}

	select {
	case p.Sem <- struct{}{}:
	case <-ctx.Done():
		release()
		return 0, true, ctx.Err()
	case <-p.ReaderDone:
		release()
		return 0, true, p.Refusal()
	}
	req.TimeoutNS = callctx.RelativeTimeoutNS(ctx)

	p.Mu.Lock()
	if err := p.refusalLocked(); err != nil {
		p.Mu.Unlock()
		<-p.Sem
		release()
		return 0, true, err
	}
	if p.Next >= SupervisorIDCeiling-1 {
		p.Mu.Unlock()
		<-p.Sem
		release()
		return 0, true, errTicketSpaceFor(p.errPrefix)
	}
	p.Next++
	req.ID = p.Next
	p.Tickets[req.ID] = &TicketState{unpin: in.Unpin, freeTemp: in.FreeTemp}
	p.Mu.Unlock()

	if err := p.send(ctx, &req); err != nil {
		var unpin, freeTemp func()
		p.Mu.Lock()
		if t, ok := p.Tickets[req.ID]; ok && t.Res == nil {
			unpin, freeTemp = t.releaseInput()
			if t.Waiter != nil {
				t.Waiter <- Result{Err: err}
				t.Waiter = nil
			}
			delete(p.Tickets, req.ID)
			<-p.Sem
		}
		p.Mu.Unlock()
		if unpin != nil {
			unpin()
		}
		if freeTemp != nil {
			freeTemp()
		}
		if gate := p.SendFailGate.Load(); gate != nil {
			(*gate)()
		}
		if cerr := ctx.Err(); cerr != nil {
			return 0, false, cerr
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return 0, false, err
		}
		select {
		case <-p.ReaderDone:
		case <-ctx.Done():
			return 0, false, ctx.Err()
		}
		if refusal := p.Refusal(); refusal != nil {
			return 0, false, refusal
		}
		return 0, false, err
	}
	return req.ID, false, nil
}

func (p *Proc) SendFrame(ctx context.Context, req *Request) error {
	return p.send(ctx, req)
}

func (p *Proc) send(ctx context.Context, req *Request) error {
	if ctx == nil {
		ctx = context.Background()
	}
	err := p.Transport.Send(ctx, req)
	if err != nil && (errors.Is(err, os.ErrDeadlineExceeded) || (ctx.Err() != nil && !errors.Is(err, ctx.Err()))) {
		p.poisonStream()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return context.DeadlineExceeded
	}
	return err
}

func (p *Proc) poisonStream() {
	p.Mu.Lock()
	if !p.Closed {
		p.Poisoned = true
	}
	p.NotifyRetireLocked("cut frame")
	p.Mu.Unlock()
	p.CloseStdin()
}

// NotifyRetireLocked signals a fault retirement once under p.Mu.
func (p *Proc) NotifyRetireLocked(cause string) {
	p.notifyRetireKindLocked(cause, false)
}

func (p *Proc) notifyRetireKindLocked(cause string, planned bool) {
	p.StopStallLocked()
	if p.Retire == nil || p.RetireSent {
		return
	}
	p.RetireSent = true
	p.retirePlanned = planned
	if cause != "" {
		p.retireCause = cause
	}
	select {
	case p.Retire <- struct{}{}:
	default:
	}
}

// TriggerRetire signals the supervisor to retire this Proc. When planned is
// true (proactive Recycle or MemoryPolicy.RecycleOnLimit), the supervisor does
// not charge the crash restart budget.
func (p *Proc) TriggerRetire(cause string, planned bool) {
	p.Mu.Lock()
	p.notifyRetireKindLocked(cause, planned)
	p.Mu.Unlock()
}

// StopStallLocked stops and clears any armed stall timer under p.Mu.
func (p *Proc) StopStallLocked() {
	if p.StallTimer != nil {
		p.StallTimer.Stop()
		p.StallTimer = nil
	}
	p.StallArmed = false
}

// JudgeStallLocked arms the stall timer when stalled under p.Mu.
func (p *Proc) JudgeStallLocked() {
	if p.Retire == nil || p.Stall <= 0 || p.StallArmed || p.RetireSent || !p.StalledLocked() {
		return
	}
	p.armStallLocked()
}

func (p *Proc) armStallLocked() {
	p.StopStallLocked()
	p.StallArmed = true
	seen := p.Frames.Load()
	var timer *time.Timer
	timer = time.AfterFunc(p.Stall, func() {
		p.Mu.Lock()
		defer p.Mu.Unlock()
		if p.StallTimer != timer {
			return
		}
		p.StallTimer = nil
		p.StallArmed = false
		if p.Closed || p.Dead != nil || p.RetireSent || !p.StalledLocked() {
			return
		}
		if p.Frames.Load() != seen {
			p.armStallLocked()
			return
		}
		p.NotifyRetireLocked("unresponsive")
	})
	p.StallTimer = timer
}

// StalledLocked reports whether cancelled uncollected tickets satisfy the
// stall condition (>= 1 when PartialPoolStall is enabled, else >= cap(Sem)).
func (p *Proc) StalledLocked() bool {
	n := 0
	for _, t := range p.Tickets {
		if t.Cancelled && t.Res == nil {
			n++
		}
	}
	if p.PartialPoolStall {
		return n >= 1
	}
	return n >= cap(p.Sem)
}

func (p *Proc) RetireReason() string {
	cause, _ := p.RetireInfo()
	return cause
}

func (p *Proc) RetireInfo() (string, bool) {
	p.Mu.Lock()
	defer p.Mu.Unlock()
	if p.retireCause != "" {
		return p.retireCause, p.retirePlanned
	}
	return "poison", p.retirePlanned
}

func (p *Proc) CloseStdin() {
	if p == nil || p.Transport == nil {
		return
	}
	_ = p.Transport.CloseSend()
}

func (p *Proc) Usable() bool {
	p.Mu.Lock()
	defer p.Mu.Unlock()
	return !p.Closed && !p.Poisoned && p.Dead == nil && !p.Exited() && !p.RetireSent
}

func (p *Proc) Refusal() error {
	p.Mu.Lock()
	defer p.Mu.Unlock()
	return p.refusalLocked()
}

func (p *Proc) RefusalLocked() error {
	return p.refusalLocked()
}

func (p *Proc) refusalLocked() error {
	switch {
	case p.Closed:
		return gusset.ErrClosed
	case p.Dead != nil:
		return p.Dead
	case p.Exited():
		return WorkerExitError(nil, p.WaitErr)
	case p.Poisoned:
		return &gusset.Error{
			Code: gusset.ErrPoisoned.Code,
			Msg:  "handle is poisoned: a job panicked; Close it and open a new handle",
		}
	}
	return nil
}

// WaitRaw waits for ticket and returns its raw Result (inline bytes, ShmRef,
// or worker error).
func (p *Proc) WaitRaw(ctx context.Context, ticket uint64) (Result, error) {
	if p == nil || p.Sem == nil {
		return Result{}, gusset.ErrNilHandle
	}
	if ctx == nil {
		return Result{}, gusset.ErrNilContext
	}
	p.Mu.Lock()
	t, ok := p.Tickets[ticket]
	switch {
	case p.Closed:
		p.Mu.Unlock()
		return Result{}, gusset.ErrClosed
	case !ok && p.Dead != nil:
		p.Mu.Unlock()
		return Result{}, p.Dead
	case !ok || t.Abandoned:
		p.Mu.Unlock()
		return Result{}, gusset.ErrUnknownTicket
	case t.Waiter != nil:
		p.Mu.Unlock()
		return Result{}, gusset.ErrTicketBusy
	case t.Res != nil:
		res := *t.Res
		delete(p.Tickets, ticket)
		p.Mu.Unlock()
		return res, nil
	}
	ch := make(chan Result, 1)
	t.Waiter = ch
	p.Mu.Unlock()

	select {
	case r := <-ch:
		return r, nil
	case <-ctx.Done():
	}
	p.Mu.Lock()
	select {
	case r := <-ch:
		p.Mu.Unlock()
		return r, nil
	default:
	}
	t.Waiter = nil
	t.Abandoned = true
	t.Cancelled = true
	p.JudgeStallLocked()
	p.Mu.Unlock()

	go p.sendCancel(ticket)
	return Result{}, ctx.Err()
}

func (p *Proc) sendCancel(ticket uint64) {
	for {
		p.Mu.Lock()
		_, running := p.Tickets[ticket]
		done := !running || p.Closed || p.Poisoned || p.Dead != nil
		p.Mu.Unlock()
		if done {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), CancelSendBudget)
		err := p.send(ctx, &Request{Op: OpCancel, ID: ticket})
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) {
			return
		}
	}
}

// Wait waits for ticket and returns its inline response bytes.
func (p *Proc) Wait(ctx context.Context, ticket uint64) ([]byte, error) {
	r, err := p.WaitRaw(ctx, ticket)
	if err != nil {
		return nil, err
	}
	return r.Out, r.Err
}

// Discard gives up ticket's result without cancelling the work.
func (p *Proc) Discard(ticket uint64) error {
	if p == nil || p.Sem == nil {
		return gusset.ErrNilHandle
	}
	var dropShm string
	p.Mu.Lock()
	if p.Closed {
		p.Mu.Unlock()
		return gusset.ErrClosed
	}
	t, ok := p.Tickets[ticket]
	switch {
	case !ok || t.Abandoned:
		p.Mu.Unlock()
		return gusset.ErrUnknownTicket
	case t.Waiter != nil:
		p.Mu.Unlock()
		return gusset.ErrTicketBusy
	case t.Res != nil:
		if t.Res.ShmRef != nil {
			dropShm = t.Res.ShmRef.File
		}
		delete(p.Tickets, ticket)
	default:
		t.Abandoned = true
	}
	p.Mu.Unlock()
	if dropShm != "" && p.shm != nil {
		p.shm.RemoveFile(dropShm)
	}
	return nil
}

// Close ends the worker using the configured CloseBudget.
func (p *Proc) Close() error {
	if p == nil || p.Sem == nil {
		return gusset.ErrNilHandle
	}
	return p.CloseWithTimeout(p.closeBudget)
}

// CloseWithTimeout ends the worker, SIGKILLing its process group if it does
// not exit within budget.
func (p *Proc) CloseWithTimeout(budget time.Duration) error {
	if p == nil || p.Sem == nil {
		return gusset.ErrNilHandle
	}
	if budget <= 0 {
		budget = DefaultIsolateCloseBudget
	}
	var cleanupFns []func()
	var dropShms []string
	p.Mu.Lock()
	if p.Closed {
		p.Mu.Unlock()
		<-p.CloseDone
		return p.closeErr
	}
	p.Closed = true
	p.StopStallLocked()
	for id, t := range p.Tickets {
		if unpin, freeTemp := t.releaseInput(); unpin != nil || freeTemp != nil {
			if unpin != nil {
				cleanupFns = append(cleanupFns, unpin)
			}
			if freeTemp != nil {
				cleanupFns = append(cleanupFns, freeTemp)
			}
		}
		if t.Res != nil {
			if t.Res.ShmRef != nil {
				dropShms = append(dropShms, t.Res.ShmRef.File)
			}
			delete(p.Tickets, id)
			continue
		}
		if t.Waiter != nil {
			t.Waiter <- Result{Err: errProcClosed}
			t.Waiter = nil
		}
		t.Abandoned = true
	}
	p.Mu.Unlock()
	for _, fn := range cleanupFns {
		fn()
	}
	if p.shm != nil {
		for _, f := range dropShms {
			p.shm.RemoveFile(f)
		}
	}
	defer close(p.CloseDone)

	timer := time.NewTimer(budget)
	defer timer.Stop()
	p.stopControl()
	p.CloseStdin()
	select {
	case <-p.ReaderDone:
	case <-timer.C:
		p.KillTree()
		if p.Transport != nil {
			_ = p.Transport.Close()
		}
		<-p.ReaderDone
		prefix := p.errPrefix
		if prefix == "" {
			prefix = "isolate"
		}
		p.closeErr = fmt.Errorf("%s: worker did not exit within %v of Close and was killed", prefix, budget)
	}
	if p.controlDone != nil {
		<-p.controlDone
	}
	if p.ownShm && p.shm != nil {
		p.shm.Close()
	} else {
		p.CleanupWorkerShm()
	}
	return p.closeErr
}

// ReadContext populates req.Trace, req.TraceFlags, and req.Opcode from ctx.
func ReadContext(ctx context.Context, req *Request, extractor traceextract.Extractor) error {
	tid, sid, traceFlags, ok, err := traceextract.Extract(ctx, extractor, gusset.SpanContextKey)
	if err != nil {
		return err
	}
	if ok {
		var trace [24]byte
		copy(trace[:16], tid[:])
		copy(trace[16:], sid[:])
		req.Trace = &trace
		req.TraceFlags = traceFlags
	}
	if v := ctx.Value(gusset.OpcodeContextKey); v != nil {
		op, err := callctx.ParseOpcode(v)
		if err != nil {
			return err
		}
		req.Opcode = &op
	}
	return nil
}

// ReplaceEnv drops every entry of key and appends key=value.
func ReplaceEnv(env []string, key, value string) []string {
	out := make([]string, 0, len(env)+1)
	for _, e := range env {
		k, _, ok := strings.Cut(e, "=")
		if ok && k == key {
			continue
		}
		out = append(out, e)
	}
	return append(out, key+"="+value)
}
