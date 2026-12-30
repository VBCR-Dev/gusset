package main

import (
	"fmt"
	"go/ast"
	"go/build"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/checker"
	"golang.org/x/tools/go/packages"

	"github.com/bharathvbcr/gusset/tools/gussetvet/analyzers"
)

// loadPackageForAnalysis loads the Go package in dir under ctx and tags using
// golang.org/x/tools/go/packages. If packages.Load cannot compile cgo (for
// example, in isolated fixtures with missing pkg-config or stub C declarations)
// while the Go files themselves are syntactically valid, it falls back to
// parsing and type-checking the build-matched files directly so the exact same
// go/analysis passes still execute. Load and type errors do not stop the run,
// but they leave typed checks with partial information, so warn gets a line
// naming the first one.
func loadPackageForAnalysis(ctx *build.Context, dir string, tags []string, warn io.Writer) (*packages.Package, error) {
	filenames, err := packageFiles(ctx, dir)
	if err != nil {
		return nil, err
	}
	if len(filenames) == 0 {
		return nil, nil
	}

	absDir, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("cannot resolve %s: %w", dir, err)
	}

	// Verify Go syntax up front so syntax errors always fail closed (exit 1),
	// even if packages.Load fails earlier during cgo preprocessing.
	rawFset := token.NewFileSet()
	rawFiles := make([]*ast.File, 0, len(filenames))
	for _, fn := range filenames {
		f, parseErr := parser.ParseFile(rawFset, fn, nil, parser.ParseComments)
		if parseErr != nil {
			return nil, fmt.Errorf("parse error in %s: %w", fn, parseErr)
		}
		rawFiles = append(rawFiles, f)
	}

	// Attempt full go/packages loading when a go.mod exists at or above dir.
	if _, modErr := moduleRoot(absDir); modErr == nil {
		env := append([]string(nil), os.Environ()...)
		if ctx.CgoEnabled {
			env = append(env, "CGO_ENABLED=1")
		} else {
			env = append(env, "CGO_ENABLED=0")
		}
		var buildFlags []string
		if len(tags) > 0 {
			buildFlags = append(buildFlags, "-tags="+strings.Join(tags, ","))
		}
		cfg := &packages.Config{
			Mode:       packages.LoadSyntax,
			Dir:        absDir,
			Env:        env,
			BuildFlags: buildFlags,
		}
		pkgs, loadErr := packages.Load(cfg, ".")
		if loadErr == nil && len(pkgs) > 0 {
			pkg := pkgs[0]
			for _, pe := range pkg.Errors {
				if pe.Kind == packages.ParseError {
					return nil, fmt.Errorf("parse error in %s: %s", dir, pe.Msg)
				}
			}
			if len(pkg.Syntax) > 0 && pkg.Types != nil && pkg.TypesInfo != nil && pkg.TypesSizes != nil {
				// Syntax errors were already rejected above; clear non-parse type/import
				// errors (e.g. unresolved external modules in isolated test fixtures) so
				// checker.Analyze still runs all passes on the parsed AST and TypesInfo.
				if len(pkg.Errors) > 0 {
					warnPartialTypes(warn, dir, len(pkg.Errors), pkg.Errors[0])
				}
				pkg.Errors = nil
				pkg.IllTyped = false
				return pkg, nil
			}
		}
	}

	// Fallback: type-check the already-parsed Go files in-process so all
	// go/analysis passes still run with TypesInfo on synthetic/cgo-stub packages.
	pkgName := rawFiles[0].Name.Name
	info := &types.Info{
		Types:      make(map[ast.Expr]types.TypeAndValue),
		Defs:       make(map[*ast.Ident]types.Object),
		Uses:       make(map[*ast.Ident]types.Object),
		Implicits:  make(map[ast.Node]types.Object),
		Selections: make(map[*ast.SelectorExpr]*types.Selection),
		Scopes:     make(map[ast.Node]*types.Scope),
		Instances:  make(map[*ast.Ident]types.Instance),
	}
	sizes := types.SizesFor("gc", build.Default.GOARCH)
	var typeErrs []error
	tcfg := types.Config{
		Importer: importer.Default(),
		Sizes:    sizes,
		// Unresolved C or external imports are expected in isolated fixtures.
		Error: func(err error) { typeErrs = append(typeErrs, err) },
	}
	tpkg, _ := tcfg.Check(pkgName, rawFset, rawFiles, info)
	if len(typeErrs) > 0 {
		warnPartialTypes(warn, dir, len(typeErrs), typeErrs[0])
	}
	if tpkg == nil {
		tpkg = types.NewPackage(pkgName, pkgName)
	}
	return &packages.Package{
		ID:              absDir,
		Name:            pkgName,
		PkgPath:         pkgName,
		GoFiles:         filenames,
		CompiledGoFiles: filenames,
		Fset:            rawFset,
		Syntax:          rawFiles,
		Types:           tpkg,
		TypesInfo:       info,
		TypesSizes:      sizes,
	}, nil
}

func warnPartialTypes(w io.Writer, dir string, n int, first error) {
	msg, _, _ := strings.Cut(first.Error(), "\n")
	fmt.Fprintf(w, "gussetvet: WARNING: %s has %d load or type error(s), so R6/R16 and buffer checks may miss findings there; first: %s\n", dir, n, msg)
}

// analyzePackage executes the given go/analysis analyzers on pkg via
// golang.org/x/tools/go/analysis/checker and returns formatted diagnostic strings.
func analyzePackage(pkg *packages.Package, root string, isTarget bool, an []*analysis.Analyzer) ([]string, error) {
	if pkg == nil {
		return nil, nil
	}
	graph, err := checker.Analyze(an, []*packages.Package{pkg}, nil)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, act := range graph.Roots {
		if act.Err != nil {
			return nil, act.Err
		}
		for _, d := range act.Diagnostics {
			p := act.Package.Fset.Position(d.Pos)
			display := p.Filename
			if root != "" && !isTarget {
				if rel, rerr := filepath.Rel(root, p.Filename); rerr == nil {
					display = rel
				}
			}
			if act.Analyzer == analyzers.R5Analyzer && strings.HasPrefix(d.Message, "R5: missing '") {
				out = append(out, fmt.Sprintf("%s: %s (line %d)", display, strings.TrimPrefix(d.Message, "R5: "), p.Line))
			} else {
				out = append(out, fmt.Sprintf("%s:%d: %s", display, p.Line, d.Message))
			}
		}
	}
	return out, nil
}

// resetAnalyzerConfig clears all programmatic analyzer configuration overrides.
func resetAnalyzerConfig() {
	analyzers.SetExports(nil)
	analyzers.SetExportsFile("")
	analyzers.SetR1TargetDir("")
	analyzers.SetR5EnforceExportList(nil)
}

// packageHasCgoDirectives reports whether any build-matched Go file in dir
// contains at least one `#cgo ` directive inside an `import "C"` preamble.
func packageHasCgoDirectives(ctx *build.Context, dir string) (bool, error) {
	filenames, err := packageFiles(ctx, dir)
	if err != nil {
		return false, err
	}
	fset := token.NewFileSet()
	for _, filename := range filenames {
		file, err := parser.ParseFile(fset, filename, nil, parser.ParseComments)
		if err != nil {
			return false, fmt.Errorf("parse error in %s: %w", filename, err)
		}
		for _, line := range preambleLines(file) {
			text := strings.Join(strings.Fields(line), " ")
			if strings.HasPrefix(text, "#cgo ") {
				return true, nil
			}
		}
	}
	return false, nil
}

func sortedKeys(m map[string]bool) []string {
	if len(m) == 0 {
		return nil
	}
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func ctxExtraTags(ctx *build.Context) []string {
	if ctx == nil || len(ctx.BuildTags) <= len(build.Default.BuildTags) {
		return nil
	}
	return ctx.BuildTags[len(build.Default.BuildTags):]
}

// runBufferTicketAnalyzer runs BufferTicketAnalyzer on dirs (used by unit tests).
func runBufferTicketAnalyzer(ctx *build.Context, dirs []string) ([]string, error) {
	tags := ctxExtraTags(ctx)
	var violations []string
	for _, dir := range dirs {
		pkg, err := loadPackageForAnalysis(ctx, dir, tags, io.Discard)
		if err != nil {
			return nil, err
		}
		v, err := analyzePackage(pkg, "", true, []*analysis.Analyzer{analyzers.BufferTicketAnalyzer})
		if err != nil {
			return nil, err
		}
		violations = append(violations, v...)
	}
	return violations, nil
}
