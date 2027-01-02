//go:build !linux

package ipc

import (
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
)

// doorbell is a cross-process wakeup primitive backed by a POSIX pipe on
// non-Linux Unix systems (e.g. macOS). The read end integrates with Go's
// kqueue netpoller and the write end is non-blocking so Signal never blocks.
type doorbell struct {
	rd     *os.File
	wr     *os.File
	wrFD   int
	closed atomic.Bool
	mu     sync.Mutex
	buf    [64]byte
}

// newDoorbellPair creates a directional pipe doorbell.
// For request wakeup ("req"): host signals (wr), child waits (rd).
// For response wakeup ("resp"): child signals (wr), host waits (rd).
func newDoorbellPair(name string) (host *doorbell, childFile *os.File, err error) {
	rd, wr, err := os.Pipe()
	if err != nil {
		return nil, nil, fmt.Errorf("ipc: pipe(%s): %w", name, err)
	}
	if err := syscall.SetNonblock(int(wr.Fd()), true); err != nil {
		_ = rd.Close()
		_ = wr.Close()
		return nil, nil, fmt.Errorf("ipc: set nonblock on pipe(%s): %w", name, err)
	}
	if name == "req" {
		// Host signals via wr; child waits on rd.
		return &doorbell{wr: wr, wrFD: int(wr.Fd())}, rd, nil
	}
	// Host waits on rd; child signals via wr.
	return &doorbell{rd: rd}, wr, nil
}

func openDoorbell(fd int, name string) (*doorbell, error) {
	syscall.CloseOnExec(fd)
	f := os.NewFile(uintptr(fd), "gusset-ipc-"+name)
	if name == "req" {
		// Child waits on req pipe read end.
		return &doorbell{rd: f}, nil
	}
	// Child signals via resp pipe write end.
	if err := syscall.SetNonblock(fd, true); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("ipc: set nonblock on doorbell %s: %w", name, err)
	}
	return &doorbell{wr: f, wrFD: fd}, nil
}

// Signal writes a single wakeup byte to the non-blocking pipe.
func (d *doorbell) Signal() {
	if d == nil || d.closed.Load() || d.wr == nil {
		return
	}
	var one [1]byte
	one[0] = 1
	for {
		_, err := syscall.Write(d.wrFD, one[:])
		if err == syscall.EINTR {
			continue
		}
		return
	}
}

// Wait blocks in Go's netpoller until at least one wakeup byte arrives or
// Close is called.
func (d *doorbell) Wait() error {
	if d == nil || d.closed.Load() || d.rd == nil {
		return os.ErrClosed
	}
	_, err := d.rd.Read(d.buf[:])
	return err
}

// Close closes the doorbell descriptor(s), waking any goroutine blocked in Wait.
func (d *doorbell) Close() error {
	if d == nil {
		return nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed.Swap(true) {
		return nil
	}
	var err error
	if d.rd != nil {
		err = d.rd.Close()
	}
	if d.wr != nil {
		if werr := d.wr.Close(); werr != nil && err == nil {
			err = werr
		}
	}
	return err
}
