package ci_test

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
)

// The Miri job runs `cargo miri test -p gusset --lib`. Miri runs pipe(2),
// O_NONBLOCK, fstat and threads, and pool/sys.rs stubs the four calls a Handle
// makes that it does not (miriStubs), so a test that opens a pipe or a Handle
// runs there. The calls Miri is known to refuse are in needsOS, and a lib test that
// reaches it carries #[cfg_attr(miri, ignore = "why")]. A test added without the
// ignore fails only in Miri, and only once every earlier Miri step passes: three
// respawn tests once waited behind a cancelled job for days and then failed with
// "unsupported operation: fcntl" (run 40065501109). This makes that a per-push
// failure instead. An ignore on a test that reaches none of it fails too, unless
// miriIgnoreReasons gives the reason: each one is unsafe code Miri never checks.
//
// The scan covers every .rs file under crates/gusset/src, the whole --lib
// target. A test usually reaches the OS through a helper, not by naming libc
// itself, so a function that calls an OS function is an OS function too, to a
// fixed point, and a test that calls one must be ignored under Miri. A call is
// seen as `name(`, `Type::name(`, `module::path::name(`, `name::<T>(`,
// `.name(` and a function passed as a value (`map(name)`); a qualified call
// counts when its qualifier is a type or module the crate defines (or Self,
// self, super, crate), so std's `File::open(` is not a call of a crate
// function called open. A method call is matched by name alone, which can only
// over-report: a test that trips on it takes one #[cfg_attr(miri, ignore)].
//
// Comments, string and char literals are blanked before anything is read, so a
// brace or a call named inside one moves nothing; a multi-line attribute is
// read whole; `ignore` is matched as a word, so `ignored` is not it.
//
// Seen to fail in nightly-2026-12-18 with "unsupported
// operation": AF_UNIX socket(2), setsockopt(2) on a socketpair, F_SETFL with
// O_APPEND, sigaltstack(2),
// mprotect(2) to PROT_NONE, and process spawn (posix_spawnattr_init). The
// pthread and pipe-size calls are the ones the sys.rs stubs replace.

// needsOS names the calls Miri was seen to refuse. Another it refuses fails only
// in the Miri job; add it here then.
var needsOS = regexp.MustCompile(`\blibc::socket\(|\blibc::setsockopt\(|\blibc::sigaltstack\(|\blibc::mprotect\(|\blibc::pthread_sigmask\(|\blibc::pthread_getattr_np\(|\blibc::F_[GS]ETPIPE_SZ\b|\bCommand::new\(|\bset_status\([^;]*\bO_APPEND\b`)

// miriStubs are the functions that make a needsOS call but not under Miri: four
// in pool/sys.rs, and the ffi/alloc.rs test helper that runs its caller in a
// child process everywhere else. One that loses its cfg(miri) counts as an OS
// function again.
var miriStubs = []string{
	"block_sigpipe_on_this_thread",
	"current_thread_stack_size",
	"ensure_pipe_capacity",
	"install_sigaltstack",
	"runs_alone",
}

var miriCfg = regexp.MustCompile(`cfg!\(miri\)|\bnot\(miri\)`)

func miriStubbed(f rsFn) bool {
	return slices.Contains(miriStubs, f.name) && miriCfg.MatchString(f.body)
}

// miriIgnoreReasons lists the ignored tests that reach no needsOS call, each
// with why it cannot run under Miri. An entry that names no ignored test fails.
var miriIgnoreReasons = map[string]string{
	"worker_stack_is_explicitly_sized_not_inherited":                        "reads the worker's real stack size, which the current_thread_stack_size stub cannot give",
	"a_submit_replaces_a_worker_that_is_still_dying":                        "sleeps 1.7 s for a worker held 1.5 s in its drop; under Miri the worker is still there",
	"set_nonblocking_reports_both_failures_when_restore_fails":              "macOS only, so the Linux job neither builds nor checks it",
	"set_nonblocking_still_errs_when_injected_failures_leave_errno_at_zero": "macOS only, so the Linux job neither builds nor checks it",
}

// rsFnDecl matches a function declaration, with any visibility and qualifier a
// test module is likely to use.
var rsFnDecl = regexp.MustCompile(`^\s*(?:pub(?:\([a-z]+\))?\s+)?(?:(?:unsafe|async|const|extern\s+"C")\s+)*fn\s+(\w+)\s*[(<]`)

// rsFn is one Rust function: its name, whether it is a #[test] and carries
// #[cfg_attr(miri, ignore)] or #[ignore], and its body with comments and
// literals blanked.
type rsFn struct {
	name        string
	test        bool
	ignored     bool
	miriIgnored bool
	body        string
}

// rustCode returns src with comments (line, and nested block), string
// literals (plain, byte, raw) and char literals replaced by spaces, newlines
// kept, so line structure and brace balance describe code only.
func rustCode(src string) string {
	b := []byte(src)
	out := append([]byte(nil), b...)
	blank := func(from, to int) {
		if to > len(b) {
			to = len(b)
		}
		for k := from; k < to; k++ {
			if out[k] != '\n' {
				out[k] = ' '
			}
		}
	}
	isIdent := func(c byte) bool {
		return c == '_' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
	}
	i := 0
	for i < len(b) {
		switch {
		case b[i] == '/' && i+1 < len(b) && b[i+1] == '/':
			j := i
			for j < len(b) && b[j] != '\n' {
				j++
			}
			blank(i, j)
			i = j
		case b[i] == '/' && i+1 < len(b) && b[i+1] == '*':
			j, depth := i+2, 1
			for j < len(b) && depth > 0 {
				switch {
				case j+1 < len(b) && b[j] == '/' && b[j+1] == '*':
					depth++
					j += 2
				case j+1 < len(b) && b[j] == '*' && b[j+1] == '/':
					depth--
					j += 2
				default:
					j++
				}
			}
			blank(i, j)
			i = j
		case b[i] == 'r' && (i == 0 || !isIdent(b[i-1]) || (b[i-1] == 'b' && (i == 1 || !isIdent(b[i-2])))) && rawStringEnd(b, i) > 0:
			end := rawStringEnd(b, i)
			blank(i, end)
			i = end
		case b[i] == '"':
			j := i + 1
			for j < len(b) && b[j] != '"' {
				if b[j] == '\\' {
					j++
				}
				j++
			}
			blank(i, j+1)
			i = j + 1
		case b[i] == '\'':
			switch {
			case i+1 < len(b) && b[i+1] == '\\':
				j := i + 3 // past the escaped character, which may itself be a quote
				for j < len(b) && b[j] != '\'' {
					j++
				}
				blank(i, j+1)
				i = j + 1
			default:
				_, size := utf8.DecodeRune(b[min(i+1, len(b)):])
				if i+1+size < len(b) && b[i+1+size] == '\'' && b[i+1] != '\'' {
					blank(i, i+2+size) // a char literal
					i += 2 + size
				} else {
					i++ // a lifetime
				}
			}
		default:
			i++
		}
	}
	return string(out)
}

// rawStringEnd returns the offset just past the raw string literal that starts
// at b[i] ('r', then any number of #, then a quote), or 0 if none starts there.
func rawStringEnd(b []byte, i int) int {
	j := i + 1
	for j < len(b) && b[j] == '#' {
		j++
	}
	if j >= len(b) || b[j] != '"' {
		return 0
	}
	closer := "\"" + strings.Repeat("#", j-i-1)
	k := strings.Index(string(b[j+1:]), closer)
	if k < 0 {
		return len(b)
	}
	return j + 1 + k + len(closer)
}

var (
	// attrIgnored is a squashed cfg_attr(miri, ignore) or an unconditional
	// #[ignore], with `ignore` as a whole word.
	attrIgnored = regexp.MustCompile(`^#\[(?:cfg_attr\(miri,)?ignore(?:[^A-Za-z0-9_]|$)`)
	// attrMiriIgnored is specifically a squashed cfg_attr(miri, ignore...).
	attrMiriIgnored = regexp.MustCompile(`^#\[cfg_attr\(miri,ignore(?:[^A-Za-z0-9_]|$)`)
	spaces          = regexp.MustCompile(`\s+`)
)

// attrEnd returns the offset in s just past the attribute that starts at its
// beginning (`#[` ... balanced `]`), and whether it closes within s.
func attrEnd(s string) (end int, closed bool) {
	depth := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '[':
			depth++
		case ']':
			depth--
			if depth == 0 {
				return i + 1, true
			}
		}
	}
	return len(s), false
}

// parseRsFns returns every function declared in code (already passed through
// rustCode), nested ones included. The attributes are those directly above the
// declaration, one that spans lines included; the body runs to the brace that
// closes the first one. Anything after an attribute's closing bracket on its
// own line is dropped, so a one-line `#[test] fn x() {}` yields no function,
// and checkTestsParsed reports it.
func parseRsFns(code string) []rsFn {
	lines := strings.Split(code, "\n")
	var fns []rsFn
	var isTest, isIgnored, isMiriIgnored bool
	for i := 0; i < len(lines); i++ {
		t := strings.TrimSpace(lines[i])
		if strings.HasPrefix(t, "#[") || strings.HasPrefix(t, "#![") {
			attr := t
			for _, closed := attrEnd(attr); !closed && i+1 < len(lines); _, closed = attrEnd(attr) {
				i++
				attr += " " + strings.TrimSpace(lines[i])
			}
			end, _ := attrEnd(attr)
			attr = spaces.ReplaceAllString(attr[:end], "")
			if attr == "#[test]" {
				isTest = true
			}
			if attrIgnored.MatchString(attr) {
				isIgnored = true
			}
			if attrMiriIgnored.MatchString(attr) {
				isMiriIgnored = true
			}
			continue
		}
		if t == "" {
			continue // a blank line, or a comment blanked by rustCode, between attributes and the item
		}
		m := rsFnDecl.FindStringSubmatch(lines[i])
		test, ignored, miriIgnored := isTest, isIgnored, isMiriIgnored
		isTest, isIgnored, isMiriIgnored = false, false, false
		if m == nil {
			continue
		}
		f := rsFn{name: m[1], test: test, ignored: ignored, miriIgnored: miriIgnored}
		depth, started := 0, false
		var body strings.Builder
		for k := i; k < len(lines); k++ {
			body.WriteString(lines[k])
			body.WriteByte('\n')
			opens := strings.Count(lines[k], "{")
			depth += opens - strings.Count(lines[k], "}")
			if opens > 0 {
				started = true
			}
			if (started && depth <= 0) || (!started && strings.HasSuffix(strings.TrimSpace(lines[k]), ";")) {
				break
			}
		}
		f.body = body.String()
		fns = append(fns, f)
	}
	return fns
}

// crateTypeNames is every type, trait, module or impl target code names, plus
// the path words that stand for the crate's own.
var crateTypeName = regexp.MustCompile(`\b(?:struct|enum|trait|mod|type|union)\s+(\w+)|\bimpl(?:<[^>]*>)?\s+(?:[\w:<>]+\s+for\s+)?(\w+)`)

func crateNames(code string, into map[string]bool) {
	for _, m := range crateTypeName.FindAllStringSubmatch(code, -1) {
		for _, n := range m[1:] {
			if n != "" {
				into[n] = true
			}
		}
	}
	for _, n := range []string{"Self", "self", "super", "crate"} {
		into[n] = true
	}
}

// pathUse matches an identifier path followed by `(` (a call) or by `,` `)`
// `]` `;` (a function used as a value): qualifiers, the name, an optional
// turbofish, the follower.
var pathUse = regexp.MustCompile(`((?:[A-Za-z_]\w*(?:::<[^<>]*>)?::)*)([A-Za-z_]\w*)\s*(?:::<[^<>]*>)?\s*([(,)\];])`)

var turbofish = regexp.MustCompile(`::<[^<>]*>`)

// callsAny reports whether body calls, or takes as a value, any function in
// names (see the doc comment at the top of this file for what counts).
func callsAny(body string, names, types map[string]bool) bool {
	if len(names) == 0 {
		return false
	}
	for _, m := range pathUse.FindAllStringSubmatchIndex(body, -1) {
		name := body[m[4]:m[5]]
		if !names[name] {
			continue
		}
		if body[m[6]:m[7]] != "(" {
			// A value: only inside an argument list or array, never `let x = name;`.
			k := m[0] - 1
			for k >= 0 && (body[k] == ' ' || body[k] == '\n' || body[k] == '\t') {
				k--
			}
			if k < 0 || (body[k] != '(' && body[k] != ',' && body[k] != '[') {
				continue
			}
		}
		if quals := strings.TrimSuffix(turbofish.ReplaceAllString(body[m[2]:m[3]], ""), "::"); quals != "" {
			last := quals[strings.LastIndex(quals, "::")+1:]
			last = strings.TrimPrefix(last, ":")
			if !types[last] {
				continue
			}
		}
		return true
	}
	return false
}

// osFunctions is the set of non-test function names whose bodies reach the OS
// directly or through another such function, to a fixed point.
func osFunctions(fns []rsFn, types map[string]bool) map[string]bool {
	found := map[string]bool{}
	for changed := true; changed; {
		changed = false
		for _, f := range fns {
			if f.test || f.name == "drop" || found[f.name] || miriStubbed(f) {
				continue
			}
			if needsOS.MatchString(f.body) || callsAny(f.body, found, types) {
				found[f.name] = true
				changed = true
			}
		}
	}
	return found
}

// unignoredOSTests returns the names of the #[test] functions that reach the
// OS, directly or through a function in osFns, and lack an ignore under Miri.
func unignoredOSTests(fns []rsFn, osFns, types map[string]bool) []string {
	var bad []string
	for _, f := range fns {
		if f.test && !f.ignored && (needsOS.MatchString(f.body) || callsAny(f.body, osFns, types)) {
			bad = append(bad, f.name)
		}
	}
	return bad
}

// unnecessarilyIgnoredTests returns the names of the #[test] functions that
// carry #[cfg_attr(miri, ignore)] despite reaching no needsOS call directly or
// transitively through osFns, and that reasons does not name.
func unnecessarilyIgnoredTests(fns []rsFn, osFns, types map[string]bool, reasons map[string]string) []string {
	var bad []string
	for _, f := range fns {
		if f.test && f.miriIgnored && reasons[f.name] == "" && !needsOS.MatchString(f.body) && !callsAny(f.body, osFns, types) {
			bad = append(bad, f.name)
		}
	}
	return bad
}

// testAttrLines counts the lines of code that open with #[test].
func testAttrLines(code string) int {
	n := 0
	for line := range strings.SplitSeq(code, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "#[test]") {
			n++
		}
	}
	return n
}

// checkTestsParsed is the guard's own guard: every #[test] attribute line must
// have produced a test function. A parser that loses one (a declaration form
// or attribute layout it does not read) would leave that test unexamined and
// the scan green.
func checkTestsParsed(code string, fns []rsFn) (attrs, parsed int) {
	for _, f := range fns {
		if f.test {
			parsed++
		}
	}
	return testAttrLines(code), parsed
}

// libSources reads every .rs file under crates/gusset/src: the sources of the
// target `cargo miri test --lib` builds.
func libSources(t *testing.T) map[string]string {
	t.Helper()
	root := filepath.Join("..", "..", "crates", "gusset", "src")
	out := map[string]string{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || filepath.Ext(path) != ".rs" {
			return nil
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		out[path] = string(b)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestLibTestsThatNeedTheOSAreIgnoredUnderMiri(t *testing.T) {
	sources := libSources(t)
	// The crate has 23 source files; a path change that leaves a handful would
	// scan almost nothing and pass.
	if len(sources) < 15 {
		t.Fatalf("found %d crate source files; the path no longer matches the crate layout", len(sources))
	}
	var all []rsFn
	perFile := map[string][]rsFn{}
	types := map[string]bool{}
	attrs, tests := 0, 0
	for path, src := range sources {
		code := rustCode(src)
		fns := parseRsFns(code)
		perFile[path] = fns
		all = append(all, fns...)
		crateNames(code, types)
		a, p := checkTestsParsed(code, fns)
		attrs, tests = attrs+a, tests+p
	}
	if attrs == 0 || tests != attrs {
		t.Fatalf("%d #[test] attributes in %d files but %d test functions parsed; the parser no longer reads the crate's tests", attrs, len(sources), tests)
	}
	osFns := osFunctions(all, types)
	if !osFns["tiny_socketpair"] || !osFns["current_altstack"] {
		t.Fatalf("tiny_socketpair and current_altstack are not both recognised as OS functions (%d found); the call-through rule scans nothing", len(osFns))
	}
	for _, name := range miriStubs {
		if !slices.ContainsFunc(all, func(f rsFn) bool { return f.name == name && miriStubbed(f) }) {
			t.Errorf("miriStubs names %s, but no function of that name has a cfg(miri) stub", name)
		}
	}
	for name := range miriIgnoreReasons {
		if !slices.ContainsFunc(all, func(f rsFn) bool { return f.name == name && f.test && f.miriIgnored }) {
			t.Errorf("miriIgnoreReasons names %s, which is no test ignored under Miri; drop the entry", name)
		}
	}
	var paths []string
	for p := range perFile {
		paths = append(paths, p)
	}
	slices.Sort(paths)
	for _, path := range paths {
		for _, name := range unignoredOSTests(perFile[path], osFns, types) {
			t.Errorf("%s: test %s makes a call Miri does not model (directly or through a helper) but has no #[cfg_attr(miri, ignore)]; the Miri job fails on it", path, name)
		}
		for _, name := range unnecessarilyIgnoredTests(perFile[path], osFns, types, miriIgnoreReasons) {
			t.Errorf("%s: test %s carries #[cfg_attr(miri, ignore)] but reaches no call Miri refuses; remove the ignore, reduce iteration counts under cfg!(miri), or give the reason in miriIgnoreReasons", path, name)
		}
	}
}

// flagged runs the whole guard over one source text the way the test does.
func flagged(src string) (bad string, attrs, parsed int) {
	code := rustCode(src)
	fns := parseRsFns(code)
	types := map[string]bool{}
	crateNames(code, types)
	attrs, parsed = checkTestsParsed(code, fns)
	return strings.Join(unignoredOSTests(fns, osFunctions(fns, types), types), ","), attrs, parsed
}

// flaggedUnnecessary runs the reverse guard over one source text.
func flaggedUnnecessary(src string) (bad string, attrs, parsed int) {
	code := rustCode(src)
	fns := parseRsFns(code)
	types := map[string]bool{}
	crateNames(code, types)
	attrs, parsed = checkTestsParsed(code, fns)
	return strings.Join(unnecessarilyIgnoredTests(fns, osFunctions(fns, types), types, map[string]string{"ignored_for_a_listed_reason": "too slow"}), ","), attrs, parsed
}

func TestMiriIgnoreRuleOnFixtures(t *testing.T) {
	const fixture = `
#[test]
#[cfg_attr(miri, ignore)]
fn ignored_pipe_test() {
    let s = libc::socket(1, 1, 0);
}

#[test]
fn pure_test() {
    assert_eq!(1, 1);
    // libc::socket(1, 1, 0) in a comment is not a call
    let s = "libc::socket(1, 1, 0) in a string is not a call";
}

#[test]
fn planted_pipe_test() {
    let out = Command::new(exe).output();
}

#[test]
#[should_panic]
fn planted_after_another_attribute() {
    let s = libc::socket(1, 1, 0);
}

fn pipe() -> (i32, i32) {
    let mut fds = [0i32; 2];
    assert_eq!(unsafe { libc::setsockopt(fds[0], 1, 1, p, 4) }, 0);
    (fds[0], fds[1])
}

pub(super) fn open_via_pipe() -> i32 {
    let (r, w) = pipe();
    w
}

fn pure_helper() -> i32 {
    1
}

#[test]
fn planted_through_a_helper() {
    let (r, w) = pipe();
}

#[test]
fn planted_through_a_helper_of_a_helper() {
    let w = open_via_pipe();
}

#[test]
#[cfg_attr(miri, ignore)]
fn ignored_through_a_helper() {
    let (r, w) = pipe();
}

#[test]
fn pure_with_a_pure_helper_and_std_paths() {
    assert_eq!(pure_helper(), 1);
    let f = std::fs::File::open("x");
    let g = File::open("x");
}

#[test]
fn planted_append() {
    set_status(w, base | libc::O_APPEND);
}
`
	if got, a, p := flagged(fixture); got != "planted_pipe_test,planted_after_another_attribute,planted_through_a_helper,planted_through_a_helper_of_a_helper,planted_append" || a != p {
		t.Fatalf("flagged %q (attrs %d, parsed %d); want exactly the five planted tests", got, a, p)
	}

	// Each row is a test that reaches the OS through a form the guard once could
	// not see, or an ignore it once could not read. want is the flagged names.
	rows := []struct {
		name, src, want string
	}{
		{"a method on a rig", `
struct Rig { fd: i32 }
impl Rig {
    fn start() -> Rig { let s = libc::socket(1, 1, 0); Rig { fd: w } }
    fn fd(&self) -> i32 { self.fd }
}
#[test]
fn via_rig() { let rig = Rig::start(); }
#[test]
fn via_rig_method() { let n = rig.start(); }
`, "via_rig,via_rig_method"},
		{"a module path", `
mod m {
    pub fn make_rig() { libc::socket(1, 1, 0); }
}
#[test]
fn via_super() { super::m::make_rig(); }
#[test]
fn via_self_path() { self::m::make_rig(); }
#[test]
fn via_mod_path() { m::make_rig(); }
`, "via_super,via_self_path,via_mod_path"},
		{"a turbofish and a function value", `
fn helper<T>() { libc::socket(1, 1, 0); }
fn spawn_with(f: fn()) { f(); }
#[test]
fn via_turbofish() { helper::<u8>(); }
#[test]
fn via_value() { spawn_with(helper::<u8>); }
#[test]
fn via_map() { let v: Vec<()> = (0..2).map(helper_plain).collect(); }
fn helper_plain(_: i32) { libc::socket(1, 1, 0); }
#[test]
fn via_array() { let fs = [helper_plain, helper_plain]; }
#[test]
fn a_binding_named_like_it_is_not_a_value() { let x = helper_plain; }
`, "via_turbofish,via_value,via_map,via_array"},
		{"a brace in a string", `
fn helper() {
    let s = "}";
    libc::socket(1, 1, 0);
}
#[test]
fn closing_brace_in_a_string() { helper(); }
fn other() {
    let s = "{";
}
#[test]
fn pure_after_an_open_brace_string() { let x = 1; }
#[test]
fn braces_in_chars() { let a = '{'; let b = '}'; libc::socket(1, 1, 0); }
#[test]
fn braces_in_a_raw_string() { let a = r#"{ } " "#; libc::socket(1, 1, 0); }
#[test]
fn braces_in_a_comment() { /* { { */ let a = 1; // }
}
`, "closing_brace_in_a_string,braces_in_chars,braces_in_a_raw_string"},
		{"a lifetime is not a char", `
fn first<'a>(x: &'a str) -> &'a str { x }
#[test]
fn with_lifetimes() { let s = first("a"); libc::socket(1, 1, 0); }
`, "with_lifetimes"},
		{"a multi-line ignore", `
#[test]
#[cfg_attr(
    miri,
    ignore
)]
fn ignored_across_lines() { libc::socket(1, 1, 0); }
#[test]
#[cfg_attr(miri, ignore = "needs fcntl")]
fn ignored_with_a_reason() { libc::socket(1, 1, 0); }
#[test]
#[ignore]
fn ignored_always() { libc::socket(1, 1, 0); }
`, ""},
		{"ignored is not ignore", `
#[test]
#[cfg_attr(miri, ignored)]
fn not_ignored() { libc::socket(1, 1, 0); }
#[test]
#[cfg_attr(miri, ignore_this)]
fn not_ignored_either() { libc::socket(1, 1, 0); }
#[test]
#[cfg_attr(not(miri), ignore)]
fn ignored_off_miri_only() { libc::socket(1, 1, 0); }
`, "not_ignored,not_ignored_either,ignored_off_miri_only"},
		{"a multi-line cfg before the test", `
#[test]
#[cfg(any(
    target_os = "macos",
    target_os = "linux"
))]
fn cfg_across_lines() { libc::socket(1, 1, 0); }
#[test]
#[cfg(any(
    target_os = "macos"
))]
#[cfg_attr(miri, ignore)]
fn cfg_across_lines_ignored() { libc::socket(1, 1, 0); }
`, "cfg_across_lines"},
		{"std paths are not crate functions", `
fn open() { libc::socket(1, 1, 0); }
#[test]
fn std_open() { let f = std::fs::File::open("x"); let g = File::open("y"); }
#[test]
fn crate_open() { open(); }
#[test]
fn crate_open_by_path() { super::open(); }
`, "crate_open,crate_open_by_path"},
		{"what Miri runs is not flagged", `
#[test]
fn a_pipe() { let rc = unsafe { libc::pipe(p) }; set_nonblocking(3); }
#[test]
fn a_handle() { let h = Handle::open(1, w); }
#[test]
fn a_socketpair() { let rc = unsafe { libc::socketpair(libc::AF_UNIX, libc::SOCK_STREAM, 0, p) }; }
#[test]
fn nonblock_only() { set_status(w, base | libc::O_NONBLOCK); let f = libc::O_APPEND; }
`, ""},
		{"each call Miri refuses", `
#[test]
fn via_setsockopt() { unsafe { libc::setsockopt(s, 1, 1, p, 4) }; }
#[test]
fn via_sigaltstack() { unsafe { libc::sigaltstack(p, q) }; }
#[test]
fn via_sigmask() { unsafe { libc::pthread_sigmask(1, p, q) }; }
#[test]
fn via_getattr() { unsafe { libc::pthread_getattr_np(t, p) }; }
#[test]
fn via_pipe_size() { unsafe { libc::fcntl(fd, libc::F_GETPIPE_SZ) }; }
#[test]
fn via_spawn() { let o = std::process::Command::new(exe).output(); }
`, "via_setsockopt,via_sigaltstack,via_sigmask,via_getattr,via_pipe_size,via_spawn"},
		{"a stubbed sys function", `
pub fn install_sigaltstack() -> i32 {
    if cfg!(miri) {
        return 0;
    }
    unsafe { libc::sigaltstack(p, q) }
}
#[test]
fn through_the_stub() { install_sigaltstack(); }
`, ""},
		{"a sys function that lost its stub", `
pub fn install_sigaltstack() -> i32 {
    unsafe { libc::sigaltstack(p, q) }
}
fn worker() { install_sigaltstack(); }
#[test]
fn through_the_lost_stub() { worker(); }
`, "through_the_lost_stub"},
		{"cfg(miri) outside the stub list", `
fn helper() { let n = if cfg!(miri) { 1 } else { 2 }; unsafe { libc::sigaltstack(p, q) }; }
#[test]
fn through_a_helper_that_only_scales() { helper(); }
`, "through_a_helper_that_only_scales"},
	}
	for _, r := range rows {
		got, a, p := flagged(r.src)
		if got != r.want || a != p {
			t.Errorf("%s: flagged %q (attrs %d, parsed %d); want %q", r.name, got, a, p, r.want)
		}
	}

	// A one-line `#[test] fn` is not read; the count must say so.
	if _, a, p := flagged("#[test] fn one_liner() { libc::socket(1, 1, 0); }\n"); a == p {
		t.Errorf("a one-line #[test] fn was parsed (attrs %d, parsed %d); the parse check cannot see a test the parser lost", a, p)
	}

	// Reverse check: a pure-Rust test carrying #[cfg_attr(miri, ignore)] must be flagged,
	// while an OS-dependent ignored test and an unignored pure-Rust test must pass.
	reverseRows := []struct {
		name, src, want string
	}{
		{"planted pure-Rust ignored tests", `
#[test]
#[cfg_attr(miri, ignore)]
fn planted_pure_ignored() {
    assert_eq!(1 + 1, 2);
}
#[test]
#[cfg_attr(miri, ignore = "slow")]
fn planted_pure_ignored_with_reason() {
    let x = std::sync::atomic::AtomicUsize::new(0);
    assert_eq!(x.load(std::sync::atomic::Ordering::SeqCst), 0);
}
#[test]
#[cfg_attr(
    miri,
    ignore
)]
fn planted_pure_multiline_ignored() {
    assert!(true);
}
#[test]
fn unignored_pure_test() {
    assert_eq!(2 + 2, 4);
}
#[test]
#[cfg_attr(miri, ignore)]
fn os_ignored_test() {
    let s = libc::socket(1, 1, 0);
}
fn pipe_helper() { libc::socket(1, 1, 0); }
#[test]
#[cfg_attr(miri, ignore)]
fn os_ignored_through_helper() {
    pipe_helper();
}
`, "planted_pure_ignored,planted_pure_ignored_with_reason,planted_pure_multiline_ignored"},
		{"a pipe or a Handle does not excuse ignore, a listed reason does", `
#[test]
#[cfg_attr(miri, ignore)]
fn planted_handle_ignored() { let h = Handle::open(1, w); }
#[test]
#[cfg_attr(miri, ignore = "too slow")]
fn ignored_for_a_listed_reason() { let h = Handle::open(1, w); }
`, "planted_handle_ignored"},
		{"pure helper does not excuse ignore", `
fn pure_helper() -> usize { 42 }
#[test]
#[cfg_attr(miri, ignore)]
fn planted_pure_via_helper() {
    assert_eq!(pure_helper(), 42);
}
`, "planted_pure_via_helper"},
		{"commented OS call does not excuse ignore", `
#[test]
#[cfg_attr(miri, ignore)]
fn planted_commented_os() {
    // libc::socket(1, 1, 0)
    let _ = "Command::new(1)";
}
`, "planted_commented_os"},
	}
	for _, r := range reverseRows {
		got, a, p := flaggedUnnecessary(r.src)
		if got != r.want || a != p {
			t.Errorf("%s: flaggedUnnecessary %q (attrs %d, parsed %d); want %q", r.name, got, a, p, r.want)
		}
	}
}
