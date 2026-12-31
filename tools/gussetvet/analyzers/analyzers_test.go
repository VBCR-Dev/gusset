package analyzers_test

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/analysistest"
	"golang.org/x/tools/go/analysis/checker"
	"golang.org/x/tools/go/packages"

	"github.com/bharathvbcr/gusset/tools/gussetvet/analyzers"
)

func TestR4Analyzer(t *testing.T) {
	testdata := analysistest.TestData()
	analysistest.Run(t, testdata, analyzers.R4Analyzer, "r4clean")
}

func TestR4Analyzer_BadGoAndPreamble(t *testing.T) {
	diags := runCheckerOnDir(t, filepath.Join(analysistest.TestData(), "src", "r4bad"), analyzers.R4Analyzer)
	joined := strings.Join(diags, "\n")

	wantSubstrings := []string{
		"r4bad.go:6: R4: free in C code",     // #define MY_FREE free
		"r4bad.go:7: R4: free in C code",     // #define DROP(x) free(x)
		"r4bad.go:8: R4: realloc in C code",  // #define GROW(p, n) realloc(p, n)
		"r4bad.go:10: R4: free in C code",    // direct_free
		"r4bad.go:11: R4: free in C code",    // paren_free
		"r4bad.go:12: R4: free in C code",    // macro_obj
		"r4bad.go:13: R4: free in C code",    // macro_fn
		"r4bad.go:14: R4: realloc in C code", // direct_realloc
		"r4bad.go:15: R4: realloc in C code", // paren_realloc
		"r4bad.go:16: R4: realloc in C code", // macro_realloc
		"r4bad.go:18: R4: free in C code",    // fnptr_free
		"r4bad.go:22: R4: realloc in C code", // fnptr_realloc
		"r4bad.go:32: R4: C.free on Rust-owned memory",
		"r4bad.go:33: R4: C.realloc on Rust-owned memory",
	}
	for _, want := range wantSubstrings {
		if !strings.Contains(joined, want) {
			t.Errorf("missing expected diagnostic %q in:\n%s", want, joined)
		}
	}
	// Ensure gusset_buf_free on line 26 was NOT flagged.
	if strings.Contains(joined, "r4bad.go:26:") {
		t.Errorf("gusset_buf_free must not be flagged:\n%s", joined)
	}
}

func TestR5Analyzer(t *testing.T) {
	testdata := analysistest.TestData()
	analysistest.Run(t, testdata, analyzers.R5Analyzer, "r5clean")
}

func TestR5Analyzer_BadDirectivesTrampolinesCallbacks(t *testing.T) {
	diags := runCheckerOnDir(t, filepath.Join(analysistest.TestData(), "src", "r5bad"), analyzers.R5Analyzer)
	joined := strings.Join(diags, "\n")

	wantSubstrings := []string{
		"r5bad.go:11: R5: C trampoline SUBMIT_ALIAS reaches export gusset_submit",
		"r5bad.go:13: R5: C trampoline direct_tramp reaches export gusset_submit",
		"r5bad.go:17: R5: C trampoline hop2 reaches export gusset_submit",
		"r5bad.go:21: R5: C trampoline hop1 reaches export gusset_submit (hop1 -> hop2 -> gusset_submit)",
		"r5bad.go:28: R5: missing '#cgo noescape gusset_cancel'",
		"r5bad.go:28: R5: missing '#cgo nocallback gusset_cancel'",
		"r5bad.go:30: R5: C.direct_tramp invokes C trampoline reaching export gusset_submit",
		"r5bad.go:31: R5: C.hop1 invokes C trampoline reaching export gusset_submit (hop1 -> hop2 -> gusset_submit)",
		"r5bad.go:34: R5: //export makes Go callable from C",
	}
	for _, want := range wantSubstrings {
		if !strings.Contains(joined, want) {
			t.Errorf("missing expected diagnostic %q in:\n%s", want, joined)
		}
	}
	if strings.Contains(joined, "gusset_cancel_all") {
		t.Errorf("gusset_cancel_all has both directives and must not be flagged:\n%s", joined)
	}
}

// TestR5Analyzer_UnlistedCCallAndMissingDirectives verifies that R5Analyzer in
// vettool mode checks #cgo noescape/nocallback for every C function call and
// flags unlisted C.<fn>() calls when an exports.txt export list is present,
// matching CLI gussetvet parity while not flagging exempt C symbols or types.
func TestR5Analyzer_UnlistedCCallAndMissingDirectives(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "go.mod", "module example.com/r5unlisted\n\ngo 1.27\n")
	writeFile(t, dir, "exports.txt", "allowed_fn\n")
	writeFile(t, dir, "shim.go", `package r5unlisted

/*
#cgo noescape allowed_fn
#cgo nocallback allowed_fn
#include <stdint.h>
typedef struct { uint32_t code; } Status;
static const uint32_t STATUS_OK = 0;
extern void allowed_fn(uint32_t x);
extern void unlisted_fn(void);
*/
import "C"

func Call(x uint32) uint32 {
	var st C.Status
	st.code = C.uint32_t(x)
	C.allowed_fn(st.code)
	C.unlisted_fn()
	return uint32(C.STATUS_OK)
}
`)

	diags := runCheckerOnDir(t, dir, analyzers.R5Analyzer)
	joined := strings.Join(diags, "\n")

	wantSubstrings := []string{
		"shim.go:18: R5: unlisted C.unlisted_fn call is not in exports.txt",
		"shim.go:18: R5: missing '#cgo noescape unlisted_fn'",
		"shim.go:18: R5: missing '#cgo nocallback unlisted_fn'",
	}
	for _, want := range wantSubstrings {
		if !strings.Contains(joined, want) {
			t.Errorf("missing expected diagnostic %q in:\n%s", want, joined)
		}
	}
	for _, forbidden := range []string{"allowed_fn", "uint32_t", "Status", "STATUS_OK"} {
		if strings.Contains(joined, forbidden) {
			t.Errorf("unexpected diagnostic mentioning %q in:\n%s", forbidden, joined)
		}
	}
}

func TestR1Analyzer(t *testing.T) {
	testdata := analysistest.TestData()
	analysistest.Run(t, testdata, analyzers.R1Analyzer, "r1clean", "r1bad")
}

func TestR6Analyzer(t *testing.T) {
	testdata := analysistest.TestData()
	analysistest.Run(t, testdata, analyzers.R6Analyzer, "r6bad")
}

func TestBufferTicketAnalyzer(t *testing.T) {
	testdata := analysistest.TestData()
	analysistest.Run(t, testdata, analyzers.BufferTicketAnalyzer, "bufbad")
}

// TestSiblingCFile_R4AndR5 verifies that sibling .c files compiled by cgo are
// parsed with modernc.org/cc/v4, catching both R4 free/realloc (including macros
// and parenthesized calls) and R5 multi-hop C trampolines with exact .c:line positions.
func TestSiblingCFile_R4AndR5(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "go.mod", "module example.com/sibtest\n\ngo 1.27\n")
	writeFile(t, dir, "shim.go", `package sibtest

/*
#include <stdint.h>
extern void c_entry(void);
extern void c_free_entry(void *p);
*/
import "C"
import "unsafe"

func Run(p unsafe.Pointer) {
	C.c_entry()
	C.c_free_entry(p)
}
`)
	writeFile(t, dir, "helper.c", `#include <stdlib.h>
#include <stdint.h>

extern void gusset_submit(void);

#define OBLITERATE(p) (free)(p)

static void inner_hop(void) {
	gusset_submit();
}

void c_entry(void) {
	inner_hop();
}

void c_free_entry(void *p) {
	OBLITERATE(p);
	(void)realloc(p, 32);
}
`)

	r4Diags := runCheckerOnDir(t, dir, analyzers.R4Analyzer)
	r4Joined := strings.Join(r4Diags, "\n")
	for _, want := range []string{
		"helper.c:6: R4: free in C code",
		"helper.c:17: R4: free in C code",
		"helper.c:18: R4: realloc in C code",
	} {
		if !strings.Contains(r4Joined, want) {
			t.Errorf("R4 missing %q in:\n%s", want, r4Joined)
		}
	}

	r5Diags := runCheckerOnDir(t, dir, analyzers.R5Analyzer)
	r5Joined := strings.Join(r5Diags, "\n")
	for _, want := range []string{
		"helper.c:8: R5: C trampoline inner_hop reaches export gusset_submit",
		"helper.c:12: R5: C trampoline c_entry reaches export gusset_submit (c_entry -> inner_hop -> gusset_submit)",
		"shim.go:12: R5: C.c_entry invokes C trampoline reaching export gusset_submit (c_entry -> inner_hop -> gusset_submit)",
	} {
		if !strings.Contains(r5Joined, want) {
			t.Errorf("R5 missing %q in:\n%s", want, r5Joined)
		}
	}
}

// TestSiblingHeaderAndCxx_R4AndR5 verifies that headers and C++ files get the
// same rules as sibling .c files.
func TestSiblingHeaderAndCxx_R4AndR5(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "go.mod", "module example.com/hdrtest\n\ngo 1.27\n")
	writeFile(t, dir, "shim.go", `package hdrtest

// #include "shim.h"
import "C"
import "unsafe"

func Run(p unsafe.Pointer) {
	C.drop(p)
	C.cxx_drop(p)
}
`)
	writeFile(t, dir, "shim.h", `#include <stdlib.h>
#ifdef __cplusplus
extern "C" {
#endif
void gusset_submit(void);
void cxx_drop(void *p);
static inline void drop(void *p) { free(p); }
static inline void go_through(void) { gusset_submit(); }
#ifdef __cplusplus
}
#endif
`)
	writeFile(t, dir, "x.cc", `#include <cstdlib>
#include "shim.h"
extern "C" void cxx_drop(void *p) { std::free(p); }
`)
	joined := strings.Join(runCheckerOnDir(t, dir, analyzers.R4Analyzer, analyzers.R5Analyzer), "\n")
	for _, want := range []string{
		"shim.h:7: R4: free in C code",
		"x.cc:3: R4: free in C code",
		"shim.h:8: R5: C trampoline go_through reaches export gusset_submit",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing %q in:\n%s", want, joined)
		}
	}
}

// TestR5Analyzer_GroupedImportDoc verifies that directives above an import
// group of several specs, which cmd/cgo does not read, do not count.
func TestR5Analyzer_GroupedImportDoc(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "go.mod", "module example.com/grouped\n\ngo 1.27\n")
	writeFile(t, dir, "shim.go", `package grouped

// void gusset_submit(void);
import "C"

func Run() { C.gusset_submit() }
`)
	writeFile(t, dir, "group.go", `package grouped

/*
#cgo noescape gusset_submit
#cgo nocallback gusset_submit
*/
import (
	"C"
	"unsafe"
)

func Drop(p unsafe.Pointer, _ C.int) {}
`)
	joined := strings.Join(runCheckerOnDir(t, dir, analyzers.R5Analyzer), "\n")
	for _, want := range []string{
		"R5: missing '#cgo noescape gusset_submit'",
		"R5: missing '#cgo nocallback gusset_submit'",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing %q in:\n%s", want, joined)
		}
	}
}

// TestR4Allowlist_CgoProbe verifies tests/cgoprobe/probe.go and crossfree.go
// remain allowlisted for both R4 and R6.
func TestR4Allowlist_CgoProbe(t *testing.T) {
	root := t.TempDir()
	writeFile(t, root, "go.mod", "module example.com/probetest\n\ngo 1.27\n")
	probeDir := filepath.Join(root, "tests", "cgoprobe")
	if err := os.MkdirAll(probeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, probeDir, "crossfree.go", `package cgoprobe
/*
#include <stdlib.h>
*/
import "C"
import "unsafe"
func FreeWithLibcFree(p unsafe.Pointer) { C.free(p) }
`)
	writeFile(t, probeDir, "probe.go", `package cgoprobe
/*
#include <stdlib.h>
static void** slot(void) { return (void**)malloc(sizeof(void*)); }
static void drop(void** p) { free(p); }
*/
import "C"
import "unsafe"
func Probe() {
	s := C.slot()
	defer C.drop(s)
	v := new(int)
	dst := (*unsafe.Pointer)(unsafe.Pointer(s))
	*dst = unsafe.Pointer(v)
}
`)

	diags := runCheckerOnDir(t, probeDir, analyzers.R4Analyzer, analyzers.R6Analyzer)
	if len(diags) != 0 {
		t.Fatalf("expected 0 diagnostics for allowlisted tests/cgoprobe, got:\n%s", strings.Join(diags, "\n"))
	}
}

func runCheckerOnDir(t *testing.T, dir string, an ...*analysis.Analyzer) []string {
	t.Helper()
	env := append(os.Environ(), "CGO_ENABLED=1")
	if _, err := os.Stat(filepath.Join(dir, "go.mod")); err != nil {
		// Inside testdata/src/<pkg>: load in GOPATH mode like analysistest does.
		env = append(env, "GO111MODULE=off", "GOPATH="+analysistest.TestData())
	}
	cfg := &packages.Config{
		Mode: packages.LoadAllSyntax,
		Dir:  dir,
		Env:  env,
	}
	pkgs, err := packages.Load(cfg, ".")
	if err != nil {
		t.Fatalf("packages.Load(%s): %v", dir, err)
	}
	if len(pkgs) == 0 {
		t.Fatalf("packages.Load(%s) returned 0 packages", dir)
	}
	for _, p := range pkgs {
		if len(p.Errors) > 0 {
			t.Fatalf("packages.Load(%s) package errors: %v", dir, p.Errors)
		}
	}
	graph, err := checker.Analyze(an, pkgs, nil)
	if err != nil {
		t.Fatalf("checker.Analyze: %v", err)
	}
	var out []string
	for _, act := range graph.Roots {
		if act.Err != nil {
			t.Fatalf("analyzer %s failed: %v", act.Analyzer.Name, act.Err)
		}
		for _, d := range act.Diagnostics {
			p := act.Package.Fset.Position(d.Pos)
			out = append(out, fmt.Sprintf("%s:%d: %s", filepath.Base(p.Filename), p.Line, d.Message))
		}
	}
	return out
}

func writeFile(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestInspectCgo_FailsClosedOnUnreadableSiblingCFile verifies that vettool mode
// (R4Analyzer and R5Analyzer via InspectCgo) returns an error instead of passing
// silently when a sibling C file/header cannot be read.
func TestInspectCgo_FailsClosedOnUnreadableSiblingCFile(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "go.mod", "module example.com/unreadablehdr\n\ngo 1.27\n")
	writeFile(t, dir, "shim.go", `package unreadablehdr

/*
#cgo noescape gusset_submit
#cgo nocallback gusset_submit
extern void gusset_submit(void);
*/
import "C"

func Run() { C.gusset_submit() }
`)
	// A dangling .h symlink is not #included by Go (so packages.Load succeeds),
	// is discovered by InspectCgo via os.ReadDir + IsCSource, and fails os.ReadFile
	// regardless of UID (including root).
	brokenH := filepath.Join(dir, "broken.h")
	if err := os.Symlink(filepath.Join(dir, "missing.h"), brokenH); err != nil {
		t.Fatal(err)
	}

	cfg := &packages.Config{
		Mode: packages.LoadAllSyntax,
		Dir:  dir,
		Env:  append(os.Environ(), "CGO_ENABLED=1"),
	}
	pkgs, err := packages.Load(cfg, ".")
	if err != nil {
		t.Fatalf("packages.Load: %v", err)
	}
	for _, p := range pkgs {
		if len(p.Errors) > 0 {
			t.Fatalf("packages.Load errors: %v", p.Errors)
		}
	}

	graph, err := checker.Analyze([]*analysis.Analyzer{analyzers.R4Analyzer, analyzers.R5Analyzer}, pkgs, nil)
	if err != nil {
		t.Fatalf("checker.Analyze: %v", err)
	}
	for _, act := range graph.Roots {
		if act.Err == nil {
			t.Errorf("analyzer %s passed silently on unreadable sibling C file %s", act.Analyzer.Name, brokenH)
		}
	}
}

// TestInspectCgo_FailsClosedOnRewrittenGoFileErrors verifies that InspectCgo
// returns an error when a cgo-rewritten Go file's original source is missing or
// fails to parse.
func TestInspectCgo_FailsClosedOnRewrittenGoFileErrors(t *testing.T) {
	t.Run("missing_original_go_file", func(t *testing.T) {
		dir := t.TempDir()
		missingPath := filepath.Join(dir, "missing.go")
		cgo1Src := fmt.Sprintf("//line %s:1\npackage p\nfunc F() {}\n", missingPath)
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, filepath.Join(dir, "missing.cgo1.go"), cgo1Src, parser.ParseComments)
		if err != nil {
			t.Fatal(err)
		}
		pass := &analysis.Pass{Fset: fset, Files: []*ast.File{f}}
		if _, err := analyzers.InspectCgo(pass); err == nil {
			t.Fatalf("InspectCgo passed silently when rewritten Go file %s is missing", missingPath)
		}
	})

	t.Run("invalid_original_go_file", func(t *testing.T) {
		dir := t.TempDir()
		badPath := filepath.Join(dir, "bad.go")
		writeFile(t, dir, "bad.go", "package p\nfunc broken( {\n")
		cgo1Src := fmt.Sprintf("//line %s:1\npackage p\nfunc F() {}\n", badPath)
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, filepath.Join(dir, "bad.cgo1.go"), cgo1Src, parser.ParseComments)
		if err != nil {
			t.Fatal(err)
		}
		pass := &analysis.Pass{Fset: fset, Files: []*ast.File{f}}
		if _, err := analyzers.InspectCgo(pass); err == nil {
			t.Fatalf("InspectCgo passed silently when rewritten Go file %s has syntax errors", badPath)
		}
	})
}

// TestInspectCgo_LineDirectiveInPlainGoFile: a generated file whose //line names
// a template that is not there is checked as itself, //export included.
func TestInspectCgo_LineDirectiveInPlainGoFile(t *testing.T) {
	for _, tmpl := range []string{"sub/tmpl.go", "gram.y"} {
		t.Run(tmpl, func(t *testing.T) {
			dir := t.TempDir()
			gen := filepath.Join(dir, "gen.go")
			src := fmt.Sprintf("//line %s:1\npackage p\n\n//export F\nfunc F() {}\n", tmpl)
			writeFile(t, dir, "gen.go", src)
			fset := token.NewFileSet()
			f, err := parser.ParseFile(fset, gen, src, parser.ParseComments)
			if err != nil {
				t.Fatal(err)
			}
			info, err := analyzers.InspectCgo(&analysis.Pass{Fset: fset, Files: []*ast.File{f}})
			if err != nil {
				t.Fatalf("InspectCgo: %v", err)
			}
			if info.PkgDir != dir || len(info.ExportComments) != 1 {
				t.Fatalf("PkgDir = %q, export comments = %+v; want %q and one comment", info.PkgDir, info.ExportComments, dir)
			}
		})
	}
}
