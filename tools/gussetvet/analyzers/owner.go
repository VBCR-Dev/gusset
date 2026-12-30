package analyzers

import (
	"go/ast"
	"go/types"

	"golang.org/x/tools/go/analysis"
)

// ownerRelation says whether a handle expression names the handle a buffer
// came from.
type ownerRelation int

const (
	ownerUnknown ownerRelation = iota
	ownerSame
	ownerDifferent
)

// handleKey identifies a handle expression such as h or s.engine: the object
// at its root and the field path below it.
type handleKey struct {
	root types.Object
	path string
}

// bufferOwners records, for a package, which handles each buffer variable was
// created from and which handle variables are copies of another expression.
type bufferOwners struct {
	owners  map[types.Object]map[handleKey]bool
	aliases map[types.Object]map[handleKey]bool
	// opaque holds variables also assigned from something that is neither, so
	// the recorded sources are not the whole story.
	opaque map[types.Object]bool
}

func collectBufferOwners(pass *analysis.Pass) *bufferOwners {
	o := &bufferOwners{
		owners:  make(map[types.Object]map[handleKey]bool),
		aliases: make(map[types.Object]map[handleKey]bool),
		opaque:  make(map[types.Object]bool),
	}
	add := func(m map[types.Object]map[handleKey]bool, obj types.Object, k handleKey) {
		if m[obj] == nil {
			m[obj] = make(map[handleKey]bool)
		}
		m[obj][k] = true
	}
	record := func(lhs, rhs ast.Expr) {
		obj := identObject(pass, lhs)
		if obj == nil || rhs == nil {
			return
		}
		switch {
		case isBufferType(obj.Type()):
			if recv := bufferCallReceiver(pass, rhs); recv != nil {
				if k, ok := handleKeyOf(pass, recv); ok {
					add(o.owners, obj, k)
					return
				}
			}
			o.opaque[obj] = true
		case isHandleType(obj.Type()):
			if k, ok := handleKeyOf(pass, rhs); ok {
				add(o.aliases, obj, k)
			}
		}
	}
	for _, f := range pass.Files {
		ast.Inspect(f, func(n ast.Node) bool {
			switch s := n.(type) {
			case *ast.AssignStmt:
				for i, lhs := range s.Lhs {
					record(lhs, assignedExpr(s.Rhs, len(s.Lhs), i))
				}
			case *ast.ValueSpec:
				for i, name := range s.Names {
					record(name, assignedExpr(s.Values, len(s.Names), i))
				}
			}
			return true
		})
	}
	return o
}

// assignedExpr returns the expression that gives the i-th of n targets its
// value; a multi-value call gives all of them.
func assignedExpr(values []ast.Expr, n, i int) ast.Expr {
	switch {
	case len(values) == n:
		return values[i]
	case len(values) == 1:
		return values[0]
	}
	return nil
}

func bufferCallReceiver(pass *analysis.Pass, expr ast.Expr) ast.Expr {
	call, ok := ast.Unparen(expr).(*ast.CallExpr)
	if !ok {
		return nil
	}
	sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr)
	if !ok {
		return nil
	}
	switch sel.Sel.Name {
	case "NewBuffer", "CallBuffer", "WaitBuffer":
		if isHandleType(pass.TypesInfo.TypeOf(sel.X)) {
			return sel.X
		}
	}
	return nil
}

func handleKeyOf(pass *analysis.Pass, expr ast.Expr) (handleKey, bool) {
	path := ""
	for {
		switch e := expr.(type) {
		case *ast.ParenExpr:
			expr = e.X
		case *ast.SelectorExpr:
			path = "." + e.Sel.Name + path
			expr = e.X
		case *ast.Ident:
			obj, ok := identObject(pass, e).(*types.Var)
			return handleKey{root: obj, path: path}, ok
		default:
			return handleKey{}, false
		}
	}
}

// relation compares the handle in expr with the handles buf was created from.
// A handle variable set from a call counts as its own handle. Handles reached
// through fields of different variables could be the same one, so those, and a
// buffer with an untracked source, are ownerUnknown.
func (o *bufferOwners) relation(pass *analysis.Pass, buf types.Object, expr ast.Expr) ownerRelation {
	recv, ok := handleKeyOf(pass, expr)
	if !ok || buf == nil || len(o.owners[buf]) == 0 {
		return ownerUnknown
	}
	single := len(o.owners[buf]) == 1 && !o.opaque[buf]
	recvSources := o.sources(recv)
	distinct := true
	for owner := range o.owners[buf] {
		for a := range o.sources(owner) {
			if recvSources[a] {
				if single {
					return ownerSame
				}
				return ownerUnknown
			}
			for b := range recvSources {
				if a.root != b.root && (a.path != "" || b.path != "") {
					distinct = false
				}
			}
		}
	}
	if distinct && !o.opaque[buf] {
		return ownerDifferent
	}
	return ownerUnknown
}

// sources returns k and everything it was copied from, transitively.
func (o *bufferOwners) sources(k handleKey) map[handleKey]bool {
	seen := map[handleKey]bool{k: true}
	work := []handleKey{k}
	for len(work) > 0 {
		cur := work[len(work)-1]
		work = work[:len(work)-1]
		if cur.path != "" {
			continue
		}
		for src := range o.aliases[cur.root] {
			if !seen[src] {
				seen[src] = true
				work = append(work, src)
			}
		}
	}
	return seen
}
