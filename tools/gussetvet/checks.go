package main

import (
	"fmt"
	"go/ast"
	"go/build"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// expandTargets resolves explicit directory arguments and ./... patterns into
// deduplicated package directories, following Go's module-boundary rules.
func expandTargets(args []string) ([]resolvedTarget, error) {
	var targets []resolvedTarget
	indexByAbs := make(map[string]int)

	add := func(dir string, fromPattern bool) error {
		abs, err := filepath.Abs(dir)
		if err != nil {
			return fmt.Errorf("cannot resolve %s: %w", dir, err)
		}
		if idx, exists := indexByAbs[abs]; exists {
			if !fromPattern {
				targets[idx].fromPattern = false
			}
			return nil
		}
		indexByAbs[abs] = len(targets)
		targets = append(targets, resolvedTarget{dir: dir, fromPattern: fromPattern})
		return nil
	}

	for _, arg := range args {
		if isRecursivePattern(arg) {
			dirs, err := expandPattern(arg)
			if err != nil {
				return nil, err
			}
			for _, d := range dirs {
				if err := add(d, true); err != nil {
					return nil, err
				}
			}
			continue
		}
		info, err := os.Stat(arg)
		if err != nil {
			return nil, fmt.Errorf("cannot read %s: %w", arg, err)
		}
		if !info.IsDir() {
			return nil, fmt.Errorf("%s is not a directory", arg)
		}
		if err := add(arg, false); err != nil {
			return nil, err
		}
	}
	return targets, nil
}

func isRecursivePattern(arg string) bool {
	return arg == "..." || strings.HasSuffix(arg, "/...") || strings.HasSuffix(arg, string(filepath.Separator)+"...")
}

func expandPattern(pattern string) ([]string, error) {
	base := "."
	if pattern != "..." {
		base = strings.TrimSuffix(pattern, "/...")
		base = strings.TrimSuffix(base, string(filepath.Separator)+"...")
		if base == "" {
			base = "."
		}
	}
	absBase, err := filepath.Abs(base)
	if err != nil {
		return nil, fmt.Errorf("cannot resolve %s: %w", pattern, err)
	}
	info, err := os.Stat(absBase)
	if err != nil {
		return nil, fmt.Errorf("cannot read %s: %w", base, err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("%s is not a directory", base)
	}

	modRoot, modErr := moduleRoot(absBase)
	replaced := map[string]bool{}
	if modErr == nil {
		replaced, err = replacedDirs(modRoot)
		if err != nil {
			return nil, err
		}
	}

	var dirs []string
	hasGo := make(map[string]bool)
	err = filepath.WalkDir(absBase, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if path == absBase {
				return nil
			}
			name := d.Name()
			if strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") || name == "testdata" {
				return filepath.SkipDir
			}
			skipParent := absBase
			if modErr == nil {
				skipParent = modRoot
			}
			if filepath.Dir(path) == skipParent && (name == "target" || name == "vendor") {
				return filepath.SkipDir
			}
			if _, statErr := os.Stat(filepath.Join(path, "go.mod")); statErr == nil && !replaced[path] {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(path, ".go") {
			dir := filepath.Dir(path)
			if !hasGo[dir] {
				hasGo[dir] = true
				dirs = append(dirs, dir)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(dirs)
	return dirs, nil
}

// hasCgoImport reports whether any compiled file in dir imports "C".
func hasCgoImport(ctx *build.Context, dir string) (bool, error) {
	filenames, err := packageFiles(ctx, dir)
	if err != nil {
		return false, err
	}
	fset := token.NewFileSet()
	for _, filename := range filenames {
		file, err := parser.ParseFile(fset, filename, nil, parser.ImportsOnly)
		if err != nil {
			return false, fmt.Errorf("parse %s: %w", filename, err)
		}
		for _, imp := range file.Imports {
			if imp.Path.Value == `"C"` {
				return true, nil
			}
		}
	}
	return false, nil
}

var localIncludeRe = regexp.MustCompile(`(?m)^\s*#\s*include\s*"([^"]+)"`)

// discoverPreambleExports extracts non-static C function declarations from
// `import "C"` preambles (and any local quoted `#include "..."` headers in dir)
// across the files of dir compiled under ctx.
func discoverPreambleExports(ctx *build.Context, dir string) ([]string, error) {
	filenames, err := packageFiles(ctx, dir)
	if err != nil {
		return nil, err
	}
	fset := token.NewFileSet()
	seenExports := make(map[string]bool)
	visitedHeaders := make(map[string]bool)
	var exports []string

	addDecl := func(name string) {
		if !seenExports[name] {
			seenExports[name] = true
			exports = append(exports, name)
		}
	}

	var scanSource func(src, baseDir string) error
	scanSource = func(src, baseDir string) error {
		for _, name := range extractCFuncDecls(src) {
			addDecl(name)
		}
		for _, m := range localIncludeRe.FindAllStringSubmatch(src, -1) {
			hdr := filepath.Clean(filepath.Join(baseDir, m[1]))
			if visitedHeaders[hdr] {
				continue
			}
			visitedHeaders[hdr] = true
			data, err := os.ReadFile(hdr)
			if err != nil {
				if os.IsNotExist(err) {
					continue
				}
				return fmt.Errorf("read header %s: %w", hdr, err)
			}
			if err := scanSource(string(data), filepath.Dir(hdr)); err != nil {
				return err
			}
		}
		return nil
	}

	for _, filename := range filenames {
		file, err := parser.ParseFile(fset, filename, nil, parser.ParseComments)
		if err != nil {
			return nil, fmt.Errorf("parse %s: %w", filename, err)
		}
		preamble := preambleText(file)
		if preamble == "" {
			continue
		}
		if err := scanSource(preamble, dir); err != nil {
			return nil, err
		}
	}
	return exports, nil
}

// preambleText returns the uncommented text of every comment attached to `import "C"`.
func preambleText(file *ast.File) string {
	var b strings.Builder
	for _, imp := range file.Imports {
		if imp.Path.Value != `"C"` {
			continue
		}
		doc := imp.Doc
		if doc == nil {
			for _, d := range file.Decls {
				if g, ok := d.(*ast.GenDecl); ok && g.Tok == token.IMPORT {
					for _, sp := range g.Specs {
						if sp == imp {
							doc = g.Doc
						}
					}
				}
			}
		}
		if doc == nil {
			continue
		}
		for _, c := range doc.List {
			text := c.Text
			if strings.HasPrefix(text, "/*") && strings.HasSuffix(text, "*/") {
				text = text[2 : len(text)-2]
			} else if strings.HasPrefix(text, "//") {
				text = text[2:]
			}
			b.WriteString(text)
			b.WriteByte('\n')
		}
	}
	return b.String()
}

var (
	externCBlockRe = regexp.MustCompile(`extern\s+"C"\s*\{`)
	cIdentTailRe   = regexp.MustCompile(`([A-Za-z_][A-Za-z0-9_]*)\s*$`)
	cKeywords      = map[string]bool{
		"if": true, "for": true, "while": true, "switch": true, "return": true,
		"sizeof": true, "typeof": true, "typedef": true, "struct": true,
		"union": true, "enum": true, "extern": true, "static": true,
		"inline": true, "const": true, "volatile": true, "unsigned": true,
		"signed": true, "void": true, "char": true, "short": true, "int": true,
		"long": true, "float": true, "double": true, "register": true,
		"restrict": true, "auto": true, "case": true, "default": true,
		"do": true, "else": true, "goto": true, "break": true, "continue": true,
	}
)

// extractCFuncDecls parses top-level non-static C function prototypes from src.
func extractCFuncDecls(src string) []string {
	clean := stripCComments(src)
	clean = stripPreprocessorLines(clean)
	clean = externCBlockRe.ReplaceAllString(clean, " ")

	var stmts []string
	var cur strings.Builder
	braceDepth := 0
	hadBody := false

	for i := 0; i < len(clean); i++ {
		ch := clean[i]
		switch ch {
		case '{':
			if braceDepth == 0 {
				hadBody = true
			}
			braceDepth++
		case '}':
			if braceDepth > 0 {
				braceDepth--
				if braceDepth == 0 && hadBody {
					// Discard function/struct body definitions; only prototypes ending in ';'.
					cur.Reset()
					hadBody = false
				}
			}
		case ';':
			if braceDepth == 0 {
				if !hadBody {
					stmts = append(stmts, cur.String())
				}
				cur.Reset()
				hadBody = false
			}
		default:
			if braceDepth == 0 {
				cur.WriteByte(ch)
			}
		}
	}

	var out []string
	seen := make(map[string]bool)
	for _, stmt := range stmts {
		name := parseCPrototypeName(stmt)
		if name != "" && !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	return out
}

func stripCComments(src string) string {
	var b strings.Builder
	b.Grow(len(src))
	inString := false
	inChar := false
	for i := 0; i < len(src); i++ {
		ch := src[i]
		if inString {
			b.WriteByte(ch)
			if ch == '\\' && i+1 < len(src) {
				i++
				b.WriteByte(src[i])
			} else if ch == '"' {
				inString = false
			}
			continue
		}
		if inChar {
			b.WriteByte(ch)
			if ch == '\\' && i+1 < len(src) {
				i++
				b.WriteByte(src[i])
			} else if ch == '\'' {
				inChar = false
			}
			continue
		}
		if ch == '/' && i+1 < len(src) && src[i+1] == '/' {
			for i < len(src) && src[i] != '\n' {
				i++
			}
			if i < len(src) {
				b.WriteByte('\n')
			}
			continue
		}
		if ch == '/' && i+1 < len(src) && src[i+1] == '*' {
			i += 2
			for i+1 < len(src) && !(src[i] == '*' && src[i+1] == '/') {
				if src[i] == '\n' {
					b.WriteByte('\n')
				}
				i++
			}
			i++ // skip '/'
			b.WriteByte(' ')
			continue
		}
		if ch == '"' {
			inString = true
		} else if ch == '\'' {
			inChar = true
		}
		b.WriteByte(ch)
	}
	return b.String()
}

func stripPreprocessorLines(src string) string {
	lines := strings.Split(src, "\n")
	var out []string
	skipping := false
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if skipping {
			skipping = strings.HasSuffix(trimmed, `\`)
			continue
		}
		if strings.HasPrefix(trimmed, "#") {
			skipping = strings.HasSuffix(trimmed, `\`)
			continue
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n")
}

func parseCPrototypeName(stmt string) string {
	fields := strings.Fields(stmt)
	if len(fields) < 2 {
		return ""
	}
	norm := strings.Join(fields, " ")
	if strings.Contains(norm, "=") {
		return ""
	}
	for _, f := range fields {
		if f == "typedef" || f == "static" || f == "inline" || f == "__inline__" {
			return ""
		}
	}
	openIdx := strings.IndexByte(norm, '(')
	if openIdx <= 0 {
		return ""
	}
	// Skip function pointer variables like `int (*fp)(int)`.
	afterOpen := strings.TrimSpace(norm[openIdx+1:])
	if strings.HasPrefix(afterOpen, "*") {
		return ""
	}
	// Ensure matching closing paren exists.
	depth := 0
	closeIdx := -1
	for i := openIdx; i < len(norm); i++ {
		switch norm[i] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				closeIdx = i
			}
		}
		if closeIdx >= 0 {
			break
		}
	}
	if closeIdx < 0 {
		return ""
	}
	prefix := strings.TrimSpace(norm[:openIdx])
	m := cIdentTailRe.FindStringSubmatchIndex(prefix)
	if m == nil {
		return ""
	}
	name := prefix[m[2]:m[3]]
	retType := strings.TrimSpace(prefix[:m[2]])
	if retType == "" || cKeywords[name] {
		return ""
	}
	return name
}
