package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestMultiTargetAndModuleWideR5 covers the seam between multi-target runs and
// the module-wide directive scan: each target is judged once, against its own
// export list, and packages nobody named are still scanned.
func TestMultiTargetAndModuleWideR5(t *testing.T) {
	shim := func(pkg, fn string) string {
		return "package " + pkg + "\n/*\n#cgo noescape " + fn + "\n#cgo nocallback " + fn +
			"\nvoid " + fn + "(void);\n*/\nimport \"C\"\nfunc F() { C." + fn + "() }\n"
	}
	bare := func(pkg, fn string) string {
		return "package " + pkg + "\n/*\n#cgo LDFLAGS: -lm\nvoid " + fn + "(void);\n*/\nimport \"C\"\nfunc F() { C." + fn + "() }\n"
	}
	module := func(t *testing.T, files map[string]string) string {
		t.Helper()
		root := t.TempDir()
		write(t, root, "go.mod", "module example.com/m\n\ngo 1.27\n")
		for name, src := range files {
			path := filepath.Join(root, filepath.FromSlash(name))
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			write(t, filepath.Dir(path), filepath.Base(path), src)
		}
		return root
	}
	vet := func(root string, dirs ...string) (int, string) {
		args := make([]string, 0, len(dirs))
		for _, d := range dirs {
			args = append(args, filepath.Join(root, d))
		}
		var stdout, stderr strings.Builder
		code := realMain(args, &stdout, &stderr)
		return code, stdout.String() + stderr.String()
	}

	t.Run("each target uses its own list", func(t *testing.T) {
		root := module(t, map[string]string{
			"a/a.go": shim("a", "eng_a"), "a/exports.txt": "eng_a\n",
			"b/b.go": shim("b", "eng_b"), "b/exports.txt": "eng_b\n",
		})
		if code, out := vet(root, "a", "b"); code != 0 {
			t.Fatalf("clean targets failed:\n%s", out)
		}
	})

	t.Run("unnamed package is scanned", func(t *testing.T) {
		root := module(t, map[string]string{
			"a/a.go": shim("a", "eng_a"), "a/exports.txt": "eng_a\n",
			"c/c.go": bare("c", "eng_c"),
		})
		code, out := vet(root, "a")
		if code != 3 || !strings.Contains(out, "missing '#cgo noescape eng_c'") {
			t.Fatalf("exit %d, unannotated call in an unnamed package not reported:\n%s", code, out)
		}
	})

	t.Run("a violating target is reported once", func(t *testing.T) {
		root := module(t, map[string]string{
			"a/a.go": shim("a", "eng_a"), "a/exports.txt": "eng_a\n",
			"b/b.go": bare("b", "eng_b"), "b/exports.txt": "eng_b\n",
		})
		code, out := vet(root, "a", "b")
		if n := strings.Count(out, "missing '#cgo noescape eng_b'"); code != 3 || n != 1 {
			t.Fatalf("exit %d, violation reported %d times, want once:\n%s", code, n, out)
		}
	})

	t.Run("same file name in two packages is reported for both", func(t *testing.T) {
		src := func(pkg string) string {
			return "package " + pkg + "\n/*\n#cgo noescape eng_ok\n#cgo nocallback eng_ok\n" +
				"#include <stdlib.h>\nvoid eng_ok(void);\n*/\nimport \"C\"\nimport \"unsafe\"\n" +
				"func F(p unsafe.Pointer) { C.eng_ok(); C.free(p) }\n"
		}
		helper := "#include <stdlib.h>\nvoid drop(void *p) { free(p); }\n"
		root := module(t, map[string]string{
			"a/ffi.go": src("a"), "a/exports.txt": "eng_ok\n", "a/helper.c": helper,
			"b/ffi.go": src("b"), "b/exports.txt": "eng_ok\n", "b/helper.c": helper,
		})
		code, out := vet(root, "a", "b")
		for _, file := range []string{"a/ffi.go:10:", "b/ffi.go:10:", "a/helper.c:2:", "b/helper.c:2:"} {
			if n := strings.Count(out, file+" R4:"); code != 3 || n != 1 {
				t.Errorf("exit %d, %s reported %d times, want once:\n%s", code, file, n, out)
			}
		}
	})

	t.Run("membership needs an actual list", func(t *testing.T) {
		src := "package a\n/*\n#include <math.h>\n#cgo noescape eng_a\n#cgo nocallback eng_a\n" +
			"#cgo noescape floor\n#cgo nocallback floor\nvoid eng_a(void);\n*/\nimport \"C\"\n" +
			"func F() { C.eng_a(); C.floor(1) }\n"
		root := module(t, map[string]string{"a/a.go": src})
		if code, out := vet(root, "a"); code != 0 {
			t.Fatalf("libc call reported against an inferred list:\n%s", out)
		}
		write(t, filepath.Join(root, "a"), "exports.txt", "eng_a\n")
		if code, out := vet(root, "a"); code != 3 || !strings.Contains(out, "unlisted C.floor") {
			t.Fatalf("exit %d, call missing from exports.txt not reported:\n%s", code, out)
		}
	})
}

// TestCallerPackageOutsideShimBufferAndTicketScan verifies that invoking
// `gussetvet ./internal/ffi` scans caller packages elsewhere in the module for
// buffer use-after-free, unfreed NewBuffer results, and ignored Submit tickets.
func TestCallerPackageOutsideShimBufferAndTicketScan(t *testing.T) {
	root := t.TempDir()
	write(t, root, "go.mod", "module example.com/callercheck\n\ngo 1.27\n")

	ffiDir := filepath.Join(root, "internal", "ffi")
	if err := os.MkdirAll(ffiDir, 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, ffiDir, "exports.txt", "eng_ok\n")
	write(t, ffiDir, "ffi.go", `package ffi
/*
#cgo noescape eng_ok
#cgo nocallback eng_ok
void eng_ok(void);
*/
import "C"

func OK() { C.eng_ok() }
`)

	callerDir := filepath.Join(root, "caller")
	if err := os.MkdirAll(callerDir, 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, callerDir, "caller.go", `package caller

import (
	"context"

	"github.com/bharathvbcr/gusset"
)

func Misuse(ctx context.Context, h *gusset.Handle) {
	buf, _ := h.NewBuffer(64)
	buf.Free()
	_ = buf.Bytes()

	leaked, _ := h.NewBuffer(32)
	_ = leaked

	_, _ = h.Submit(ctx, []byte("hi"))
}
`)

	t.Chdir(root)
	var stdout, stderr strings.Builder
	code := realMain([]string{"./internal/ffi"}, &stdout, &stderr)
	out := stdout.String() + stderr.String()
	if code != exitFindings {
		t.Fatalf("gussetvet ./internal/ffi exited %d, want %d (findings):\n%s", code, exitFindings, out)
	}
	for _, want := range []string{
		"Buffer.Bytes() called on buf after buf.Free()",
		`NewBuffer result "leaked" is never freed`,
		"Submit ticket ignored ('_')",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing expected diagnostic %q in:\n%s", want, out)
		}
	}
}
