package bufbad

import (
	"bytes"
	"context"
)

type FakeBuffer struct {
	data []byte
}

func (b *FakeBuffer) Bytes() []byte { return b.data }
func (b *FakeBuffer) Free() error   { b.data = nil; return nil }

type FakeHandle struct{}

func (h *FakeHandle) NewBuffer(n int) (*FakeBuffer, error) { return &FakeBuffer{}, nil }
func (h *FakeHandle) CallBuffer(ctx context.Context, in *FakeBuffer) (*FakeBuffer, error) {
	return &FakeBuffer{}, nil
}
func (h *FakeHandle) Submit(ctx context.Context, in []byte) (uint64, error) { return 1, nil }
func (h *FakeHandle) Close() error                                          { return nil }

func BadNewBufferLeak(h *FakeHandle) error {
	b, err := h.NewBuffer(8192) // want `NewBuffer result "b" is never freed \(add defer b\.Free\(\)\)`
	if err != nil {
		return err
	}
	_ = b.Bytes()
	return nil
}

func BadNewBufferBlank(h *FakeHandle) error {
	_, err := h.NewBuffer(8192) // want `NewBuffer result assigned to '_' without Free\(\)`
	return err
}

func BadNewBufferBare(h *FakeHandle) {
	h.NewBuffer(8192) // want `NewBuffer result ignored without Free\(\)`
}

func BadCallBufferLeak(ctx context.Context, h *FakeHandle, in *FakeBuffer) error {
	out, err := h.CallBuffer(ctx, in) // want `CallBuffer result "out" is never freed \(add defer out\.Free\(\)\)`
	if err != nil {
		return err
	}
	_ = out.Bytes()
	return nil
}

func BadBytesAfterFree(h *FakeHandle) error {
	b, err := h.NewBuffer(8192)
	if err != nil {
		return err
	}
	b.Free()
	_ = b.Bytes() // want `Buffer\.Bytes\(\) called on b after b\.Free\(\) at line`
	return nil
}

func BadSubmitBlank(ctx context.Context, h *FakeHandle, in []byte) error {
	_, err := h.Submit(ctx, in) // want `Submit ticket ignored \('_'\)`
	return err
}

func BadSubmitBare(ctx context.Context, h *FakeHandle, in []byte) {
	h.Submit(ctx, in) // want `Submit ticket ignored; collect with Wait, WaitBuffer, or Discard`
}

func CleanPatterns(ctx context.Context, h *FakeHandle, in *FakeBuffer) (*FakeBuffer, error) {
	b, err := h.NewBuffer(8192)
	if err != nil {
		return nil, err
	}
	defer b.Free()
	_ = b.Bytes()

	// bytes.NewBuffer is stdlib, not gusset.
	_ = bytes.NewBuffer([]byte("ok"))

	// Submit ticket captured.
	tk, err := h.Submit(ctx, []byte("ok"))
	if err != nil {
		return nil, err
	}
	_ = tk

	// Returned buffer does not need Free in this function.
	out, err := h.CallBuffer(ctx, in)
	if err != nil {
		return nil, err
	}
	return out, nil
}

type workerPool struct{}

func (p *workerPool) Submit(ctx context.Context, job func()) error { return nil }
func (p *workerPool) Close() error                                 { return nil }

// A worker pool with Submit and Close is not a Gusset Handle.
func CleanWorkerPool(ctx context.Context, p *workerPool) {
	p.Submit(ctx, func() {})
	_ = p.Submit(ctx, func() {})
}

// A finding inside a nested literal is reported once.
func BadNestedLiteral(ctx context.Context, h *FakeHandle, in []byte, ok bool) {
	if ok {
		func() {
			h.Submit(ctx, in) // want `Submit ticket ignored; collect with Wait, WaitBuffer, or Discard`
		}()
	}
}
