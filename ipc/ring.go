package ipc

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"unsafe"

	"github.com/bharathvbcr/gusset"
	"github.com/bharathvbcr/gusset/internal/ffi"
)

const (
	// EnvRingFile names the generation's shared-memory ring file inside EnvShmDir.
	envRingFile = "GUSSET_IPC_RING_FILE"
	// EnvRespSlabFile names the generation's shared-memory response slab file inside EnvShmDir.
	envRespSlabFile = "GUSSET_IPC_RESP_SLAB_FILE"
	// EnvReqDoorbellFD names the worker's request wakeup doorbell descriptor.
	envReqDoorbellFD = "GUSSET_IPC_REQ_DOORBELL_FD"
	// EnvRespDoorbellFD names the worker's response wakeup doorbell descriptor.
	envRespDoorbellFD = "GUSSET_IPC_RESP_DOORBELL_FD"
)

const (
	ringMagic   uint64 = 0x4755535345545234 // "GUSSETR4"
	ringVersion uint32 = 4

	// Ring capacities (powers of two). 2048 exceeds gusset.MaxPoolSize (1024),
	// so bounded in-flight requests + concurrent cancels never stall on ring space.
	ringReqCap  uint32 = 2048
	ringRespCap uint32 = 2048
	ringFreeCap uint32 = 2048

	ringReqMask  uint64 = uint64(ringReqCap - 1)
	ringRespMask uint64 = uint64(ringRespCap - 1)
	ringFreeMask uint64 = uint64(ringFreeCap - 1)

	ringHeaderSize = 512
	ringSlotSize   = 128 + maxInlineInput // 4224 bytes (66 cache lines)
	ringFreeSize   = 16
)

const (
	ringOpSubmit uint32 = 1
	ringOpCancel uint32 = 2
)

const (
	reqFlagHasOpcode uint32 = 1 << 0
	reqFlagHasTrace  uint32 = 1 << 1
	reqFlagHasSlab   uint32 = 1 << 2
)

const (
	respStatusOK    uint32 = 0
	respStatusError uint32 = 1
)

const (
	respFlagHasSlab uint32 = 1 << 0
)

const (
	ringErrKindFFI      uint32 = 0
	ringErrKindClosed   uint32 = 1
	ringErrKindShutdown uint32 = 2
	ringErrKindDeadline uint32 = 3
	ringErrKindCanceled uint32 = 4
	ringErrKindOther    uint32 = 5
)

// ringHeader sits at offset 0 of the generation's shared-memory ring file.
// Producer and consumer indices are separated onto distinct 64-byte cache lines
// to avoid false sharing across host and worker processes. All cross-process
// atomic fields are 8-byte aligned uint64 atomics safe on amd64 and arm64.
type ringHeader struct {
	// Cache line 0 (0..63): immutable metadata
	magic      uint64
	version    uint32
	reqCap     uint32
	respCap    uint32
	freeCap    uint32
	slotSize   uint32
	_padMeta0  uint32
	reqOffset  uint64
	respOffset uint64
	freeOffset uint64
	_padMeta1  [8]byte

	// Cache line 1 (64..127): request producer (host-written)
	reqHead    atomic.Uint64
	hostClosed atomic.Uint64
	_padCL1    [48]byte

	// Cache line 2 (128..191): request consumer (worker-written)
	reqTail        atomic.Uint64
	workerSleeping atomic.Uint64
	_padCL2        [48]byte

	// Cache line 3 (192..255): response producer (worker-written)
	respHead     atomic.Uint64
	workerClosed atomic.Uint64
	_padCL3      [48]byte

	// Cache line 4 (256..319): response consumer (host-written)
	respTail     atomic.Uint64
	hostSleeping atomic.Uint64
	_padCL4      [48]byte

	// Cache line 5 (320..383): response-slab free ring producer (host-written)
	freeHead atomic.Uint64
	_padCL5  [56]byte

	// Cache line 6 (384..447): response-slab free ring consumer (worker-written)
	freeTail atomic.Uint64
	_padCL6  [56]byte

	// Cache line 7 (448..511): reserved
	_padCL7 [64]byte
}

// reqSlot is a fixed-size binary request ring entry (4224 bytes, 64-byte aligned).
type reqSlot struct {
	ticketID   uint64
	timeoutNS  uint64
	op         uint32
	flags      uint32
	opcode     uint32
	inlineLen  uint32
	trace      [24]byte
	slabArena  uint64
	slabOffset uint64
	slabLen    uint64
	_pad       [48]byte
	inline     [maxInlineInput]byte
}

// respSlot is a fixed-size binary response ring entry (4224 bytes, 64-byte aligned).
type respSlot struct {
	ticketID    uint64
	status      uint32
	flags       uint32
	inlineLen   uint32
	errCode     int32
	errFFIKind  uint32
	errDomain   uint32
	errLine     int32
	errSentMask uint32
	errKind     uint32
	errFileLen  uint32
	errMsgLen   uint32
	_pad0       uint32
	slabArena   uint64
	slabOffset  uint64
	slabLen     uint64
	_pad1       [48]byte
	inline      [maxInlineInput]byte
}

// freeSlot returns a worker response-slab block back to the worker for reuse.
type freeSlot struct {
	offset uint64
	order  uint32
	_pad   uint32
}

// Compile-time layout assertions.
var (
	_ [ringHeaderSize]byte = [unsafe.Sizeof(ringHeader{})]byte{}
	_ [ringSlotSize]byte   = [unsafe.Sizeof(reqSlot{})]byte{}
	_ [ringSlotSize]byte   = [unsafe.Sizeof(respSlot{})]byte{}
	_ [ringFreeSize]byte   = [unsafe.Sizeof(freeSlot{})]byte{}
)

const (
	ringReqOffset  = ringHeaderSize
	ringRespOffset = ringReqOffset + int(ringReqCap)*ringSlotSize
	ringFreeOffset = ringRespOffset + int(ringRespCap)*ringSlotSize
	ringTotalSize  = ringFreeOffset + int(ringFreeCap)*ringFreeSize
)

// shmRing is a mapped view of the generation's shared-memory ring file.
type shmRing struct {
	path string
	data []byte
	hdr  *ringHeader
	reqs []reqSlot
	resp []respSlot
	free []freeSlot

	closed atomic.Bool
}

func createShmRing(dir, name string) (*shmRing, error) {
	fullPath := filepath.Join(dir, name)
	f, err := os.OpenFile(fullPath, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, fmt.Errorf("ipc: create ring shm: %w", err)
	}
	if err := f.Truncate(int64(ringTotalSize)); err != nil {
		_ = f.Close()
		_ = os.Remove(fullPath)
		return nil, fmt.Errorf("ipc: size ring shm: %w", err)
	}
	data, err := syscall.Mmap(int(f.Fd()), 0, ringTotalSize, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED)
	_ = f.Close()
	if err != nil {
		_ = os.Remove(fullPath)
		return nil, fmt.Errorf("ipc: mmap ring shm: %w", err)
	}
	r := mapShmRing(fullPath, data)
	r.hdr.magic = ringMagic
	r.hdr.version = ringVersion
	r.hdr.reqCap = ringReqCap
	r.hdr.respCap = ringRespCap
	r.hdr.freeCap = ringFreeCap
	r.hdr.slotSize = ringSlotSize
	r.hdr.reqOffset = uint64(ringReqOffset)
	r.hdr.respOffset = uint64(ringRespOffset)
	r.hdr.freeOffset = uint64(ringFreeOffset)
	return r, nil
}

func openShmRing(dir, name string) (*shmRing, error) {
	if err := validateShmName(name); err != nil {
		return nil, err
	}
	fullPath := filepath.Join(dir, name)
	f, err := os.OpenFile(fullPath, os.O_RDWR, 0)
	if err != nil {
		return nil, fmt.Errorf("ipc: worker open ring shm %q: %w", name, err)
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("ipc: worker stat ring shm %q: %w", name, err)
	}
	if info.Size() < int64(ringTotalSize) {
		_ = f.Close()
		return nil, fmt.Errorf("ipc: worker ring shm %q size %d < %d", name, info.Size(), ringTotalSize)
	}
	data, err := syscall.Mmap(int(f.Fd()), 0, ringTotalSize, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED)
	_ = f.Close()
	if err != nil {
		return nil, fmt.Errorf("ipc: worker mmap ring shm %q: %w", name, err)
	}
	r := mapShmRing(fullPath, data)
	if r.hdr.magic != ringMagic || r.hdr.version != ringVersion {
		_ = syscall.Munmap(data)
		return nil, fmt.Errorf("ipc: ring shm magic/version mismatch (%#x v%d)", r.hdr.magic, r.hdr.version)
	}
	if r.hdr.reqCap != ringReqCap || r.hdr.respCap != ringRespCap || r.hdr.freeCap != ringFreeCap || r.hdr.slotSize != ringSlotSize {
		_ = syscall.Munmap(data)
		return nil, errors.New("ipc: ring shm geometry mismatch")
	}
	return r, nil
}

func mapShmRing(path string, data []byte) *shmRing {
	return &shmRing{
		path: path,
		data: data,
		hdr:  (*ringHeader)(unsafe.Pointer(&data[0])),
		reqs: unsafe.Slice((*reqSlot)(unsafe.Pointer(&data[ringReqOffset])), ringReqCap),
		resp: unsafe.Slice((*respSlot)(unsafe.Pointer(&data[ringRespOffset])), ringRespCap),
		free: unsafe.Slice((*freeSlot)(unsafe.Pointer(&data[ringFreeOffset])), ringFreeCap),
	}
}

func (r *shmRing) close(unlink bool) {
	if r == nil || r.closed.Swap(true) {
		return
	}
	if len(r.data) > 0 {
		_ = syscall.Munmap(r.data)
	}
	if unlink && r.path != "" {
		_ = os.Remove(r.path)
	}
}

// encodeRingError packs err into a respSlot without heap allocations on the
// common path, preserving every wireSentinels match, FFIKind, DomainCode,
// File, and Line.
func encodeRingError(slot *respSlot, err error) {
	slot.status = respStatusError
	slot.flags = 0
	slot.slabArena = 0
	slot.slabOffset = 0
	slot.slabLen = 0
	slot.errCode = 0
	slot.errFFIKind = 0
	slot.errDomain = 0
	slot.errLine = 0
	slot.errSentMask = 0
	slot.errKind = ringErrKindOther
	slot.errFileLen = 0
	slot.errMsgLen = 0
	slot.inlineLen = 0

	if err == nil {
		return
	}
	var mask uint32
	for i, s := range wireSentinels {
		if i < 32 && errors.Is(err, s.err) {
			mask |= 1 << uint(i)
		}
	}
	slot.errSentMask = mask

	var file, msg string
	if fe, ok := errors.AsType[*gusset.Error](err); ok {
		slot.errKind = ringErrKindFFI
		slot.errCode = int32(fe.Code)
		slot.errFFIKind = ffi.ErrorKind(fe)
		slot.errDomain = fe.DomainCode
		slot.errLine = int32(fe.Line)
		file = fe.File
		msg = fe.Msg
	} else {
		msg = err.Error()
		switch {
		case errors.Is(err, gusset.ErrClosed):
			slot.errKind = ringErrKindClosed
		case errors.Is(err, gusset.ErrShutdown):
			slot.errKind = ringErrKindShutdown
		case errors.Is(err, context.DeadlineExceeded):
			slot.errKind = ringErrKindDeadline
		case errors.Is(err, context.Canceled):
			slot.errKind = ringErrKindCanceled
		default:
			slot.errKind = ringErrKindOther
		}
	}

	// Pack file + msg into slot.inline (up to maxInlineInput bytes).
	avail := maxInlineInput
	fLen := min(len(file), avail)
	copy(slot.inline[:fLen], file[:fLen])
	avail -= fLen
	mLen := min(len(msg), avail)
	copy(slot.inline[fLen:fLen+mLen], msg[:mLen])

	slot.errFileLen = uint32(fLen)
	slot.errMsgLen = uint32(mLen)
	slot.inlineLen = uint32(fLen + mLen)
}

// decodeRingError reconstructs a host-side error from a validated respSlot.
func decodeRingError(slot *respSlot) error {
	fLen := int(slot.errFileLen)
	mLen := int(slot.errMsgLen)
	if fLen < 0 || mLen < 0 || fLen+mLen > maxInlineInput {
		return &gusset.Error{
			Code: gusset.ErrPoisoned.Code,
			Msg:  "ipc: corrupt error bounds in response ring slot",
		}
	}
	file := string(slot.inline[:fLen])
	msg := string(slot.inline[fLen : fLen+mLen])

	var causes []error
	mask := slot.errSentMask
	for i, s := range wireSentinels {
		if i < 32 && (mask&(1<<uint(i))) != 0 {
			causes = append(causes, s.err)
		}
	}
	if slot.errKind != ringErrKindFFI {
		if len(causes) == 0 {
			switch slot.errKind {
			case ringErrKindClosed:
				causes = append(causes, gusset.ErrClosed)
			case ringErrKindShutdown:
				causes = append(causes, gusset.ErrShutdown)
			case ringErrKindDeadline:
				causes = append(causes, context.DeadlineExceeded)
			case ringErrKindCanceled:
				causes = append(causes, context.Canceled)
			}
		}
		return &remoteMultiError{msg: msg, errs: causes}
	}
	fe := ffi.NewError(int(slot.errCode), slot.errFFIKind, msg, file, int(slot.errLine))
	fe.DomainCode = slot.errDomain
	var extra []error
	for _, c := range causes {
		if !errors.Is(fe, c) {
			extra = append(extra, c)
		}
	}
	if len(extra) == 0 {
		return fe
	}
	return &remoteMultiError{msg: fe.Error(), errs: append(extra, fe)}
}
