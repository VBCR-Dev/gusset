package main

import (
	"bufio"
	"errors"
	"flag"
	"fmt"
	"go/ast"
	"go/build"
	"go/parser"
	"go/token"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/multichecker"

	"github.com/bharathvbcr/gusset/tools/gussetvet/analyzers"
	"github.com/bharathvbcr/gusset/tools/gussetvet/cparse"
)

// Exit codes, the contract of tools/internal/cliexit. This is a module of its
// own, so an adopter can `go install` it, and cannot import that package.
const (
	exitClean    = 0
	exitFailed   = 1 // a check could not run; outranks exitFindings
	exitUsage    = 2
	exitFindings = 3
)

// R5 enforcer:
// Every #cgo import of a Rust export carries #cgo noescape and #cgo nocallback;
// no C trampoline bypasses those directives; no export calls back into Go.
//
// Supports both:
//   - Standard `go vet -vettool=$(which gussetvet) ./...` / multichecker mode
//   - Backward-compatible CLI mode: `gussetvet [-exports file] [-tags list] [dir]`
func main() {
	if isMulticheckerInvocation(os.Args[1:]) {
		multichecker.Main(analyzers.AllAnalyzers()...)
		return
	}
	os.Exit(realMain(os.Args[1:], os.Stdout, os.Stderr))
}

// isMulticheckerInvocation reports whether args are intended for the standard
// go/analysis multichecker / unitchecker driver (e.g. `go vet -vettool=...`,
// `-V`, `-V=full`, `-flags`, `-json`, analyzer flags like `-gussetr4`, or a
// `.cfg` unitchecker config file). Plain `./...` directory patterns stay on
// the CLI path so `gussetvet ./...` runs the full CLI suite.
func isMulticheckerInvocation(args []string) bool {
	if len(args) == 0 {
		return false
	}
	for _, a := range args {
		if a == "-V" || strings.HasPrefix(a, "-V=") ||
			a == "-flags" || a == "-json" || a == "-source" || a == "-fix" || a == "-diff" ||
			strings.HasPrefix(a, "-gussetr1") || strings.HasPrefix(a, "-gussetr4") ||
			strings.HasPrefix(a, "-gussetr5") || strings.HasPrefix(a, "-gussetr6") ||
			strings.HasPrefix(a, "-gussetbuf") {
			return true
		}
		if strings.HasSuffix(a, ".cfg") && !strings.HasPrefix(a, "-") {
			if fi, err := os.Stat(a); err != nil || fi.Mode().IsRegular() {
				return true
			}
		}
	}
	return false
}

const usage = `Usage:
  gussetvet [-exports file] [-tags list] [-scan-module] [dir ...]
  go vet -vettool=$(which gussetvet) ./...

Checks Go packages (default internal/ffi; supports multiple directories and
./... patterns), and all cgo packages under their Go modules, against the
Gusset rules:
R5 (every C.<fn> call carries #cgo noescape and #cgo nocallback, module-wide;
every C.<fn> call in a target with an export list is on that list; no direct or
transitive C trampolines in preambles or sibling C/C++ files and headers; no
//export), R4 (no C.free/C.realloc or C free/realloc including macros,
parenthesized calls, function pointers, and C/C++ files and headers), R1 (every
export in exports.txt has a Go wrapper), R6/R16 (type-checked cgo pointer
lifetime and Rust buffer unsafe.Slice scope checks),
and local Buffer/Submit usage (missing Free on NewBuffer/CallBuffer, Bytes()
after Free, ignored Submit tickets). R5's directive check, R1, R6/R16, and
Buffer/Submit checks read the files that go build compiles; R4 and the //export
scan walk every file of each Go module containing a target, whatever its build
constraints.

  -exports file   list of exported C symbols, one per line, '#' comments allowed
                  (optional override; otherwise dir/exports.txt is read if
                  present, or C function declarations are discovered from
                  import "C" preambles automatically).
  -tags list      comma-separated build tags, as for go build -tags. Run once per
                  tag set you build with: -tags gusset_pkgconfig for Option A.
  -scan-module    scan the Go module containing dir for R4 (no C.free) and R5
                  (no //export) only, for nested modules without an exports.txt.
`

// warnRepeatedFlags inspects raw args before flag.Parse and warns on stderr if
// -tags or -exports is provided multiple times with different values, following
// a fail-closed discipline where silent overrides are surfaced explicitly.
func warnRepeatedFlags(args []string, stderr io.Writer) {
	seen := make(map[string]string)
	warned := make(map[string]bool)
	record := func(name, val string) {
		if prev, ok := seen[name]; ok && prev != val && !warned[name] {
			warned[name] = true
		}
		seen[name] = val
	}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			break
		}
		if !strings.HasPrefix(a, "-") || a == "-" {
			continue
		}
		trimmed := strings.TrimLeft(a, "-")
		name, val, hasEq := strings.Cut(trimmed, "=")
		if name != "tags" && name != "exports" {
			continue
		}
		if !hasEq && i+1 < len(args) {
			i++
			val = args[i]
		}
		record(name, val)
	}
	for _, name := range []string{"tags", "exports"} {
		if warned[name] {
			fmt.Fprintf(stderr, "gussetvet: WARNING: -%s was given more than once with different values; the last value (%q) decides\n", name, seen[name])
		}
	}
}

// realMain parses args and returns the process exit status: 0 clean (or -h),
// 1 operational error (unreadable exports, missing go.mod, parse failure),
// 2 usage error, 3 R1/R4/R5 violations found.
func realMain(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("gussetvet", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	exports := fs.String("exports", "", "")
	tagList := fs.String("tags", "", "")
	scanModule := fs.Bool("scan-module", false, "")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(stdout, usage)
			return exitClean
		}
		fmt.Fprintf(stderr, "gussetvet: %v\n\n%s", err, usage)
		return exitUsage
	}
	exportsSet := false
	fs.Visit(func(f *flag.Flag) { exportsSet = exportsSet || f.Name == "exports" })
	if exportsSet && *exports == "" {
		fmt.Fprintf(stderr, "gussetvet: -exports needs a file\n\n%s", usage)
		return exitUsage
	}
	tags, err := parseTags(*tagList)
	if err != nil {
		fmt.Fprintf(stderr, "gussetvet: -tags: %v\n\n%s", err, usage)
		return exitUsage
	}
	warnRepeatedFlags(args, stderr)
	if *scanModule {
		if exportsSet {
			fmt.Fprintf(stderr, "gussetvet: -scan-module cannot be combined with -exports\n\n%s", usage)
			return exitUsage
		}
		if fs.NArg() > 1 {
			fmt.Fprintf(stderr, "gussetvet: -scan-module expects at most one directory, got %d\n\n%s", fs.NArg(), usage)
			return exitUsage
		}
		targetDir := "."
		if fs.NArg() == 1 {
			targetDir = fs.Arg(0)
		}
		return runModuleScan(targetDir, stdout, stderr)
	}
	targetArgs := []string{"internal/ffi"}
	if fs.NArg() > 0 {
		targetArgs = fs.Args()
	}
	return runTargets(targetArgs, *exports, tags, stdout, stderr)
}

// runModuleScan checks the Go module containing targetDir for R4 (no C.free)
// and R5 (no //export) without requiring an exports.txt shim directory.
func runModuleScan(targetDir string, stdout, stderr io.Writer) int {
	root, err := moduleRoot(targetDir)
	if err != nil {
		fmt.Fprintf(stderr, "gussetvet: %v; R4 and the R5 callback scan were not run\n", err)
		return exitFailed
	}
	var violations []string
	crossFree, err := checkAllocatorSymmetry(root)
	if err != nil {
		fmt.Fprintf(stderr, "gussetvet: R4 scan failed: %v\n", err)
		return exitFailed
	}
	violations = append(violations, crossFree...)

	callbacks, err := checkNoCallbacks(root)
	if err != nil {
		fmt.Fprintf(stderr, "gussetvet: R5 callback scan failed: %v\n", err)
		return exitFailed
	}
	violations = append(violations, callbacks...)

	if len(violations) > 0 {
		fmt.Fprintln(stderr, "gussetvet: violations found:")
		for _, v := range violations {
			fmt.Fprintf(stderr, "  - %s\n", v)
		}
		return exitFindings
	}
	fmt.Fprintf(stdout, "gussetvet: R4 checks passed (no C.free or preamble free() on Rust-owned memory under %s)\n", root)
	fmt.Fprintf(stdout, "gussetvet: R5 checks passed (no //export callbacks from C into Go under %s)\n", root)
	return exitClean
}

// buildTag is what a //go:build expression accepts as a tag.
var buildTag = regexp.MustCompile(`^[A-Za-z0-9_.]+$`)

// parseTags splits a -tags value on commas, as go build does, dropping empty
// entries.
func parseTags(s string) ([]string, error) {
	var tags []string
	for t := range strings.SplitSeq(s, ",") {
		if t == "" {
			continue
		}
		if !buildTag.MatchString(t) {
			return nil, fmt.Errorf("%q is not a build tag; separate tags with commas", t)
		}
		tags = append(tags, t)
	}
	return tags, nil
}

// buildContext is go/build's default context (GOOS, GOARCH, cgo, release
// tags) with tags added: the file set `go build -tags` would compile.
func buildContext(tags []string) *build.Context {
	ctx := build.Default
	ctx.BuildTags = append(append([]string(nil), build.Default.BuildTags...), tags...)
	return &ctx
}

// run checks targetDir with no explicit exports file and no build tags and
// returns the exit status.
func run(targetDir string, stdout, stderr io.Writer) int {
	return runWith(targetDir, "", nil, stdout, stderr)
}

// runWith checks targetDir against exportsFile (optional override), building
// with tags, and returns the process exit status.
func runWith(targetDir, exportsFile string, tags []string, stdout, stderr io.Writer) int {
	return runTargets([]string{targetDir}, exportsFile, tags, stdout, stderr)
}

type resolvedTarget struct {
	dir         string
	fromPattern bool
}

// runTargets expands targetArgs (explicit directories and/or ./... patterns)
// and enforces R5, R4, R1, and local Buffer/Submit rules across all targets.
func runTargets(targetArgs []string, exportsFile string, tags []string, stdout, stderr io.Writer) int {
	ctx := buildContext(tags)

	var explicitExports []string
	if exportsFile != "" {
		var err error
		explicitExports, err = readExports(exportsFile)
		if err != nil {
			fmt.Fprintf(stderr, "gussetvet: %v\n", err)
			return exitFailed
		}
	}

	targets, err := expandTargets(targetArgs)
	if err != nil {
		fmt.Fprintf(stderr, "gussetvet: %v\n", err)
		return exitFailed
	}
	if len(tags) > 0 {
		fmt.Fprintf(stderr, "gussetvet: WARNING: -tags=%s narrows R1/R5 analysis to files matching those build tags; files excluded by build constraints are not checked\n", strings.Join(tags, ","))
	}
	if !ctx.CgoEnabled {
		fmt.Fprintln(stderr, "gussetvet: WARNING: CGO_ENABLED=0 narrows analysis coverage; files requiring the cgo build tag are excluded")
	}

	var violations []finding
	var roots []string
	seenRoots := make(map[string]bool)
	rootExports := make(map[string]map[string]bool)
	checkedR1Pkgs := 0
	checkedDirs := make(map[string]bool) // absolute dirs already analyzed as targets

	// Ensure programmatic analyzer config is always clean on exit.
	defer resetAnalyzerConfig()

	for _, t := range targets {
		root, err := moduleRoot(t.dir)
		if err != nil {
			fmt.Fprintf(stderr, "gussetvet: %v; R4 and the R5 callback scan were not run\n", err)
			return exitFailed
		}
		if !seenRoots[root] {
			seenRoots[root] = true
			roots = append(roots, root)
		}

		cgoPkg, err := hasCgoImport(ctx, t.dir)
		if err != nil {
			fmt.Fprintf(stderr, "gussetvet: %v\n", err)
			return exitFailed
		}

		var exports []string
		listed := true // false when exports were inferred from the preamble
		if cgoPkg || !t.fromPattern {
			if exportsFile != "" {
				exports = explicitExports
			} else {
				defaultFile := filepath.Join(t.dir, "exports.txt")
				if _, statErr := os.Stat(defaultFile); statErr == nil {
					exports, err = readExports(defaultFile)
					if err != nil {
						fmt.Fprintf(stderr, "gussetvet: %v\n", err)
						return exitFailed
					}
				} else if !os.IsNotExist(statErr) {
					fmt.Fprintf(stderr, "gussetvet: cannot stat %s: %v\n", defaultFile, statErr)
					return exitFailed
				} else {
					listed = false
					exports, err = discoverPreambleExports(ctx, t.dir)
					if err != nil {
						fmt.Fprintf(stderr, "gussetvet: %v\n", err)
						return exitFailed
					}
					if len(exports) == 0 && !t.fromPattern {
						fmt.Fprintf(stderr, "gussetvet: no exports found in %s (no exports.txt and no C function declarations in import \"C\" preamble); nothing was checked\n", t.dir)
						return exitFailed
					}
				}
			}
		} else {
			listed = false
		}

		if !t.fromPattern {
			sawCgo, err := packageHasCgoDirectives(ctx, t.dir)
			if err != nil {
				fmt.Fprintf(stderr, "gussetvet: %v; R5 was not checked\n", err)
				return exitFailed
			}
			if !sawCgo {
				fmt.Fprintf(stderr, "gussetvet: no cgo preamble with #cgo lines in %s; R5 was not checked\n", t.dir)
				return exitFailed
			}
		}
		absDir, err := filepath.Abs(t.dir)
		if err != nil {
			fmt.Fprintf(stderr, "gussetvet: cannot resolve %s: %v\n", t.dir, err)
			return exitFailed
		}
		checkedDirs[absDir] = true

		if len(exports) > 0 {
			exportSet := makeExportSet(exports)
			if rootExports[root] == nil {
				rootExports[root] = make(map[string]bool, len(exportSet))
			}
			for sym := range exportSet {
				rootExports[root][sym] = true
			}
		}

		pkg, err := loadPackageForAnalysis(ctx, t.dir, tags, stderr)
		if err != nil {
			fmt.Fprintf(stderr, "gussetvet: %v\n", err)
			return exitFailed
		}
		if pkg == nil {
			continue
		}

		resetAnalyzerConfig()
		if len(exports) > 0 {
			analyzers.SetExports(exports)
		}
		if listed && len(exports) > 0 {
			analyzers.SetR1TargetDir(absDir)
			checkedR1Pkgs++
		} else {
			// Prevent R1 from running on pure-Go or non-shim cgo packages without exports.txt.
			analyzers.SetR1TargetDir("__none__")
		}
		analyzers.SetR5EnforceExportList(&listed)

		pkgViolations, err := analyzePackage(pkg, root, true, analyzers.AllAnalyzers())
		if err != nil {
			fmt.Fprintf(stderr, "gussetvet: %v\n", err)
			return exitFailed
		}
		violations = appendFindings(violations, "", pkgViolations)
	}

	// Module-wide checks:
	// 1. Run BufferTicketAnalyzer (and R6Analyzer) on all non-target packages
	//    under each module root, plus R5Analyzer on any non-target cgo packages.
	// 2. Scan every file (including uncompiled build-tagged files and C/C++ sources)
	//    for R4 (C.free/C.realloc + C free/realloc) and R5 (//export callbacks).
	for _, root := range roots {
		dirs, err := walkPackageDirs(root)
		if err != nil {
			fmt.Fprintf(stderr, "gussetvet: %v; R5 was not checked\n", err)
			return exitFailed
		}
		rootExportSlice := sortedKeys(rootExports[root])
		falseVal := false
		for _, pkgDir := range dirs {
			if checkedDirs[pkgDir] {
				continue
			}
			checkedDirs[pkgDir] = true
			cgoPkg, err := hasCgoImport(ctx, pkgDir)
			if err != nil {
				fmt.Fprintf(stderr, "gussetvet: %v; R5 was not checked\n", err)
				return exitFailed
			}
			pkg, err := loadPackageForAnalysis(ctx, pkgDir, tags, stderr)
			if err != nil {
				fmt.Fprintf(stderr, "gussetvet: %v\n", err)
				return exitFailed
			}
			if pkg == nil {
				continue
			}
			modAnalyzers := []*analysis.Analyzer{analyzers.BufferTicketAnalyzer, analyzers.R6Analyzer}
			resetAnalyzerConfig()
			if cgoPkg {
				if len(rootExportSlice) > 0 {
					analyzers.SetExports(rootExportSlice)
				}
				analyzers.SetR5EnforceExportList(&falseVal)
				modAnalyzers = append(modAnalyzers, analyzers.R5Analyzer)
			}

			modViolations, err := analyzePackage(pkg, root, false, modAnalyzers)
			if err != nil {
				fmt.Fprintf(stderr, "gussetvet: %v\n", err)
				return exitFailed
			}
			violations = appendFindings(violations, root, modViolations)
		}

		crossFree, err := checkAllocatorSymmetry(root)
		if err != nil {
			fmt.Fprintf(stderr, "gussetvet: R4 scan failed: %v\n", err)
			return exitFailed
		}
		violations = appendFindings(violations, root, crossFree)

		callbacks, err := checkNoCallbacks(root)
		if err != nil {
			fmt.Fprintf(stderr, "gussetvet: R5 callback scan failed: %v\n", err)
			return exitFailed
		}
		violations = appendFindings(violations, root, callbacks)
	}

	violations = dedupViolations(violations)

	if len(violations) > 0 {
		fmt.Fprintln(stderr, "gussetvet: violations found:")
		for _, v := range violations {
			fmt.Fprintf(stderr, "  - %s\n", v.text)
		}
		return exitFindings
	}

	for _, root := range roots {
		fmt.Fprintf(stdout, "gussetvet: R5 checks passed (all C calls under %s carry noescape and nocallback; no C trampolines)\n", root)
		fmt.Fprintf(stdout, "gussetvet: R4 checks passed (no C.free/C.realloc or C free/realloc on Rust-owned memory under %s)\n", root)
		fmt.Fprintf(stdout, "gussetvet: R5 checks passed (no //export callbacks from C into Go under %s)\n", root)
	}
	if checkedR1Pkgs > 0 {
		fmt.Fprintln(stdout, "gussetvet: R1 checks passed (every export has a Go wrapper)")
	}
	fmt.Fprintln(stdout, "gussetvet: buffer and ticket checks passed")
	fmt.Fprintln(stdout, "gussetvet: R6/R16 checks passed")
	return exitClean
}

// finding is one report line and the directory its file path is relative to;
// an empty base means the current directory.
type finding struct {
	base string
	text string
}

func appendFindings(dst []finding, base string, texts []string) []finding {
	for _, text := range texts {
		dst = append(dst, finding{base: base, text: text})
	}
	return dst
}

// dedupViolations removes a finding reported by both a go/analysis pass on a
// target package and the module-wide scan. Findings match only when the
// resolved file, the line and the message all agree, so files with the same
// name in different packages stay apart.
func dedupViolations(in []finding) []finding {
	seen := make(map[string]bool, len(in))
	out := make([]finding, 0, len(in))
	for _, v := range in {
		key := violationDedupKey(v)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, v)
	}
	return out
}

func violationDedupKey(v finding) string {
	path, rest, ok := strings.Cut(v.text, ":")
	if !ok {
		return v.text
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(v.base, path)
	}
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	return path + ":" + rest
}

func makeExportSet(exports []string) map[string]bool {
	exportSet := make(map[string]bool, len(exports))
	for _, fn := range exports {
		fn = strings.TrimSpace(fn)
		if fn == "" || strings.HasPrefix(fn, "#") {
			continue
		}
		exportSet[fn] = true
	}
	return exportSet
}

func fileImportsC(file *ast.File) bool {
	for _, imp := range file.Imports {
		if imp.Path.Value == `"C"` {
			return true
		}
	}
	return false
}

// checkDirectives enforces R5 on the cgo preambles of the single package in dir
// using R5Analyzer.
func checkDirectives(ctx *build.Context, dir string, exports []string) ([]string, error) {
	sawCgo, err := packageHasCgoDirectives(ctx, dir)
	if err != nil {
		return nil, err
	}
	if !sawCgo {
		return nil, fmt.Errorf("no cgo preamble with #cgo lines in %s", dir)
	}
	pkg, err := loadPackageForAnalysis(ctx, dir, ctxExtraTags(ctx), io.Discard)
	if err != nil {
		return nil, err
	}
	defer resetAnalyzerConfig()
	analyzers.SetExports(exports)
	trueVal := true
	analyzers.SetR5EnforceExportList(&trueVal)
	return analyzePackage(pkg, "", true, []*analysis.Analyzer{analyzers.R5Analyzer})
}

// walkPackageDirs returns all directories under root that belong to the module,
// using the same module-boundary rules as walkGo.
func walkPackageDirs(root string) ([]string, error) {
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return nil, fmt.Errorf("cannot resolve %s: %w", root, err)
	}
	replaced, err := replacedDirs(absRoot)
	if err != nil {
		return nil, err
	}
	var dirs []string
	err = filepath.WalkDir(absRoot, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			return nil
		}
		if path != absRoot {
			name := d.Name()
			if strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") || name == "testdata" {
				return filepath.SkipDir
			}
			if filepath.Dir(path) == absRoot && (name == "target" || name == "vendor") {
				return filepath.SkipDir
			}
			if _, err := os.Stat(filepath.Join(path, "go.mod")); err == nil && !replaced[path] {
				return filepath.SkipDir
			}
		}
		dirs = append(dirs, path)
		return nil
	})
	return dirs, err
}

// packageFiles returns the files of dir that the build compiles into the
// package under ctx: non-test .go files whose //go:build line and GOOS/GOARCH
// filename suffix ctx.MatchFile accepts.
func packageFiles(ctx *build.Context, dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("cannot read %s: %w", dir, err)
	}
	var files []string
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		match, err := ctx.MatchFile(dir, name)
		if err != nil {
			return nil, fmt.Errorf("build constraints for %s: %w", filepath.Join(dir, name), err)
		}
		if match {
			files = append(files, filepath.Join(dir, name))
		}
	}
	return files, nil
}

// moduleRoot returns the directory of the nearest go.mod at or above dir.
func moduleRoot(dir string) (string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", fmt.Errorf("cannot resolve %s: %w", dir, err)
	}
	for d := abs; ; d = filepath.Dir(d) {
		if _, err := os.Stat(filepath.Join(d, "go.mod")); err == nil {
			return d, nil
		} else if !os.IsNotExist(err) {
			return "", fmt.Errorf("cannot stat %s: %w", filepath.Join(d, "go.mod"), err)
		}
		if filepath.Dir(d) == d {
			return "", fmt.Errorf("no go.mod at or above %s, so there is no module to scan", abs)
		}
	}
}

// crossFreeAllowed lists the paths permitted to call C.free.
var crossFreeAllowed = map[string]bool{
	filepath.Join("tests", "cgoprobe", "probe.go"):     true,
	filepath.Join("tests", "cgoprobe", "crossfree.go"): true,
}

// checkAllocatorSymmetry enforces R4 statically across the module at root:
//   - Rejects Go C.free and C.realloc references (call, alias, value).
//   - Parses every import "C" preamble, C source and header with modernc.org/cc/v4
//     to reject free, realloc, (free)(p), (realloc)(p, n), macro aliases, and
//     function pointers, honoring tests/cgoprobe allowlisting.
func checkAllocatorSymmetry(root string) ([]string, error) {
	var violations []string
	seen := make(map[string]bool)
	add := func(msg string) {
		if !seen[msg] {
			seen[msg] = true
			violations = append(violations, msg)
		}
	}

	err := walkGo(root, func(rel string, fset *token.FileSet, file *ast.File) {
		if crossFreeAllowed[rel] || analyzers.CrossFreeAllowed(rel) {
			return
		}
		if fileImportsC(file) {
			ast.Inspect(file, func(n ast.Node) bool {
				sel, ok := n.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				if pkg, ok := sel.X.(*ast.Ident); ok && pkg.Name == "C" && (sel.Sel.Name == "free" || sel.Sel.Name == "realloc") {
					add(fmt.Sprintf(
						"%s:%d: R4: C.%s on Rust-owned memory; use gusset_buf_free / Buffer.Free",
						rel, fset.Position(sel.Pos()).Line, sel.Sel.Name))
				}
				return true
			})
		}

		// Parse import "C" preambles using modernc.org/cc/v4.
		pkgDir := filepath.Dir(filepath.Join(root, rel))
		for _, pr := range extractPreambleBlocks(file, fset) {
			unit := cparse.ParsePreamble(rel, pr.text, cparse.ParseOptions{
				IncludeDirs: []string{pkgDir},
				LineOffset:  pr.startLine - 1,
			})
			for _, ref := range unit.AllocRefs {
				add(formatPreambleAllocViolation(rel, ref))
			}
		}
	})
	if err != nil {
		return nil, err
	}

	// Also scan the C sources and headers in every module package directory.
	cErr := walkC(root, func(rel, absPath string) error {
		if crossFreeAllowed[rel] || analyzers.CrossFreeAllowed(rel) {
			return nil
		}
		unit, err := cparse.ParseFile(absPath, cparse.ParseOptions{
			IncludeDirs: []string{filepath.Dir(absPath)},
		})
		if err != nil {
			return fmt.Errorf("parse %s: %w", absPath, err)
		}
		if unit == nil {
			return nil
		}
		for _, ref := range unit.AllocRefs {
			add(fmt.Sprintf(
				"%s:%d: R4: %s in C code; Rust memory is released only by its own *_free export",
				rel, ref.Line, ref.Symbol))
		}
		return nil
	})
	if cErr != nil {
		return nil, cErr
	}

	return violations, nil
}

// checkNoCallbacks enforces the other half of R5: no Go function is exported
// to C via `//export`.
func checkNoCallbacks(root string) ([]string, error) {
	var violations []string
	err := walkGo(root, func(rel string, fset *token.FileSet, file *ast.File) {
		for _, cg := range file.Comments {
			for _, c := range cg.List {
				if strings.HasPrefix(c.Text, "//export ") {
					violations = append(violations, fmt.Sprintf(
						"%s:%d: R5: //export makes Go callable from C; Gusset exports must never call back into Go",
						rel, fset.Position(c.Pos()).Line))
				}
			}
		}
	})
	return violations, err
}

// checkWrappers requires a Go reference to every export in exports from the
// ffi package using R1Analyzer.
func checkWrappers(ctx *build.Context, dir string, exports []string) ([]string, error) {
	pkg, err := loadPackageForAnalysis(ctx, dir, ctxExtraTags(ctx), io.Discard)
	if err != nil {
		return nil, err
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	var cleaned []string
	for _, fn := range exports {
		fn = strings.TrimSpace(fn)
		if fn == "" || strings.HasPrefix(fn, "#") {
			continue
		}
		cleaned = append(cleaned, fn)
	}
	defer resetAnalyzerConfig()
	analyzers.SetExports(cleaned)
	analyzers.SetR1TargetDir(absDir)
	return analyzePackage(pkg, "", true, []*analysis.Analyzer{analyzers.R1Analyzer})
}

func formatPreambleAllocViolation(rel string, ref cparse.Ref) string {
	switch ref.Symbol {
	case "free":
		if ref.Kind == cparse.RefCall {
			return fmt.Sprintf(
				"%s:%d: R4: free() in a cgo preamble; Rust memory is released only by its own *_free export",
				rel, ref.Line)
		}
		return fmt.Sprintf(
			"%s:%d: R4: free reference in a cgo preamble; Rust memory is released only by its own *_free export",
			rel, ref.Line)
	default:
		return fmt.Sprintf(
			"%s:%d: R4: %s in a cgo preamble; Rust memory is released only by its own *_free export",
			rel, ref.Line, ref.Symbol)
	}
}

// importDoc returns the comment group cmd/cgo reads as imp's preamble: the
// ImportSpec's own doc, or its GenDecl's when imp is the only spec in it.
func importDoc(file *ast.File, imp *ast.ImportSpec) *ast.CommentGroup {
	if imp.Doc != nil {
		return imp.Doc
	}
	for _, d := range file.Decls {
		if g, ok := d.(*ast.GenDecl); ok && g.Tok == token.IMPORT && len(g.Specs) == 1 && g.Specs[0] == imp {
			return g.Doc
		}
	}
	return nil
}

// preambleLines returns the preamble lines of `import "C"` as cmd/cgo reads them:
// only the Go comment delimiters are removed, so inside a /* */ block a line
// starting with // is a C comment and not a directive.
func preambleLines(file *ast.File) []string {
	var out []string
	for _, imp := range file.Imports {
		if imp.Path.Value != `"C"` {
			continue
		}
		doc := importDoc(file, imp)
		if doc == nil {
			continue
		}
		for _, c := range doc.List {
			text := c.Text
			if inner, ok := strings.CutPrefix(text, "/*"); ok {
				text = strings.TrimSuffix(inner, "*/")
			} else {
				text = strings.TrimPrefix(text, "//")
			}
			out = append(out, strings.Split(text, "\n")...)
		}
	}
	return out
}

type preambleBlock struct {
	text      string
	startLine int
}

func extractPreambleBlocks(file *ast.File, fset *token.FileSet) []preambleBlock {
	var out []preambleBlock
	for _, imp := range file.Imports {
		if imp.Path.Value != `"C"` {
			continue
		}
		doc := importDoc(file, imp)
		if doc == nil || len(doc.List) == 0 {
			continue
		}
		startLine := fset.Position(doc.List[0].Pos()).Line
		endLine := fset.Position(doc.List[len(doc.List)-1].End()).Line
		totalLines := max(endLine-startLine+1, 1)
		lines := make([]string, totalLines)
		for _, c := range doc.List {
			cStart := fset.Position(c.Pos()).Line
			text := c.Text
			if strings.HasPrefix(text, "//") {
				idx := cStart - startLine
				if idx >= 0 && idx < len(lines) {
					lines[idx] = strings.TrimPrefix(text, "//")
				}
			} else if after, ok := strings.CutPrefix(text, "/*"); ok {
				inner := after
				inner = strings.TrimSuffix(inner, "*/")
				parts := strings.Split(inner, "\n")
				for i, part := range parts {
					idx := (cStart - startLine) + i
					if idx >= 0 && idx < len(lines) {
						lines[idx] = part
					}
				}
			}
		}
		out = append(out, preambleBlock{
			text:      strings.Join(lines, "\n"),
			startLine: startLine,
		})
	}
	return out
}

// walkGo parses every .go file of the module at root, test files included.
func walkGo(root string, visit func(rel string, fset *token.FileSet, file *ast.File)) error {
	fset := token.NewFileSet()
	replaced, err := replacedDirs(root)
	if err != nil {
		return err
	}
	return filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if skipModuleDir(root, path, d.Name(), replaced) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") {
			return nil
		}
		file, err := parser.ParseFile(fset, path, nil, parser.ParseComments)
		if err != nil {
			return fmt.Errorf("parse %s: %w", path, err)
		}
		rel, rerr := filepath.Rel(root, path)
		if rerr != nil {
			rel = path
		}
		visit(rel, fset, file)
		return nil
	})
}

// walkC visits every C source and header of the module at root.
func walkC(root string, visit func(rel, absPath string) error) error {
	replaced, err := replacedDirs(root)
	if err != nil {
		return err
	}
	return filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if skipModuleDir(root, path, d.Name(), replaced) {
				return filepath.SkipDir
			}
			return nil
		}
		// go build ignores these names, and editors use them for lock files.
		if !analyzers.IsCSource(path) || strings.HasPrefix(d.Name(), ".") || strings.HasPrefix(d.Name(), "_") {
			return nil
		}
		rel, rerr := filepath.Rel(root, path)
		if rerr != nil {
			rel = path
		}
		return visit(rel, path)
	})
}

func skipModuleDir(root, path, name string, replaced map[string]bool) bool {
	if path == root {
		return false
	}
	if strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") || name == "testdata" {
		return true
	}
	if filepath.Dir(path) == root && (name == "target" || name == "vendor") {
		return true
	}
	if _, err := os.Stat(filepath.Join(path, "go.mod")); err == nil && !replaced[path] {
		return true
	}
	return false
}

// replaceTarget matches the local-directory right-hand side of a go.mod replace
// directive, in the single-line and the block form.
var replaceTarget = regexp.MustCompile(`=>\s*"?(\.{1,2}/[^\s"]*|\.)"?\s*(//.*)?$`)

// replacedDirs returns the directories root's go.mod replaces a module with.
func replacedDirs(root string) (map[string]bool, error) {
	lines, err := readLines(filepath.Join(root, "go.mod"))
	if errors.Is(err, os.ErrNotExist) {
		return map[string]bool{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read go.mod in %s: %w", root, err)
	}
	dirs := map[string]bool{}
	for _, line := range lines {
		if m := replaceTarget.FindStringSubmatch(strings.TrimSpace(line)); m != nil {
			dirs[filepath.Join(root, filepath.FromSlash(m[1]))] = true
		}
	}
	return dirs, nil
}

func readLines(path string) ([]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var lines []string
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		lines = append(lines, scanner.Text())
	}
	return lines, scanner.Err()
}

// readExports reads the export list at path: one symbol per line, blank lines
// and '#' comments dropped.
func readExports(path string) ([]string, error) {
	return analyzers.ReadExports(path)
}
