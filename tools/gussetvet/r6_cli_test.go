package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestCLI_R6AndR16Violations verifies that CLI `gussetvet ./...` runs the
// type-checked R6Analyzer pass and reports both R6 pointer-escape violations
// and R16 unsafe.Slice / Buffer.Bytes() escape violations.
func TestCLI_R6AndR16Violations(t *testing.T) {
	t.Run("r6_pointer_store_into_c_memory", func(t *testing.T) {
		mod := t.TempDir()
		write(t, mod, "go.mod", "module example.com/r6cli\n\ngo 1.27\n")
		ffiDir := filepath.Join(mod, "internal", "ffi")
		if err := os.MkdirAll(ffiDir, 0o755); err != nil {
			t.Fatal(err)
		}
		write(t, ffiDir, "exports.txt", "gusset_init\n")
		write(t, ffiDir, "ffi.go", `package ffi

/*
#cgo noescape gusset_init
#cgo nocallback gusset_init
#include <stdint.h>
void gusset_init(void);
*/
import "C"

func Init() { C.gusset_init() }
`)
		callerDir := filepath.Join(mod, "caller")
		if err := os.MkdirAll(callerDir, 0o755); err != nil {
			t.Fatal(err)
		}
		write(t, callerDir, "bad.go", `package caller

/*
#cgo noescape alloc_slot
#cgo nocallback alloc_slot
#include <stdlib.h>
static void** alloc_slot(void) { return (void**)malloc(sizeof(void*)); }
*/
import "C"
import "unsafe"

func StoreGoPtrInC() {
	slot := C.alloc_slot()
	x := 42
	dst := (*unsafe.Pointer)(unsafe.Pointer(slot))
	*dst = unsafe.Pointer(&x)
}
`)

		var stdout, stderr strings.Builder
		code := realMain([]string{filepath.Join(mod, "...")}, &stdout, &stderr)
		if code != exitFindings {
			t.Fatalf("gussetvet ./... on R6 violation: exit=%d, want %d\nstdout:\n%s\nstderr:\n%s",
				code, exitFindings, stdout.String(), stderr.String())
		}
		if !strings.Contains(stderr.String(), "R6: storing Go pointer into C-allocated memory") {
			t.Errorf("expected R6 diagnostic in stderr, got:\n%s", stderr.String())
		}
	})

	t.Run("r16_buffer_view_escape_and_unsafe_string", func(t *testing.T) {
		mod := t.TempDir()
		write(t, mod, "go.mod", "module example.com/r16cli\n\ngo 1.27\n")
		write(t, mod, "buf.go", `package r16cli

import "unsafe"

type Buffer struct {
	data []byte
}

func (b *Buffer) Bytes() []byte { return b.data }
func (b *Buffer) Free() error   { return nil }

func ReturnFreedView(b *Buffer) []byte {
	defer b.Free()
	v := b.Bytes()
	return v
}

func UnsafeStringOverBuf(b *Buffer) string {
	v := b.Bytes()
	return unsafe.String(&v[0], len(v))
}
`)

		var stdout, stderr strings.Builder
		code := realMain([]string{filepath.Join(mod, "...")}, &stdout, &stderr)
		if code != exitFindings {
			t.Fatalf("gussetvet ./... on R16 violation: exit=%d, want %d\nstdout:\n%s\nstderr:\n%s",
				code, exitFindings, stdout.String(), stderr.String())
		}
		got := stderr.String()
		if !strings.Contains(got, "R16: Rust buffer slice view v returned after Buffer.Free/defer Free") {
			t.Errorf("expected R16 escaping slice view diagnostic, got:\n%s", got)
		}
		if !strings.Contains(got, "R16: unsafe.String over Rust-owned buffer memory") {
			t.Errorf("expected R16 unsafe.String diagnostic, got:\n%s", got)
		}
	})
}

// TestCLI_CallerPackageBufferAndTicketChecks verifies that `gussetvet ./...`
// catches caller-package buffer use-after-free and ignored Submit tickets
// outside internal/ffi, and does NOT run R1 export-wrapper checks on cgo
// packages without exports.txt.
func TestCLI_CallerPackageBufferAndTicketChecks(t *testing.T) {
	mod := t.TempDir()
	write(t, mod, "go.mod", "module example.com/callers\n\ngo 1.27\n")

	ffiDir := filepath.Join(mod, "internal", "ffi")
	if err := os.MkdirAll(ffiDir, 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, ffiDir, "exports.txt", "gusset_init\n")
	write(t, ffiDir, "ffi.go", `package ffi

/*
#cgo noescape gusset_init
#cgo nocallback gusset_init
void gusset_init(void);
*/
import "C"

func Init() { C.gusset_init() }
`)

	// Non-shim cgo package without exports.txt declaring two C prototypes but
	// only calling one: R1 must NOT fire here.
	extraDir := filepath.Join(mod, "extra")
	if err := os.MkdirAll(extraDir, 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, extraDir, "extra.go", `package extra

/*
#cgo noescape helper_used
#cgo nocallback helper_used
void helper_used(void);
void helper_unused(void);
*/
import "C"

func Call() { C.helper_used() }
`)

	// Caller package outside internal/ffi with buffer UAF and ignored Submit ticket.
	appDir := filepath.Join(mod, "app")
	if err := os.MkdirAll(appDir, 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, appDir, "app.go", `package app

import "context"

type Buffer struct{}

func (b *Buffer) Bytes() []byte { return nil }
func (b *Buffer) Free() error   { return nil }

type Handle struct{}

func (h *Handle) Close() error                                          { return nil }
func (h *Handle) NewBuffer(n int) (*Buffer, error)                      { return &Buffer{}, nil }
func (h *Handle) Submit(ctx context.Context, in []byte) (uint64, error) { return 0, nil }

func BadCaller(ctx context.Context, h *Handle) {
	b, _ := h.NewBuffer(16)
	b.Free()
	_ = b.Bytes()
	h.Submit(ctx, []byte("hi"))
}
`)

	var stdout, stderr strings.Builder
	code := realMain([]string{filepath.Join(mod, "...")}, &stdout, &stderr)
	if code != exitFindings {
		t.Fatalf("gussetvet ./... on caller violations: exit=%d, want %d\nstdout:\n%s\nstderr:\n%s",
			code, exitFindings, stdout.String(), stderr.String())
	}
	got := stderr.String()
	if !strings.Contains(got, "Buffer.Bytes() called on b after b.Free()") {
		t.Errorf("expected buffer use-after-free diagnostic, got:\n%s", got)
	}
	if !strings.Contains(got, "Submit ticket ignored") {
		t.Errorf("expected ignored Submit ticket diagnostic, got:\n%s", got)
	}
	if strings.Contains(got, "R1:") {
		t.Errorf("R1 export-wrapper check must not run on packages without exports.txt, got:\n%s", got)
	}
}
