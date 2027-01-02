package ipc

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/bharathvbcr/gusset"
)

// EnvProtocolFD names the environment variable Start sets for the worker's
// response pipe descriptor. Stdout stays the engine's own.
const EnvProtocolFD = "GUSSET_IPC_PROTOCOL_FD"

// EnvControlFD names the environment variable Start sets for the worker's
// dedicated control/telemetry pipe descriptor. Control frames never share the
// data rings.
const EnvControlFD = "GUSSET_IPC_CONTROL_FD"

// defaultTelemetryInterval is how often ServeWithOptions emits Telemetry frames
// on the dedicated control pipe when Telemetry is configured and no interval is
// specified.
const defaultTelemetryInterval = 200 * time.Millisecond

// Caller is the byte-oriented Handle contract shared by in-process
// *gusset.Handle, out-of-process *Proc, and supervised *Supervisor.
type Caller interface {
	Call(ctx context.Context, in []byte) ([]byte, error)
	Submit(ctx context.Context, in any) (uint64, error)
	Wait(ctx context.Context, ticket uint64) ([]byte, error)
	Discard(ticket uint64) error
	Close() error
}

// BufferCaller is the shared-memory Buffer contract implemented by *Proc and
// *Supervisor for zero-copy large tensor payloads.
type BufferCaller interface {
	Caller
	NewBuffer(n int) (*Buffer, error)
	CallBuffer(ctx context.Context, in *Buffer) (*Buffer, error)
	WaitBuffer(ctx context.Context, ticket uint64) (*Buffer, error)
}

// gussetBufferHandle is the subset of *gusset.Handle used by Serve to transfer
// large shared-memory payloads into the worker's in-process Rust engine without
// hitting the 4 KiB inline limit (R16).
type gussetBufferHandle interface {
	NewBuffer(n int) (*gusset.Buffer, error)
	WaitBuffer(ctx context.Context, ticket uint64) (*gusset.Buffer, error)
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
	// Zero defaults to defaultTelemetryInterval (200ms).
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

// ServeWithOptions runs the worker loop. It announces poolSize, dispatches
// requests concurrently on h, transfers payloads over the shared-memory rings
// and slabs when configured (falling back to pipe framing otherwise), and
// streams periodic Telemetry frames on ControlOut independently of the data
// path.
func ServeWithOptions(r io.Reader, w io.Writer, h Caller, poolSize int, opts ServeOptions) error {
	if poolSize < 1 || poolSize > gusset.MaxPoolSize {
		return fmt.Errorf("ipc: pool size %d outside [1, %d]", poolSize, gusset.MaxPoolSize)
	}
	shmDir := opts.ShmDir
	if shmDir == "" {
		shmDir = ShmDir()
	}

	var wmu sync.Mutex
	send := func(resp *response) error {
		wmu.Lock()
		defer wmu.Unlock()
		return writeFrame(w, resp, maxResponseFrame)
	}
	if err := send(&response{Op: opHello, Version: protocolVersion, PoolSize: poolSize}); err != nil {
		return err
	}

	// Start dedicated control-channel telemetry loop if ControlOut is wired.
	var (
		telemetryStop chan struct{}
		telemetryDone chan struct{}
	)
	if opts.ControlOut != nil {
		interval := opts.TelemetryInterval
		if interval <= 0 {
			interval = defaultTelemetryInterval
		}
		collect := opts.Telemetry
		if collect == nil {
			collect = func() Telemetry {
				st := gusset.Stats()
				return Telemetry{
					HostHeapLiveBytes: st.LiveBytes,
					HostHeapPeakBytes: st.PeakBytes,
				}
			}
		}
		telemetryStop = make(chan struct{})
		telemetryDone = make(chan struct{})
		go func() {
			defer close(telemetryDone)
			emit := func() bool {
				t := collect()
				t.Op = opTelemetry
				if t.Generation == 0 {
					t.Generation = opts.Generation
				}
				if t.TimestampUnixNano == 0 {
					t.TimestampUnixNano = time.Now().UnixNano()
				}
				return writeFrame(opts.ControlOut, &t, maxControlFrame) == nil
			}
			if !emit() {
				return
			}
			ticker := time.NewTicker(interval)
			defer ticker.Stop()
			for {
				select {
				case <-telemetryStop:
					return
				case <-ticker.C:
					if !emit() {
						return
					}
				}
			}
		}()
	}

	stopTelemetry := func() {
		if telemetryStop != nil {
			close(telemetryStop)
			<-telemetryDone
			telemetryStop = nil
		}
	}

	if ringFile := os.Getenv(envRingFile); ringFile != "" && shmDir != "" {
		return serveRing(shmDir, ringFile, h, poolSize, stopTelemetry)
	}

	// Legacy pipe-framing fallback for direct in-process ServeWithOptions calls.
	var (
		mu      sync.Mutex
		cancels = make(map[uint64]context.CancelFunc)
		wg      sync.WaitGroup
		sendErr error
		shmSeq  atomic.Uint64
		pid     = os.Getpid()
	)
	stop := func() {
		stopTelemetry()
		mu.Lock()
		for _, cancel := range cancels {
			cancel()
		}
		mu.Unlock()
		wg.Wait()
	}

	br := bufio.NewReader(r)
	for {
		var req request
		if err := readFrame(br, maxRequestFrame, &req); err != nil {
			stop()
			if errors.Is(err, io.EOF) {
				return sendErr
			}
			return err
		}
		switch req.Op {
		case opSubmit:
			ctx, cancel := requestContext(req)
			mu.Lock()
			if _, dup := cancels[req.ID]; dup {
				mu.Unlock()
				cancel()
				stop()
				return fmt.Errorf("ipc: duplicate in-flight id %d", req.ID)
			}
			cancels[req.ID] = cancel
			mu.Unlock()
			reqCopy := req
			wg.Add(1)
			go func() {
				defer wg.Done()
				out, err := runRequest(ctx, h, shmDir, &reqCopy)
				mu.Lock()
				delete(cancels, reqCopy.ID)
				mu.Unlock()
				cancel()

				resp := response{ID: reqCopy.ID, Err: encodeError(err)}
				if err == nil {
					if len(out) > maxInlineInput && shmDir != "" {
						ref, serr := workerWriteShm(shmDir, pid, shmSeq.Add(1), out)
						if serr != nil {
							resp.Err = encodeError(serr)
						} else {
							resp.Shm = ref
						}
					} else {
						resp.Out = out
					}
				}
				if werr := send(&resp); werr != nil {
					mu.Lock()
					sendErr = errors.Join(sendErr, werr)
					mu.Unlock()
				}
			}()
		case opCancel:
			mu.Lock()
			if cancel, ok := cancels[req.ID]; ok {
				cancel()
			}
			mu.Unlock()
		default:
			stop()
			return fmt.Errorf("ipc: unknown op %q", req.Op)
		}
	}
}

var workerInlinePool = sync.Pool{
	New: func() any {
		return new([maxInlineInput]byte)
	},
}

type ringReqMeta struct {
	ticketID   uint64
	timeoutNS  uint64
	flags      uint32
	opcode     uint32
	trace      [24]byte
	inlineBuf  *[maxInlineInput]byte
	inlineLen  uint32
	slabArena  uint64
	slabOffset uint64
	slabLen    uint64
}

func openEnvDoorbell(envKey, name string) (*doorbell, error) {
	v := os.Getenv(envKey)
	fd, err := strconv.Atoi(v)
	if err != nil || fd < 3 {
		return nil, fmt.Errorf("ipc: %s=%q is not a doorbell descriptor", envKey, v)
	}
	return openDoorbell(fd, name)
}

type ringJob struct {
	meta   ringReqMeta
	ctx    context.Context
	cancel context.CancelFunc
}

func serveRing(shmDir, ringFile string, h Caller, poolSize int, stopTelemetry func()) error {
	ring, err := openShmRing(shmDir, ringFile)
	if err != nil {
		stopTelemetry()
		return err
	}
	defer ring.close(false)

	arenaCache, err := openWorkerArenaCache(shmDir)
	if err != nil {
		stopTelemetry()
		return err
	}
	defer arenaCache.close()

	respSlabFile := os.Getenv(envRespSlabFile)
	respSlab, err := openWorkerRespSlab(shmDir, respSlabFile, ring)
	if err != nil {
		stopTelemetry()
		return err
	}
	defer respSlab.close()

	reqDoorbell, err := openEnvDoorbell(envReqDoorbellFD, "req")
	if err != nil {
		stopTelemetry()
		return err
	}
	defer func() { _ = reqDoorbell.Close() }()

	respDoorbell, err := openEnvDoorbell(envRespDoorbellFD, "resp")
	if err != nil {
		stopTelemetry()
		return err
	}
	defer func() { _ = respDoorbell.Close() }()

	var (
		mu           sync.Mutex
		cancels      = make(map[uint64]context.CancelFunc)
		respMu       sync.Mutex
		reqMu        sync.Mutex
		wg           sync.WaitGroup
		shmSeq       atomic.Uint64
		pid          = os.Getpid()
		bufPool      = newWorkerBufCache()
		standbyErr   atomic.Value
		standbyWake  = make(chan struct{}, 1)
		standbyDone  = make(chan struct{})
		leaderParked atomic.Bool
	)

	publishResp := func(writeFn func(slot *respSlot)) {
		respMu.Lock()
		head := ring.hdr.respHead.Load()
		for head-ring.hdr.respTail.Load() >= uint64(ringRespCap) {
			if ring.hdr.hostClosed.Load() != 0 {
				respMu.Unlock()
				return
			}
			respDoorbell.Signal()
			runtime.Gosched()
		}
		slot := &ring.resp[head&ringRespMask]
		writeFn(slot)
		// If the Leader is executing this request inline (not parked idle),
		// clear workerSleeping BEFORE publishing respHead so when the host
		// immediately submits the next serial request it sees workerSleeping==0
		// and avoids waking standbyReader via eventfd.
		if !leaderParked.Load() {
			ring.hdr.workerSleeping.Store(0)
		}
		ring.hdr.respHead.Store(head + 1)
		if ring.hdr.hostSleeping.Load() != 0 {
			respDoorbell.Signal()
		}
		respMu.Unlock()
	}

	execJob := func(j ringJob) {
		runRequestRing(j.ctx, h, shmDir, pid, &shmSeq, arenaCache, respSlab, bufPool, &j.meta, publishResp)
		mu.Lock()
		delete(cancels, j.meta.ticketID)
		mu.Unlock()
		j.cancel()
	}

	jobs := make(chan ringJob, poolSize)
	for range poolSize {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range jobs {
				execJob(j)
			}
		}()
	}

	dispatchAsync := func(j ringJob) {
		select {
		case jobs <- j:
		default:
			wg.Add(1)
			go func(job ringJob) {
				defer wg.Done()
				execJob(job)
			}(j)
		}
	}

	// popOneLocked pops one entry from reqRing while holding reqMu.
	// Returns (job, true, nil) for a submit, (zero, false, nil) if empty or
	// cancel handled, or a non-nil error on protocol violation.
	popOneLocked := func() (ringJob, bool, error) {
		tail := ring.hdr.reqTail.Load()
		head := ring.hdr.reqHead.Load()
		if tail == head {
			return ringJob{}, false, nil
		}
		if head < tail || head-tail > uint64(ringReqCap) {
			return ringJob{}, false, errors.New("ipc: request ring index overflow")
		}
		slot := &ring.reqs[tail&ringReqMask]
		op := slot.op
		ticketID := slot.ticketID

		if op == ringOpCancel {
			ring.hdr.reqTail.Store(tail + 1)
			mu.Lock()
			if cancel, ok := cancels[ticketID]; ok {
				cancel()
			}
			mu.Unlock()
			return ringJob{}, false, nil
		}
		if op != ringOpSubmit {
			ring.hdr.reqTail.Store(tail + 1)
			return ringJob{}, false, fmt.Errorf("ipc: unknown ring op %d", op)
		}

		meta := ringReqMeta{
			ticketID:   ticketID,
			timeoutNS:  slot.timeoutNS,
			flags:      slot.flags,
			opcode:     slot.opcode,
			trace:      slot.trace,
			inlineLen:  slot.inlineLen,
			slabArena:  slot.slabArena,
			slabOffset: slot.slabOffset,
			slabLen:    slot.slabLen,
		}
		if meta.flags&reqFlagHasSlab == 0 {
			if meta.inlineLen > maxInlineInput {
				ring.hdr.reqTail.Store(tail + 1)
				return ringJob{}, false, fmt.Errorf("ipc: invalid inline length %d", meta.inlineLen)
			}
			if meta.inlineLen > 0 {
				ib := workerInlinePool.Get().(*[maxInlineInput]byte)
				copy(ib[:meta.inlineLen], slot.inline[:meta.inlineLen])
				meta.inlineBuf = ib
			}
		}
		ring.hdr.reqTail.Store(tail + 1)

		ctx, cancel := ringRequestContext(&meta)
		mu.Lock()
		if _, dup := cancels[ticketID]; dup {
			mu.Unlock()
			cancel()
			if meta.inlineBuf != nil {
				workerInlinePool.Put(meta.inlineBuf)
			}
			return ringJob{}, false, fmt.Errorf("ipc: duplicate in-flight id %d", ticketID)
		}
		cancels[ticketID] = cancel
		mu.Unlock()
		return ringJob{meta: meta, ctx: ctx, cancel: cancel}, true, nil
	}

	// standbyReader is the sole goroutine that blocks in reqDoorbell.Wait().
	// While the Leader is executing a lone request inline (with workerSleeping=1)
	// or parked idle, standbyReader wakes on reqDoorbell to handle concurrent
	// requests, cancels, or hostClosed without spinning.
	go func() {
		defer close(standbyDone)
		for {
			if werr := reqDoorbell.Wait(); werr != nil {
				select {
				case standbyWake <- struct{}{}:
				default:
				}
				return
			}
			if leaderParked.Load() {
				select {
				case standbyWake <- struct{}{}:
				default:
				}
				if ring.hdr.hostClosed.Load() != 0 {
					return
				}
				continue
			}
			// Leader is busy executing a request inline: drain any newly
			// arrived concurrent requests or cancels asynchronously.
			reqMu.Lock()
			for ring.hdr.reqTail.Load() != ring.hdr.reqHead.Load() {
				j, ok, perr := popOneLocked()
				if perr != nil {
					standbyErr.Store(perr)
					reqMu.Unlock()
					select {
					case standbyWake <- struct{}{}:
					default:
					}
					return
				}
				if ok {
					dispatchAsync(j)
				}
			}
			closed := ring.hdr.hostClosed.Load() != 0
			reqMu.Unlock()
			if closed {
				select {
				case standbyWake <- struct{}{}:
				default:
				}
				return
			}
		}
	}()

	stopAll := func() {
		stopTelemetry()
		_ = reqDoorbell.Close()
		<-standbyDone
		mu.Lock()
		for _, cancel := range cancels {
			cancel()
		}
		mu.Unlock()
		close(jobs)
		wg.Wait()
		bufPool.freeAll()
		ring.hdr.workerClosed.Store(1)
		respDoorbell.Signal()
	}

	var pollStart time.Time
	spins := 0
	for {
		if v := standbyErr.Load(); v != nil {
			stopAll()
			return v.(error)
		}
		if ring.hdr.reqTail.Load() == ring.hdr.reqHead.Load() {
			if ring.hdr.hostClosed.Load() != 0 {
				stopAll()
				return nil
			}
			if pollStart.IsZero() {
				pollStart = time.Now()
				spins = 0
			}
			spins++
			if spins&63 != 0 || time.Since(pollStart) < ringPollBudget {
				if spins&63 == 0 {
					runtime.Gosched()
				}
				continue
			}
			pollStart = time.Time{}
			leaderParked.Store(true)
			ring.hdr.workerSleeping.Store(1)
			if ring.hdr.reqTail.Load() != ring.hdr.reqHead.Load() || ring.hdr.hostClosed.Load() != 0 {
				leaderParked.Store(false)
				ring.hdr.workerSleeping.Store(0)
				continue
			}
			select {
			case <-standbyWake:
			case <-standbyDone:
				leaderParked.Store(false)
				ring.hdr.workerSleeping.Store(0)
				stopAll()
				return nil
			}
			leaderParked.Store(false)
			ring.hdr.workerSleeping.Store(0)
			continue
		}
		pollStart = time.Time{}

		reqMu.Lock()
		// Pop one entry. If more entries are queued behind it, dispatch async
		// so all queued entries start immediately. If this is the sole entry
		// (serial fast path), set workerSleeping=1 so standbyReader handles any
		// cancel or concurrent arrival, release reqMu, and execute inline on
		// this goroutine (avoiding a 5th active thread on 4-vCPU hosts).
		j, ok, perr := popOneLocked()
		if perr != nil {
			reqMu.Unlock()
			stopAll()
			return perr
		}
		if !ok {
			reqMu.Unlock()
			continue
		}
		if ring.hdr.reqTail.Load() != ring.hdr.reqHead.Load() {
			reqMu.Unlock()
			dispatchAsync(j)
			continue
		}
		ring.hdr.workerSleeping.Store(1)
		if ring.hdr.reqTail.Load() != ring.hdr.reqHead.Load() {
			ring.hdr.workerSleeping.Store(0)
			reqMu.Unlock()
			dispatchAsync(j)
			continue
		}
		reqMu.Unlock()

		execJob(j)
		ring.hdr.workerSleeping.Store(0)
	}
}

// workerBufCache keeps a small bounded pool of reusable *gusset.Buffer values
// on the worker so repeated large calls avoid per-call mmap/munmap minor page
// faults in the Rust allocator.
type workerBufCache struct {
	mu    sync.Mutex
	byLen map[int][]*gusset.Buffer
}

const maxCachedBufsPerSize = 4

func newWorkerBufCache() *workerBufCache {
	return &workerBufCache{byLen: make(map[int][]*gusset.Buffer)}
}

func (c *workerBufCache) get(bh gussetBufferHandle, n int) (*gusset.Buffer, error) {
	if c != nil {
		c.mu.Lock()
		if list := c.byLen[n]; len(list) > 0 {
			b := list[len(list)-1]
			c.byLen[n] = list[:len(list)-1]
			c.mu.Unlock()
			return b, nil
		}
		c.mu.Unlock()
	}
	return bh.NewBuffer(n)
}

func (c *workerBufCache) put(n int, b *gusset.Buffer) {
	if b == nil {
		return
	}
	if c != nil && n <= slabArenaSize {
		c.mu.Lock()
		if len(c.byLen[n]) < maxCachedBufsPerSize {
			c.byLen[n] = append(c.byLen[n], b)
			c.mu.Unlock()
			return
		}
		c.mu.Unlock()
	}
	_ = b.Free()
}

func (c *workerBufCache) freeAll() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for n, list := range c.byLen {
		for _, b := range list {
			_ = b.Free()
		}
		delete(c.byLen, n)
	}
}

// runRequestRing executes one request from the ring and publishes its response
// directly into the response ring/slab with zero intermediate Go []byte payload
// allocations when h implements gussetBufferHandle.
func runRequestRing(
	ctx context.Context,
	h Caller,
	shmDir string,
	pid int,
	shmSeq *atomic.Uint64,
	arenaCache *workerArenaCache,
	respSlab *workerRespSlab,
	bufPool *workerBufCache,
	m *ringReqMeta,
	publish func(func(*respSlot)),
) {
	publishErr := func(err error) {
		publish(func(slot *respSlot) {
			slot.ticketID = m.ticketID
			encodeRingError(slot, err)
		})
	}
	publishBytes := func(view []byte) {
		if len(view) <= maxInlineInput {
			publish(func(slot *respSlot) {
				slot.ticketID = m.ticketID
				slot.status = respStatusOK
				slot.flags = 0
				slot.inlineLen = uint32(len(view))
				slot.slabArena = 0
				slot.slabOffset = 0
				slot.slabLen = 0
				copy(slot.inline[:len(view)], view)
			})
			return
		}
		if dst, off, order, ok := respSlab.alloc(len(view)); ok {
			copy(dst, view)
			publish(func(slot *respSlot) {
				slot.ticketID = m.ticketID
				slot.status = respStatusOK
				slot.flags = respFlagHasSlab
				slot.inlineLen = 0
				slot.slabArena = 0
				slot.slabOffset = off
				slot.slabLen = uint64(len(view))
			})
			_ = order
			return
		}
		// Overflow response > 64 MiB (up to MaxBufferBytes) or slab saturated.
		seq := shmSeq.Add(1)
		if _, serr := workerWriteShm(shmDir, pid, seq, view); serr != nil {
			publishErr(serr)
			return
		}
		publish(func(slot *respSlot) {
			slot.ticketID = m.ticketID
			slot.status = respStatusOK
			slot.flags = respFlagHasSlab
			slot.inlineLen = 0
			slot.slabArena = seq
			slot.slabOffset = 0
			slot.slabLen = uint64(len(view))
		})
	}

	// Zero-copy slab path for *gusset.Handle / gussetBufferHandle.
	if m.flags&reqFlagHasSlab != 0 {
		reqSlice, releaseReq, err := arenaCache.borrow(m.slabArena, m.slabOffset, m.slabLen)
		if err != nil {
			publishErr(err)
			return
		}
		if releaseReq != nil {
			defer releaseReq()
		}
		if len(reqSlice) > maxInlineInput {
			if bh, ok := h.(gussetBufferHandle); ok {
				buf, err := bufPool.get(bh, len(reqSlice))
				if err != nil {
					publishErr(err)
					return
				}
				if err := buf.Write(func(dst []byte) error {
					if len(dst) < len(reqSlice) {
						return errors.New("ipc: worker buffer view is short")
					}
					copy(dst, reqSlice)
					return nil
				}); err != nil {
					_ = buf.Free()
					publishErr(err)
					return
				}
				ticket, err := h.Submit(ctx, buf)
				if err != nil {
					_ = buf.Free()
					publishErr(err)
					return
				}
				outBuf, err := bh.WaitBuffer(ctx, ticket)
				runtime.KeepAlive(buf)
				if err != nil {
					_ = buf.Free()
					publishErr(err)
					return
				}
				// WaitBuffer succeeded so the engine is done reading buf; recycle it.
				bufPool.put(len(reqSlice), buf)
				defer func() { _ = outBuf.Free() }()
				if err := outBuf.Read(func(view []byte) error {
					publishBytes(view)
					return nil
				}); err != nil {
					publishErr(err)
				}
				return
			}
		}
		// Generic Caller (e.g. pure-Go echoCaller) or small slab buffer.
		ticket, err := h.Submit(ctx, reqSlice)
		if err != nil {
			publishErr(err)
			return
		}
		out, err := h.Wait(ctx, ticket)
		if err != nil {
			publishErr(err)
			return
		}
		publishBytes(out)
		return
	}

	// Inline path (<= 4 KiB).
	var payload []byte
	if m.inlineBuf != nil {
		payload = m.inlineBuf[:m.inlineLen]
	}
	ticket, err := h.Submit(ctx, payload)
	// R6: Submit copies inline payloads before returning, so we can immediately
	// recycle the pooled inline buffer.
	if m.inlineBuf != nil {
		workerInlinePool.Put(m.inlineBuf)
		m.inlineBuf = nil
	}
	if err != nil {
		publishErr(err)
		return
	}
	out, err := h.Wait(ctx, ticket)
	if err != nil {
		publishErr(err)
		return
	}
	publishBytes(out)
}

func ringRequestContext(m *ringReqMeta) (context.Context, context.CancelFunc) {
	ctx := context.Background()
	if m.flags&reqFlagHasOpcode != 0 {
		ctx = gusset.ContextWithOpcode(ctx, m.opcode)
	}
	if m.flags&reqFlagHasTrace != 0 {
		ctx = context.WithValue(ctx, gusset.SpanContextKey, wireTrace(m.trace))
	}
	if m.timeoutNS > 0 {
		return context.WithTimeout(ctx, time.Duration(min(m.timeoutNS, uint64(1<<63-1))))
	}
	return context.WithCancel(ctx)
}

func runRequest(ctx context.Context, h Caller, shmDir string, req *request) ([]byte, error) {
	payload := req.In
	if req.Shm != nil {
		var err error
		payload, err = workerReadShm(shmDir, req.Shm)
		if err != nil {
			return nil, err
		}
	}
	if len(payload) > maxInlineInput {
		if bh, ok := h.(gussetBufferHandle); ok {
			buf, err := bh.NewBuffer(len(payload))
			if err != nil {
				return nil, err
			}
			defer func() { _ = buf.Free() }()
			if err := buf.Write(func(dst []byte) error {
				if len(dst) < len(payload) {
					return errors.New("ipc: worker buffer view is short")
				}
				copy(dst, payload)
				return nil
			}); err != nil {
				return nil, err
			}
			ticket, err := h.Submit(ctx, buf)
			if err != nil {
				return nil, err
			}
			outBuf, err := bh.WaitBuffer(ctx, ticket)
			runtime.KeepAlive(buf)
			if err != nil {
				return nil, err
			}
			defer func() { _ = outBuf.Free() }()
			var out []byte
			if err := outBuf.Read(func(view []byte) error {
				out = make([]byte, len(view))
				copy(out, view)
				return nil
			}); err != nil {
				return nil, err
			}
			return out, nil
		}
	}
	ticket, err := h.Submit(ctx, payload)
	if err != nil {
		return nil, err
	}
	return h.Wait(ctx, ticket)
}

type wireTrace [24]byte

func (t wireTrace) TraceID() (id [16]byte) { copy(id[:], t[:16]); return id }
func (t wireTrace) SpanID() (id [8]byte)   { copy(id[:], t[16:]); return id }

func requestContext(req request) (context.Context, context.CancelFunc) {
	ctx := context.Background()
	if req.Opcode != nil {
		ctx = gusset.ContextWithOpcode(ctx, *req.Opcode)
	}
	if req.Trace != nil {
		ctx = context.WithValue(ctx, gusset.SpanContextKey, wireTrace(*req.Trace))
	}
	if req.TimeoutNS > 0 {
		return context.WithTimeout(ctx, time.Duration(min(req.TimeoutNS, uint64(1<<63-1))))
	}
	return context.WithCancel(ctx)
}
