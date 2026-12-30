package r6bad

/*
#cgo noescape gusset_submit
#cgo nocallback gusset_submit

#include <stdlib.h>
#include <stdint.h>

extern void gusset_submit(void *p);
extern void** alloc_slot(void);
*/
import "C"
import (
	"context"
	"unsafe"
)

type FakeBuffer struct {
	data []byte
}

func (b *FakeBuffer) Bytes() []byte                     { return b.data }
func (b *FakeBuffer) Read(fn func([]byte) error) error  { return fn(b.data) }
func (b *FakeBuffer) Write(fn func([]byte) error) error { return fn(b.data) }
func (b *FakeBuffer) View(fn func([]byte) error) error  { return fn(b.data) }
func (b *FakeBuffer) Seal()                             {}
func (b *FakeBuffer) Free() error                       { b.data = nil; return nil }

type FakeHandle struct{}

func (h *FakeHandle) NewBuffer(n int) (*FakeBuffer, error) { return &FakeBuffer{}, nil }
func (h *FakeHandle) CallBuffer(ctx context.Context, in *FakeBuffer) (*FakeBuffer, error) {
	return &FakeBuffer{}, nil
}
func (h *FakeHandle) Submit(ctx context.Context, in []byte) (uint64, error) { return 1, nil }
func (h *FakeHandle) Close() error                                          { return nil }
func (h *FakeHandle) CloseContext(ctx context.Context) error                { return nil }

var globalPtr unsafe.Pointer
var globalSlice []byte

type Nested struct {
	P *int
}

func BadRetainedPtr() {
	x := 42
	p := unsafe.Pointer(&x)
	globalPtr = p // want `R6: Go pointer p passed to C export is retained in package-level variable across calls`
	C.gusset_submit(p)
}

func BadMultiCallPtr() {
	x := 42
	p := unsafe.Pointer(&x)
	C.gusset_submit(p)
	C.gusset_submit(p) // want `R6: Go pointer p is passed across multiple C export calls`
}

func BadNestedPtr() {
	v := 1
	n := Nested{P: &v}
	C.gusset_submit(unsafe.Pointer(&n)) // want `R6: passing Go pointer containing nested Go pointers to C\.gusset_submit`
}

func BadStoreIntoC() {
	slot := C.alloc_slot()
	v := 1
	dst := (*unsafe.Pointer)(unsafe.Pointer(slot))
	*dst = unsafe.Pointer(&v) // want `R6: storing Go pointer into C-allocated memory`
}

func BadReturnBufferView(b *FakeBuffer) []byte {
	defer b.Free()
	view := b.Bytes()
	return view // want `R16: Rust buffer slice view view returned after Buffer\.Free/defer Free`
}

func BadGlobalBufferView(b *FakeBuffer) {
	defer b.Free()
	view := b.Bytes()
	globalSlice = view // want `R16: Rust buffer slice view view escapes into package-level variable`
}

func BadGoroutineBufferView(b *FakeBuffer) {
	defer b.Free()
	view := b.Bytes()
	go func() {
		_ = len(view) // want `R16: Rust buffer slice view view captured by goroutine`
	}()
}

func BadUseAfterFree(b *FakeBuffer) byte {
	view := b.Bytes()
	_ = b.Free()
	return view[0] // want `R16: Rust buffer slice view view used after explicit b\.Free\(\)`
}

func BadUnsafeString(b *FakeBuffer) string {
	defer b.Free()
	view := b.Bytes()
	return unsafe.String(&view[0], len(view)) // want `R16: unsafe\.String over Rust-owned buffer memory`
}

func CleanCopyBeforeFree(b *FakeBuffer) []byte {
	defer b.Free()
	out := append([]byte(nil), b.Bytes()...)
	return out
}

func BadUnsafeStringSliceData(b *FakeBuffer) string {
	defer b.Free()
	view := b.Bytes()
	return unsafe.String(unsafe.SliceData(view), len(view)) // want `R16: unsafe\.String over Rust-owned buffer memory`
}

func BadUnsafeStringSliceDataAlias(b *FakeBuffer) string {
	defer b.Free()
	view := b.Bytes()
	ptr := unsafe.SliceData(view)
	return unsafe.String(ptr, len(view)) // want `R16: unsafe\.String over Rust-owned buffer memory`
}

func BadReadCallbackOuterEscape(b *FakeBuffer) []byte {
	var leaked []byte
	_ = b.Read(func(p []byte) error {
		leaked = p // want `R16: Rust buffer slice view p from Buffer\.Read callback escapes callback scope`
		return nil
	})
	return leaked
}

func BadWriteCallbackOuterEscape(b *FakeBuffer) []byte {
	var leaked []byte
	_ = b.Write(func(p []byte) error {
		leaked = p[1:4] // want `R16: Rust buffer slice view p from Buffer\.Write callback escapes callback scope`
		return nil
	})
	return leaked
}

func BadViewCallbackOuterEscape(b *FakeBuffer) []byte {
	var leaked []byte
	_ = b.View(func(p []byte) error {
		leaked = p // want `R16: Rust buffer slice view p from Buffer\.View callback escapes callback scope`
		return nil
	})
	return leaked
}

func BadReadCallbackGlobalAndChannelAndGoroutine(b *FakeBuffer, ch chan<- []byte) {
	_ = b.Read(func(p []byte) error {
		globalSlice = p // want `R16: Rust buffer slice view p escapes into package-level variable`
		ch <- p         // want `R16: Rust buffer slice view p sent over channel`
		go func() {
			_ = len(p) // want `R16: Rust buffer slice view p captured by goroutine`
		}()
		return nil
	})
}

func BadReadCallbackUnsafeString(b *FakeBuffer) string {
	var s string
	_ = b.Read(func(p []byte) error {
		s = unsafe.String(unsafe.SliceData(p), len(p)) // want `R16: unsafe\.String over Rust-owned buffer memory`
		return nil
	})
	return s
}

func BadCallbackReentrantDeadlocks(ctx context.Context, h *FakeHandle, b *FakeBuffer) {
	_ = b.Read(func(p []byte) error {
		_ = b.Free()                                   // want `R16: re-entrant b\.Free\(\) inside Buffer\.Read callback will deadlock`
		b.Seal()                                       // want `R16: re-entrant b\.Seal\(\) inside Buffer\.Read callback will deadlock`
		_ = b.Read(func([]byte) error { return nil })  // want `R16: re-entrant b\.Read\(\) inside Buffer\.Read callback will deadlock`
		_ = b.Write(func([]byte) error { return nil }) // want `R16: re-entrant b\.Write\(\) inside Buffer\.Read callback will deadlock`
		_ = b.View(func([]byte) error { return nil })  // want `R16: re-entrant b\.View\(\) inside Buffer\.Read callback will deadlock`
		_ = h.Close()                                  // want `R16: re-entrant Handle\.Close\(\) inside Buffer\.Read callback will deadlock`
		_ = h.CloseContext(ctx)                        // want `R16: re-entrant Handle\.CloseContext\(\) inside Buffer\.Read callback will deadlock`
		return nil
	})
}

func BadCallbackDeferFreeDeadlock(b *FakeBuffer) {
	_ = b.Write(func(p []byte) error {
		defer b.Free() // want `R16: re-entrant b\.Free\(\) inside Buffer\.Write callback will deadlock`
		return nil
	})
}

func GoodCallbackOtherElement(bs []*FakeBuffer, i, j int) {
	_ = bs[0].Read(func(p []byte) error {
		return bs[1].Write(func(q []byte) error { copy(q, p); return nil })
	})
	_ = bs[i].Read(func(p []byte) error {
		return bs[j].Write(func(q []byte) error { copy(q, p); return nil })
	})
}

func BadCallbackSameElement(bs []*FakeBuffer) {
	_ = bs[0].Read(func(p []byte) error {
		return bs[0].Free() // want `R16: re-entrant bs\.Free\(\) inside Buffer\.Read callback will deadlock`
	})
}

func CleanScopedCallbacks(b *FakeBuffer) ([]byte, string, byte) {
	var copied []byte
	var str string
	var b0 byte
	_ = b.Read(func(p []byte) error {
		copied = append([]byte(nil), p...)
		str = string(p)
		if len(p) > 0 {
			b0 = p[0]
		}
		return nil
	})
	return copied, str, b0
}

func BadCloseOwningHandle(h *FakeHandle) error {
	b, err := h.NewBuffer(8)
	if err != nil {
		return err
	}
	defer b.Free()
	same := h
	return b.View(func(p []byte) error {
		return same.Close() // want `R16: re-entrant Handle\.Close\(\) inside Buffer\.View callback will deadlock$`
	})
}

func BadCloseUnknownHandle(h *FakeHandle, b *FakeBuffer) error {
	return b.View(func(p []byte) error {
		return h.Close() // want `R16: re-entrant Handle\.Close\(\) inside Buffer\.View callback will deadlock if that handle owns the buffer`
	})
}

func GoodCloseUnrelatedHandle(h, other *FakeHandle) error {
	b, err := h.NewBuffer(8)
	if err != nil {
		return err
	}
	defer b.Free()
	return b.View(func(p []byte) error {
		return other.Close()
	})
}

type pool struct{}

func (p *pool) Submit(ctx context.Context, job func()) error { return nil }
func (p *pool) Close() error                                 { return nil }
func (p *pool) CloseContext(ctx context.Context) error       { return nil }

func GoodClosePoolInCallback(p *pool, b *FakeBuffer) error {
	return b.Read(func([]byte) error { return p.Close() })
}
