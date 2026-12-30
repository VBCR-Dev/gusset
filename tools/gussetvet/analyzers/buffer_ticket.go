package analyzers

import (
	"go/ast"
	"go/types"
	"maps"
	"path/filepath"
	"strings"

	"golang.org/x/tools/go/analysis"
)

// BufferTicketAnalyzer enforces local Gusset Buffer and Submit ticket lifecycle rules:
//   - NewBuffer / CallBuffer results must be freed (e.g., defer b.Free()) unless returned.
//   - Buffer.Bytes() must not be called after a non-deferred Buffer.Free().
//   - Submit(ctx, in) calls must not ignore their returned ticket.
var BufferTicketAnalyzer = &analysis.Analyzer{
	Name: "gussetbuf",
	Doc:  "enforces Gusset Buffer lifecycle (Free on NewBuffer/CallBuffer, no Bytes after Free) and Submit ticket consumption",
	Run:  runBufferTicket,
}

func runBufferTicket(pass *analysis.Pass) (any, error) {
	for _, f := range pass.Files {
		fname := filepath.Clean(pass.Fset.Position(f.Package).Filename)
		if isCgoGeneratedName(fname) || CrossFreeAllowed(fname) || strings.HasSuffix(fname, "_test.go") {
			continue
		}
		fileImportedPkgs := fileImportNames(f)
		hasGussetImport := fileImportsGusset(f) || (pass.Pkg != nil && pass.Pkg.Name() == "gusset")

		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			knownBufs := typedBufferParams(pass, fn.Type, hasGussetImport)
			checkFuncBodyBufferTicket(pass, fn.Body, knownBufs, fileImportedPkgs, hasGussetImport)
		}
	}
	return nil, nil
}

func fileImportNames(file *ast.File) map[string]bool {
	names := make(map[string]bool)
	for _, imp := range file.Imports {
		if imp.Name != nil {
			if imp.Name.Name != "_" && imp.Name.Name != "." {
				names[imp.Name.Name] = true
			}
			continue
		}
		p := strings.Trim(imp.Path.Value, `"`)
		if idx := strings.LastIndexByte(p, '/'); idx >= 0 {
			p = p[idx+1:]
		}
		if p != "" {
			names[p] = true
		}
	}
	return names
}

func fileImportsGusset(file *ast.File) bool {
	for _, imp := range file.Imports {
		p := strings.Trim(imp.Path.Value, `"`)
		if p == "github.com/bharathvbcr/gusset" || strings.HasSuffix(p, "/gusset") {
			return true
		}
	}
	return false
}

func typedBufferParams(pass *analysis.Pass, ft *ast.FuncType, hasGussetImport bool) map[types.Object]bool {
	bufs := make(map[types.Object]bool)
	if ft == nil || ft.Params == nil {
		return bufs
	}
	for _, field := range ft.Params.List {
		for _, name := range field.Names {
			if name.Name == "_" {
				continue
			}
			obj := identObject(pass, name)
			if obj == nil {
				continue
			}
			t := obj.Type()
			if isBufferType(t) || (hasGussetImport && isInvalidType(t) && isBufferSyntaxType(field.Type)) {
				bufs[obj] = true
			}
		}
	}
	return bufs
}

func isInvalidType(t types.Type) bool {
	if t == nil {
		return true
	}
	b, ok := t.Underlying().(*types.Basic)
	return ok && b.Kind() == types.Invalid
}

func isBufferSyntaxType(expr ast.Expr) bool {
	star, ok := expr.(*ast.StarExpr)
	if !ok {
		return false
	}
	switch t := star.X.(type) {
	case *ast.SelectorExpr:
		return t.Sel.Name == "Buffer"
	case *ast.Ident:
		return t.Name == "Buffer"
	}
	return false
}

func checkFuncBodyBufferTicket(
	pass *analysis.Pass,
	body *ast.BlockStmt,
	knownBufs map[types.Object]bool,
	importedPkgs map[string]bool,
	hasGussetImport bool,
) {
	freedAnywhere := make(map[types.Object]bool)
	returnedObjs := make(map[types.Object]bool)

	// Collect all Free() calls (including inside defer closures) and returned vars
	// in this function scope.
	ast.Inspect(body, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.CallExpr:
			if obj, ok := methodCallObjOnIdent(pass, node, "Free", 0); ok {
				freedAnywhere[obj] = true
			}
		case *ast.ReturnStmt:
			for _, res := range node.Results {
				if obj := identObject(pass, res); obj != nil {
					returnedObjs[obj] = true
				}
			}
		}
		return true
	})

	copyBufs := func(m map[types.Object]bool) map[types.Object]bool {
		c := make(map[types.Object]bool, len(m))
		maps.Copy(c, m)
		return c
	}
	copyFreed := func(m map[types.Object]int) map[types.Object]int {
		c := make(map[types.Object]int, len(m))
		maps.Copy(c, m)
		return c
	}

	checkExprForBytesAfterFree := func(node ast.Node, freedNow map[types.Object]int) {
		if node == nil || len(freedNow) == 0 {
			return
		}
		ast.Inspect(node, func(n ast.Node) bool {
			if _, isLit := n.(*ast.FuncLit); isLit {
				return false
			}
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			if obj, ok := methodCallObjOnIdent(pass, call, "Bytes", 0); ok {
				if freeLine, isFreed := freedNow[obj]; isFreed {
					pass.Reportf(call.Pos(), "Buffer.Bytes() called on %s after %s.Free() at line %d", obj.Name(), obj.Name(), freeLine)
				}
			}
			return true
		})
	}

	checkAssignOrExpr := func(stmt ast.Stmt, bufs map[types.Object]bool, freedNow map[types.Object]int) {
		switch s := stmt.(type) {
		case *ast.ExprStmt:
			checkExprForBytesAfterFree(s.X, freedNow)
			if isGussetSubmitCall(pass, s.X, importedPkgs, hasGussetImport) {
				pass.Reportf(s.Pos(), "Submit ticket ignored; collect with Wait, WaitBuffer, or Discard")
			}
			if kind, ok := isGussetBufferAllocCall(pass, s.X, importedPkgs, hasGussetImport); ok {
				pass.Reportf(s.Pos(), "%s result ignored without Free()", kind)
			}
			if obj, ok := methodCallObjOnIdent(pass, s.X, "Free", 0); ok && bufs[obj] {
				freedNow[obj] = pass.Fset.Position(s.Pos()).Line
			}
		case *ast.AssignStmt:
			for _, rhs := range s.Rhs {
				checkExprForBytesAfterFree(rhs, freedNow)
			}
			// Reassigning a previously freed buffer variable resets its freed state.
			for _, lhs := range s.Lhs {
				if obj := identObject(pass, lhs); obj != nil {
					delete(freedNow, obj)
				}
			}
			if len(s.Rhs) == 1 {
				if isGussetSubmitCall(pass, s.Rhs[0], importedPkgs, hasGussetImport) && len(s.Lhs) > 0 {
					if id, ok := s.Lhs[0].(*ast.Ident); ok && id.Name == "_" {
						pass.Reportf(s.Pos(), "Submit ticket ignored ('_'); collect with Wait, WaitBuffer, or Discard")
					}
				}
				if kind, ok := isGussetBufferAllocCall(pass, s.Rhs[0], importedPkgs, hasGussetImport); ok && len(s.Lhs) > 0 {
					if id, ok := s.Lhs[0].(*ast.Ident); ok {
						if id.Name == "_" {
							pass.Reportf(s.Pos(), "%s result assigned to '_' without Free()", kind)
						} else if obj := identObject(pass, id); obj != nil {
							bufs[obj] = true
							delete(freedNow, obj)
							if !freedAnywhere[obj] && !returnedObjs[obj] {
								pass.Reportf(s.Pos(), "%s result %q is never freed (add defer %s.Free())", kind, obj.Name(), obj.Name())
							}
						}
					}
				}
			}
		}
	}

	var walkStmts func(stmts []ast.Stmt, bufs map[types.Object]bool, freedNow map[types.Object]int)
	walkStmts = func(stmts []ast.Stmt, bufs map[types.Object]bool, freedNow map[types.Object]int) {
		for _, stmt := range stmts {
			switch s := stmt.(type) {
			case *ast.ExprStmt, *ast.AssignStmt:
				checkAssignOrExpr(s, bufs, freedNow)
			case *ast.DeferStmt:
				// defer b.Free() runs on function return, so it does not mark b freed now.
				checkExprForBytesAfterFree(s.Call, freedNow)
			case *ast.BlockStmt:
				walkStmts(s.List, copyBufs(bufs), copyFreed(freedNow))
			case *ast.IfStmt:
				branchBufs := copyBufs(bufs)
				branchFreed := copyFreed(freedNow)
				if s.Init != nil {
					checkAssignOrExpr(s.Init, branchBufs, branchFreed)
				}
				checkExprForBytesAfterFree(s.Cond, branchFreed)
				walkStmts(s.Body.List, copyBufs(branchBufs), copyFreed(branchFreed))
				if s.Else != nil {
					walkStmts([]ast.Stmt{s.Else}, copyBufs(branchBufs), copyFreed(branchFreed))
				}
			case *ast.ForStmt:
				loopBufs := copyBufs(bufs)
				loopFreed := copyFreed(freedNow)
				if s.Init != nil {
					checkAssignOrExpr(s.Init, loopBufs, loopFreed)
				}
				checkExprForBytesAfterFree(s.Cond, loopFreed)
				walkStmts(s.Body.List, loopBufs, loopFreed)
				if s.Post != nil {
					checkAssignOrExpr(s.Post, loopBufs, loopFreed)
				}
			case *ast.RangeStmt:
				checkExprForBytesAfterFree(s.X, freedNow)
				walkStmts(s.Body.List, copyBufs(bufs), copyFreed(freedNow))
			case *ast.SwitchStmt:
				swBufs := copyBufs(bufs)
				swFreed := copyFreed(freedNow)
				if s.Init != nil {
					checkAssignOrExpr(s.Init, swBufs, swFreed)
				}
				checkExprForBytesAfterFree(s.Tag, swFreed)
				for _, clause := range s.Body.List {
					if cc, ok := clause.(*ast.CaseClause); ok {
						for _, expr := range cc.List {
							checkExprForBytesAfterFree(expr, swFreed)
						}
						walkStmts(cc.Body, copyBufs(swBufs), copyFreed(swFreed))
					}
				}
			case *ast.TypeSwitchStmt:
				swBufs := copyBufs(bufs)
				swFreed := copyFreed(freedNow)
				if s.Init != nil {
					checkAssignOrExpr(s.Init, swBufs, swFreed)
				}
				for _, clause := range s.Body.List {
					if cc, ok := clause.(*ast.CaseClause); ok {
						walkStmts(cc.Body, copyBufs(swBufs), copyFreed(swFreed))
					}
				}
			case *ast.SelectStmt:
				for _, clause := range s.Body.List {
					if cc, ok := clause.(*ast.CommClause); ok {
						walkStmts(cc.Body, copyBufs(bufs), copyFreed(freedNow))
					}
				}
			case *ast.ReturnStmt:
				for _, res := range s.Results {
					checkExprForBytesAfterFree(res, freedNow)
				}
			default:
				checkExprForBytesAfterFree(stmt, freedNow)
			}
		}
	}

	walkStmts(body.List, copyBufs(knownBufs), make(map[types.Object]int))

	// Check each nested function literal once, in its own scope. Its own nested
	// literals are reached by the recursive call.
	ast.Inspect(body, func(n ast.Node) bool {
		lit, ok := n.(*ast.FuncLit)
		if !ok {
			return true
		}
		litBufs := typedBufferParams(pass, lit.Type, hasGussetImport)
		checkFuncBodyBufferTicket(pass, lit.Body, litBufs, importedPkgs, hasGussetImport)
		return false
	})
}

func methodCallObjOnIdent(pass *analysis.Pass, expr ast.Expr, method string, wantArgs int) (types.Object, bool) {
	call, ok := expr.(*ast.CallExpr)
	if !ok || len(call.Args) != wantArgs {
		return nil, false
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != method {
		return nil, false
	}
	obj := identObject(pass, sel.X)
	if obj == nil {
		return nil, false
	}
	return obj, true
}

func isGussetBufferAllocCall(pass *analysis.Pass, expr ast.Expr, importedPkgs map[string]bool, hasGussetImport bool) (string, bool) {
	call, ok := expr.(*ast.CallExpr)
	if !ok {
		return "", false
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return "", false
	}
	kind := sel.Sel.Name
	switch kind {
	case "NewBuffer":
		if len(call.Args) != 1 {
			return "", false
		}
	case "CallBuffer":
		if len(call.Args) != 2 {
			return "", false
		}
	default:
		return "", false
	}
	// Exclude package-qualified calls like bytes.NewBuffer(b).
	if id, ok := sel.X.(*ast.Ident); ok {
		if pass.TypesInfo != nil {
			if _, isPkg := pass.TypesInfo.Uses[id].(*types.PkgName); isPkg {
				return "", false
			}
		} else if importedPkgs[id.Name] {
			return "", false
		}
	}
	// Type-checked path: verify the first returned value is a Gusset Buffer type
	// or the receiver is a Gusset Handle type.
	if pass.TypesInfo != nil {
		callType := pass.TypesInfo.TypeOf(call)
		if callType != nil && !isInvalidType(callType) {
			if tup, ok := callType.(*types.Tuple); ok && tup.Len() >= 1 {
				return kind, isBufferType(tup.At(0).Type())
			}
			return kind, isBufferType(callType)
		}
		recvType := pass.TypesInfo.TypeOf(sel.X)
		if recvType != nil && !isInvalidType(recvType) {
			return kind, isHandleType(recvType)
		}
	}
	// Fallback when external gusset import is unresolved in an isolated fixture.
	return kind, hasGussetImport
}

func isGussetSubmitCall(pass *analysis.Pass, expr ast.Expr, importedPkgs map[string]bool, hasGussetImport bool) bool {
	call, ok := expr.(*ast.CallExpr)
	if !ok || len(call.Args) != 2 {
		return false
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "Submit" {
		return false
	}
	if id, ok := sel.X.(*ast.Ident); ok {
		if pass.TypesInfo != nil {
			if _, isPkg := pass.TypesInfo.Uses[id].(*types.PkgName); isPkg {
				return false
			}
		} else if importedPkgs[id.Name] {
			return false
		}
	}
	if pass.TypesInfo != nil {
		recvType := pass.TypesInfo.TypeOf(sel.X)
		if recvType != nil && !isInvalidType(recvType) {
			return isHandleType(recvType)
		}
	}
	return hasGussetImport
}
