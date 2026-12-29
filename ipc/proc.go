package ipc

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/bharathvbcr/gusset"
)

// defaultCloseBudget bounds Proc.Close before SIGKILLing the worker process
// group. Shorter than in-process Handle::CLOSE_JOIN_BUDGET (30s) because OS
// process termination immediately reclaims worker memory and GPU contexts.
const defaultCloseBudget = 5 * time.Second

// errProcClosed matches in-process gusset.ErrClosed text.
var errProcClosed error = &remoteError{msg: "gusset: handle closed", base: gusset.ErrClosed}

const (
	waitDelay = 500 * time.Millisecond
)

// StartOptions configures an individual *Proc started via StartWithOptions.
type StartOptions struct {
	// BufferBudget caps live host-allocated *Buffer bytes for this Proc.
	// Zero means unlimited.
	BufferBudget int64
	// CloseTimeout bounds Proc.Close before SIGKILLing the worker group.
	// Zero defaults to defaultCloseBudget (5s).
	CloseTimeout time.Duration
	// OnTelemetry is called whenever a Telemetry frame arrives on the control pipe.
	OnTelemetry func(Telemetry)
}

type result struct {
	out        []byte
	hasSlab    bool
	slabArena  uint64 // 0 = generation respSlab, >0 = overflow w-<pid>-<slabArena>.shm
	slabOffset uint64
	slabLen    uint64
	err        error
}

type ticketState struct {
	res       result
	hasRes    bool
	ch        chan result
	waiting   bool
	abandoned bool
	cancelled bool
	// tempBuf is an internal shm buffer created when bridging a *gusset.Buffer
	// or foreign *Buffer input; freed once the ticket finishes, is abandoned,
	// or the Proc closes.
	tempBuf *Buffer
}

var ticketPool = sync.Pool{
	New: func() any {
		return &ticketState{
			ch: make(chan result, 1),
		}
	},
}

func getTicketState(tempBuf *Buffer) *ticketState {
	ts := ticketPool.Get().(*ticketState)
	ts.res = result{}
	ts.hasRes = false
	ts.waiting = false
	ts.abandoned = false
	ts.cancelled = false
	ts.tempBuf = tempBuf
	return ts
}

func putTicketState(ts *ticketState) {
	ts.res = result{}
	ts.hasRes = false
	ts.waiting = false
	ts.abandoned = false
	ts.cancelled = false
	ts.tempBuf = nil
	ticketPool.Put(ts)
}

// Proc is the out-of-process Handle: the Caller and BufferCaller contract
// served by a worker subprocess running Serve/ServeWithOptions.
type Proc struct {
	cmd    *exec.Cmd
	stdin  *os.File
	rd     *os.File // protocol handshake pipe read end
	ctrlRd *os.File // dedicated control/telemetry pipe read end
	sem    chan struct{}

	shm      *shmPool
	ownShm   bool   // true when Proc owns shm and closes it on Close/exit
	wPrefix  string // "w-<pid>-" prefix for cleaning worker-created overflow files
	ring     *shmRing
	respSlab *respSlab
	reqDB    *doorbell
	respDB   *doorbell

	reqMu          sync.Mutex
	ringClosed     bool
	respMu         sync.Mutex
	respRingClosed bool

	mu       sync.Mutex
	next     uint64
	tickets  map[uint64]*ticketState
	closed   bool
	poisoned bool
	dead     error
	waitErr  error

	frames atomic.Uint64

	telemetryMu sync.RWMutex
	telemetry   Telemetry
	onTelemetry func(Telemetry)

	readerDone  chan struct{}
	controlDone chan struct{}
	procExited  chan struct{}
	closeDone   chan struct{}
	closeErr    error
	closeBudget time.Duration

	retire      chan struct{}
	retireSent  bool
	retireCause string

	pgid int

	stall      time.Duration
	stallArmed bool

	stdinOnce sync.Once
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
	p, err := start(ctx, cmd, nil, 0, opts.CloseTimeout, pool, true, opts.OnTelemetry)
	if err != nil {
		pool.close()
		return nil, err
	}
	return p, nil
}

func start(
	ctx context.Context,
	cmd *exec.Cmd,
	retire chan struct{},
	stall time.Duration,
	closeBudget time.Duration,
	shm *shmPool,
	ownShm bool,
	onTelemetry func(Telemetry),
) (*Proc, error) {
	if ctx == nil {
		return nil, gusset.ErrNilContext
	}
	if closeBudget <= 0 {
		closeBudget = defaultCloseBudget
	}
	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdin, ok := stdinPipe.(*os.File)
	if !ok {
		_ = stdinPipe.Close()
		return nil, fmt.Errorf("ipc: stdin pipe is %T, want *os.File", stdinPipe)
	}
	rd, wr, err := os.Pipe()
	if err != nil {
		_ = stdin.Close()
		return nil, err
	}
	ctrlRd, ctrlWr, err := os.Pipe()
	if err != nil {
		_ = rd.Close()
		_ = wr.Close()
		_ = stdin.Close()
		return nil, err
	}

	genID := shm.genSeq.Add(1)
	ringFile := fmt.Sprintf("ring-%d.shm", genID)
	ring, err := createShmRing(shm.dir, ringFile)
	if err != nil {
		_ = rd.Close()
		_ = wr.Close()
		_ = ctrlRd.Close()
		_ = ctrlWr.Close()
		_ = stdin.Close()
		return nil, err
	}
	respSlabFile := fmt.Sprintf("w-slab-%d.shm", genID)
	rslab, err := createRespSlab(shm.dir, respSlabFile, ring)
	if err != nil {
		ring.close(true)
		_ = rd.Close()
		_ = wr.Close()
		_ = ctrlRd.Close()
		_ = ctrlWr.Close()
		_ = stdin.Close()
		return nil, err
	}
	reqDB, reqChild, err := newDoorbellPair("req")
	if err != nil {
		rslab.detachRing()
		ring.close(true)
		_ = rd.Close()
		_ = wr.Close()
		_ = ctrlRd.Close()
		_ = ctrlWr.Close()
		_ = stdin.Close()
		return nil, err
	}
	respDB, respChild, err := newDoorbellPair("resp")
	if err != nil {
		_ = reqDB.Close()
		_ = reqChild.Close()
		rslab.detachRing()
		ring.close(true)
		_ = rd.Close()
		_ = wr.Close()
		_ = ctrlRd.Close()
		_ = ctrlWr.Close()
		_ = stdin.Close()
		return nil, err
	}

	if cmd.Env == nil {
		cmd.Env = os.Environ()
	}
	protoFD := 3 + len(cmd.ExtraFiles)
	ctrlFD := protoFD + 1
	reqDoorFD := protoFD + 2
	respDoorFD := protoFD + 3

	cmd.Env = replaceEnv(cmd.Env, EnvProtocolFD, strconv.Itoa(protoFD))
	cmd.Env = replaceEnv(cmd.Env, EnvControlFD, strconv.Itoa(ctrlFD))
	cmd.Env = replaceEnv(cmd.Env, EnvShmDir, shm.dir)
	cmd.Env = replaceEnv(cmd.Env, envRingFile, ringFile)
	cmd.Env = replaceEnv(cmd.Env, envRespSlabFile, respSlabFile)
	cmd.Env = replaceEnv(cmd.Env, envReqDoorbellFD, strconv.Itoa(reqDoorFD))
	cmd.Env = replaceEnv(cmd.Env, envRespDoorbellFD, strconv.Itoa(respDoorFD))

	cmd.ExtraFiles = append(cmd.ExtraFiles, wr, ctrlWr, reqChild, respChild)
	if cmd.WaitDelay == 0 {
		cmd.WaitDelay = waitDelay
	}
	ownProcessGroup(cmd)
	err = cmd.Start()
	_ = wr.Close()
	_ = ctrlWr.Close()
	_ = reqChild.Close()
	_ = respChild.Close()
	if err != nil {
		_ = reqDB.Close()
		_ = respDB.Close()
		rslab.detachRing()
		ring.close(true)
		_ = rd.Close()
		_ = ctrlRd.Close()
		_ = stdin.Close()
		return nil, err
	}
	br := bufio.NewReader(rd)

	hello := make(chan error, 1)
	var h response
	go func() { hello <- readFrame(br, maxResponseFrame, &h) }()
	select {
	case err = <-hello:
	case <-ctx.Done():
		err = ctx.Err()
	}
	if err == nil && (h.Op != opHello || h.Version != protocolVersion) {
		err = fmt.Errorf("ipc: worker announced op %q version %d, want %q version %d", h.Op, h.Version, opHello, protocolVersion)
	}
	if err == nil && (h.PoolSize < 1 || h.PoolSize > gusset.MaxPoolSize) {
		err = fmt.Errorf("ipc: worker announced pool size %d outside [1, %d]", h.PoolSize, gusset.MaxPoolSize)
	}
	pgid := ownedGroup(cmd)
	if err != nil {
		killTree(cmd, pgid)
		_ = rd.Close()
		_ = ctrlRd.Close()
		_ = stdin.Close()
		_ = cmd.Wait()
		_ = reqDB.Close()
		_ = respDB.Close()
		rslab.detachRing()
		ring.close(true)
		return nil, fmt.Errorf("ipc: worker handshake: %w", err)
	}

	wPrefix := ""
	if cmd.Process != nil {
		wPrefix = fmt.Sprintf("w-%d-", cmd.Process.Pid)
	}

	p := &Proc{
		cmd:         cmd,
		stdin:       stdin,
		rd:          rd,
		ctrlRd:      ctrlRd,
		sem:         make(chan struct{}, h.PoolSize),
		shm:         shm,
		ownShm:      ownShm,
		wPrefix:     wPrefix,
		ring:        ring,
		respSlab:    rslab,
		reqDB:       reqDB,
		respDB:      respDB,
		tickets:     make(map[uint64]*ticketState, h.PoolSize*2),
		onTelemetry: onTelemetry,
		readerDone:  make(chan struct{}),
		controlDone: make(chan struct{}),
		procExited:  make(chan struct{}),
		closeDone:   make(chan struct{}),
		closeBudget: closeBudget,
		retire:      retire,
		stall:       stall,
		pgid:        pgid,
	}
	go p.waitProc()
	go p.readRing()
	go p.readControl()
	return p, nil
}

// Telemetry returns the most recent memory telemetry snapshot received from the
// worker over the dedicated control pipe.
func (p *Proc) Telemetry() Telemetry {
	if p == nil {
		return Telemetry{}
	}
	p.telemetryMu.RLock()
	defer p.telemetryMu.RUnlock()
	return p.telemetry
}

// readControl reads periodic Telemetry frames from the dedicated control pipe
// without ever contending with the shared-memory data rings.
func (p *Proc) readControl() {
	defer close(p.controlDone)
	defer func() { _ = p.ctrlRd.Close() }()
	br := bufio.NewReader(p.ctrlRd)
	for {
		var t Telemetry
		if err := readFrame(br, maxControlFrame, &t); err != nil {
			return
		}
		if t.Op != "" && t.Op != opTelemetry {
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

func (p *Proc) waitProc() {
	err := p.cmd.Wait()
	p.mu.Lock()
	p.waitErr = err
	p.mu.Unlock()
	close(p.procExited)
	// Wake readRing immediately so it drains any final published response slots
	// and fails remaining in-flight tickets with ErrPoisoned.
	p.respDB.Signal()
	<-p.readerDone
	p.cleanupWorkerShm()
}

func (p *Proc) cleanupWorkerShm() {
	if p.shm != nil && p.wPrefix != "" {
		p.shm.cleanupWorkerFiles(p.wPrefix)
	}
}

func (p *Proc) releaseResultSlab(res *result) {
	if !res.hasSlab {
		return
	}
	if res.slabArena == 0 {
		if res.slabLen > 0 && res.slabLen <= slabArenaSize {
			p.respSlab.returnBlock(res.slabOffset, sizeToOrder(int(res.slabLen)))
		}
		return
	}
	if p.shm != nil && p.wPrefix != "" {
		name := fmt.Sprintf("%s%d.shm", p.wPrefix, res.slabArena)
		_ = os.Remove(filepath.Join(p.shm.dir, name))
	}
}

const (
	// ringPollBudget is the maximum duration a ring reader polls with
	// runtime.Gosched() after recent activity before parking on the OS
	// doorbell (0% CPU when idle).
	ringPollBudget = 1 * time.Millisecond
)

// drainRespRingLocked drains all currently published response ring slots while
// holding p.respMu. If waitTicket != 0 and that ticket completes, its result
// is returned directly in (got, true, nil) without touching t.ch.
func (p *Proc) drainRespRingLocked(waitTicket uint64) (got result, found bool, cause error) {
	if p.respRingClosed {
		return result{}, false, nil
	}
	hdr := p.ring.hdr
	tail := hdr.respTail.Load()
	head := hdr.respHead.Load()
	if tail == head {
		return result{}, false, nil
	}
	if head < tail || head-tail > uint64(ringRespCap) {
		p.killIfAlive()
		return result{}, false, errors.New("ipc: response ring index overflow")
	}

	for tail < head {
		slot := &p.ring.resp[tail&ringRespMask]
		ticketID := slot.ticketID
		var res result
		var protocolErr error
		switch slot.status {
		case respStatusOK:
			if slot.flags&respFlagHasSlab != 0 {
				if slot.slabLen > gusset.MaxBufferBytes {
					protocolErr = fmt.Errorf("ipc: invalid response slab length %d", slot.slabLen)
				} else {
					res = result{
						hasSlab:    true,
						slabArena:  slot.slabArena,
						slabOffset: slot.slabOffset,
						slabLen:    slot.slabLen,
					}
				}
			} else {
				n := slot.inlineLen
				if n > maxInlineInput {
					protocolErr = fmt.Errorf("ipc: invalid inline response length %d", n)
				} else if n > 0 {
					out := make([]byte, n)
					copy(out, slot.inline[:n])
					res.out = out
				}
			}
		case respStatusError:
			res.err = decodeRingError(slot)
		default:
			protocolErr = fmt.Errorf("ipc: unknown response status %d", slot.status)
		}

		tail++
		hdr.respTail.Store(tail)

		if protocolErr != nil {
			p.killIfAlive()
			return result{}, false, protocolErr
		}
		if waitTicket != 0 && ticketID == waitTicket {
			if p.claimDirectResult(ticketID, res) {
				p.frames.Add(1)
				got = res
				found = true
				continue
			}
			p.releaseResultSlab(&res)
			p.killIfAlive()
			return result{}, false, fmt.Errorf("ipc: worker answered unknown id %d", ticketID)
		}
		if !p.deliverResult(ticketID, res) {
			p.releaseResultSlab(&res)
			p.killIfAlive()
			return result{}, false, fmt.Errorf("ipc: worker answered unknown id %d", ticketID)
		}
		p.frames.Add(1)
	}
	return got, found, nil
}

// claimDirectResult completes waitTicket directly for the caller goroutine
// without waking a channel. Returns (true, true) when claimed by the direct
// waiter, (false, true) when the ticket was valid in p.tickets but not waiting
// (unreachable for direct waiter), or (false, false) for an unknown ticket ID.
func (p *Proc) claimDirectResult(id uint64, res result) bool {
	var tempToFree *Buffer
	p.mu.Lock()
	t, ok := p.tickets[id]
	if !ok {
		p.mu.Unlock()
		return false
	}
	if t.tempBuf != nil {
		tempToFree = t.tempBuf
		t.tempBuf = nil
	}
	if errors.Is(res.err, gusset.ErrPoisoned) {
		p.poisoned = true
		p.notifyRetireLocked("poisoned")
	}
	t.waiting = false
	delete(p.tickets, id)
	<-p.sem
	p.mu.Unlock()
	if tempToFree != nil {
		_ = tempToFree.Free()
	}
	if res.err == nil {
		putTicketState(t)
	}
	return true
}

func (p *Proc) readRing() {
	var cause error
	for {
		p.respMu.Lock()
		_, _, ferr := p.drainRespRingLocked(0)
		if ferr != nil {
			cause = ferr
			p.respMu.Unlock()
			break
		}
		if p.exited() || p.ring.hdr.workerClosed.Load() != 0 {
			_, _, ferr = p.drainRespRingLocked(0)
			if ferr != nil {
				cause = ferr
			}
			p.respMu.Unlock()
			break
		}
		p.ring.hdr.hostSleeping.Store(1)
		if p.ring.hdr.respTail.Load() != p.ring.hdr.respHead.Load() || p.exited() || p.ring.hdr.workerClosed.Load() != 0 {
			p.ring.hdr.hostSleeping.Store(0)
			p.respMu.Unlock()
			continue
		}
		p.respMu.Unlock()

		if err := p.respDB.Wait(); err != nil {
			p.ring.hdr.hostSleeping.Store(0)
			break
		}
		p.ring.hdr.hostSleeping.Store(0)
	}

	_ = p.rd.Close()
	<-p.procExited

	// Final drain before unmapping the ring.
	p.respMu.Lock()
	if cause == nil {
		_, _, _ = p.drainRespRingLocked(0)
	}
	p.respRingClosed = true
	p.respMu.Unlock()

	var toFree []*Buffer
	var dropSlabs []result
	p.mu.Lock()
	waitErr := p.waitErr
	if !p.closed {
		p.dead = workerExitError(cause, waitErr)
	}
	for id, t := range p.tickets {
		if t.tempBuf != nil {
			toFree = append(toFree, t.tempBuf)
			t.tempBuf = nil
		}
		if t.waiting {
			err := p.dead
			if err == nil {
				err = errProcClosed
			}
			t.waiting = false
			delete(p.tickets, id)
			t.ch <- result{err: err}
			continue
		}
		if t.hasRes && !t.abandoned && !p.closed {
			continue
		}
		if t.hasRes && t.res.hasSlab {
			dropSlabs = append(dropSlabs, t.res)
		}
		delete(p.tickets, id)
	}
	p.mu.Unlock()

	for _, b := range toFree {
		_ = b.Free()
	}
	for i := range dropSlabs {
		p.releaseResultSlab(&dropSlabs[i])
	}

	// Ensure no concurrent sendRequest or late Buffer.Free can touch the ring
	// after it is unmapped.
	p.reqMu.Lock()
	p.ringClosed = true
	p.reqMu.Unlock()

	p.respSlab.detachRing()
	p.ring.close(true)
	_ = p.reqDB.Close()
	_ = p.respDB.Close()
	close(p.readerDone)
}

func (p *Proc) exited() bool {
	select {
	case <-p.procExited:
		return true
	default:
		return false
	}
}

func (p *Proc) killIfAlive() {
	if !p.exited() {
		p.killTree()
	}
}

// ownProcessGroup places the worker in its own process group (Setpgid).
// Pdeathsig is never used: it fires on creating-thread exit on Linux and does
// not exist on macOS (docs/ipc.md).
func ownProcessGroup(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	if cmd.SysProcAttr.Setsid || cmd.SysProcAttr.Pgid != 0 {
		return
	}
	cmd.SysProcAttr.Setpgid = true
}

func ownedGroup(cmd *exec.Cmd) int {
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

func killTree(cmd *exec.Cmd, pgid int) {
	if pgid > 1 && pgid != syscall.Getpgrp() {
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
	}
	if cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}

func (p *Proc) killTree() {
	killTree(p.cmd, p.pgid)
}

func workerExitError(cause, waitErr error) error {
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

func (p *Proc) deliverResult(ticketID uint64, res result) bool {
	var tempToFree *Buffer
	p.mu.Lock()
	t, ok := p.tickets[ticketID]
	if !ok || t.hasRes {
		p.mu.Unlock()
		return false
	}
	<-p.sem
	if t.tempBuf != nil {
		tempToFree = t.tempBuf
		t.tempBuf = nil
	}
	if res.err != nil {
		if errors.Is(res.err, gusset.ErrPanic) || errors.Is(res.err, gusset.ErrPoisoned) {
			p.poisoned = true
			p.notifyRetireLocked("engine poison")
		}
	}
	var dropSlab bool
	switch {
	case t.abandoned:
		dropSlab = res.hasSlab
		delete(p.tickets, ticketID)
	case t.waiting:
		t.waiting = false
		delete(p.tickets, ticketID)
		t.ch <- res
	default:
		t.res = res
		t.hasRes = true
	}
	p.mu.Unlock()
	if tempToFree != nil {
		_ = tempToFree.Free()
	}
	if dropSlab {
		p.releaseResultSlab(&res)
	}
	return true
}

// NewBuffer allocates a host-owned shared-memory *Buffer of size n.
func (p *Proc) NewBuffer(n int) (*Buffer, error) {
	if p == nil {
		return nil, gusset.ErrNilHandle
	}
	if err := p.refusal(); err != nil {
		return nil, err
	}
	if p.shm == nil {
		return nil, errors.New("ipc: shared-memory pool is not configured")
	}
	return p.shm.allocBuffer(n)
}

// Call submits in (<= 4 KiB) and waits for its result.
func (p *Proc) Call(ctx context.Context, in []byte) ([]byte, error) {
	if p == nil {
		return nil, gusset.ErrNilHandle
	}
	if ctx == nil {
		return nil, gusset.ErrNilContext
	}
	ticket, err := p.submitBytes(ctx, in)
	if err != nil {
		return nil, err
	}
	return p.Wait(ctx, ticket)
}

// CallBuffer submits a shared-memory *Buffer and returns the response as a
// shared-memory *Buffer (zero-copy over pre-mapped shared-memory slabs).
func (p *Proc) CallBuffer(ctx context.Context, in *Buffer) (*Buffer, error) {
	if p == nil {
		return nil, gusset.ErrNilHandle
	}
	if ctx == nil {
		return nil, gusset.ErrNilContext
	}
	if in == nil {
		return nil, gusset.ErrNilBuffer
	}
	ticket, _, err := p.submitBufferCounted(ctx, in)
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
	if p == nil {
		return 0, gusset.ErrNilHandle
	}
	if ctx == nil {
		return 0, gusset.ErrNilContext
	}
	id, _, err := p.submitAnyCounted(ctx, in)
	if err == nil {
		// Async Submit callers may not call Wait immediately (or may call
		// Discard); ensure the worker wakes readRing when this ticket finishes.
		p.respMu.Lock()
		if !p.respRingClosed {
			p.ring.hdr.hostSleeping.Store(1)
			if p.ring.hdr.respTail.Load() != p.ring.hdr.respHead.Load() {
				p.respDB.Signal()
			}
		}
		p.respMu.Unlock()
	}
	return id, err
}

type submitPayload struct {
	inline     []byte
	hasSlab    bool
	slabArena  uint64
	slabOffset uint64
	slabLen    uint64
	tempBuf    *Buffer
}

func (p *Proc) submitBytes(ctx context.Context, in []byte) (uint64, error) {
	if len(in) > maxInlineInput {
		return 0, gusset.ErrInputTooLarge
	}
	id, _, err := p.submitPrepared(ctx, submitPayload{inline: in})
	return id, err
}

func (p *Proc) submitBufferCounted(ctx context.Context, v *Buffer) (uint64, bool, error) {
	if v == nil {
		return 0, true, gusset.ErrNilBuffer
	}
	if err := p.refusal(); err != nil {
		return 0, true, err
	}
	var sp submitPayload
	v.mu.Lock()
	if v.freed.Load() {
		v.mu.Unlock()
		return 0, true, gusset.ErrNilBuffer
	}
	if p.shm != nil && v.pool == p.shm && (v.hostSlab || v.mapped) {
		sp.hasSlab = true
		sp.slabArena = v.arena
		sp.slabOffset = v.offset
		sp.slabLen = uint64(len(v.data))
		v.mu.Unlock()
	} else {
		data := v.data
		v.mu.Unlock()
		if len(data) <= maxInlineInput {
			sp.inline = data
		} else if p.shm != nil {
			tb, aerr := p.shm.adoptBytes(data)
			if aerr != nil {
				return 0, true, aerr
			}
			sp.tempBuf = tb
			sp.hasSlab = true
			sp.slabArena = tb.arena
			sp.slabOffset = tb.offset
			sp.slabLen = uint64(len(data))
		} else {
			return 0, true, gusset.ErrInputTooLarge
		}
	}
	return p.submitPrepared(ctx, sp)
}

func (p *Proc) submitAnyCounted(ctx context.Context, in any) (id uint64, unsent bool, err error) {
	if err := p.refusal(); err != nil {
		return 0, true, err
	}
	var sp submitPayload
	switch v := in.(type) {
	case nil:
	case []byte:
		if len(v) > maxInlineInput {
			return 0, true, gusset.ErrInputTooLarge
		}
		sp.inline = v
	case *Buffer:
		return p.submitBufferCounted(ctx, v)
	case *gusset.Buffer:
		if v == nil {
			return 0, true, gusset.ErrNilBuffer
		}
		seen := false
		rerr := v.Read(func(data []byte) error {
			if data == nil {
				return nil
			}
			seen = true
			if len(data) <= maxInlineInput {
				sp.inline = append([]byte(nil), data...)
				return nil
			}
			if p.shm == nil {
				return gusset.ErrInputTooLarge
			}
			tb, aerr := p.shm.adoptBytes(data)
			if aerr != nil {
				return aerr
			}
			sp.tempBuf = tb
			sp.hasSlab = true
			sp.slabArena = tb.arena
			sp.slabOffset = tb.offset
			sp.slabLen = uint64(len(data))
			return nil
		})
		if !seen {
			return 0, true, gusset.ErrNilBuffer
		}
		if rerr != nil {
			return 0, true, rerr
		}
	default:
		return 0, true, errors.New("gusset: input must be []byte or *Buffer")
	}
	return p.submitPrepared(ctx, sp)
}

type reqCtxMeta struct {
	flags  uint32
	opcode uint32
	trace  [24]byte
}

func (p *Proc) submitPrepared(ctx context.Context, sp submitPayload) (id uint64, unsent bool, err error) {
	if err := p.refusal(); err != nil {
		if sp.tempBuf != nil {
			_ = sp.tempBuf.Free()
		}
		return 0, true, err
	}
	var meta reqCtxMeta
	if err := readContextMeta(ctx, &meta); err != nil {
		if sp.tempBuf != nil {
			_ = sp.tempBuf.Free()
		}
		return 0, true, err
	}
	if sp.hasSlab {
		meta.flags |= reqFlagHasSlab
	}

	select {
	case p.sem <- struct{}{}:
	case <-ctx.Done():
		if sp.tempBuf != nil {
			_ = sp.tempBuf.Free()
		}
		return 0, true, ctx.Err()
	case <-p.readerDone:
		if sp.tempBuf != nil {
			_ = sp.tempBuf.Free()
		}
		return 0, true, p.refusal()
	}
	timeoutNS := relativeTimeout(ctx)

	p.mu.Lock()
	if err := p.refusalLocked(); err != nil {
		p.mu.Unlock()
		<-p.sem
		if sp.tempBuf != nil {
			_ = sp.tempBuf.Free()
		}
		return 0, true, err
	}
	p.next++
	ticketID := p.next
	p.tickets[ticketID] = getTicketState(sp.tempBuf)
	p.mu.Unlock()

	if err := p.enqueueRequest(ctx, ticketID, timeoutNS, &meta, &sp); err != nil {
		var toFree *Buffer
		p.mu.Lock()
		if t, ok := p.tickets[ticketID]; ok && !t.hasRes {
			if t.tempBuf != nil {
				toFree = t.tempBuf
				t.tempBuf = nil
			}
			if t.waiting {
				t.waiting = false
				delete(p.tickets, ticketID)
				<-p.sem
				t.ch <- result{err: err}
			} else {
				delete(p.tickets, ticketID)
				<-p.sem
			}
		}
		p.mu.Unlock()
		if toFree != nil {
			_ = toFree.Free()
		}
		if cerr := ctx.Err(); cerr != nil {
			return 0, false, cerr
		}
		select {
		case <-p.readerDone:
		case <-ctx.Done():
			return 0, false, ctx.Err()
		}
		if refusal := p.refusal(); refusal != nil {
			return 0, false, refusal
		}
		return 0, false, err
	}
	return ticketID, false, nil
}

func (p *Proc) enqueueRequest(ctx context.Context, ticketID, timeoutNS uint64, meta *reqCtxMeta, sp *submitPayload) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	p.reqMu.Lock()
	defer p.reqMu.Unlock()
	if p.ringClosed {
		return errProcClosed
	}
	hdr := p.ring.hdr
	head := hdr.reqHead.Load()
	for head-hdr.reqTail.Load() >= uint64(ringReqCap) {
		if err := ctx.Err(); err != nil {
			return err
		}
		if p.exited() || p.ringClosed {
			return errProcClosed
		}
		p.reqDB.Signal()
		p.reqMu.Unlock()
		time.Sleep(50 * time.Microsecond)
		p.reqMu.Lock()
		if p.ringClosed {
			return errProcClosed
		}
		head = hdr.reqHead.Load()
	}

	slot := &p.ring.reqs[head&ringReqMask]
	slot.ticketID = ticketID
	slot.timeoutNS = timeoutNS
	slot.op = ringOpSubmit
	slot.flags = meta.flags
	slot.opcode = meta.opcode
	if meta.flags&reqFlagHasTrace != 0 {
		slot.trace = meta.trace
	}
	if sp.hasSlab {
		slot.inlineLen = 0
		slot.slabArena = sp.slabArena
		slot.slabOffset = sp.slabOffset
		slot.slabLen = sp.slabLen
	} else {
		slot.slabArena = 0
		slot.slabOffset = 0
		slot.slabLen = 0
		slot.inlineLen = uint32(len(sp.inline))
		if len(sp.inline) > 0 {
			copy(slot.inline[:len(sp.inline)], sp.inline)
		}
	}
	hdr.reqHead.Store(head + 1)
	if hdr.workerSleeping.Load() != 0 {
		p.reqDB.Signal()
	}
	return nil
}

func (p *Proc) sendCancel(ticketID uint64) {
	p.reqMu.Lock()
	defer p.reqMu.Unlock()
	if p.ringClosed || p.exited() {
		return
	}
	hdr := p.ring.hdr
	head := hdr.reqHead.Load()
	if head-hdr.reqTail.Load() >= uint64(ringReqCap) {
		// Ring is momentarily full; signal worker and skip blocking cancel.
		p.reqDB.Signal()
		return
	}
	slot := &p.ring.reqs[head&ringReqMask]
	slot.ticketID = ticketID
	slot.timeoutNS = 0
	slot.op = ringOpCancel
	slot.flags = 0
	slot.inlineLen = 0
	slot.slabArena = 0
	slot.slabOffset = 0
	slot.slabLen = 0
	hdr.reqHead.Store(head + 1)
	if hdr.workerSleeping.Load() != 0 {
		p.reqDB.Signal()
	}
}

func (p *Proc) notifyRetireLocked(cause string) {
	if p.retire == nil || p.retireSent {
		return
	}
	p.retireSent = true
	if cause != "" {
		p.retireCause = cause
	}
	select {
	case p.retire <- struct{}{}:
	default:
	}
}

func (p *Proc) triggerRetire(cause string) {
	p.mu.Lock()
	p.notifyRetireLocked(cause)
	p.mu.Unlock()
}

func (p *Proc) judgeStallLocked() {
	if p.retire == nil || p.stall <= 0 || p.stallArmed || p.retireSent || !p.stalledLocked() {
		return
	}
	p.armStallLocked()
}

func (p *Proc) armStallLocked() {
	p.stallArmed = true
	seen := p.frames.Load()
	time.AfterFunc(p.stall, func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		p.stallArmed = false
		if p.closed || p.dead != nil || p.retireSent || !p.stalledLocked() {
			return
		}
		if p.frames.Load() != seen {
			p.armStallLocked()
			return
		}
		p.notifyRetireLocked("unresponsive")
	})
}

func (p *Proc) stalledLocked() bool {
	n := 0
	for _, t := range p.tickets {
		if t.cancelled && !t.hasRes {
			n++
		}
	}
	return n >= cap(p.sem)
}

func (p *Proc) retireReason() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.retireCause != "" {
		return p.retireCause
	}
	return "poison"
}

func (p *Proc) closeStdin() {
	if p == nil || p.stdin == nil {
		return
	}
	p.stdinOnce.Do(func() { _ = p.stdin.Close() })
}

func (p *Proc) usable() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return !p.closed && !p.poisoned && p.dead == nil && !p.exited() && !p.retireSent
}

func (p *Proc) refusal() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.refusalLocked()
}

func (p *Proc) refusalLocked() error {
	switch {
	case p.closed:
		return gusset.ErrClosed
	case p.dead != nil:
		return p.dead
	case p.exited():
		return workerExitError(nil, p.waitErr)
	case p.poisoned:
		return &gusset.Error{
			Code: gusset.ErrPoisoned.Code,
			Msg:  "handle is poisoned: a job panicked; Close it and open a new handle",
		}
	}
	return nil
}

func (p *Proc) waitRaw(ctx context.Context, ticket uint64) (result, error) {
	if p == nil {
		return result{}, gusset.ErrNilHandle
	}
	if ctx == nil {
		return result{}, gusset.ErrNilContext
	}
	p.mu.Lock()
	t, ok := p.tickets[ticket]
	switch {
	case p.closed:
		p.mu.Unlock()
		return result{}, gusset.ErrClosed
	case !ok && p.dead != nil:
		p.mu.Unlock()
		return result{}, p.dead
	case !ok || t.abandoned:
		p.mu.Unlock()
		return result{}, gusset.ErrUnknownTicket
	case t.waiting:
		p.mu.Unlock()
		return result{}, gusset.ErrTicketBusy
	case t.hasRes:
		res := t.res
		delete(p.tickets, ticket)
		p.mu.Unlock()
		putTicketState(t)
		return res, nil
	}
	t.waiting = true
	ch := t.ch
	p.mu.Unlock()

	// Fast path: if no other goroutine is currently draining the response ring,
	// poll respHead directly on the caller goroutine for up to ringPollBudget.
	// This avoids waking a second OS thread (readRing) and eliminates the t.ch
	// futex handoff on hot serial calls, keeping host CPU usage to 1 thread.
	if p.respMu.TryLock() {
		if !p.respRingClosed && !p.exited() {
			hdr := p.ring.hdr
			hdr.hostSleeping.Store(0)
			done := ctx.Done()
			var pollStart time.Time
			for i := 0; ; i++ {
				if hdr.respTail.Load() != hdr.respHead.Load() {
					got, found, ferr := p.drainRespRingLocked(ticket)
					if ferr != nil {
						hdr.hostSleeping.Store(1)
						p.respMu.Unlock()
						p.respDB.Signal()
						break
					}
					if found {
						if len(p.sem) > 0 {
							hdr.hostSleeping.Store(1)
						}
						p.respMu.Unlock()
						return got, nil
					}
				}
				if i&63 == 63 {
					if p.exited() || hdr.workerClosed.Load() != 0 {
						hdr.hostSleeping.Store(1)
						p.respMu.Unlock()
						p.respDB.Signal()
						break
					}
					select {
					case <-done:
						hdr.hostSleeping.Store(1)
						p.respMu.Unlock()
						goto parkWait
					default:
					}
					if pollStart.IsZero() {
						pollStart = time.Now()
					} else if time.Since(pollStart) >= ringPollBudget {
						hdr.hostSleeping.Store(1)
						got, found, ferr := p.drainRespRingLocked(ticket)
						p.respMu.Unlock()
						if ferr != nil {
							p.respDB.Signal()
							break
						}
						if found {
							return got, nil
						}
						break
					}
					runtime.Gosched()
				}
			}
		} else {
			p.respMu.Unlock()
		}
	}

parkWait:
	select {
	case r := <-ch:
		if r.err == nil {
			putTicketState(t)
		}
		return r, nil
	case <-ctx.Done():
	}
	p.mu.Lock()
	select {
	case r := <-ch:
		p.mu.Unlock()
		if r.err == nil {
			putTicketState(t)
		}
		return r, nil
	default:
	}
	t.waiting = false
	t.abandoned = true
	t.cancelled = true
	p.judgeStallLocked()
	p.mu.Unlock()

	p.sendCancel(ticket)
	return result{}, ctx.Err()
}

// Wait waits for ticket's result and returns its bytes.
func (p *Proc) Wait(ctx context.Context, ticket uint64) ([]byte, error) {
	r, err := p.waitRaw(ctx, ticket)
	if err != nil {
		return nil, err
	}
	if r.err != nil {
		return nil, r.err
	}
	if r.hasSlab {
		if r.slabArena == 0 {
			return p.respSlab.readBytes(r.slabOffset, r.slabLen)
		}
		if p.shm == nil {
			return nil, errors.New("ipc: received shm response without shm pool")
		}
		return p.shm.readWorkerShmBytes(&shmRef{
			File: fmt.Sprintf("%s%d.shm", p.wPrefix, r.slabArena),
			Len:  int(r.slabLen),
		})
	}
	return r.out, nil
}

// WaitBuffer waits for ticket's result and returns it as a *Buffer (backed
// directly by the pre-mapped response slab when large, or Go-heap backed when
// small).
func (p *Proc) WaitBuffer(ctx context.Context, ticket uint64) (*Buffer, error) {
	r, err := p.waitRaw(ctx, ticket)
	if err != nil {
		return nil, err
	}
	if r.err != nil {
		return nil, r.err
	}
	if r.hasSlab {
		if r.slabArena == 0 {
			return p.respSlab.wrapBuffer(p.shm, r.slabOffset, r.slabLen)
		}
		if p.shm == nil {
			return nil, errors.New("ipc: received shm response without shm pool")
		}
		return p.shm.openWorkerShm(&shmRef{
			File: fmt.Sprintf("%s%d.shm", p.wPrefix, r.slabArena),
			Len:  int(r.slabLen),
		})
	}
	return newHeapBuffer(r.out), nil
}

// Discard gives up ticket's result without cancelling the work.
func (p *Proc) Discard(ticket uint64) error {
	if p == nil {
		return gusset.ErrNilHandle
	}
	var dropRes result
	var hasDrop bool
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return gusset.ErrClosed
	}
	t, ok := p.tickets[ticket]
	switch {
	case !ok || t.abandoned:
		p.mu.Unlock()
		return gusset.ErrUnknownTicket
	case t.waiting:
		p.mu.Unlock()
		return gusset.ErrTicketBusy
	case t.hasRes:
		dropRes = t.res
		hasDrop = dropRes.hasSlab
		delete(p.tickets, ticket)
		p.mu.Unlock()
		putTicketState(t)
		if hasDrop {
			p.releaseResultSlab(&dropRes)
		}
		return nil
	default:
		t.abandoned = true
	}
	p.mu.Unlock()
	// Ensure readRing wakes to drain and release the semaphore for this
	// abandoned ticket even if a prior synchronous Call left hostSleeping==0.
	p.respMu.Lock()
	if !p.respRingClosed {
		p.ring.hdr.hostSleeping.Store(1)
		if p.ring.hdr.respTail.Load() != p.ring.hdr.respHead.Load() {
			p.respDB.Signal()
		}
	}
	p.respMu.Unlock()
	return nil
}

// Close ends the worker using the configured CloseTimeout (default 5s). If the
// worker does not exit within the budget, its process group is SIGKILLed.
func (p *Proc) Close() error {
	if p == nil {
		return gusset.ErrNilHandle
	}
	return p.CloseWithTimeout(p.closeBudget)
}

// CloseWithTimeout ends the worker, SIGKILLing its process group if it has not
// exited within budget.
func (p *Proc) CloseWithTimeout(budget time.Duration) error {
	if p == nil {
		return gusset.ErrNilHandle
	}
	if budget <= 0 {
		budget = defaultCloseBudget
	}
	var toFree []*Buffer
	var dropSlabs []result
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		<-p.closeDone
		return p.closeErr
	}
	p.closed = true
	for id, t := range p.tickets {
		if t.tempBuf != nil {
			toFree = append(toFree, t.tempBuf)
			t.tempBuf = nil
		}
		if t.hasRes {
			if t.res.hasSlab {
				dropSlabs = append(dropSlabs, t.res)
			}
			delete(p.tickets, id)
			continue
		}
		if t.waiting {
			t.waiting = false
			t.abandoned = true
			t.ch <- result{err: errProcClosed}
			continue
		}
		t.abandoned = true
	}
	p.mu.Unlock()
	for _, b := range toFree {
		_ = b.Free()
	}
	for i := range dropSlabs {
		p.releaseResultSlab(&dropSlabs[i])
	}
	defer close(p.closeDone)

	// Signal graceful shutdown to the worker over the ring + doorbell.
	p.reqMu.Lock()
	if !p.ringClosed {
		p.ring.hdr.hostClosed.Store(1)
		p.reqDB.Signal()
	}
	p.reqMu.Unlock()
	p.closeStdin()

	timer := time.NewTimer(budget)
	defer timer.Stop()
	select {
	case <-p.readerDone:
	case <-timer.C:
		p.killTree()
		_ = p.rd.Close()
		_ = p.ctrlRd.Close()
		_ = p.respDB.Close()
		<-p.readerDone
		p.closeErr = fmt.Errorf("ipc: worker did not exit within %v of Close and was killed", budget)
	}
	_ = p.ctrlRd.Close()
	<-p.controlDone
	if p.ownShm && p.shm != nil {
		p.shm.close()
	} else {
		p.cleanupWorkerShm()
	}
	return p.closeErr
}

func readContextMeta(ctx context.Context, meta *reqCtxMeta) error {
	if sc, ok := ctx.Value(gusset.SpanContextKey).(gusset.TraceCarrier); ok && sc != nil {
		err := func() (err error) {
			defer func() {
				if r := recover(); r != nil {
					err = fmt.Errorf("gusset: trace carrier %T panicked: %v", sc, r)
				}
			}()
			tid, sid := sc.TraceID(), sc.SpanID()
			copy(meta.trace[:16], tid[:])
			copy(meta.trace[16:], sid[:])
			return nil
		}()
		if err != nil {
			return err
		}
		meta.flags |= reqFlagHasTrace
	}
	if v := ctx.Value(gusset.OpcodeContextKey); v != nil {
		op, ok := v.(uint32)
		if !ok {
			return fmt.Errorf("ipc: opcode context value must be uint32 (gusset.ContextWithOpcode), got %T", v)
		}
		meta.opcode = op
		meta.flags |= reqFlagHasOpcode
	}
	return nil
}

func relativeTimeout(ctx context.Context) uint64 {
	if ctx.Err() != nil {
		return 1
	}
	deadline, ok := ctx.Deadline()
	if !ok {
		return 0
	}
	if remaining := time.Until(deadline); remaining > 0 {
		return uint64(remaining.Nanoseconds())
	}
	return 1
}

func replaceEnv(env []string, key, value string) []string {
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
