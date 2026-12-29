//go:build linux

package ipc

import (
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
	"unsafe"
)

const (
	efdCloexec  = syscall.O_CLOEXEC
	efdNonblock = syscall.O_NONBLOCK
)

// doorbell is a cross-process wakeup primitive backed by Linux eventfd.
// Wrapping the non-blocking eventfd in *os.File integrates Wait with Go's
// epoll netpoller so blocked readers park without pinning OS threads and wake
// immediately on Signal or Close.
type doorbell struct {
	f      *os.File
	fd     int
	closed atomic.Bool
	mu     sync.Mutex
	buf    [8]byte
}

func newDoorbellPair(name string) (host *doorbell, childFile *os.File, err error) {
	r1, _, errno := syscall.Syscall(syscall.SYS_EVENTFD2, 0, efdCloexec|efdNonblock, 0)
	if errno != 0 {
		return nil, nil, fmt.Errorf("ipc: eventfd2(%s): %w", name, errno)
	}
	fd := int(r1)
	// Duplicate the fd for the child process so host and child hold independent
	// descriptors pointing to the same kernel eventfd object. cmd.ExtraFiles
	// clears CLOEXEC on the child's inherited fd.
	childFD, err := syscall.Dup(fd)
	if err != nil {
		_ = syscall.Close(fd)
		return nil, nil, fmt.Errorf("ipc: dup eventfd(%s): %w", name, err)
	}
	syscall.CloseOnExec(childFD)

	hf := os.NewFile(uintptr(fd), "gusset-ipc-"+name)
	cf := os.NewFile(uintptr(childFD), "gusset-ipc-"+name+"-child")
	return &doorbell{f: hf, fd: fd}, cf, nil
}

func openDoorbell(fd int, name string) (*doorbell, error) {
	syscall.CloseOnExec(fd)
	if err := syscall.SetNonblock(fd, true); err != nil {
		return nil, fmt.Errorf("ipc: set nonblock on doorbell %s: %w", name, err)
	}
	f := os.NewFile(uintptr(fd), "gusset-ipc-"+name)
	return &doorbell{f: f, fd: fd}, nil
}

// Signal increments the eventfd counter by 1 without blocking.
func (d *doorbell) Signal() {
	if d == nil || d.closed.Load() {
		return
	}
	var one uint64 = 1
	// Use RawSyscall directly on the non-blocking eventfd to avoid runtime
	// entersyscall overhead on the hot path.
	for {
		_, _, errno := syscall.RawSyscall(
			syscall.SYS_WRITE,
			uintptr(d.fd),
			uintptr(unsafe.Pointer(&one)),
			8,
		)
		if errno == syscall.EINTR {
			continue
		}
		return
	}
}

// Wait blocks in Go's netpoller until the peer signals or Close is called.
func (d *doorbell) Wait() error {
	if d == nil || d.closed.Load() {
		return os.ErrClosed
	}
	_, err := d.f.Read(d.buf[:])
	return err
}

// Close closes the underlying eventfd, waking any goroutine blocked in Wait.
func (d *doorbell) Close() error {
	if d == nil {
		return nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed.Swap(true) {
		return nil
	}
	return d.f.Close()
}
