// Package cparse parses cgo preambles and sibling C sources and headers using modernc.org/cc/v4
// (a pure-Go C99/C11 preprocessor and parser with no native libclang or C compiler
// runtime dependency). It expands local #define macros, builds a C call/reference
// graph across translation units, and detects R4 allocator violations (free/realloc)
// and R5 direct/transitive C trampolines to exported Rust symbols.
package cparse

import (
	"cmp"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing/fstest"

	"modernc.org/cc/v4"
)

// RefKind describes how a C identifier is used.
type RefKind int

const (
	RefCall  RefKind = iota // Direct or parenthesized call: foo(...), (foo)(...)
	RefValue                // Value/function-pointer reference: fn = foo, &foo, return foo
	RefMacro                // Macro replacement list referencing a symbol: #define M free
)

// Ref records a reference to a C symbol at a specific source location.
type Ref struct {
	Symbol   string
	Caller   string // Enclosing C function name, or "" for file-scope / macro
	Filename string
	Line     int // 1-based line number in Filename
	Column   int // 1-based column number (may be 0 if unavailable)
	Kind     RefKind
}

// FuncDef records a C function definition in a preamble, C source or header.
type FuncDef struct {
	Name     string
	Filename string
	Line     int
	Column   int
}

// Unit holds the extracted C AST facts from a single preamble, C source or header.
type Unit struct {
	Filename     string
	Functions    map[string]FuncDef // defined C functions
	Edges        map[string][]Ref   // caller (func name or macro name) -> referenced symbols
	AllocRefs    []Ref              // R4: all references to free or realloc
	GlobalRefs   []Ref              // file-scope references (e.g. function pointer initializers)
	MacroDefs    map[string]FuncDef // local #define macro definitions
	UsedFallback bool               // true if strict C parse failed and token fallback ran
	ParseErr     error              // error from modernc.org/cc/v4 if UsedFallback is true
}

// Graph merges one or more Units (all preambles and sibling C sources and headers in a package)
// so transitive trampolines across files/preambles are resolved together.
type Graph struct {
	Functions  map[string]FuncDef
	Edges      map[string][]Ref
	AllocRefs  []Ref
	GlobalRefs []Ref
	MacroDefs  map[string]FuncDef
}

// Trampoline describes a C function or macro that directly or transitively
// calls/references an exported Rust symbol.
type Trampoline struct {
	Name   string   // C function or macro name
	Def    FuncDef  // where the trampoline is defined
	Export string   // the reached export symbol
	Chain  []string // call chain from Name to Export, e.g. ["wrapper", "helper", "gusset_submit"]
	Site   Ref      // the call/ref site along the first hop (or export call)
}

// Merge combines multiple parsed Units into a single package-level Graph.
func Merge(units ...*Unit) *Graph {
	g := &Graph{
		Functions: make(map[string]FuncDef),
		Edges:     make(map[string][]Ref),
		MacroDefs: make(map[string]FuncDef),
	}
	for _, u := range units {
		if u == nil {
			continue
		}
		for k, v := range u.Functions {
			if _, exists := g.Functions[k]; !exists {
				g.Functions[k] = v
			}
		}
		for k, v := range u.MacroDefs {
			if _, exists := g.MacroDefs[k]; !exists {
				g.MacroDefs[k] = v
			}
		}
		for caller, refs := range u.Edges {
			g.Edges[caller] = append(g.Edges[caller], refs...)
		}
		g.AllocRefs = append(g.AllocRefs, u.AllocRefs...)
		g.GlobalRefs = append(g.GlobalRefs, u.GlobalRefs...)
	}
	return g
}

// FindTrampolines returns all C functions and macros in g that directly or
// transitively call or reference any symbol in exports.
func (g *Graph) FindTrampolines(exports map[string]bool) []Trampoline {
	if g == nil || len(exports) == 0 {
		return nil
	}
	// Collect all candidate roots: defined functions and local macros.
	type candidate struct {
		name string
		def  FuncDef
	}
	var roots []candidate
	for name, def := range g.Functions {
		if !exports[name] {
			roots = append(roots, candidate{name: name, def: def})
		}
	}
	for name, def := range g.MacroDefs {
		if !exports[name] {
			if _, isFn := g.Functions[name]; !isFn {
				roots = append(roots, candidate{name: name, def: def})
			}
		}
	}
	sort.Slice(roots, func(i, j int) bool {
		if roots[i].def.Filename != roots[j].def.Filename {
			return roots[i].def.Filename < roots[j].def.Filename
		}
		if roots[i].def.Line != roots[j].def.Line {
			return roots[i].def.Line < roots[j].def.Line
		}
		return roots[i].name < roots[j].name
	})

	var out []Trampoline
	for _, root := range roots {
		// BFS to find shortest path from root.name to any export symbol.
		type queueItem struct {
			node  string
			chain []string
			site  Ref
		}
		visited := map[string]bool{root.name: true}
		queue := []queueItem{{node: root.name, chain: []string{root.name}}}
		found := false
		for len(queue) > 0 && !found {
			cur := queue[0]
			queue = queue[1:]
			for _, edge := range g.Edges[cur.node] {
				next := edge.Symbol
				site := cur.site
				if len(cur.chain) == 1 {
					site = edge
				}
				if exports[next] {
					chain := append(append([]string(nil), cur.chain...), next)
					out = append(out, Trampoline{
						Name:   root.name,
						Def:    root.def,
						Export: next,
						Chain:  chain,
						Site:   site,
					})
					found = true
					break
				}
				if !visited[next] {
					if _, hasEdges := g.Edges[next]; hasEdges {
						visited[next] = true
						chain := append(append([]string(nil), cur.chain...), next)
						queue = append(queue, queueItem{node: next, chain: chain, site: site})
					}
				}
			}
		}
	}
	return out
}

// ParseOptions configures C parsing for a preamble, C source or header.
type ParseOptions struct {
	// IncludeDirs are local directories searched for #include "...".
	IncludeDirs []string
	// LineOffset is added to 1-based line numbers reported by the parser
	// (used to map cgo preamble lines back to the enclosing .go file).
	LineOffset int
}

// ParsePreamble parses the C source extracted from an `import "C"` preamble.
// Any `#cgo` directive lines are blanked out (preserving 1:1 line numbering)
// before preprocessing with modernc.org/cc/v4.
func ParsePreamble(filename, src string, opts ParseOptions) *Unit {
	cleaned := blankCgoDirectives(src)
	return parseC(filename, cleaned, opts)
}

// ParseFile parses a sibling C source or header on disk.
func ParseFile(path string, opts ParseOptions) (*Unit, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	dir := filepath.Dir(path)
	hasDir := slices.Contains(opts.IncludeDirs, dir)
	if !hasDir {
		opts.IncludeDirs = append([]string{dir}, opts.IncludeDirs...)
	}
	return parseC(path, string(data), opts), nil
}

// blankCgoDirectives replaces `#cgo ...` lines with empty lines so line numbers
// stay identical to the original preamble.
func blankCgoDirectives(src string) string {
	lines := strings.Split(src, "\n")
	for i, l := range lines {
		trimmed := strings.TrimSpace(l)
		if strings.HasPrefix(trimmed, "#cgo ") || trimmed == "#cgo" {
			lines[i] = ""
		}
	}
	return strings.Join(lines, "\n")
}

// isAllocForbidden reports whether sym is a forbidden C allocator function (R4).
func isAllocForbidden(sym string) bool {
	return sym == "free" || sym == "realloc"
}

func parseC(filename, src string, opts ParseOptions) *Unit {
	u := &Unit{
		Filename:  filename,
		Functions: make(map[string]FuncDef),
		Edges:     make(map[string][]Ref),
		MacroDefs: make(map[string]FuncDef),
	}

	ast, err := parseWithCC(filename, src, opts.IncludeDirs, false)
	if err != nil {
		// Retry with unresolved #include lines blanked out (preserving line numbers).
		ast, err = parseWithCC(filename, blankUnresolvedIncludes(src, opts.IncludeDirs), opts.IncludeDirs, false)
	}
	if err != nil {
		// Retry with all #include lines blanked out in case a local header had vendor extensions.
		ast, err = parseWithCC(filename, blankAllIncludes(src), opts.IncludeDirs, true)
	}
	if err != nil || ast == nil {
		// Deterministic pure-Go fallback: expand local #define macros and scan C tokens/calls.
		u.UsedFallback = true
		u.ParseErr = err
		parseFallback(u, src, opts.LineOffset)
		return u
	}

	extractFromCC(u, ast, filename, opts.LineOffset)
	return u
}

func defaultABI() *cc.ABI {
	abi, err := cc.NewABI("linux", "amd64")
	if err != nil {
		return nil
	}
	return abi
}

func parseWithCC(filename, src string, includeDirs []string, onlyStubs bool) (*cc.AST, error) {
	vfs := newHybridFS(includeDirs, onlyStubs)
	cfg := &cc.Config{
		ABI:             defaultABI(),
		FS:              vfs,
		FSOnly:          true,
		IncludePaths:    []string{"@", "local", "sys"},
		SysIncludePaths: []string{"sys", "local"},
		ExpansionLimit:  1_000_000,
	}
	// Predefine standard types in a preamble source so snippets without #include <stdint.h>
	// or <stddef.h> still parse cleanly as valid C.
	sources := []cc.Source{
		{Name: "<predefined>", Value: predefinedMacros},
		{Name: "<prelude>", Value: builtinPrelude},
		{Name: filename, Value: src},
	}
	return cc.Parse(cfg, sources)
}

func extractFromCC(u *Unit, ast *cc.AST, filename string, lineOffset int) {
	// 1. Inspect local #define macros defined in filename.
	if ast.Macros != nil {
		// Sort macro names for determinism.
		names := make([]string, 0, len(ast.Macros))
		for name, m := range ast.Macros {
			if m == nil || m.Position().Filename != filename {
				continue
			}
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			m := ast.Macros[name]
			mpos := m.Position()
			line := mpos.Line + lineOffset
			u.MacroDefs[name] = FuncDef{
				Name:     name,
				Filename: filename,
				Line:     line,
				Column:   mpos.Column,
			}
			paramSet := make(map[string]bool, len(m.Params))
			for _, p := range m.Params {
				paramSet[p.SrcStr()] = true
			}
			seenInMacro := make(map[string]bool)
			for _, tok := range m.ReplacementList() {
				sym := tok.SrcStr()
				if !isCIdent(sym) || paramSet[sym] || isCKeyword(sym) || seenInMacro[sym] {
					continue
				}
				seenInMacro[sym] = true
				ref := Ref{
					Symbol:   sym,
					Caller:   name,
					Filename: filename,
					Line:     line,
					Column:   mpos.Column,
					Kind:     RefMacro,
				}
				u.Edges[name] = append(u.Edges[name], ref)
				if isAllocForbidden(sym) {
					u.AllocRefs = append(u.AllocRefs, ref)
				}
			}
		}
	}

	// 2. Walk external declarations in the translation unit.
	for tu := ast.TranslationUnit; tu != nil; tu = tu.TranslationUnit {
		ed := tu.ExternalDeclaration
		if ed == nil {
			continue
		}
		switch ed.Case {
		case cc.ExternalDeclarationFuncDef:
			fn := ed.FunctionDefinition
			if fn == nil || fn.Declarator == nil {
				continue
			}
			fnPos := fn.Position()
			if fnPos.Filename != filename {
				continue
			}
			fnName := fn.Declarator.Name()
			if fnName == "" {
				continue
			}
			u.Functions[fnName] = FuncDef{
				Name:     fnName,
				Filename: filename,
				Line:     fnPos.Line + lineOffset,
				Column:   fnPos.Column,
			}
			walkFunctionBody(u, fnName, fn, filename, lineOffset)

		case cc.ExternalDeclarationDecl:
			decl := ed.Declaration
			if decl == nil || decl.Position().Filename != filename {
				continue
			}
			walkFileScopeDecl(u, decl, filename, lineOffset)
		}
	}
}

type scopeStack []map[string]bool

func (s *scopeStack) push() {
	*s = append(*s, nil)
}

func (s *scopeStack) pop() {
	if len(*s) > 0 {
		*s = (*s)[:len(*s)-1]
	}
}

func (s *scopeStack) declare(name string) {
	if name == "" || len(*s) == 0 {
		return
	}
	top := &(*s)[len(*s)-1]
	if *top == nil {
		*top = make(map[string]bool)
	}
	(*top)[name] = true
}

func (s scopeStack) isShadowed(name string) bool {
	for _, scope := range slices.Backward(s) {
		if scope[name] {
			return true
		}
	}
	return false
}

// collectParamNames extracts the parameter names of the function declared by d
// without descending into nested parameter lists of function-pointer parameters.
func collectParamNames(d *cc.Declarator) []string {
	if d == nil {
		return nil
	}
	dd := findFuncDirectDeclarator(d.DirectDeclarator)
	if dd == nil {
		return nil
	}
	var names []string
	switch dd.Case {
	case cc.DirectDeclaratorFuncParam:
		if dd.ParameterTypeList != nil {
			for pl := dd.ParameterTypeList.ParameterList; pl != nil; pl = pl.ParameterList {
				if pl.ParameterDeclaration != nil && pl.ParameterDeclaration.Declarator != nil {
					if name := pl.ParameterDeclaration.Declarator.Name(); name != "" {
						names = append(names, name)
					}
				}
			}
		}
	case cc.DirectDeclaratorFuncIdent:
		for il := dd.IdentifierList; il != nil; il = il.IdentifierList {
			if name := il.Token.SrcStr(); name != "" {
				names = append(names, name)
			}
		}
	}
	return names
}

func findFuncDirectDeclarator(dd *cc.DirectDeclarator) *cc.DirectDeclarator {
	if dd == nil {
		return nil
	}
	switch dd.Case {
	case cc.DirectDeclaratorFuncParam, cc.DirectDeclaratorFuncIdent:
		if isParenPointer(dd.DirectDeclarator) {
			return findFuncDirectDeclarator(dd.DirectDeclarator)
		}
		return dd
	case cc.DirectDeclaratorDecl:
		if dd.Declarator != nil {
			return findFuncDirectDeclarator(dd.Declarator.DirectDeclarator)
		}
	case cc.DirectDeclaratorArr, cc.DirectDeclaratorStaticArr, cc.DirectDeclaratorArrStatic, cc.DirectDeclaratorStar:
		// A function returning a pointer to an array: int (*f(int n))[3].
		return findFuncDirectDeclarator(dd.DirectDeclarator)
	}
	return nil
}

// isParenPointer reports whether dd is a parenthesized pointer declarator such
// as `(*free)` or `((**free))`, distinguishing function-pointer variables from
// function prototypes.
func isParenPointer(dd *cc.DirectDeclarator) bool {
	for dd != nil && dd.Case == cc.DirectDeclaratorDecl && dd.Declarator != nil {
		if dd.Declarator.Pointer != nil {
			return true
		}
		dd = dd.Declarator.DirectDeclarator
	}
	return false
}

// isFuncPrototype reports whether d syntactically declares a function prototype
// (e.g. `void free(void *)`, `void *realloc(void *, size_t)`) rather than a
// local variable or function pointer (e.g. `void (*free)(void *)`).
func isFuncPrototype(d *cc.Declarator) bool {
	if d == nil {
		return false
	}
	return directDeclIsFunc(d.DirectDeclarator)
}

func directDeclIsFunc(dd *cc.DirectDeclarator) bool {
	if dd == nil {
		return false
	}
	switch dd.Case {
	case cc.DirectDeclaratorIdent:
		return false
	case cc.DirectDeclaratorDecl:
		if dd.Declarator == nil {
			return false
		}
		return directDeclIsFunc(dd.Declarator.DirectDeclarator)
	case cc.DirectDeclaratorFuncParam, cc.DirectDeclaratorFuncIdent:
		if isParenPointer(dd.DirectDeclarator) {
			return directDeclIsFunc(dd.DirectDeclarator)
		}
		return true
	case cc.DirectDeclaratorArr, cc.DirectDeclaratorStaticArr, cc.DirectDeclaratorArrStatic, cc.DirectDeclaratorStar:
		return directDeclIsFunc(dd.DirectDeclarator)
	default:
		return false
	}
}

func isExternOrTypedef(ds *cc.DeclarationSpecifiers) bool {
	for ; ds != nil; ds = ds.DeclarationSpecifiers {
		if ds.Case == cc.DeclarationSpecifiersStorage && ds.StorageClassSpecifier != nil {
			switch ds.StorageClassSpecifier.Case {
			case cc.StorageClassSpecifierExtern, cc.StorageClassSpecifierTypedef:
				return true
			}
		}
	}
	return false
}

func walkFunctionBody(u *Unit, fnName string, fn *cc.FunctionDefinition, filename string, lineOffset int) {
	body := fn.CompoundStatement
	if body == nil {
		return
	}
	// Track PrimaryExpressions that are the direct callee of a PostfixExpressionCall
	// so we can tag them RefCall vs RefValue.
	callIdents := make(map[*cc.PrimaryExpression]bool)
	walkReflect(body, func(n any) bool {
		pe, ok := n.(*cc.PostfixExpression)
		if !ok || pe.Case != cc.PostfixExpressionCall {
			return true
		}
		if ident := unwrapCalleeIdent(pe.PostfixExpression); ident != nil {
			callIdents[ident] = true
		}
		return true
	})

	var scopes scopeStack
	scopes.push()
	for _, param := range collectParamNames(fn.Declarator) {
		scopes.declare(param)
	}
	defer scopes.pop()

	visited := make(map[uintptr]bool)
	var visit func(v reflect.Value)
	visitFields := func(elem reflect.Value) {
		if elem.Kind() != reflect.Struct {
			return
		}
		for i := range elem.NumField() {
			f := elem.Field(i)
			if !f.CanInterface() {
				continue
			}
			ft := f.Type()
			if ft == tokenType || ft == scopePtrType {
				continue
			}
			visit(f)
		}
	}
	visit = func(v reflect.Value) {
		if !v.IsValid() {
			return
		}
		switch v.Kind() {
		case reflect.Interface:
			if !v.IsNil() {
				visit(v.Elem())
			}
		case reflect.Pointer:
			if v.IsNil() {
				return
			}
			ptr := v.Pointer()
			if visited[ptr] {
				return
			}
			visited[ptr] = true
			switch n := v.Interface().(type) {
			case *cc.CompoundStatement:
				scopes.push()
				for bl := n.BlockItemList; bl != nil; bl = bl.BlockItemList {
					visit(reflect.ValueOf(bl.BlockItem))
				}
				scopes.pop()
				return
			case *cc.IterationStatement:
				if n.Case == cc.IterationStatementForDecl {
					scopes.push()
					visit(reflect.ValueOf(n.Declaration))
					visit(reflect.ValueOf(n.ExpressionList))
					visit(reflect.ValueOf(n.ExpressionList2))
					visit(reflect.ValueOf(n.ExpressionList3))
					visit(reflect.ValueOf(n.Statement))
					scopes.pop()
					return
				}
			case *cc.Declaration:
				switch n.Case {
				case cc.DeclarationDecl:
					skipBind := isExternOrTypedef(n.DeclarationSpecifiers)
					visit(reflect.ValueOf(n.DeclarationSpecifiers))
					for il := n.InitDeclaratorList; il != nil; il = il.InitDeclaratorList {
						id := il.InitDeclarator
						if id == nil {
							continue
						}
						// A name is in scope from the end of its declarator, so its
						// own initializer refers to the local (C11 6.2.1p7).
						visit(reflect.ValueOf(id.Declarator))
						if !skipBind && id.Declarator != nil && !isFuncPrototype(id.Declarator) {
							scopes.declare(id.Declarator.Name())
						}
						visit(reflect.ValueOf(id.Initializer))
					}
					return
				case cc.DeclarationAuto:
					// GNU __auto_type is the exception: the name is in scope only
					// after the initializer that gives it a type.
					visit(reflect.ValueOf(n.Declarator))
					visit(reflect.ValueOf(n.Initializer))
					if n.Declarator != nil && !isFuncPrototype(n.Declarator) {
						scopes.declare(n.Declarator.Name())
					}
					return
				}
			case *cc.BlockItem:
				if n.Case == cc.BlockItemFuncDef {
					scopes.push()
					for _, param := range collectParamNames(n.Declarator) {
						scopes.declare(param)
					}
					visit(reflect.ValueOf(n.CompoundStatement))
					scopes.pop()
					return
				}
			case *cc.PrimaryExpression:
				if n.Case == cc.PrimaryExpressionIdent {
					sym := n.Token.SrcStr()
					if sym == "" || scopes.isShadowed(sym) {
						return
					}
					pos := n.Position()
					if pos.Filename != filename {
						// If expanded from a macro in filename, cc.Token.Position() is the
						// expansion site in filename; skip symbols purely inside included headers.
						return
					}
					kind := RefValue
					if callIdents[n] {
						kind = RefCall
					}
					ref := Ref{
						Symbol:   sym,
						Caller:   fnName,
						Filename: filename,
						Line:     pos.Line + lineOffset,
						Column:   pos.Column,
						Kind:     kind,
					}
					u.Edges[fnName] = append(u.Edges[fnName], ref)
					if isAllocForbidden(sym) {
						u.AllocRefs = append(u.AllocRefs, ref)
					}
					return
				}
			}
			visitFields(v.Elem())
		case reflect.Slice:
			for i := range v.Len() {
				visit(v.Index(i))
			}
		}
	}
	visit(reflect.ValueOf(body))
}

func walkFileScopeDecl(u *Unit, decl *cc.Declaration, filename string, lineOffset int) {
	walkReflect(decl, func(n any) bool {
		id, ok := n.(*cc.InitDeclarator)
		if !ok || id.Initializer == nil {
			return true
		}
		varName := ""
		if id.Declarator != nil {
			varName = id.Declarator.Name()
		}
		walkReflect(id.Initializer, func(inner any) bool {
			pe, ok := inner.(*cc.PrimaryExpression)
			if !ok || pe.Case != cc.PrimaryExpressionIdent {
				return true
			}
			sym := pe.Token.SrcStr()
			if sym == "" {
				return true
			}
			pos := pe.Position()
			if pos.Filename != filename {
				return true
			}
			ref := Ref{
				Symbol:   sym,
				Caller:   varName,
				Filename: filename,
				Line:     pos.Line + lineOffset,
				Column:   pos.Column,
				Kind:     RefValue,
			}
			u.GlobalRefs = append(u.GlobalRefs, ref)
			if varName != "" {
				u.Edges[varName] = append(u.Edges[varName], ref)
			}
			if isAllocForbidden(sym) {
				u.AllocRefs = append(u.AllocRefs, ref)
			}
			return true
		})
		return false
	})
}

// unwrapCalleeIdent extracts the underlying PrimaryExpressionIdent from a call
// target, peeling off arbitrary parentheses like `(free)(p)` or `((fn))(p)` and
// unary `*` / `&` like `(*free)(p)`.
func unwrapCalleeIdent(expr cc.ExpressionNode) *cc.PrimaryExpression {
	for expr != nil {
		switch e := expr.(type) {
		case *cc.PostfixExpression:
			if e.Case == cc.PostfixExpressionPrimary {
				expr = e.PrimaryExpression
				continue
			}
			return nil
		case *cc.PrimaryExpression:
			switch e.Case {
			case cc.PrimaryExpressionIdent:
				return e
			case cc.PrimaryExpressionExpr:
				expr = e.ExpressionList
				continue
			}
			return nil
		case *cc.ExpressionList:
			if e.ExpressionList == nil {
				expr = e.AssignmentExpression
				continue
			}
			return nil
		case *cc.UnaryExpression:
			switch e.Case {
			case cc.UnaryExpressionPostfix:
				expr = e.PostfixExpression
				continue
			case cc.UnaryExpressionDeref, cc.UnaryExpressionAddrof:
				expr = e.CastExpression
				continue
			}
			return nil
		case *cc.CastExpression:
			if e.Case == cc.CastExpressionUnary {
				expr = e.UnaryExpression
				continue
			}
			return nil
		default:
			return nil
		}
	}
	return nil
}

// walkReflect recursively visits every cc AST node reachable from root.
func walkReflect(root any, fn func(any) bool) {
	if root == nil {
		return
	}
	visited := make(map[uintptr]bool)
	var visit func(v reflect.Value)
	visit = func(v reflect.Value) {
		if !v.IsValid() {
			return
		}
		switch v.Kind() {
		case reflect.Interface:
			if !v.IsNil() {
				visit(v.Elem())
			}
		case reflect.Pointer:
			if v.IsNil() {
				return
			}
			ptr := v.Pointer()
			if visited[ptr] {
				return
			}
			visited[ptr] = true
			if !fn(v.Interface()) {
				return
			}
			elem := v.Elem()
			if elem.Kind() == reflect.Struct {
				for i := 0; i < elem.NumField(); i++ {
					f := elem.Field(i)
					if !f.CanInterface() {
						continue
					}
					// Skip Token values (no child AST nodes) and Scope/Type metadata.
					ft := f.Type()
					if ft == tokenType || ft == scopePtrType {
						continue
					}
					visit(f)
				}
			}
		case reflect.Slice:
			for i := 0; i < v.Len(); i++ {
				visit(v.Index(i))
			}
		}
	}
	visit(reflect.ValueOf(root))
}

var (
	tokenType    = reflect.TypeOf(cc.Token{})
	scopePtrType = reflect.TypeOf((*cc.Scope)(nil))
)

// hybridFS resolves #include headers from local includeDirs first and then
// from built-in standard C stub headers so no host C toolchain is required.
type hybridFS struct {
	includeDirs []string
	onlyStubs   bool
	stubs       fstest.MapFS
}

func newHybridFS(includeDirs []string, onlyStubs bool) *hybridFS {
	return &hybridFS{
		includeDirs: includeDirs,
		onlyStubs:   onlyStubs,
		stubs:       stdStubHeaders,
	}
}

func (h *hybridFS) Open(name string) (fs.File, error) {
	clean := filepath.ToSlash(filepath.Clean(name))
	// Strip virtual search path prefixes added by cc.Config.IncludePaths.
	rel := clean
	for _, prefix := range []string{"local/", "sys/", "@/"} {
		if after, ok := strings.CutPrefix(rel, prefix); ok {
			rel = after
			break
		}
	}

	if !h.onlyStubs {
		// Direct path if absolute or relative to any includeDir.
		if filepath.IsAbs(name) {
			if f, err := os.Open(name); err == nil {
				return f, nil
			}
		}
		for _, dir := range h.includeDirs {
			if dir == "" {
				continue
			}
			candidate := filepath.Join(dir, filepath.FromSlash(rel))
			if f, err := os.Open(candidate); err == nil {
				return f, nil
			}
		}
	}

	if f, err := h.stubs.Open(rel); err == nil {
		return f, nil
	}
	return nil, fs.ErrNotExist
}

func blankUnresolvedIncludes(src string, includeDirs []string) string {
	lines := strings.Split(src, "\n")
	for i, l := range lines {
		trimmed := strings.TrimSpace(l)
		if !strings.HasPrefix(trimmed, "#include") {
			continue
		}
		hdr := extractIncludePath(trimmed)
		if hdr == "" {
			continue
		}
		if _, ok := stdStubHeaders[hdr]; ok {
			continue
		}
		found := false
		for _, dir := range includeDirs {
			if dir != "" {
				if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(hdr))); err == nil {
					found = true
					break
				}
			}
		}
		if !found {
			lines[i] = ""
		}
	}
	return strings.Join(lines, "\n")
}

func blankAllIncludes(src string) string {
	lines := strings.Split(src, "\n")
	for i, l := range lines {
		if strings.HasPrefix(strings.TrimSpace(l), "#include") {
			lines[i] = ""
		}
	}
	return strings.Join(lines, "\n")
}

func extractIncludePath(line string) string {
	rest := strings.TrimSpace(strings.TrimPrefix(line, "#include"))
	if len(rest) >= 2 && (rest[0] == '"' || rest[0] == '<') {
		end := byte('"')
		if rest[0] == '<' {
			end = '>'
		}
		if idx := strings.IndexByte(rest[1:], end); idx >= 0 {
			return rest[1 : 1+idx]
		}
	}
	return ""
}

const predefinedMacros = `
#define __SIZE_TYPE__ unsigned long
#define __PTRDIFF_TYPE__ long
#define __WCHAR_TYPE__ int
#define __CHAR_BIT__ 8
#define __SIZEOF_POINTER__ 8
#define __SIZEOF_LONG__ 8
#define __SIZEOF_INT__ 4
#define __STDC__ 1
#define __STDC_VERSION__ 201112L
`

const builtinPrelude = `
typedef int __predefined_declarator;
typedef unsigned char uint8_t;
typedef signed char int8_t;
typedef unsigned short uint16_t;
typedef short int16_t;
typedef unsigned int uint32_t;
typedef int int32_t;
typedef unsigned long long uint64_t;
typedef long long int64_t;
typedef unsigned long size_t;
typedef long ssize_t;
typedef long ptrdiff_t;
typedef unsigned long uintptr_t;
typedef long intptr_t;
typedef _Bool bool;
#define true 1
#define false 0
#ifndef NULL
#define NULL ((void*)0)
#endif
void *malloc(size_t size);
void *calloc(size_t nmemb, size_t size);
void *realloc(void *ptr, size_t size);
void free(void *ptr);
void *memcpy(void *dst, const void *src, size_t n);
void *memset(void *s, int c, size_t n);
`

var stdStubHeaders = fstest.MapFS{
	"stdlib.h":    {Data: []byte("/* stub stdlib.h */\n")},
	"stdint.h":    {Data: []byte("/* stub stdint.h */\n")},
	"stddef.h":    {Data: []byte("/* stub stddef.h */\n")},
	"stdbool.h":   {Data: []byte("/* stub stdbool.h */\n")},
	"stdio.h":     {Data: []byte("typedef struct _IO_FILE FILE;\nint printf(const char *fmt, ...);\n")},
	"string.h":    {Data: []byte("size_t strlen(const char *s);\nint strcmp(const char *a, const char *b);\n")},
	"errno.h":     {Data: []byte("extern int errno;\n")},
	"limits.h":    {Data: []byte("#define INT_MAX 2147483647\n")},
	"inttypes.h":  {Data: []byte("/* stub inttypes.h */\n")},
	"sys/types.h": {Data: []byte("typedef int pid_t;\n")},
	"unistd.h":    {Data: []byte("int close(int fd);\n")},
	"pthread.h":   {Data: []byte("typedef unsigned long pthread_t;\n")},
	"assert.h":    {Data: []byte("#define assert(x) ((void)0)\n")},
}

func isCIdent(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if i == 0 {
			if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_') {
				return false
			}
		} else {
			if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_') {
				return false
			}
		}
	}
	return true
}

var cKeywords = map[string]bool{
	"auto": true, "break": true, "case": true, "char": true, "const": true,
	"continue": true, "default": true, "do": true, "double": true, "else": true,
	"enum": true, "extern": true, "float": true, "for": true, "goto": true,
	"if": true, "inline": true, "int": true, "long": true, "register": true,
	"restrict": true, "return": true, "short": true, "signed": true, "sizeof": true,
	"static": true, "struct": true, "switch": true, "typedef": true, "union": true,
	"unsigned": true, "void": true, "volatile": true, "while": true,
	"_Bool": true, "_Complex": true, "_Imaginary": true, "NULL": true,
	"true": true, "false": true, "bool": true,
	"uint8_t": true, "int8_t": true, "uint16_t": true, "int16_t": true,
	"uint32_t": true, "int32_t": true, "uint64_t": true, "int64_t": true,
	"size_t": true, "ssize_t": true, "uintptr_t": true, "intptr_t": true,
}

func isCKeyword(s string) bool { return cKeywords[s] }

// parseFallback is a deterministic pure-Go fallback used only when a C file
// cannot be parsed by modernc.org/cc/v4 (e.g. unresolvable vendor typedefs).
// It strips comments/strings, expands simple #define macros, tracks brace depth
// to identify function definitions, and records free/realloc and call-graph refs.
func parseFallback(u *Unit, src string, lineOffset int) {
	type macro struct {
		body string
		line int
	}
	macros := make(map[string]macro)
	lines := joinDirectives(strings.Split(src, "\n"))
	for idx, raw := range lines {
		lineNo := idx + 1 + lineOffset
		rest, ok := defineBody(raw)
		if !ok {
			continue
		}
		// Extract macro name (stopping at space or '(')
		end := 0
		for end < len(rest) && (isIdentByte(rest[end])) {
			end++
		}
		name := rest[:end]
		if !isCIdent(name) {
			continue
		}
		body := strings.TrimSpace(rest[end:])
		if strings.HasPrefix(body, "(") {
			if closeIdx := strings.IndexByte(body, ')'); closeIdx >= 0 {
				body = strings.TrimSpace(body[closeIdx+1:])
			}
		}
		macros[name] = macro{body: body, line: lineNo}
		u.MacroDefs[name] = FuncDef{Name: name, Filename: u.Filename, Line: lineNo}
		for _, tok := range scanIdents(body) {
			if isCKeyword(tok) {
				continue
			}
			ref := Ref{Symbol: tok, Caller: name, Filename: u.Filename, Line: lineNo, Kind: RefMacro}
			u.Edges[name] = append(u.Edges[name], ref)
			if isAllocForbidden(tok) {
				u.AllocRefs = append(u.AllocRefs, ref)
			}
		}
	}

	// Strip comments and string literals while keeping newlines intact.
	sLines := joinDirectives(strings.Split(stripCCommentsAndStrings(src), "\n"))

	type token struct {
		sym    string
		line   int
		isDecl bool // sits where a declaration names what it declares
	}
	curFunc := ""
	emit := func(t token) {
		if isCKeyword(t.sym) || t.sym == curFunc {
			return
		}
		// Expand macro one level if defined locally.
		targets := []string{t.sym}
		if m, ok := macros[t.sym]; ok {
			targets = append(targets, scanIdents(m.body)...)
		}
		for _, sym := range targets {
			if isCKeyword(sym) {
				continue
			}
			ref := Ref{Symbol: sym, Caller: curFunc, Filename: u.Filename, Line: t.line, Kind: RefValue}
			if curFunc != "" {
				u.Edges[curFunc] = append(u.Edges[curFunc], ref)
			} else {
				u.GlobalRefs = append(u.GlobalRefs, ref)
			}
			if isAllocForbidden(sym) {
				u.AllocRefs = append(u.AllocRefs, ref)
			}
		}
	}

	// Outside a function, stmt is the text since the last ';', '{' or '}' and
	// pending its identifiers: whose they are is known only at the next '{'.
	var (
		stmt     strings.Builder
		pending  []token
		scopes   []scopeKind
		funcAt   int // len(scopes) outside curFunc's body
		stmtLine int
		header   string // the last flushed statement's function name, for K&R C
	)
	// Only file, namespace and class scope hold declarations.
	declScope := func() bool {
		return !slices.ContainsFunc(scopes, func(k scopeKind) bool { return k != scopeMembers })
	}
	flush := func() {
		for _, t := range pending {
			if !t.isDecl {
				emit(t)
			}
		}
		pending = pending[:0]
		stmt.Reset()
	}
	for idx, l := range sLines {
		lineNo := idx + 1 + lineOffset
		if strings.HasPrefix(strings.TrimSpace(l), "#") {
			continue
		}
		for i := 0; i < len(l); i++ {
			c := l[i]
			if isIdentByte(c) {
				j := i + 1
				for j < len(l) && isIdentByte(l[j]) {
					j++
				}
				sym, before := l[i:j], l[:i]
				if curFunc == "" {
					if strings.TrimSpace(stmt.String()) == "" {
						stmtLine = lineNo
					}
					before = stmt.String()
					stmt.WriteString(sym)
				}
				if !(c >= '0' && c <= '9') && !isMemberAccess(before) {
					if curFunc == "" {
						pending = append(pending, token{sym: sym, line: lineNo, isDecl: declScope() && namesDeclaration(before, l[j:])})
					} else if !declaredVoid(before) {
						emit(token{sym: sym, line: lineNo})
					}
				}
				i = j - 1
				continue
			}
			switch {
			case c == '{' && curFunc != "":
				scopes = append(scopes, scopeOther)
			case c == '{':
				kind, fn := classifyBrace(stmt.String(), header)
				if kind == scopeArgument {
					// The statement goes on after the matching '}'.
					stmt.WriteByte(c)
					scopes = append(scopes, kind)
					break
				}
				funcAt = len(scopes)
				if fn != "" {
					curFunc = fn
					if _, dup := u.Functions[fn]; !dup {
						u.Functions[fn] = FuncDef{Name: fn, Filename: u.Filename, Line: stmtLine}
					}
				}
				flush()
				scopes = append(scopes, kind)
			case c == '}':
				kind := scopeOther
				if len(scopes) > 0 {
					kind = scopes[len(scopes)-1]
				}
				if kind == scopeArgument {
					stmt.WriteByte(c)
				} else if curFunc == "" {
					flush()
				}
				if len(scopes) > 0 {
					scopes = scopes[:len(scopes)-1]
				}
				if curFunc != "" && len(scopes) <= funcAt {
					curFunc = ""
				}
			case c == ';' && len(scopes) > 0 && scopes[len(scopes)-1] == scopeArgument:
				stmt.WriteByte(' ') // a struct defined in a parameter list
			case c == ';' && curFunc == "":
				if fn := guessFuncName(stmt.String()); fn != "" {
					header = fn
				}
				flush()
			case curFunc == "":
				stmt.WriteByte(c)
			}
		}
		if curFunc == "" {
			stmt.WriteByte('\n')
		}
	}
	flush()
}

// scopeKind is what an open brace in parseFallback encloses.
type scopeKind int

const (
	scopeOther    scopeKind = iota // a function body, block, enum or initializer
	scopeMembers                   // extern "C", a namespace or a class: functions may follow
	scopeArgument                  // a braced value inside parentheses
)

// unnamedFunction is the caller of code whose function the fallback cannot
// name, so that a trampoline there is still reported.
const unnamedFunction = "(unnamed function)"

var (
	// beforeBody matches what stands between a parameter list, or a lambda's
	// capture, and the code.
	beforeBody = regexp.MustCompile(`(?:[)\]]|\b(?:const|volatile|noexcept|override|final|mutable|try)|->[^;{}()]*)$`)
	// memberInit matches a constructor's initializer list cut at `name{`.
	memberInit = regexp.MustCompile(`\)\s*(?:noexcept\s*)?:[^:](?s:.*)[\w>]$|\)\s*(?:noexcept\s*)?:\s*\w$`)
)

// classifyBrace says what a '{' after stmt opens, and names the function when
// it opens a function body. String literals in stmt are already blanked. header
// is the last declared function: K&R C puts `;` between it and its body.
func classifyBrace(stmt, header string) (scopeKind, string) {
	stmt = strings.TrimSpace(dropTemplateHead(stmt))
	if stmt == "" {
		return scopeOther, cmp.Or(header, unnamedFunction)
	}
	isBody := beforeBody.MatchString(stmt)
	if strings.Count(stmt, "(") > strings.Count(stmt, ")") {
		if isBody {
			return scopeOther, cmp.Or(guessFuncName(stmt), unnamedFunction) // a lambda argument
		}
		return scopeArgument, ""
	}
	if !isBody && memberInit.MatchString(stmt) {
		return scopeArgument, "" // C::C() : a{1} {
	}
	if fn := guessFuncName(stmt); fn != "" {
		return scopeOther, fn
	}
	if isBody && strings.Contains(stmt, "(") && !strings.HasPrefix(stmt, "extern") {
		return scopeOther, unnamedFunction
	}
	words := scanIdents(stmt)
	if len(words) == 0 || strings.Contains(stmt, "=") {
		return scopeOther, ""
	}
	if len(words) == 1 && words[0] == "extern" {
		return scopeMembers, ""
	}
	for _, w := range words {
		switch w {
		case "enum":
			return scopeOther, ""
		case "namespace", "class", "struct", "union":
			return scopeMembers, ""
		}
	}
	return scopeOther, ""
}

// defineBody returns what follows `#define` on line, whatever blanks surround
// the '#' and the word.
func defineBody(line string) (string, bool) {
	rest, ok := strings.CutPrefix(strings.TrimSpace(line), "#")
	if !ok {
		return "", false
	}
	rest, ok = strings.CutPrefix(strings.TrimSpace(rest), "define")
	if !ok || rest == "" || isIdentByte(rest[0]) {
		return "", false
	}
	return strings.TrimSpace(rest), true
}

// joinDirectives folds a preprocessor directive's backslash continuations into
// its first line and leaves the others empty, so line numbers hold.
func joinDirectives(lines []string) []string {
	for i := 0; i < len(lines); i++ {
		if !strings.HasPrefix(strings.TrimSpace(lines[i]), "#") {
			continue
		}
		first := i
		for i+1 < len(lines) {
			head, ok := strings.CutSuffix(strings.TrimRight(lines[first], " \t\r"), "\\")
			if !ok {
				break
			}
			i++
			lines[first] = head + " " + lines[i]
			lines[i] = ""
		}
	}
	return lines
}

func isIdentByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_'
}

func scanIdents(s string) []string {
	var out []string
	for i := 0; i < len(s); {
		if isIdentByte(s[i]) && !(s[i] >= '0' && s[i] <= '9') {
			j := i + 1
			for j < len(s) && isIdentByte(s[j]) {
				j++
			}
			out = append(out, s[i:j])
			i = j
		} else {
			i++
		}
	}
	return out
}

// isMemberAccess reports whether before ends in `.` or `->`.
func isMemberAccess(before string) bool {
	before = strings.TrimRight(before, " \t")
	return strings.HasSuffix(before, ".") || strings.HasSuffix(before, "->")
}

// declaredVoid reports whether before ends in `void` or `void *`, so the next
// identifier is being declared.
func declaredVoid(before string) bool {
	return lastWord(strings.TrimRight(before, " \t*")) == "void"
}

// lastWord returns the identifier s ends in, or "".
func lastWord(s string) string {
	i := len(s)
	for i > 0 && isIdentByte(s[i-1]) {
		i--
	}
	return s[i:]
}

// expressionWords can stand directly before an expression, so a name after one
// is used, not declared.
var expressionWords = map[string]bool{
	"return": true, "else": true, "do": true, "case": true, "goto": true,
	"sizeof": true, "throw": true, "new": true, "delete": true, "using": true,
	"co_return": true, "co_yield": true, "co_await": true, "typeid": true,
	"and": true, "or": true, "not": true, "xor": true, "operator": true,
	"if": true, "while": true, "for": true, "switch": true, "NULL": true,
	"true": true, "false": true,
}

// namesDeclaration reports whether the identifier between before and after, at
// file, namespace or class scope, is the name being declared: it follows a type
// and any `*` and `&`, or is the `(*name)(` of a function pointer. C++ headers
// always take the fallback, and a class may well have its own member called
// free. Anything unclear is a use: a wrong report is seen, a missed one is not.
func namesDeclaration(before, after string) bool {
	before = dropTemplateHead(before)
	if strings.Contains(before, "=") {
		return false
	}
	trimmed := strings.TrimRight(before, " \t")
	head := strings.TrimRight(trimmed, " \t*&")
	if typ, ok := strings.CutSuffix(head, "("); ok {
		if ptr := trimmed[len(head):]; !strings.Contains(ptr, "*") || strings.Contains(ptr, "&") {
			return false // f(free), f(&free)
		}
		rest, ok := strings.CutPrefix(strings.TrimSpace(after), ")")
		return ok && strings.HasPrefix(strings.TrimSpace(rest), "(") &&
			lastWord(strings.TrimRight(typ, " \t*&>")) != ""
	}
	if at := strings.LastIndex(head, "__attribute__"); at >= 0 && strings.HasSuffix(head, "))") {
		head = strings.TrimRight(head[:at], " \t*&")
	}
	if strings.HasSuffix(head, ">") && !strings.HasSuffix(head, "->") {
		return true // vector<T> free(...)
	}
	w := lastWord(head)
	if w == "" { // GNU style puts the return type on its own line.
		w = lastWord(strings.TrimRight(head, " \t\n*"))
		return isCKeyword(w) && !expressionWords[w]
	}
	return isCIdent(w) && !expressionWords[w]
}

// dropTemplateHead removes access labels and `template <...>` from the front of
// stmt; a default argument there is no initializer.
func dropTemplateHead(stmt string) string {
	for {
		t := strings.TrimLeft(stmt, " \t\r\n")
		for _, label := range []string{"public", "protected", "private"} {
			if rest, ok := strings.CutPrefix(t, label); ok {
				if rest, ok = strings.CutPrefix(strings.TrimLeft(rest, " \t"), ":"); ok {
					t = strings.TrimLeft(rest, " \t\r\n")
				}
			}
		}
		rest, ok := strings.CutPrefix(t, "template")
		if !ok || !strings.HasPrefix(strings.TrimSpace(rest), "<") {
			return t
		}
		end := -1
		for i, depth := 0, 0; i < len(rest); i++ {
			if rest[i] == '<' {
				depth++
			} else if rest[i] == '>' {
				if depth--; depth == 0 {
					end = i + 1
					break
				}
			}
		}
		if end < 0 {
			return t
		}
		stmt = rest[end:]
	}
}

// notFunctionNames precede a parenthesis in a declaration without naming it.
var notFunctionNames = map[string]bool{
	"__attribute__": true, "__declspec": true, "alignas": true, "decltype": true,
	"noexcept": true, "explicit": true, "requires": true, "__extension__": true,
}

// afterParams can follow a parameter list. Another word there means that the
// parentheses belong to a macro, as in `ATTR(x) void f(void)`, or to K&R C.
var afterParams = map[string]bool{
	"const": true, "volatile": true, "noexcept": true, "override": true,
	"final": true, "try": true, "requires": true, "throw": true, "mutable": true,
	"__attribute__": true, "asm": true, "__asm__": true,
}

// guessFuncName returns the name of the function stmt declares, or "".
func guessFuncName(stmt string) string {
	stmt = dropTemplateHead(stmt)
	first, name := "", ""
	depth := 0
	for i := 0; i < len(stmt); i++ {
		switch stmt[i] {
		case '(':
			if depth == 0 {
				name = calleeName(stmt[:i])
				first = cmp.Or(first, name)
			}
			depth++
		case ')':
			if depth--; depth != 0 || name == "" {
				continue
			}
			rest := strings.TrimSpace(stmt[i+1:])
			end := 0
			for end < len(rest) && isIdentByte(rest[end]) {
				end++
			}
			if end == 0 || afterParams[rest[:end]] {
				return name
			}
		}
	}
	return first
}

// calleeName returns the function name that before, the text up to a parameter
// list, ends in, or "".
func calleeName(before string) string {
	before = strings.TrimSpace(before)
	if lastWord(strings.TrimRight(before, "=<>!+-*/%&|^~[], \t")) == "operator" {
		return "operator"
	}
	if strings.HasSuffix(before, "]") { // auto name = [](...)
		if at := strings.LastIndex(before, "["); at >= 0 {
			if v, ok := strings.CutSuffix(strings.TrimSpace(before[:at]), "="); ok {
				return cmp.Or(lastWord(strings.TrimSpace(v)), unnamedFunction)
			}
		}
		return unnamedFunction
	}
	if strings.HasSuffix(before, ">") { // name<T>(...)
		depth := 0
		for i := len(before) - 1; i >= 0; i-- {
			if before[i] == '>' {
				depth++
			} else if before[i] == '<' {
				if depth--; depth == 0 {
					before = strings.TrimSpace(before[:i])
					break
				}
			}
		}
	}
	name := lastWord(before)
	if !isCIdent(name) || isCKeyword(name) || notFunctionNames[name] {
		return ""
	}
	return name
}

// stripCCommentsAndStrings blanks comments and string and character literals,
// keeping newlines. An ordinary literal ends at its line's end at the latest,
// so a stray quote cannot hide the rest of the file.
func stripCCommentsAndStrings(src string) string {
	var b strings.Builder
	b.Grow(len(src))
	word := 0 // where the identifier or number being read starts
	for i := 0; i < len(src); i++ {
		if i == 0 || !isIdentByte(src[i-1]) && src[i-1] != '\'' {
			word = i
		}
		if strings.HasPrefix(src[i:], "//") {
			for i < len(src) && src[i] != '\n' {
				i++
			}
			if i < len(src) {
				b.WriteByte('\n')
			}
			continue
		}
		if strings.HasPrefix(src[i:], "/*") {
			b.WriteByte(' ')
			i += 2
			for i < len(src) && !strings.HasPrefix(src[i:], "*/") {
				if src[i] == '\n' {
					b.WriteByte('\n')
				}
				i++
			}
			i++ // skip '/'
			continue
		}
		if src[i] == '\'' && i > word && src[word] >= '0' && src[word] <= '9' &&
			i+1 < len(src) && isIdentByte(src[i+1]) {
			continue // a C++14 digit separator, 1'000
		}
		if src[i] == '"' && isRawPrefix(src[word:i]) {
			if end := rawStringEnd(src, i); end > 0 {
				b.WriteByte(' ')
				b.WriteString(strings.Repeat("\n", strings.Count(src[i:end], "\n")))
				i = end - 1
				continue
			}
		}
		if src[i] == '"' || src[i] == '\'' {
			q := src[i]
			b.WriteByte(' ')
			for i++; i < len(src) && src[i] != q; i++ {
				if src[i] == '\\' && i+1 < len(src) {
					i++
					if src[i] == '\n' {
						b.WriteByte('\n')
					}
					continue
				}
				if src[i] == '\n' {
					b.WriteByte('\n')
					break
				}
			}
			continue
		}
		b.WriteByte(src[i])
	}
	return b.String()
}

// isRawPrefix reports whether s before a quote starts a C++ raw string.
func isRawPrefix(s string) bool {
	return s == "R" || s == "LR" || s == "uR" || s == "UR" || s == "u8R"
}

// rawStringEnd returns the index after the raw string whose opening quote is at
// i, or 0 if it is not one.
func rawStringEnd(src string, i int) int {
	delim, body, ok := strings.Cut(src[i+1:], "(")
	if !ok || len(delim) > 16 || strings.ContainsAny(delim, " \t\n\\)\"") {
		return 0
	}
	at := strings.Index(body, ")"+delim+"\"")
	if at < 0 {
		return 0
	}
	return len(src) - len(body) + at + len(delim) + 2
}

// FormatChain formats a trampoline call chain like "a -> b -> gusset_submit".
func FormatChain(chain []string) string {
	return strings.Join(chain, " -> ")
}

// String formats a Ref for diagnostic messages.
func (r Ref) String() string {
	return fmt.Sprintf("%s:%d: %s", r.Filename, r.Line, r.Symbol)
}
