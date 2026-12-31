package analyzers

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"golang.org/x/tools/go/analysis"

	"github.com/bharathvbcr/gusset/tools/gussetvet/cparse"
)

// GoCRef represents a reference from Go code to a C symbol (e.g. C.gusset_submit,
// C.free, C.realloc, or a C trampoline wrapper).
type GoCRef struct {
	Name     string
	Filename string
	Pos      token.Pos
	Line     int
	IsCall   bool
}

// exemptCSymbols lists cgo built-in helpers and standard C scalar/stdint type
// names whose `C.<name>(x)` syntax is a Go/cgo conversion or helper rather than
// a call to a C function requiring #cgo noescape / nocallback.
var exemptCSymbols = map[string]bool{
	// cgo built-in helpers
	"GoBytes":   true,
	"GoString":  true,
	"GoStringN": true,
	"CString":   true,
	"CBytes":    true,

	// C built-in scalar types
	"char":          true,
	"schar":         true,
	"uchar":         true,
	"short":         true,
	"ushort":        true,
	"int":           true,
	"uint":          true,
	"long":          true,
	"ulong":         true,
	"longlong":      true,
	"ulonglong":     true,
	"float":         true,
	"double":        true,
	"complexfloat":  true,
	"complexdouble": true,
	"bool":          true,
	"_Bool":         true,
	"void":          true,

	// stdint / stddef / sys types
	"int8_t":         true,
	"int16_t":        true,
	"int32_t":        true,
	"int64_t":        true,
	"uint8_t":        true,
	"uint16_t":       true,
	"uint32_t":       true,
	"uint64_t":       true,
	"int_least8_t":   true,
	"int_least16_t":  true,
	"int_least32_t":  true,
	"int_least64_t":  true,
	"uint_least8_t":  true,
	"uint_least16_t": true,
	"uint_least32_t": true,
	"uint_least64_t": true,
	"int_fast8_t":    true,
	"int_fast16_t":   true,
	"int_fast32_t":   true,
	"int_fast64_t":   true,
	"uint_fast8_t":   true,
	"uint_fast16_t":  true,
	"uint_fast32_t":  true,
	"uint_fast64_t":  true,
	"intptr_t":       true,
	"uintptr_t":      true,
	"intmax_t":       true,
	"uintmax_t":      true,
	"size_t":         true,
	"ssize_t":        true,
	"ptrdiff_t":      true,
	"wchar_t":        true,
	"off_t":          true,
	"pid_t":          true,
	"uid_t":          true,
	"gid_t":          true,
	"mode_t":         true,
	"time_t":         true,
}

// IsExemptCSymbol reports whether name is a cgo helper or standard C scalar/type
// name whose `C.<name>(x)` form is a conversion rather than a C function call.
func IsExemptCSymbol(name string) bool {
	if exemptCSymbols[name] {
		return true
	}
	return strings.HasPrefix(name, "struct_") ||
		strings.HasPrefix(name, "union_") ||
		strings.HasPrefix(name, "enum_")
}

// ExportComment represents a `//export <name>` cgo callback directive.
type ExportComment struct {
	Text     string
	Filename string
	Pos      token.Pos
	Line     int
}

// PackageCgoInfo aggregates all cgo preambles, directives, Go C.<sym> references,
// `//export` comments, and parsed C AST call graphs (across both preambles and
// sibling C sources and headers) for a single analyzed Go package.
type PackageCgoInfo struct {
	PkgDir         string
	OrigFiles      []string
	Directives     map[string]bool // package-wide `#cgo ...` lines from import "C" preambles
	SawCgo         bool
	GoCRefs        []GoCRef
	ExportComments []ExportComment
	CGraph         *cparse.Graph
	CFiles         []string
	fileCache      map[string]*token.File
}

// InspectCgo extracts raw cgo preambles, sibling C sources and headers, Go C.<name> references,
// and //export directives from pass, handling both raw Go files and cmd/cgo-rewritten
// virtual files (.cgo1.go / _cgo_gotypes.go).
func InspectCgo(pass *analysis.Pass) (*PackageCgoInfo, error) {
	info := &PackageCgoInfo{
		Directives: make(map[string]bool),
		fileCache:  make(map[string]*token.File),
	}

	// Index existing token.Files in pass.Fset by clean path so we can reuse exact
	// token.Pos values whenever the file is already in pass.Fset.
	pass.Fset.Iterate(func(tf *token.File) bool {
		info.fileCache[filepath.Clean(tf.Name())] = tf
		return true
	})

	// Determine original .go files and whether pass.Files contains raw or cgo-rewritten files.
	type origFile struct {
		path    string
		astFile *ast.File // non-nil if pass.Files already has the raw AST
		fset    *token.FileSet
	}
	origByPath := make(map[string]*origFile)
	var origOrder []string

	for _, f := range pass.Files {
		rawPos := pass.Fset.PositionFor(f.Package, false)
		cleanRaw := filepath.Clean(rawPos.Filename)

		// Only cmd/cgo's output stands in for another file. In any other file a
		// //line directive names a generator's input, which need not exist.
		origPath := cleanRaw
		if isCgoGeneratedName(cleanRaw) {
			origPath = resolveOriginalGoFile(pass.Fset, f)
		}
		if origPath == "" {
			continue
		}
		cleanOrig := filepath.Clean(origPath)

		// Skip synthetic _cgo_gotypes.go / _cgo_imports.go when finding the package dir
		// unless no real file has been seen yet.
		isSyntheticCgo := isCgoGeneratedName(cleanRaw) || isCgoGeneratedName(cleanOrig)
		if !isCgoGeneratedName(cleanOrig) && info.PkgDir == "" {
			info.PkgDir = filepath.Dir(cleanOrig)
		}

		// Record Go C.<name> references from the type-checked AST (handles both raw
		// `C.<name>` and cgo-rewritten `_Cfunc_<name>` / `_C2func_<name>`).
		collectTypedCRefs(pass, f, info)

		if isCgoGeneratedName(cleanOrig) {
			continue
		}

		if _, exists := origByPath[cleanOrig]; !exists {
			of := &origFile{path: cleanOrig}
			if !isSyntheticCgo && cleanRaw == cleanOrig {
				of.astFile = f
				of.fset = pass.Fset
			}
			origByPath[cleanOrig] = of
			origOrder = append(origOrder, cleanOrig)
		} else if !isSyntheticCgo && cleanRaw == cleanOrig {
			origByPath[cleanOrig].astFile = f
			origByPath[cleanOrig].fset = pass.Fset
		}
	}

	// Sort original files for deterministic diagnostic order.
	sort.Strings(origOrder)
	info.OrigFiles = origOrder

	var cUnits []*cparse.Unit
	includeDirs := []string{}
	if info.PkgDir != "" {
		includeDirs = append(includeDirs, info.PkgDir)
	}

	// Parse raw Go files (if cgo rewrote them) to recover raw import "C" preambles,
	// #cgo directives, //export comments, and any raw C.<name> selectors (such as
	// `f := C.free` or `C.realloc`).
	rawFset := token.NewFileSet()
	for _, origPath := range origOrder {
		of := origByPath[origPath]
		file := of.astFile
		fset := of.fset
		wasRewritten := false
		if file == nil {
			wasRewritten = true
			if _, err := os.Stat(origPath); err != nil {
				return nil, fmt.Errorf("stat rewritten Go file %s: %w", origPath, err)
			}
			parsed, err := parser.ParseFile(rawFset, origPath, nil, parser.ParseComments)
			if err != nil {
				return nil, fmt.Errorf("parse rewritten Go file %s: %w", origPath, err)
			}
			file = parsed
			fset = rawFset
		}

		// Collect //export comments from raw Go source.
		for _, cg := range file.Comments {
			for _, c := range cg.List {
				if strings.HasPrefix(c.Text, "//export ") {
					p := fset.Position(c.Pos())
					pos := c.Pos()
					if wasRewritten {
						pos = info.PosForFileLine(pass, origPath, p.Line, p.Column)
					}
					info.ExportComments = append(info.ExportComments, ExportComment{
						Text:     c.Text,
						Filename: origPath,
						Pos:      pos,
						Line:     p.Line,
					})
				}
			}
		}

		// If this file was cgo-rewritten, also collect raw `C.<name>` selectors
		// from the original file so nothing rewritten/elided by cmd/cgo is missed.
		if wasRewritten {
			collectRawCRefs(pass, file, fset, origPath, info)
		}

		// Extract import "C" preambles.
		preambles := extractPreambles(file, fset)
		for _, pr := range preambles {
			for _, line := range strings.Split(pr.text, "\n") {
				trimmed := strings.Join(strings.Fields(line), " ")
				if strings.HasPrefix(trimmed, "#cgo ") {
					info.Directives[trimmed] = true
					info.SawCgo = true
				}
			}
			unit := cparse.ParsePreamble(origPath, pr.text, cparse.ParseOptions{
				IncludeDirs: includeDirs,
				LineOffset:  pr.startLine - 1,
			})
			cUnits = append(cUnits, unit)
		}
	}

	// Discover and parse sibling C sources and headers in PkgDir.
	if info.PkgDir != "" {
		entries, err := os.ReadDir(info.PkgDir)
		if err != nil {
			return nil, fmt.Errorf("read package dir %s: %w", info.PkgDir, err)
		}
		var cPaths []string
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			name := e.Name()
			if IsCSource(name) && !strings.HasPrefix(name, ".") && !strings.HasPrefix(name, "_") {
				cPaths = append(cPaths, filepath.Join(info.PkgDir, name))
			}
		}
		sort.Strings(cPaths)
		info.CFiles = cPaths
		for _, cp := range cPaths {
			unit, err := cparse.ParseFile(cp, cparse.ParseOptions{
				IncludeDirs: includeDirs,
			})
			if err != nil {
				return nil, fmt.Errorf("parse %s: %w", cp, err)
			}
			if unit != nil {
				cUnits = append(cUnits, unit)
			}
		}
	}

	info.CGraph = cparse.Merge(cUnits...)
	info.GoCRefs = dedupGoCRefs(info.GoCRefs)
	return info, nil
}

// IsCSource reports whether name has an extension go build hands to cgo as a C,
// C++ or Objective-C source or header.
func IsCSource(name string) bool {
	switch filepath.Ext(name) {
	case ".c", ".cc", ".cpp", ".cxx", ".m", ".h", ".hh", ".hpp", ".hxx":
		return true
	}
	return false
}

// PosForFileLine returns a valid token.Pos in pass.Fset corresponding to
// (filename, line, col). If filename is not yet in pass.Fset (such as a sibling
// C file or an original .go file replaced by .cgo1.go), it is added to pass.Fset
// so diagnostics carry exact file:line:col positions.
func (info *PackageCgoInfo) PosForFileLine(pass *analysis.Pass, filename string, line, col int) token.Pos {
	clean := filepath.Clean(filename)
	tf, ok := info.fileCache[clean]
	if !ok {
		data, err := os.ReadFile(clean)
		if err != nil {
			// Fallback to first file's package position if file is unreadable.
			if len(pass.Files) > 0 {
				return pass.Files[0].Package
			}
			return token.NoPos
		}
		tf = pass.Fset.AddFile(clean, -1, len(data))
		tf.SetLinesForContent(data)
		info.fileCache[clean] = tf
	}
	if line < 1 {
		line = 1
	}
	if line > tf.LineCount() {
		line = tf.LineCount()
	}
	if line < 1 {
		return token.Pos(tf.Base())
	}
	pos := tf.LineStart(line)
	if col > 1 {
		maxPos := token.Pos(tf.Base() + tf.Size())
		cand := pos + token.Pos(col-1)
		if cand < maxPos {
			pos = cand
		}
	}
	return pos
}

func isCgoGeneratedName(path string) bool {
	base := filepath.Base(path)
	return !strings.HasSuffix(base, ".go") || strings.HasPrefix(base, "_cgo_") || strings.HasSuffix(base, ".cgo1.go")
}

// resolveOriginalGoFile returns the original .go source path for f, honoring
// `//line` directives emitted by cmd/cgo in `.cgo1.go` files even when the first
// `//line` directive appears after the `package` clause.
func resolveOriginalGoFile(fset *token.FileSet, f *ast.File) string {
	check := func(pos token.Pos) string {
		if !pos.IsValid() {
			return ""
		}
		fn := fset.Position(pos).Filename
		if fn != "" && !isCgoGeneratedName(fn) {
			return fn
		}
		return ""
	}
	if fn := check(f.Package); fn != "" {
		return fn
	}
	for _, imp := range f.Imports {
		if fn := check(imp.Pos()); fn != "" {
			return fn
		}
	}
	for _, decl := range f.Decls {
		if fn := check(decl.Pos()); fn != "" {
			return fn
		}
	}
	if fn := check(f.End() - 1); fn != "" {
		return fn
	}
	return fset.Position(f.Package).Filename
}

// cgoSourceName maps a name cmd/cgo invented for a rewritten call back to the C
// name in the source. cmd/cgo renames only C.malloc, to _CMalloc.
func cgoSourceName(name string) string {
	if name == "_CMalloc" {
		return "malloc"
	}
	return name
}

// collectTypedCRefs walks f using pass.TypesInfo to find C.<name> references
// (in raw files) and _Cfunc_<name> / _C2func_<name> references (in cgo-rewritten files).
func collectTypedCRefs(pass *analysis.Pass, f *ast.File, info *PackageCgoInfo) {
	// Determine whether `import "C"` is present in f (raw mode) or cgo rewrote it.
	hasRawCImport := false
	for _, imp := range f.Imports {
		if imp.Path.Value == `"C"` {
			hasRawCImport = true
			break
		}
	}

	isCPkgIdent := func(ident *ast.Ident) bool {
		if ident == nil || ident.Name != "C" {
			return false
		}
		// Use pass.TypesInfo to ensure `C` is NOT a local variable, parameter,
		// type, or non-C package shadowing the "C" pseudo-package.
		if pass.TypesInfo != nil {
			if obj := pass.TypesInfo.Uses[ident]; obj != nil {
				pkgName, isPkg := obj.(*types.PkgName)
				if !isPkg {
					return false
				}
				if pkgName.Imported() != nil && pkgName.Imported().Path() != "C" {
					return false
				}
				return true
			}
			return hasRawCImport
		}
		return hasRawCImport
	}

	ast.Inspect(f, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.CallExpr:
			funExpr := node.Fun
			for {
				p, ok := funExpr.(*ast.ParenExpr)
				if !ok {
					break
				}
				funExpr = p.X
			}
			switch fun := funExpr.(type) {
			case *ast.SelectorExpr:
				ident, ok := fun.X.(*ast.Ident)
				if !ok || !isCPkgIdent(ident) {
					return true
				}
				if pass.TypesInfo != nil {
					if tv, ok := pass.TypesInfo.Types[fun]; ok && tv.IsType() {
						return true
					}
				}
				if IsExemptCSymbol(fun.Sel.Name) {
					return true
				}
				p := pass.Fset.Position(fun.Pos())
				info.GoCRefs = append(info.GoCRefs, GoCRef{
					Name:     fun.Sel.Name,
					Filename: filepath.Clean(p.Filename),
					Pos:      fun.Pos(),
					Line:     p.Line,
					IsCall:   true,
				})
			case *ast.Ident:
				var cName string
				if after, ok := strings.CutPrefix(fun.Name, "_Cfunc_"); ok {
					cName = after
				} else if after, ok := strings.CutPrefix(fun.Name, "_C2func_"); ok {
					cName = after
				} else {
					return true
				}
				cName = cgoSourceName(cName)
				if cName == "" || IsExemptCSymbol(cName) {
					return true
				}
				p := pass.Fset.Position(fun.Pos())
				if isCgoGeneratedName(p.Filename) {
					return true
				}
				if pass.TypesInfo != nil {
					if _, isUse := pass.TypesInfo.Uses[fun]; !isUse {
						return true
					}
				}
				info.GoCRefs = append(info.GoCRefs, GoCRef{
					Name:     cName,
					Filename: filepath.Clean(p.Filename),
					Pos:      fun.Pos(),
					Line:     p.Line,
					IsCall:   true,
				})
			}

		case *ast.SelectorExpr:
			ident, ok := node.X.(*ast.Ident)
			if !ok || !isCPkgIdent(ident) {
				return true
			}
			p := pass.Fset.Position(node.Pos())
			info.GoCRefs = append(info.GoCRefs, GoCRef{
				Name:     node.Sel.Name,
				Filename: filepath.Clean(p.Filename),
				Pos:      node.Pos(),
				Line:     p.Line,
				IsCall:   false,
			})

		case *ast.Ident:
			// After cmd/cgo rewrites `C.foo(...)`, it emits `_Cfunc_foo(...)` or
			// `_C2func_foo(...)` (two-result errno form).
			var cName string
			if after, ok := strings.CutPrefix(node.Name, "_Cfunc_"); ok {
				cName = after
			} else if after, ok := strings.CutPrefix(node.Name, "_C2func_"); ok {
				cName = after
			} else {
				return true
			}
			cName = cgoSourceName(cName)
			if cName == "" {
				return true
			}
			// Skip declarations in _cgo_gotypes.go itself; only record uses in real source files.
			p := pass.Fset.Position(node.Pos())
			if isCgoGeneratedName(p.Filename) {
				return true
			}
			if pass.TypesInfo != nil {
				if _, isUse := pass.TypesInfo.Uses[node]; !isUse {
					return true
				}
			}
			info.GoCRefs = append(info.GoCRefs, GoCRef{
				Name:     cName,
				Filename: filepath.Clean(p.Filename),
				Pos:      node.Pos(),
				Line:     p.Line,
				IsCall:   true,
			})
		}
		return true
	})
}

// collectRawCRefs extracts `C.<name>` selectors from an original .go file parsed
// directly from disk (used when pass.Files had cgo-rewritten files).
func collectRawCRefs(pass *analysis.Pass, file *ast.File, fset *token.FileSet, origPath string, info *PackageCgoInfo) {
	hasCImport := false
	for _, imp := range file.Imports {
		if imp.Path.Value == `"C"` {
			hasCImport = true
			break
		}
	}
	if !hasCImport {
		return
	}
	ast.Inspect(file, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.CallExpr:
			fun := node.Fun
			for {
				p, ok := fun.(*ast.ParenExpr)
				if !ok {
					break
				}
				fun = p.X
			}
			if sel, ok := fun.(*ast.SelectorExpr); ok {
				if ident, ok := sel.X.(*ast.Ident); ok && ident.Name == "C" {
					p := fset.Position(sel.Pos())
					pos := info.PosForFileLine(pass, origPath, p.Line, p.Column)
					info.GoCRefs = append(info.GoCRefs, GoCRef{
						Name:     sel.Sel.Name,
						Filename: filepath.Clean(origPath),
						Pos:      pos,
						Line:     p.Line,
						IsCall:   true,
					})
				}
			}
		case *ast.SelectorExpr:
			ident, ok := node.X.(*ast.Ident)
			if !ok || ident.Name != "C" {
				return true
			}
			p := fset.Position(node.Pos())
			pos := info.PosForFileLine(pass, origPath, p.Line, p.Column)
			info.GoCRefs = append(info.GoCRefs, GoCRef{
				Name:     node.Sel.Name,
				Filename: filepath.Clean(origPath),
				Pos:      pos,
				Line:     p.Line,
				IsCall:   false,
			})
		}
		return true
	})
}

func dedupGoCRefs(refs []GoCRef) []GoCRef {
	type key struct {
		file string
		line int
		name string
	}
	indexByKey := make(map[key]int, len(refs))
	out := make([]GoCRef, 0, len(refs))
	for _, r := range refs {
		k := key{file: r.Filename, line: r.Line, name: r.Name}
		if idx, exists := indexByKey[k]; exists {
			if r.IsCall {
				out[idx].IsCall = true
			}
			continue
		}
		indexByKey[k] = len(out)
		out = append(out, r)
	}
	return out
}

type preambleBlock struct {
	text      string
	startLine int // 1-based line number in the Go file of the first line of text
}

// extractPreambles returns the C source blocks attached to every `import "C"`
// declaration in file, stripping Go comment delimiters (`/*`, `*/`, `//`) while
// preserving 1:1 physical line numbers.
func extractPreambles(file *ast.File, fset *token.FileSet) []preambleBlock {
	var out []preambleBlock
	for _, imp := range file.Imports {
		if imp.Path.Value != `"C"` {
			continue
		}
		doc := imp.Doc
		if doc == nil {
			for _, d := range file.Decls {
				// cmd/cgo reads the declaration's doc only when "C" is its one spec.
				if g, ok := d.(*ast.GenDecl); ok && g.Tok == token.IMPORT && len(g.Specs) == 1 && g.Specs[0] == imp {
					doc = g.Doc
				}
			}
		}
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
