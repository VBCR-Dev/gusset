package main_test

import (
	"bytes"
	"context"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"
)

// TestParityProbe_21Cases_CLIAndVettool verifies that standalone `gussetvet ./...`
// and `go vet -vettool=<bin> ./...` report the exact same 21/21 findings on the
// probe package (5 original R16 Buffer.Bytes cases + 11 scoped callback /
// unsafe.SliceData / re-entrant deadlock cases + 5 buffer leak & Submit ticket
// cases) with 0 false positives on clean negative controls.
func TestParityProbe_21Cases_CLIAndVettool(t *testing.T) {
	mod := makeVetModule(t, map[string]string{
		"go.mod": "module example.com/probe21\n\ngo 1.27\n",
		"probe/probe.go": `package probe

import (
	"bytes"
	"context"
	"unsafe"
)

type Buffer struct {
	data []byte
}

func (b *Buffer) Bytes() []byte                     { return b.data }
func (b *Buffer) Read(fn func([]byte) error) error  { return fn(b.data) }
func (b *Buffer) Write(fn func([]byte) error) error { return fn(b.data) }
func (b *Buffer) View(fn func([]byte) error) error  { return fn(b.data) }
func (b *Buffer) Seal()                             {}
func (b *Buffer) Free() error                       { b.data = nil; return nil }

type Handle struct{}

func (h *Handle) NewBuffer(n int) (*Buffer, error)                           { return &Buffer{}, nil }
func (h *Handle) CallBuffer(ctx context.Context, in *Buffer) (*Buffer, error) { return &Buffer{}, nil }
func (h *Handle) Submit(ctx context.Context, in []byte) (uint64, error)      { return 1, nil }
func (h *Handle) Close() error                                               { return nil }
func (h *Handle) CloseContext(ctx context.Context) error                     { return nil }

var globalSlice []byte

// --- Group A: 5 original R16 Buffer.Bytes cases ---

// Case 1: Buffer.Bytes view returned after defer Free
func Case01_ReturnBytesView(b *Buffer) []byte {
	defer b.Free()
	view := b.Bytes()
	return view
}

// Case 2: Buffer.Bytes view stored in global after defer Free
func Case02_GlobalBytesView(b *Buffer) {
	defer b.Free()
	view := b.Bytes()
	globalSlice = view
}

// Case 3: Buffer.Bytes view sent over channel after defer Free
func Case03_ChannelBytesView(b *Buffer, ch chan<- []byte) {
	defer b.Free()
	view := b.Bytes()
	ch <- view
}

// Case 4: Buffer.Bytes view captured by goroutine after defer Free
func Case04_GoroutineBytesView(b *Buffer) {
	defer b.Free()
	view := b.Bytes()
	go func() {
		_ = len(view)
	}()
}

// Case 5: unsafe.String via unsafe.SliceData over Buffer.Bytes
func Case05_UnsafeStringSliceData(b *Buffer) string {
	defer b.Free()
	view := b.Bytes()
	return unsafe.String(unsafe.SliceData(view), len(view))
}

// --- Group B: 11 scoped callback / re-entrant deadlock cases ---

// Case 6: Buffer.Read callback slice escapes to outer variable
func Case06_ReadCallbackOuterEscape(b *Buffer) []byte {
	var leaked []byte
	_ = b.Read(func(p []byte) error {
		leaked = p
		return nil
	})
	return leaked
}

// Case 7: Buffer.Write callback slice escapes to outer variable
func Case07_WriteCallbackOuterEscape(b *Buffer) []byte {
	var leaked []byte
	_ = b.Write(func(p []byte) error {
		leaked = p[:4]
		return nil
	})
	return leaked
}

// Case 8: Buffer.Read callback slice escapes to package-level global
func Case08_ReadCallbackGlobalEscape(b *Buffer) {
	_ = b.Read(func(p []byte) error {
		globalSlice = p
		return nil
	})
}

// Case 9: Buffer.Read callback slice sent over channel
func Case09_ReadCallbackChannelEscape(b *Buffer, ch chan<- []byte) {
	_ = b.Read(func(p []byte) error {
		ch <- p
		return nil
	})
}

// Case 10: Buffer.Read callback slice captured by goroutine
func Case10_ReadCallbackGoroutineEscape(b *Buffer) {
	_ = b.Read(func(p []byte) error {
		go func() {
			_ = len(p)
		}()
		return nil
	})
}

// Case 11: unsafe.String(unsafe.SliceData(p), len(p)) inside Buffer.Read callback
func Case11_ReadCallbackUnsafeStringSliceData(b *Buffer) string {
	var out string
	_ = b.Read(func(p []byte) error {
		out = unsafe.String(unsafe.SliceData(p), len(p))
		return nil
	})
	return out
}

// Case 12: Re-entrant b.Free() inside Buffer.Read callback
func Case12_ReadCallbackReentrantFree(b *Buffer) {
	_ = b.Read(func(p []byte) error {
		_ = b.Free()
		return nil
	})
}

// Case 13: Re-entrant b.Read() inside Buffer.Read callback
func Case13_ReadCallbackReentrantRead(b *Buffer) {
	_ = b.Read(func(p []byte) error {
		_ = b.Read(func(inner []byte) error { return nil })
		return nil
	})
}

// Case 14: Re-entrant b.Write() inside Buffer.Write callback
func Case14_WriteCallbackReentrantWrite(b *Buffer) {
	_ = b.Write(func(p []byte) error {
		_ = b.Write(func(inner []byte) error { return nil })
		return nil
	})
}

// Case 15: Re-entrant h.Close() inside Buffer.Read callback
func Case15_ReadCallbackReentrantClose(h *Handle, b *Buffer) {
	_ = b.Read(func(p []byte) error {
		_ = h.Close()
		return nil
	})
}

// Case 16: Re-entrant h.CloseContext() inside Buffer.Write callback
func Case16_WriteCallbackReentrantCloseContext(ctx context.Context, h *Handle, b *Buffer) {
	_ = b.Write(func(p []byte) error {
		_ = h.CloseContext(ctx)
		return nil
	})
}

// --- Group C: 5 buffer leak and Submit ticket cases ---

// Case 17: NewBuffer result never freed
func Case17_NewBufferLeak(h *Handle) error {
	b, err := h.NewBuffer(8192)
	if err != nil {
		return err
	}
	_ = b.Bytes()
	return nil
}

// Case 18: CallBuffer result never freed
func Case18_CallBufferLeak(ctx context.Context, h *Handle, in *Buffer) error {
	out, err := h.CallBuffer(ctx, in)
	if err != nil {
		return err
	}
	_ = out.Bytes()
	return nil
}

// Case 19: Buffer.Bytes() called after explicit Free()
func Case19_BytesAfterFree(h *Handle) error {
	b, err := h.NewBuffer(8192)
	if err != nil {
		return err
	}
	b.Free()
	_ = b.Bytes()
	return nil
}

// Case 20: Submit ticket assigned to blank identifier
func Case20_SubmitTicketBlank(ctx context.Context, h *Handle, in []byte) error {
	_, err := h.Submit(ctx, in)
	return err
}

// Case 21: Submit ticket ignored via bare call
func Case21_SubmitTicketBare(ctx context.Context, h *Handle, in []byte) {
	h.Submit(ctx, in)
}

// --- Clean negative controls (must produce 0 diagnostics) ---

func CleanScopedCopy(ctx context.Context, h *Handle) ([]byte, string, byte, error) {
	b, err := h.NewBuffer(8192)
	if err != nil {
		return nil, "", 0, err
	}
	defer b.Free()

	var copied []byte
	var str string
	var first byte
	if err := b.Read(func(p []byte) error {
		copied = append([]byte(nil), p...)
		str = string(p)
		if len(p) > 0 {
			first = p[0]
		}
		return nil
	}); err != nil {
		return nil, "", 0, err
	}
	_ = bytes.NewBuffer(copied)
	tk, err := h.Submit(ctx, copied)
	if err != nil {
		return nil, "", 0, err
	}
	_ = tk
	return copied, str, first, nil
}
`,
	})

	bin := getGussetvetBin(t)

	// 1. Run standalone CLI mode: `gussetvet ./...` from module root.
	ctx1, cancel1 := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel1()
	cliCmd := exec.CommandContext(ctx1, bin, "./...")
	cliCmd.Dir = mod
	var cliOut, cliErr bytes.Buffer
	cliCmd.Stdout = &cliOut
	cliCmd.Stderr = &cliErr
	err1 := cliCmd.Run()
	cliExit := 0
	if err1 != nil {
		if ee, ok := err1.(*exec.ExitError); ok {
			cliExit = ee.ExitCode()
		} else {
			t.Fatalf("cli run failed to start: %v", err1)
		}
	}
	if cliExit != 3 {
		t.Fatalf("CLI mode exit %d, want 3\nstdout:\n%s\nstderr:\n%s", cliExit, cliOut.String(), cliErr.String())
	}

	// 2. Run `go vet -vettool=<bin> ./...` from module root.
	ctx2, cancel2 := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel2()
	vetCmd := exec.CommandContext(ctx2, "go", "vet", "-vettool="+bin, "./...")
	vetCmd.Dir = mod
	var vetOut, vetErr bytes.Buffer
	vetCmd.Stdout = &vetOut
	vetCmd.Stderr = &vetErr
	err2 := vetCmd.Run()
	if err2 == nil {
		t.Fatalf("go vet -vettool exited 0 unexpectedly; stdout:\n%s\nstderr:\n%s", vetOut.String(), vetErr.String())
	}

	cliFindings := extractProbeFindings(cliErr.String())
	vetFindings := extractProbeFindings(vetErr.String())

	if len(cliFindings) != 21 {
		t.Errorf("CLI mode reported %d findings, want 21:\n%s", len(cliFindings), strings.Join(cliFindings, "\n"))
	}
	if len(vetFindings) != 21 {
		t.Errorf("vettool mode reported %d findings, want 21:\n%s", len(vetFindings), strings.Join(vetFindings, "\n"))
	}
	if strings.Join(cliFindings, "\n") != strings.Join(vetFindings, "\n") {
		t.Fatalf("CLI and vettool findings diverged!\n--- CLI (%d) ---\n%s\n--- vettool (%d) ---\n%s",
			len(cliFindings), strings.Join(cliFindings, "\n"),
			len(vetFindings), strings.Join(vetFindings, "\n"))
	}
}

// extractProbeFindings normalizes diagnostic lines from both CLI mode
// (`  - /path/to/probe.go:42: msg`) and `go vet -vettool` mode
// (`probe/probe.go:42:5: msg`) into sorted `probe.go:<line>: <msg>` strings.
func extractProbeFindings(output string) []string {
	re := regexp.MustCompile(`(?:^|[/\s])(probe\.go):(\d+)(?::\d+)?:\s+(.+)$`)
	var out []string
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimSpace(line)
		line = strings.TrimPrefix(line, "- ")
		m := re.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		out = append(out, filepath.Base(m[1])+":"+m[2]+": "+m[3])
	}
	sort.Strings(out)
	return out
}
