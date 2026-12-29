package ipc

import (
	"errors"
	"fmt"
	"log/slog"
	"math/bits"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"

	"github.com/bharathvbcr/gusset"
)

// EnvShmDir names the environment variable Start sets for the worker: the
// host-owned directory where POSIX shared-memory segment files are placed.
// Host owns directory creation and teardown so a crashed worker never leaks
// orphaned shared-memory files.
const EnvShmDir = "GUSSET_IPC_SHM_DIR"

// ShmDir returns the host-owned shared-memory directory passed to the worker.
func ShmDir() string {
	return os.Getenv(EnvShmDir)
}

const (
	// Buddy slab geometry: 4 KiB minimum block (page-aligned, so always 64-byte
	// aligned like gusset.Buffer) up to 64 MiB per pre-mapped sparse arena.
	// Untouched virtual pages in a sparse ftruncate+mmap consume 0 physical RAM.
	slabMinShift  = 12 // 4 KiB
	slabMaxShift  = 26 // 64 MiB
	slabOrders    = slabMaxShift - slabMinShift + 1
	slabArenaSize = 1 << slabMaxShift

	hostArena0Name = "h-arena-0.shm"
)

func sizeToOrder(n int) uint32 {
	if n <= 1<<slabMinShift {
		return 0
	}
	return uint32(bits.Len64(uint64(n-1)) - slabMinShift)
}

// buddyAlloc is a power-of-two buddy allocator over a single 64 MiB arena.
// All allocations are page-aligned (4 KiB multiple) and 0-syscall in steady state.
type buddyAlloc struct {
	free [slabOrders][]uint64
}

func newBuddyAlloc() buddyAlloc {
	var b buddyAlloc
	b.free[slabOrders-1] = []uint64{0}
	return b
}

func (b *buddyAlloc) alloc(order uint32) (uint64, bool) {
	if order >= slabOrders {
		return 0, false
	}
	k := order
	for k < slabOrders && len(b.free[k]) == 0 {
		k++
	}
	if k >= slabOrders {
		return 0, false
	}
	list := b.free[k]
	off := list[len(list)-1]
	b.free[k] = list[:len(list)-1]

	for k > order {
		k--
		buddy := off + (uint64(1) << (slabMinShift + k))
		b.free[k] = append(b.free[k], buddy)
	}
	return off, true
}

func (b *buddyAlloc) release(off uint64, order uint32) {
	for order < slabOrders-1 {
		buddy := off ^ (uint64(1) << (slabMinShift + order))
		list := b.free[order]
		found := -1
		for i, v := range list {
			if v == buddy {
				found = i
				break
			}
		}
		if found < 0 {
			break
		}
		last := len(list) - 1
		list[found] = list[last]
		b.free[order] = list[:last]
		if buddy < off {
			off = buddy
		}
		order++
	}
	b.free[order] = append(b.free[order], off)
}

// Buffer is a shared-memory payload buffer backed by a pre-mapped slab arena
// (page-aligned, so always 64-byte aligned like gusset.Buffer), an overflow
// mmap'd POSIX file segment, or Go heap memory for small results (ID == 0).
//
// Ownership rules:
//   - The host owns the backing mapping lifecycle and buffer budget.
//   - Bytes() returns nil once Freed, preventing use-after-unmap.
//   - Free() returns slab blocks to the allocator (or unmaps overflow segments)
//     and returns budget. Idempotent.
//   - A runtime.AddCleanup backstop releases forgotten buffers.
type Buffer struct {
	mu       sync.Mutex
	id       uint64
	pool     *shmPool
	respSlab *respSlab
	arena    uint64 // 0 = pre-mapped arena0, >0 = overflow file h-<arena>.shm
	offset   uint64
	order    uint32
	file     string // relative filename for overflow segments only
	data     []byte
	mapped   bool // true when data is an independent syscall.Mmap (overflow)
	hostSlab bool // true when backed by pool.arena0
	freed    atomic.Bool
	budgeted int64
	cleanup  runtime.Cleanup
}

type bufferCleanupInfo struct {
	pool     *shmPool
	respSlab *respSlab
	id       uint64
	offset   uint64
	order    uint32
	file     string
	data     []byte
	mapped   bool
	hostSlab bool
	budgeted int64
}

// Bytes returns the slice view of the buffer's memory, or nil if freed.
func (b *Buffer) Bytes() []byte {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.freed.Load() {
		return nil
	}
	return b.data
}

// ID returns the buffer's shared-memory id, or 0 for a heap-backed buffer.
func (b *Buffer) ID() uint64 {
	if b == nil || b.freed.Load() {
		return 0
	}
	return b.id
}

// Free releases the buffer's slab slot or unmaps its overflow segment and
// returns its byte charge to the host buffer budget. Idempotent.
func (b *Buffer) Free() error {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	if b.freed.Swap(true) {
		b.mu.Unlock()
		return nil
	}
	if b.mapped || b.hostSlab || b.respSlab != nil {
		b.cleanup.Stop()
	}
	data := b.data
	mapped := b.mapped
	hostSlab := b.hostSlab
	pool := b.pool
	rslab := b.respSlab
	id := b.id
	offset := b.offset
	order := b.order
	file := b.file
	charge := b.budgeted
	b.data = nil
	b.file = ""
	b.pool = nil
	b.respSlab = nil
	b.mu.Unlock()

	return releaseBufferResources(bufferCleanupInfo{
		pool:     pool,
		respSlab: rslab,
		id:       id,
		offset:   offset,
		order:    order,
		file:     file,
		data:     data,
		mapped:   mapped,
		hostSlab: hostSlab,
		budgeted: charge,
	})
}

func releaseBufferResources(info bufferCleanupInfo) error {
	var err error
	if info.hostSlab && info.pool != nil {
		info.pool.releaseSlabBlock(info.offset, info.order, info.budgeted)
		return nil
	}
	if info.respSlab != nil {
		info.respSlab.returnBlock(info.offset, info.order)
		info.respSlab.release()
		return nil
	}
	if info.mapped && len(info.data) > 0 {
		err = syscall.Munmap(info.data)
	}
	if info.pool != nil {
		info.pool.releaseSegment(info.id, info.file, info.budgeted)
	}
	return err
}

func releaseForgottenShmBuffer(info bufferCleanupInfo) {
	slog.Warn("ipc: Buffer was garbage collected without explicit Free()")
	_ = releaseBufferResources(info)
}

func shmTempBaseDir() string {
	// Prefer RAM-backed /dev/shm on Linux when writable to avoid ext4/overlayfs
	// writeback overhead on /tmp; fall back to os.TempDir() (e.g. macOS).
	if st, err := os.Stat("/dev/shm"); err == nil && st.IsDir() {
		return "/dev/shm"
	}
	return ""
}

// shmPool manages the host-owned pre-mapped request slab arena (Arena 0) and
// overflow segment files inside a private temporary directory, enforcing the
// host-side BufferBudget.
type shmPool struct {
	dir    string
	budget int64
	used   atomic.Int64
	nextID atomic.Uint64
	genSeq atomic.Uint64

	arena0     []byte
	arena0Refs atomic.Int64

	mu       sync.Mutex
	closed   bool
	buddy    buddyAlloc
	segments map[uint64]string // overflow id -> relative filename
}

func newShmPool(budget int64) (*shmPool, error) {
	base := shmTempBaseDir()
	dir, err := os.MkdirTemp(base, "gusset-ipc-shm-*")
	if err != nil && base != "" {
		dir, err = os.MkdirTemp("", "gusset-ipc-shm-*")
	}
	if err != nil {
		return nil, fmt.Errorf("ipc: create shm dir: %w", err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		_ = os.RemoveAll(dir)
		return nil, fmt.Errorf("ipc: chmod shm dir: %w", err)
	}

	arenaPath := filepath.Join(dir, hostArena0Name)
	f, err := os.OpenFile(arenaPath, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		_ = os.RemoveAll(dir)
		return nil, fmt.Errorf("ipc: create host slab arena: %w", err)
	}
	if err := f.Truncate(slabArenaSize); err != nil {
		_ = f.Close()
		_ = os.RemoveAll(dir)
		return nil, fmt.Errorf("ipc: size host slab arena: %w", err)
	}
	arena0, err := syscall.Mmap(int(f.Fd()), 0, slabArenaSize, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED)
	_ = f.Close()
	if err != nil {
		_ = os.RemoveAll(dir)
		return nil, fmt.Errorf("ipc: mmap host slab arena: %w", err)
	}

	p := &shmPool{
		dir:      dir,
		budget:   budget,
		arena0:   arena0,
		buddy:    newBuddyAlloc(),
		segments: make(map[uint64]string),
	}
	p.arena0Refs.Store(1)
	return p, nil
}

func (p *shmPool) reserveBudget(n int64) bool {
	if p.budget <= 0 {
		return true
	}
	for {
		cur := p.used.Load()
		if cur+n > p.budget {
			return false
		}
		if p.used.CompareAndSwap(cur, cur+n) {
			return true
		}
	}
}

func (p *shmPool) releaseBudget(n int64) {
	if n > 0 {
		p.used.Add(-n)
	}
}

func (p *shmPool) releaseArena0Ref() {
	if p.arena0Refs.Add(-1) == 0 && len(p.arena0) > 0 {
		_ = syscall.Munmap(p.arena0)
	}
}

func (p *shmPool) releaseSlabBlock(off uint64, order uint32, charge int64) {
	p.mu.Lock()
	if !p.closed {
		p.buddy.release(off, order)
	}
	p.mu.Unlock()
	p.releaseBudget(charge)
	p.releaseArena0Ref()
}

func (p *shmPool) allocBuffer(n int) (*Buffer, error) {
	if n <= 0 {
		return nil, &gusset.Error{Code: gusset.ErrBadArg.Code, Msg: "buffer size must be greater than zero"}
	}
	if n > gusset.MaxBufferBytes {
		return nil, &gusset.Error{Code: gusset.ErrBadArg.Code, Msg: fmt.Sprintf("buffer size exceeds maximum %d bytes", gusset.MaxBufferBytes)}
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil, gusset.ErrClosed
	}
	p.mu.Unlock()

	var charge int64
	if p.budget > 0 {
		if !p.reserveBudget(int64(n)) {
			return nil, gusset.ErrBufferBudget
		}
		charge = int64(n)
	}

	// Fast path: allocate from pre-mapped host slab Arena 0 (0 syscalls).
	if n <= slabArenaSize {
		order := sizeToOrder(n)
		p.mu.Lock()
		if p.closed {
			p.mu.Unlock()
			p.releaseBudget(charge)
			return nil, gusset.ErrClosed
		}
		if off, ok := p.buddy.alloc(order); ok {
			p.arena0Refs.Add(1)
			p.mu.Unlock()
			id := p.nextID.Add(1)
			view := p.arena0[off : off+uint64(n)]
			buf := &Buffer{
				id:       id,
				pool:     p,
				arena:    0,
				offset:   off,
				order:    order,
				data:     view,
				hostSlab: true,
				budgeted: charge,
			}
			buf.cleanup = runtime.AddCleanup(buf, releaseForgottenShmBuffer, bufferCleanupInfo{
				pool:     p,
				id:       id,
				offset:   off,
				order:    order,
				hostSlab: true,
				budgeted: charge,
			})
			return buf, nil
		}
		p.mu.Unlock()
	}

	// Overflow path: payloads > 64 MiB (up to MaxBufferBytes) or when Arena 0
	// is saturated allocate a dedicated segment file.
	id := p.nextID.Add(1)
	name := fmt.Sprintf("h-%d.shm", id)
	fullPath := filepath.Join(p.dir, name)

	f, err := os.OpenFile(fullPath, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		p.releaseBudget(charge)
		return nil, fmt.Errorf("ipc: create shm segment: %w", err)
	}
	if err := f.Truncate(int64(n)); err != nil {
		_ = f.Close()
		_ = os.Remove(fullPath)
		p.releaseBudget(charge)
		return nil, fmt.Errorf("ipc: size shm segment: %w", err)
	}
	data, err := syscall.Mmap(int(f.Fd()), 0, n, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED)
	_ = f.Close()
	if err != nil {
		_ = os.Remove(fullPath)
		p.releaseBudget(charge)
		return nil, fmt.Errorf("ipc: mmap shm segment: %w", err)
	}

	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		_ = syscall.Munmap(data)
		_ = os.Remove(fullPath)
		p.releaseBudget(charge)
		return nil, gusset.ErrClosed
	}
	p.segments[id] = name
	p.mu.Unlock()

	buf := &Buffer{
		id:       id,
		pool:     p,
		arena:    id,
		offset:   0,
		file:     name,
		data:     data,
		mapped:   true,
		budgeted: charge,
	}
	buf.cleanup = runtime.AddCleanup(buf, releaseForgottenShmBuffer, bufferCleanupInfo{
		pool:     p,
		id:       id,
		file:     name,
		data:     data,
		mapped:   true,
		budgeted: charge,
	})
	return buf, nil
}

// adoptBytes writes raw bytes into a host-owned shm buffer (used when bridging
// an in-process *gusset.Buffer or foreign *Buffer onto IPC).
func (p *shmPool) adoptBytes(src []byte) (*Buffer, error) {
	buf, err := p.allocBuffer(len(src))
	if err != nil {
		return nil, err
	}
	copy(buf.Bytes(), src)
	return buf, nil
}

// openWorkerShm validates a worker-created overflow shmRef, maps its contents
// into a host *Buffer (not charged against NewBuffer budget, matching gusset's
// WaitBuffer rule), and immediately unlinks the file.
func (p *shmPool) openWorkerShm(ref *shmRef) (*Buffer, error) {
	if ref == nil {
		return nil, errors.New("ipc: nil shm reference")
	}
	if err := validateShmName(ref.File); err != nil {
		return nil, err
	}
	if ref.Len < 0 || ref.Len > gusset.MaxBufferBytes {
		return nil, fmt.Errorf("ipc: invalid shm length %d", ref.Len)
	}
	fullPath := filepath.Join(p.dir, ref.File)
	defer func() { _ = os.Remove(fullPath) }()

	if ref.Len == 0 {
		return &Buffer{data: []byte{}}, nil
	}
	f, err := os.OpenFile(fullPath, os.O_RDONLY, 0)
	if err != nil {
		return nil, fmt.Errorf("ipc: open worker shm %q: %w", ref.File, err)
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("ipc: stat worker shm %q: %w", ref.File, err)
	}
	if info.Size() < int64(ref.Len) {
		_ = f.Close()
		return nil, fmt.Errorf("ipc: worker shm %q size %d < declared %d", ref.File, info.Size(), ref.Len)
	}
	data, err := syscall.Mmap(int(f.Fd()), 0, ref.Len, syscall.PROT_READ, syscall.MAP_SHARED)
	_ = f.Close()
	if err != nil {
		return nil, fmt.Errorf("ipc: mmap worker shm %q: %w", ref.File, err)
	}
	id := p.nextID.Add(1)
	buf := &Buffer{
		id:     id,
		pool:   p,
		data:   data,
		mapped: true,
	}
	buf.cleanup = runtime.AddCleanup(buf, releaseForgottenShmBuffer, bufferCleanupInfo{
		pool:   p,
		id:     id,
		data:   data,
		mapped: true,
	})
	return buf, nil
}

// readWorkerShmBytes reads a worker-created overflow shmRef into a Go []byte
// slice and unlinks the segment file immediately.
func (p *shmPool) readWorkerShmBytes(ref *shmRef) ([]byte, error) {
	buf, err := p.openWorkerShm(ref)
	if err != nil {
		return nil, err
	}
	defer func() { _ = buf.Free() }()
	view := buf.Bytes()
	out := make([]byte, len(view))
	copy(out, view)
	return out, nil
}

func (p *shmPool) releaseSegment(id uint64, file string, charge int64) {
	p.mu.Lock()
	if file == "" {
		file = p.segments[id]
	}
	delete(p.segments, id)
	p.mu.Unlock()
	if file != "" {
		_ = os.Remove(filepath.Join(p.dir, file))
	}
	p.releaseBudget(charge)
}

// cleanupWorkerFiles removes any leftover worker-created overflow shm files
// (prefixed "w-<pid>-") without disturbing caller-held host buffers.
func (p *shmPool) cleanupWorkerFiles(prefix string) {
	if p == nil || p.dir == "" || prefix == "" {
		return
	}
	entries, err := os.ReadDir(p.dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), prefix) {
			_ = os.Remove(filepath.Join(p.dir, e.Name()))
		}
	}
}

// close removes the entire shm directory and marks the pool closed. Any
// already-mmap'd Buffer keeps valid pages until Munmap (POSIX unlink semantics)
// while zero files remain on disk.
func (p *shmPool) close() {
	if p == nil {
		return
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	p.segments = nil
	p.mu.Unlock()
	_ = os.RemoveAll(p.dir)
	p.releaseArena0Ref()
}

func validateShmName(name string) error {
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\`) || strings.Contains(name, "..") {
		return fmt.Errorf("ipc: invalid shm segment name %q", name)
	}
	return nil
}

// respSlab is a host-side read-only mapping of a worker generation's response
// slab (w-slab-<gen>.shm). It is reference-counted so caller-held *Buffer
// slices returned by WaitBuffer remain valid even if the worker is SIGKILLed
// and a new generation starts, and is only munmapped once all references drop.
type respSlab struct {
	path     string
	data     []byte
	refCount atomic.Int64

	freeMu      sync.Mutex
	ring        *shmRing // nil after generation teardown
	pendingFree []freeSlot
}

func createRespSlab(dir, name string, ring *shmRing) (*respSlab, error) {
	fullPath := filepath.Join(dir, name)
	f, err := os.OpenFile(fullPath, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, fmt.Errorf("ipc: create resp slab: %w", err)
	}
	if err := f.Truncate(slabArenaSize); err != nil {
		_ = f.Close()
		_ = os.Remove(fullPath)
		return nil, fmt.Errorf("ipc: size resp slab: %w", err)
	}
	data, err := syscall.Mmap(int(f.Fd()), 0, slabArenaSize, syscall.PROT_READ, syscall.MAP_SHARED)
	_ = f.Close()
	if err != nil {
		_ = os.Remove(fullPath)
		return nil, fmt.Errorf("ipc: mmap resp slab: %w", err)
	}
	rs := &respSlab{
		path: fullPath,
		data: data,
		ring: ring,
	}
	rs.refCount.Store(1)
	return rs, nil
}

func (rs *respSlab) acquire() {
	rs.refCount.Add(1)
}

func (rs *respSlab) release() {
	if rs == nil {
		return
	}
	if rs.refCount.Add(-1) == 0 && len(rs.data) > 0 {
		_ = syscall.Munmap(rs.data)
	}
}

// detachRing unlinks the backing file, detaches from the generation's ring so
// late Buffer.Free() calls never touch an unmapped ring, and drops the
// generation's own reference.
func (rs *respSlab) detachRing() {
	if rs == nil {
		return
	}
	rs.freeMu.Lock()
	rs.ring = nil
	rs.pendingFree = nil
	rs.freeMu.Unlock()
	if rs.path != "" {
		_ = os.Remove(rs.path)
	}
	rs.release()
}

// returnBlock pushes a freed response slab block onto the generation's
// lock-free freeRing so the worker can reuse the pages with zero syscalls.
func (rs *respSlab) returnBlock(off uint64, order uint32) {
	if rs == nil {
		return
	}
	rs.freeMu.Lock()
	defer rs.freeMu.Unlock()
	r := rs.ring
	if r == nil {
		return
	}
	head := r.hdr.freeHead.Load()
	tail := r.hdr.freeTail.Load()

	// Drain any previously queued overflow frees first.
	for len(rs.pendingFree) > 0 && head-tail < uint64(ringFreeCap) {
		slot := rs.pendingFree[0]
		rs.pendingFree = rs.pendingFree[1:]
		r.free[head&ringFreeMask] = slot
		head++
	}
	if head-tail < uint64(ringFreeCap) {
		r.free[head&ringFreeMask] = freeSlot{offset: off, order: order}
		head++
	} else {
		rs.pendingFree = append(rs.pendingFree, freeSlot{offset: off, order: order})
	}
	r.hdr.freeHead.Store(head)
}

// wrapBuffer returns a zero-copy *Buffer over a validated range in respSlab.
func (rs *respSlab) wrapBuffer(pool *shmPool, off, length uint64) (*Buffer, error) {
	if rs == nil {
		return nil, errors.New("ipc: response slab is not configured")
	}
	if length == 0 {
		return &Buffer{data: []byte{}}, nil
	}
	if length > gusset.MaxBufferBytes || off > uint64(len(rs.data)) || length > uint64(len(rs.data))-off {
		return nil, fmt.Errorf("ipc: response slab bounds [%d:%d] outside %d", off, off+length, len(rs.data))
	}
	if off&((1<<slabMinShift)-1) != 0 {
		return nil, fmt.Errorf("ipc: response slab offset %d is not page-aligned", off)
	}
	order := sizeToOrder(int(length))
	rs.acquire()
	id := pool.nextID.Add(1)
	buf := &Buffer{
		id:       id,
		respSlab: rs,
		offset:   off,
		order:    order,
		data:     rs.data[off : off+length],
	}
	buf.cleanup = runtime.AddCleanup(buf, releaseForgottenShmBuffer, bufferCleanupInfo{
		respSlab: rs,
		id:       id,
		offset:   off,
		order:    order,
	})
	return buf, nil
}

// readBytes copies a validated response slab range into a Go []byte and
// immediately returns the slab block to the worker.
func (rs *respSlab) readBytes(off, length uint64) ([]byte, error) {
	if rs == nil {
		return nil, errors.New("ipc: response slab is not configured")
	}
	if length == 0 {
		return nil, nil
	}
	if length > gusset.MaxBufferBytes || off > uint64(len(rs.data)) || length > uint64(len(rs.data))-off {
		return nil, fmt.Errorf("ipc: response slab bounds [%d:%d] outside %d", off, off+length, len(rs.data))
	}
	if off&((1<<slabMinShift)-1) != 0 {
		return nil, fmt.Errorf("ipc: response slab offset %d is not page-aligned", off)
	}
	order := sizeToOrder(int(length))
	out := make([]byte, length)
	copy(out, rs.data[off:off+length])
	rs.returnBlock(off, order)
	return out, nil
}

// workerArenaCache caches read-only mmaps of host request arenas on the worker.
// Arena 0 (h-arena-0.shm) is mapped once for the worker's lifetime so every
// request payload <= 64 MiB is read with zero syscalls and zero Go allocations.
type workerArenaCache struct {
	shmDir string
	arena0 []byte
}

func openWorkerArenaCache(shmDir string) (*workerArenaCache, error) {
	if shmDir == "" {
		return nil, errors.New("ipc: worker missing GUSSET_IPC_SHM_DIR")
	}
	fullPath := filepath.Join(shmDir, hostArena0Name)
	f, err := os.OpenFile(fullPath, os.O_RDONLY, 0)
	if err != nil {
		return nil, fmt.Errorf("ipc: worker open host arena 0: %w", err)
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("ipc: worker stat host arena 0: %w", err)
	}
	if info.Size() < slabArenaSize {
		_ = f.Close()
		return nil, fmt.Errorf("ipc: worker host arena 0 size %d < %d", info.Size(), slabArenaSize)
	}
	data, err := syscall.Mmap(int(f.Fd()), 0, slabArenaSize, syscall.PROT_READ, syscall.MAP_SHARED)
	_ = f.Close()
	if err != nil {
		return nil, fmt.Errorf("ipc: worker mmap host arena 0: %w", err)
	}
	return &workerArenaCache{shmDir: shmDir, arena0: data}, nil
}

func (c *workerArenaCache) close() {
	if c == nil {
		return
	}
	if len(c.arena0) > 0 {
		_ = syscall.Munmap(c.arena0)
		c.arena0 = nil
	}
}

// borrow returns a read-only slice over the host request payload and a cleanup
// func (nil on the Arena 0 fast path, Munmap on overflow segments).
func (c *workerArenaCache) borrow(arena, off, length uint64) ([]byte, func(), error) {
	if length == 0 {
		return nil, nil, nil
	}
	if length > gusset.MaxBufferBytes {
		return nil, nil, fmt.Errorf("ipc: invalid shm length %d", length)
	}
	if arena == 0 {
		if off > uint64(len(c.arena0)) || length > uint64(len(c.arena0))-off {
			return nil, nil, fmt.Errorf("ipc: request slab bounds [%d:%d] outside %d", off, off+length, len(c.arena0))
		}
		return c.arena0[off : off+length], nil, nil
	}
	// Overflow segment file h-<arena>.shm
	name := fmt.Sprintf("h-%d.shm", arena)
	fullPath := filepath.Join(c.shmDir, name)
	f, err := os.OpenFile(fullPath, os.O_RDONLY, 0)
	if err != nil {
		return nil, nil, fmt.Errorf("ipc: worker open overflow shm %q: %w", name, err)
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, fmt.Errorf("ipc: worker stat overflow shm %q: %w", name, err)
	}
	if info.Size() < int64(off+length) {
		_ = f.Close()
		return nil, nil, fmt.Errorf("ipc: worker overflow shm %q size %d < %d", name, info.Size(), off+length)
	}
	data, err := syscall.Mmap(int(f.Fd()), 0, int(off+length), syscall.PROT_READ, syscall.MAP_SHARED)
	_ = f.Close()
	if err != nil {
		return nil, nil, fmt.Errorf("ipc: worker mmap overflow shm %q: %w", name, err)
	}
	return data[off : off+length], func() { _ = syscall.Munmap(data) }, nil
}

// workerRespSlab manages the worker's writable mapping of w-slab-<gen>.shm and
// reclaims blocks returned by the host through ring.free.
type workerRespSlab struct {
	mu    sync.Mutex
	data  []byte
	buddy buddyAlloc
	ring  *shmRing
}

func openWorkerRespSlab(shmDir, name string, ring *shmRing) (*workerRespSlab, error) {
	if err := validateShmName(name); err != nil {
		return nil, err
	}
	fullPath := filepath.Join(shmDir, name)
	f, err := os.OpenFile(fullPath, os.O_RDWR, 0)
	if err != nil {
		return nil, fmt.Errorf("ipc: worker open resp slab %q: %w", name, err)
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("ipc: worker stat resp slab %q: %w", name, err)
	}
	if info.Size() < slabArenaSize {
		_ = f.Close()
		return nil, fmt.Errorf("ipc: worker resp slab %q size %d < %d", name, info.Size(), slabArenaSize)
	}
	data, err := syscall.Mmap(int(f.Fd()), 0, slabArenaSize, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED)
	_ = f.Close()
	if err != nil {
		return nil, fmt.Errorf("ipc: worker mmap resp slab %q: %w", name, err)
	}
	return &workerRespSlab{
		data:  data,
		buddy: newBuddyAlloc(),
		ring:  ring,
	}, nil
}

func (ws *workerRespSlab) close() {
	if ws == nil {
		return
	}
	ws.mu.Lock()
	defer ws.mu.Unlock()
	if len(ws.data) > 0 {
		_ = syscall.Munmap(ws.data)
		ws.data = nil
	}
}

// drainFreeLocked reclaims any response slab blocks returned by the host.
func (ws *workerRespSlab) drainFreeLocked() {
	head := ws.ring.hdr.freeHead.Load()
	tail := ws.ring.hdr.freeTail.Load()
	if head == tail || head-tail > uint64(ringFreeCap) {
		return
	}
	for tail < head {
		slot := ws.ring.free[tail&ringFreeMask]
		if slot.order < slabOrders && slot.offset < slabArenaSize && (slot.offset&((1<<slabMinShift)-1)) == 0 {
			ws.buddy.release(slot.offset, slot.order)
		}
		tail++
	}
	ws.ring.hdr.freeTail.Store(tail)
}

// alloc reserves a writable slice of size n inside w-slab-<gen>.shm.
// Returns (slice, offset, order, ok). When ok is false (e.g. n > 64 MiB or
// slab saturated), the caller falls back to an overflow worker shm file.
func (ws *workerRespSlab) alloc(n int) ([]byte, uint64, uint32, bool) {
	if ws == nil || n <= 0 || n > slabArenaSize {
		return nil, 0, 0, false
	}
	order := sizeToOrder(n)
	ws.mu.Lock()
	ws.drainFreeLocked()
	off, ok := ws.buddy.alloc(order)
	ws.mu.Unlock()
	if !ok {
		return nil, 0, 0, false
	}
	return ws.data[off : off+uint64(n)], off, order, true
}

func (ws *workerRespSlab) releaseLocal(off uint64, order uint32) {
	if ws == nil {
		return
	}
	ws.mu.Lock()
	ws.buddy.release(off, order)
	ws.mu.Unlock()
}

// workerReadShm reads a host-created shm segment inside shmDir (legacy pipe fallback).
func workerReadShm(shmDir string, ref *shmRef) ([]byte, error) {
	if shmDir == "" {
		return nil, errors.New("ipc: worker received shm request without GUSSET_IPC_SHM_DIR")
	}
	if err := validateShmName(ref.File); err != nil {
		return nil, err
	}
	if ref.Len < 0 || ref.Len > gusset.MaxBufferBytes {
		return nil, fmt.Errorf("ipc: invalid shm length %d", ref.Len)
	}
	if ref.Len == 0 {
		return nil, nil
	}
	fullPath := filepath.Join(shmDir, ref.File)
	f, err := os.OpenFile(fullPath, os.O_RDONLY, 0)
	if err != nil {
		return nil, fmt.Errorf("ipc: worker open shm %q: %w", ref.File, err)
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("ipc: worker stat shm %q: %w", ref.File, err)
	}
	if info.Size() < int64(ref.Len) {
		return nil, fmt.Errorf("ipc: worker shm %q size %d < declared %d", ref.File, info.Size(), ref.Len)
	}
	data, err := syscall.Mmap(int(f.Fd()), 0, ref.Len, syscall.PROT_READ, syscall.MAP_SHARED)
	if err != nil {
		return nil, fmt.Errorf("ipc: worker mmap shm %q: %w", ref.File, err)
	}
	out := make([]byte, ref.Len)
	copy(out, data)
	_ = syscall.Munmap(data)
	return out, nil
}

// workerWriteShm writes a large overflow response payload into a new file
// inside shmDir and returns its shmRef.
func workerWriteShm(shmDir string, pid int, seq uint64, payload []byte) (*shmRef, error) {
	name := fmt.Sprintf("w-%d-%d.shm", pid, seq)
	fullPath := filepath.Join(shmDir, name)
	f, err := os.OpenFile(fullPath, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, fmt.Errorf("ipc: worker create shm: %w", err)
	}
	if len(payload) > 0 {
		if err := f.Truncate(int64(len(payload))); err != nil {
			_ = f.Close()
			_ = os.Remove(fullPath)
			return nil, fmt.Errorf("ipc: worker size shm: %w", err)
		}
		mapped, err := syscall.Mmap(int(f.Fd()), 0, len(payload), syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED)
		if err != nil {
			_ = f.Close()
			_ = os.Remove(fullPath)
			return nil, fmt.Errorf("ipc: worker mmap shm: %w", err)
		}
		copy(mapped, payload)
		_ = syscall.Munmap(mapped)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(fullPath)
		return nil, err
	}
	return &shmRef{File: name, Len: len(payload)}, nil
}

// newHeapBuffer wraps small Go-heap bytes into a *Buffer with ID 0.
func newHeapBuffer(data []byte) *Buffer {
	cp := make([]byte, len(data))
	copy(cp, data)
	return &Buffer{data: cp}
}
