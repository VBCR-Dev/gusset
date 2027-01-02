package ipccore

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"time"
)

// ErrControlUnsupported is returned by Transport.Ping when the transport has
// no dedicated bidirectional control channel.
var ErrControlUnsupported = errors.New("isolate: transport has no control channel")

// InternalWriteDeadline bounds a write whose context can be cancelled but has
// no deadline, so cancellation has a deadline to move into the past.
var InternalWriteDeadline = 24 * time.Hour

// Transport abstracts frame I/O and control-channel heartbeats between a host
// Proc and a worker process.
type Transport interface {
	Send(ctx context.Context, req *Request) error
	Recv(resp *Response) error
	UnblockRecv() error
	Ping(ctx context.Context, seq uint64) (CtrlPong, error)
	HasControl() bool
	CloseSend() error
	CloseControl() error
	Close() error
}

// PipeTransport implements Transport over POSIX pipes in either WireBinary or
// WireJSON mode.
type PipeTransport struct {
	format  WireFormat
	reqLim  int
	respLim int

	Stdin  *os.File
	rd     *os.File
	ctrlWr *os.File
	ctrlRd *os.File

	// WriteMu serializes frames on stdin. Exported for internal tests.
	WriteMu chan struct{}
	wbuf    [4 + 47 + smallWriteBuf]byte

	src    *StreamSrc
	br     *bufio.Reader
	probed bool
	rhdr   [14]byte

	// CtrlMu serializes Ping exchanges on the control pipe pair. Exported for internal tests.
	CtrlMu   sync.Mutex
	ctrlSrc  *StreamSrc
	ctrlBr   *bufio.Reader
	ctrlDead bool

	stdinOnce sync.Once
	ctrlOnce  sync.Once
	closeOnce sync.Once
}

// NewPipeTransport constructs a PipeTransport in WireBinary mode.
func NewPipeTransport(stdin, rd *os.File, initial *bufio.Reader, ctrlWr, ctrlRd *os.File) *PipeTransport {
	return NewPipeTransportWithFormat(stdin, rd, initial, ctrlWr, ctrlRd, WireBinary)
}

// NewPipeTransportWithFormat constructs a PipeTransport in the requested WireFormat.
func NewPipeTransportWithFormat(stdin, rd *os.File, initial *bufio.Reader, ctrlWr, ctrlRd *os.File, format WireFormat) *PipeTransport {
	src := &StreamSrc{R: rd}
	var br *bufio.Reader
	if initial != nil {
		br = DetachBufio(initial, src)
	} else if rd != nil {
		br = bufio.NewReader(src)
	}
	reqLim := MaxRequestFrame
	respLim := MaxResponseFrame
	if format == WireJSON {
		reqLim = MaxJSONRequestFrame
		respLim = MaxJSONResponseFrame
	}
	pt := &PipeTransport{
		format:  format,
		reqLim:  reqLim,
		respLim: respLim,
		Stdin:   stdin,
		rd:      rd,
		ctrlWr:  ctrlWr,
		ctrlRd:  ctrlRd,
		WriteMu: make(chan struct{}, 1),
		src:     src,
		br:      br,
	}
	if ctrlRd != nil {
		pt.ctrlSrc = &StreamSrc{R: ctrlRd}
		pt.ctrlBr = bufio.NewReader(pt.ctrlSrc)
	}
	return pt
}

func (t *PipeTransport) HasControl() bool {
	return t != nil && t.ctrlWr != nil && t.ctrlRd != nil
}

func (t *PipeTransport) Send(ctx context.Context, req *Request) error {
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case t.WriteMu <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-t.WriteMu }()
	return t.writeLocked(ctx, req)
}

func (t *PipeTransport) writeLocked(ctx context.Context, req *Request) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	arm := false
	if d, ok := ctx.Deadline(); ok {
		if err := t.Stdin.SetWriteDeadline(d); err != nil {
			return err
		}
		arm = true
	} else if ctx.Done() != nil {
		if err := t.Stdin.SetWriteDeadline(time.Now().Add(InternalWriteDeadline)); err != nil {
			return err
		}
		arm = true
	}
	writeOne := func() error {
		if t.format == WireJSON {
			return WriteJSONFrame(t.Stdin, req, t.reqLim)
		}
		return WriteRequestBuf(t.Stdin, req, t.reqLim, t.wbuf[:])
	}
	var err error
	if ctx.Done() != nil {
		stop := make(chan struct{})
		var wg sync.WaitGroup
		wg.Go(func() {
			select {
			case <-ctx.Done():
				_ = t.Stdin.SetWriteDeadline(time.Unix(1, 0))
			case <-stop:
			}
		})
		err = writeOne()
		close(stop)
		wg.Wait()
	} else {
		err = writeOne()
	}
	if arm {
		_ = t.Stdin.SetWriteDeadline(time.Time{})
	}
	return err
}

func (t *PipeTransport) Recv(resp *Response) error {
	for {
		var err error
		if t.format == WireJSON {
			*resp = Response{}
			err = ReadJSONFrame(t.br, t.respLim, resp)
		} else {
			err = ReadResponseBuf(t.br, t.respLim, resp, &t.rhdr)
		}
		if err != nil && !t.probed && errors.Is(err, os.ErrDeadlineExceeded) {
			t.probed = true
			incomplete, _ := errors.AsType[*FrameError](err)
			t.br = DetachBufio(t.br, t.src)
			if incomplete != nil && len(incomplete.Consumed) > 0 {
				kept := make([]byte, len(incomplete.Consumed)+len(t.src.Pending))
				copy(kept, incomplete.Consumed)
				copy(kept[len(incomplete.Consumed):], t.src.Pending)
				t.src.Pending = kept
			}
			_ = t.rd.SetReadDeadline(time.Now().Add(QueuedFrameProbe))
			continue
		}
		if err == nil && t.probed {
			_ = t.rd.SetReadDeadline(time.Now().Add(QueuedFrameProbe))
		}
		return err
	}
}

func (t *PipeTransport) UnblockRecv() error {
	if t.rd == nil {
		return nil
	}
	if err := t.rd.SetReadDeadline(time.Now()); err != nil {
		_ = t.rd.Close()
		return err
	}
	return nil
}

func (t *PipeTransport) Ping(ctx context.Context, seq uint64) (CtrlPong, error) {
	if !t.HasControl() {
		return CtrlPong{}, ErrControlUnsupported
	}
	if ctx == nil {
		ctx = context.Background()
	}
	t.CtrlMu.Lock()
	defer t.CtrlMu.Unlock()
	if t.ctrlDead {
		return CtrlPong{}, io.EOF
	}
	if err := ctx.Err(); err != nil {
		return CtrlPong{}, err
	}

	if d, ok := ctx.Deadline(); ok {
		_ = t.ctrlWr.SetWriteDeadline(d)
		_ = t.ctrlRd.SetReadDeadline(d)
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	if ctx.Done() != nil {
		wg.Go(func() {
			select {
			case <-ctx.Done():
				_ = t.ctrlWr.SetWriteDeadline(time.Unix(1, 0))
				_ = t.ctrlRd.SetReadDeadline(time.Unix(1, 0))
			case <-stop:
			}
		})
	}

	err := WriteControlPing(t.ctrlWr, CtrlPing{Seq: seq})
	var pong CtrlPong
	if err == nil {
		pong, err = ReadControlPong(t.ctrlBr)
	}
	close(stop)
	wg.Wait()
	if ctx.Done() != nil {
		_ = t.ctrlWr.SetWriteDeadline(time.Time{})
		_ = t.ctrlRd.SetReadDeadline(time.Time{})
	}
	if err != nil {
		t.ctrlDead = true
		if ctx.Err() != nil {
			return CtrlPong{}, ctx.Err()
		}
		if errors.Is(err, os.ErrDeadlineExceeded) {
			return CtrlPong{}, context.DeadlineExceeded
		}
		return CtrlPong{}, err
	}
	if pong.Seq != seq {
		t.ctrlDead = true
		return CtrlPong{}, fmt.Errorf("isolate: control pong seq %d, want %d", pong.Seq, seq)
	}
	return pong, nil
}

func (t *PipeTransport) CloseSend() error {
	if t == nil || t.Stdin == nil {
		return nil
	}
	var err error
	t.stdinOnce.Do(func() { err = t.Stdin.Close() })
	return err
}

func (t *PipeTransport) CloseControl() error {
	if t == nil {
		return nil
	}
	t.ctrlOnce.Do(func() {
		if t.ctrlWr != nil {
			_ = t.ctrlWr.Close()
		}
		if t.ctrlRd != nil {
			_ = t.ctrlRd.Close()
		}
	})
	return nil
}

func (t *PipeTransport) Close() error {
	if t == nil {
		return nil
	}
	_ = t.CloseSend()
	_ = t.CloseControl()
	t.closeOnce.Do(func() {
		if t.rd != nil {
			_ = t.rd.Close()
		}
	})
	return nil
}

// StreamSrc is the protocol pipe plus bytes peeled out of a bufio.Reader
// before that reader is thrown away.
type StreamSrc struct {
	Pending []byte
	R       io.Reader
}

func (s *StreamSrc) Read(p []byte) (int, error) {
	if len(s.Pending) > 0 {
		n := copy(p, s.Pending)
		s.Pending = s.Pending[n:]
		return n, nil
	}
	return s.R.Read(p)
}

// DetachBufio copies br's unread bytes onto src and returns a reader with no
// sticky error.
func DetachBufio(br *bufio.Reader, src *StreamSrc) *bufio.Reader {
	if n := br.Buffered(); n > 0 {
		if peeked, _ := br.Peek(n); len(peeked) > 0 {
			kept := make([]byte, len(peeked)+len(src.Pending))
			copy(kept, peeked)
			copy(kept[len(peeked):], src.Pending)
			src.Pending = kept
		}
	}
	return bufio.NewReader(src)
}
