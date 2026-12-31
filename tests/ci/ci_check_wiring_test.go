package ci_test

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// Rules for CI checks that can report success without having run. Each is a
// pure function over lines or names, so the same code judges the real tree and
// a planted violation; TestPlantedCheckWiringViolationsAreCaught proves each
// one can fail.

// --- a pipe into tee must run under pipefail ---------------------------------

type runBlock struct {
	n         int      // 1-based line of the `run:` key
	body      []string // the script's lines
	shell     string   // the step's `shell:` value, if any
	multiline bool     // true when `run:` uses a YAML block scalar (`|` or `>`)
}

var (
	runKey   = regexp.MustCompile(`^(\s*)(- )?run:\s*(.*)$`)
	shellKey = regexp.MustCompile(`^\s*shell:\s*(.*)$`)
	// `cmd | tee`, `cmd |& tee`, `| sudo tee`, `| command tee`, `| /usr/bin/tee`;
	// `||` is not a pipe.
	teePipe  = regexp.MustCompile(`(?:^|[^|])\|&?\s*(?:(?:sudo|command|exec|time)\s+)*(?:\S*/)?tee\b`)
	shellOpt = regexp.MustCompile(`-[A-Za-z]*o\s+pipefail\b`)
)

// runBlocks extracts every `run:` step body together with its step's `shell:`.
func runBlocks(lines []string) []runBlock {
	var out []runBlock
	for i, l := range lines {
		m := runKey.FindStringSubmatch(l)
		if m == nil || isComment(l) {
			continue
		}
		keyCol := len(m[1])
		if m[2] != "" {
			keyCol += 2
		}
		b := runBlock{n: i + 1}
		if rest := strings.TrimSpace(m[3]); strings.HasPrefix(rest, "|") || strings.HasPrefix(rest, ">") {
			b.multiline = true
			for j := i + 1; j < len(lines); j++ {
				if strings.TrimSpace(lines[j]) != "" && indentOf(lines[j]) <= keyCol {
					break
				}
				b.body = append(b.body, lines[j])
			}
		} else {
			b.body = []string{rest}
		}
		b.shell = stepShell(lines, i, keyCol)
		out = append(out, b)
	}
	return out
}

// stepShell finds the `shell:` sibling of the run key at line i: a line at the
// same indentation, inside the same step (the step ends at the next `- ` at
// the step's own indentation, or at a shallower line).
func stepShell(lines []string, i, keyCol int) string {
	dash := keyCol - 2
	lo := i
	if !strings.HasPrefix(strings.TrimSpace(lines[i]), "- ") {
		for lo = i - 1; lo >= 0; lo-- {
			if strings.TrimSpace(lines[lo]) != "" && indentOf(lines[lo]) <= dash {
				break
			}
		}
	}
	if lo < 0 {
		lo = 0 // a run key with no step header above it (a one-step fragment)
	}
	for j := lo; j < len(lines); j++ {
		if j > lo && j != i && strings.TrimSpace(lines[j]) != "" && indentOf(lines[j]) <= dash {
			break
		}
		if j == i {
			continue
		}
		if indentOf(lines[j]) == keyCol || (j == lo && strings.HasPrefix(strings.TrimSpace(lines[j]), "- shell:")) {
			if m := shellKey.FindStringSubmatch(strings.Replace(lines[j], "- shell:", "  shell:", 1)); m != nil {
				return strings.TrimSpace(m[1])
			}
		}
	}
	return ""
}

// pipefailAfter applies one `set ...` command to the armed state: `-o pipefail`
// (also `-eo pipefail`, `-euo pipefail`, after any other options such as
// `set -o errexit -o pipefail` or `set +e -o pipefail`) arms it, `+o pipefail`
// (also `+eo pipefail`) disarms it. Anything else leaves it alone.
func pipefailAfter(seg string, armed bool) bool {
	f := strings.Fields(seg)
	if len(f) == 0 || f[0] != "set" {
		return armed
	}
	for i := 1; i+1 < len(f); i++ {
		if f[i] == "--" {
			break // what follows is positional parameters, not options
		}
		if f[i+1] != "pipefail" || len(f[i]) < 2 || !strings.HasSuffix(f[i], "o") {
			continue
		}
		switch f[i][0] {
		case '-':
			armed = true
		case '+':
			armed = false
		}
	}
	return armed
}

// teeWithoutPipefailViolations reports a `cmd | tee f` whose step neither sets
// pipefail before it nor runs under `shell: bash -o pipefail {0}`. Without it
// the pipeline's status is tee's, so a failing command is green; the unset
// `shell:` default is `bash -e {0}`, which has no pipefail. Commands are read
// by logicalLines (continuations, comments), quoted strings are blanked
// (printf '| tee' is not a pipe), and a `set` and a tee on one line are judged
// in order, each in its own segment.
//
// Limits of a line scanner, accepted: `xargs tee` and `find -exec tee` (tee is
// run by another program, not piped to); `bash -c '... | tee'` (the pipeline is
// inside a string); a heredoc body is read as commands, so a `| tee` inside one
// is flagged; a `set -o pipefail` on its own line inside a function or an `if`
// arms the whole script, so it errs toward accepting, while `f() { set -o
// pipefail; }` on one line, and `( set -o pipefail; go test | tee out )` in a
// subshell paren, err toward flagging; and a string spanning physical lines is
// read line by line. TestTeeRuleKnownOverFlagging pins the over-flagging cases.
func teeWithoutPipefailViolations(name string, lines []string) []string {
	var out []string
	for _, b := range runBlocks(lines) {
		// A `shell: bash -o pipefail {0}` step starts armed, but a later
		// `set +o pipefail` in its script disarms it as much as in any other.
		armed := shellOpt.MatchString(b.shell)
		for _, ll := range logicalLines(b.body) {
			for _, seg := range pipelineSegments(blankQuotes(ll.text)) {
				armed = pipefailAfter(strings.TrimSpace(seg), armed)
				if teePipe.MatchString(seg) && !armed {
					out = append(out, name+":"+strconv.Itoa(b.n)+": a pipe into tee with no `set -o pipefail` before it and no `shell: bash -o pipefail {0}`: "+strings.TrimSpace(ll.text))
				}
			}
		}
	}
	return out
}

func TestEveryTeePipeRunsUnderPipefail(t *testing.T) {
	teeLines := 0
	for name, lines := range workflows(t) {
		for _, b := range runBlocks(lines) {
			for _, ll := range logicalLines(b.body) {
				if teePipe.MatchString(blankQuotes(ll.text)) {
					teeLines++
				}
			}
		}
		for _, v := range teeWithoutPipefailViolations(name, lines) {
			t.Error(v)
		}
	}
	if teeLines == 0 {
		t.Error("no `| tee` in any workflow: the rule matched nothing, so it proves nothing; the extractor is broken or the rule is obsolete")
	}
}

// --- every multi-line run: block arms set -euo pipefail ----------------------
//
// From #181. Without -e a failing command mid-block is followed by the next
// one and the step's status is the last command's; without -u a misspelt
// variable expands to nothing; without pipefail `cmd | tee` reports tee.

type strictShellState struct {
	e        bool
	u        bool
	pipefail bool
}

func (s strictShellState) armed() bool { return s.e && s.u && s.pipefail }

// applyShellOptionFlags updates strictShellState from a shell flag list (either
// from a `shell:` line or a `set ...` command).
func applyShellOptionFlags(words []string, st strictShellState) strictShellState {
	for i := 0; i < len(words); i++ {
		w := words[i]
		if w == "--" {
			break
		}
		if len(w) < 2 || (w[0] != '-' && w[0] != '+') {
			continue
		}
		enable := w[0] == '-'
		flags := w[1:]
		for j := 0; j < len(flags); j++ {
			switch flags[j] {
			case 'e':
				st.e = enable
			case 'u':
				st.u = enable
			case 'o':
				if i+1 < len(words) {
					i++
					switch words[i] {
					case "errexit":
						st.e = enable
					case "nounset":
						st.u = enable
					case "pipefail":
						st.pipefail = enable
					}
				}
			}
		}
	}
	return st
}

// multilineRunWithoutStrictShellViolations reports any multi-line `run:` block
// (`run: |` or `run: >`) that neither uses a strict `shell:` (`-e`, `-u`, and
// `-o pipefail`) nor arms `set -euo pipefail` before executing any other
// command.
func multilineRunWithoutStrictShellViolations(name string, lines []string) []string {
	var out []string
	for _, b := range runBlocks(lines) {
		if !b.multiline {
			continue
		}
		st := strictShellState{}
		if b.shell != "" {
			st = applyShellOptionFlags(strings.Fields(b.shell), st)
		}
		// Inspect leading `set` commands before the first non-`set` command.
		for _, ll := range logicalLines(b.body) {
			if st.armed() {
				break
			}
			stopped := false
			for _, seg := range pipelineSegments(blankQuotes(ll.text)) {
				f := strings.Fields(seg)
				if len(f) == 0 {
					continue
				}
				if f[0] == "set" {
					st = applyShellOptionFlags(f[1:], st)
					if st.armed() {
						break
					}
					continue
				}
				stopped = true
				break
			}
			if stopped {
				break
			}
		}
		if !st.armed() {
			out = append(out, name+":"+strconv.Itoa(b.n)+": multi-line `run:` block does not arm `set -euo pipefail` (or `shell: bash -euo pipefail {0}`) before running commands")
		}
	}
	return out
}

func TestEveryMultilineRunBlockArmsStrictShell(t *testing.T) {
	blocks := 0
	for name, lines := range workflows(t) {
		for _, b := range runBlocks(lines) {
			if b.multiline {
				blocks++
			}
		}
		for _, v := range multilineRunWithoutStrictShellViolations(name, lines) {
			t.Error(v)
		}
	}
	if blocks == 0 {
		t.Error("no multi-line `run:` block in any workflow: the rule matched nothing, so it proves nothing")
	}
}

// --- every Go fuzz target is in a Makefile list ------------------------------

// fuzzLists maps each Makefile variable to the package directory its recipe
// fuzzes. The recipe names the package; this table is the other half of that
// pairing and a mismatch fails below.
var fuzzLists = map[string]string{
	"FUZZ_TARGETS":      "tests/pitfalls",
	"FUZZ_TARGETS_ROOT": ".",
}

var fuzzFunc = regexp.MustCompile(`(?m)^func (Fuzz\w*)\(\w+ \*testing\.F\)`)

// makefileVars reads `NAME ?= a b c` assignments, joining backslash
// continuations.
func makefileVars(lines []string) map[string][]string {
	vars := map[string][]string{}
	assign := regexp.MustCompile(`^([A-Z_]+)\s*[?:]?=\s*(.*)$`)
	for i := 0; i < len(lines); i++ {
		m := assign.FindStringSubmatch(lines[i])
		if m == nil {
			continue
		}
		text := m[2]
		for strings.HasSuffix(text, `\`) && i+1 < len(lines) {
			i++
			text = strings.TrimSuffix(text, `\`) + " " + strings.TrimSpace(lines[i])
		}
		vars[m[1]] = strings.Fields(text)
	}
	return vars
}

// fuzzSetViolations compares the Fuzz functions found per package directory
// with the Makefile lists. `go test -fuzz '^Name$'` exits 0 when nothing
// matches, so a renamed or unlisted target would go unfuzzed and stay green;
// set equality is the only thing that notices.
func fuzzSetViolations(found map[string][]string, vars map[string][]string) []string {
	var out []string
	listed := map[string][]string{}
	for v, dir := range fuzzLists {
		names, ok := vars[v]
		if !ok {
			out = append(out, "Makefile defines no "+v+" (the fuzz list for "+dir+")")
		}
		listed[dir] = names
	}
	dirs := map[string]bool{}
	for d := range found {
		dirs[d] = true
	}
	for d := range listed {
		dirs[d] = true
	}
	var sorted []string
	for d := range dirs {
		sorted = append(sorted, d)
	}
	slices.Sort(sorted)
	for _, d := range sorted {
		if _, ok := listed[d]; !ok {
			out = append(out, d+" has Fuzz targets "+strings.Join(found[d], ", ")+" and no Makefile list fuzzes that directory")
			continue
		}
		have, want := map[string]int{}, map[string]int{}
		for _, n := range found[d] {
			have[n]++
		}
		for _, n := range listed[d] {
			want[n]++
			if want[n] == 2 {
				out = append(out, d+": "+n+" is listed twice in the Makefile")
			}
		}
		for n := range have {
			if want[n] == 0 {
				out = append(out, d+": func "+n+" is in no Makefile fuzz list, so `make fuzz` never runs it")
			}
		}
		for n := range want {
			if have[n] == 0 {
				out = append(out, d+": the Makefile lists "+n+", which no *_test.go in that directory defines; its -fuzz pattern matches nothing and exits 0")
			}
		}
	}
	slices.Sort(out)
	return out
}

func goFuzzTargets(t *testing.T) map[string][]string {
	t.Helper()
	root := "../.."
	found := map[string][]string{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "target", "node_modules", "fuzz":
				if p != root {
					return filepath.SkipDir
				}
			}
			return nil
		}
		if !strings.HasSuffix(p, "_test.go") {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		dir, err := filepath.Rel(root, filepath.Dir(p))
		if err != nil {
			return err
		}
		for _, m := range fuzzFunc.FindAllStringSubmatch(string(b), -1) {
			found[filepath.ToSlash(dir)] = append(found[filepath.ToSlash(dir)], m[1])
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return found
}

func TestMakefileFuzzListsEqualTheGoFuzzTargets(t *testing.T) {
	found := goFuzzTargets(t)
	total := 0
	for _, names := range found {
		total += len(names)
	}
	if total == 0 {
		t.Fatal("found no `func Fuzz*` in any *_test.go: the scan matched nothing, so set equality proves nothing")
	}
	mk := readLines(t, "../../Makefile")
	for _, v := range fuzzSetViolations(found, makefileVars(mk)) {
		t.Error(v)
	}
	// The pairing in fuzzLists must be the one the recipe runs.
	recipe := strings.Join(mk, "\n")
	for _, want := range []string{
		`$(FUZZ_TARGETS); do`,
		`-fuzztime $(FUZZTIME) ./tests/pitfalls/ || exit 1`,
		`$(FUZZ_TARGETS_ROOT); do`,
		`-fuzzminimizetime 10x . || exit 1`,
	} {
		if !strings.Contains(recipe, want) {
			t.Errorf("Makefile fuzz recipe no longer contains %q; fuzzLists pairs each list with a directory by that recipe", want)
		}
	}
}

// --- every Rust test binary is in the ASan job or excluded with a reason -----

// asanExcluded lists the `-p gusset` test binaries the nightly AddressSanitizer
// job does not run, each with the concrete reason. An entry here that the job
// runs, or that names no binary, fails below, so the list cannot rot.
var asanExcluded = map[string]string{
	"exports_match":         "reads exports.txt and the archive's symbol table; executes no gusset code under test",
	"header_match":          "parses gusset.h and the Rust sources as text; executes no gusset code under test",
	"constants_match":       "compares #define and const lines as text; executes no gusset code under test",
	"header_field_types":    "compares field types in gusset.h and the Rust sources as text; executes no gusset code under test",
	"resource_hygiene":      "it counts glibc malloc arenas and /proc/self/maps lines, and pins one arena with mallopt(M_ARENA_MAX, 1); under ASan the allocator is ASan's, so mallopt returns 0 and the maps count would measure ASan's own mappings and quarantine; it runs un-sanitized on the Linux matrix rows (Rust 1.97 floor, Allocator API on ubuntu-latest, Unit & Pitfalls on ubuntu-24.04-arm), and hygiene_baseline and handle_fd_reuse are the procfs checks the ASan job keeps",
	"ffi_exports_bound":     "its own header says it commits up to 1 GiB per gusset_buf_alloc call; under ASan's shadow and quarantine that exceeds the runner, and the nightly cargo-fuzz job (ffi_exports, -rss_limit_mb=2048) is its sanitizer coverage",
	"tsan_negative_control": "it plants a data race for ThreadSanitizer to report; without GUSSET_TSAN_EXPECT_RACE it returns at once, and the ASan job has its own planted fault, TestR4_CrossFreeIsDetectedUnderASan",
	"rust_hammer_tsan":      "pure-Rust chaos hammer and TSan canary executed by the dedicated nightly hammer-tsan job under LLVM libtsan on x86-64 and ARM64",
}

// tsanExcluded lists the `-p gusset` test binaries the nightly ThreadSanitizer
// job does not run, each with the concrete reason.
var tsanExcluded = map[string]string{
	"exports_match":      "reads exports.txt and the archive's symbol table; executes no gusset code under test",
	"header_match":       "parses gusset.h and the Rust sources as text; executes no gusset code under test",
	"constants_match":    "compares #define and const lines as text; executes no gusset code under test",
	"header_field_types": "compares field types in gusset.h and the Rust sources as text; executes no gusset code under test",
	"resource_hygiene":   "it counts glibc malloc arenas and /proc/self/maps lines, and pins one arena with mallopt(M_ARENA_MAX, 1); under TSan the allocator is TSan's and shadow memory adds mappings, so mallopt returns 0 and the maps count would measure TSan's own mappings; it runs un-sanitized on the Linux matrix rows, and hygiene_baseline and handle_fd_reuse are the procfs checks the TSan job keeps",
	"ffi_exports_bound":  "its own header says it commits up to 1 GiB per gusset_buf_alloc call; under TSan's 4x shadow memory that exceeds the runner, and the nightly cargo-fuzz job (ffi_exports, -rss_limit_mb=2048) is its sanitizer coverage",
	"rust_hammer_tsan":   "pure-Rust chaos hammer and TSan canary executed by the dedicated nightly hammer-tsan job under LLVM libtsan on x86-64 and ARM64",
}

// rustTestBinaries lists the integration-test binaries of crates/gusset: every
// [[test]] in its Cargo.toml plus each tests/*.rs and tests/*/main.rs cargo
// discovers on its own.
func rustTestBinaries(t *testing.T) []string {
	t.Helper()
	set := map[string]bool{}
	name := regexp.MustCompile(`^name\s*=\s*"([^"]+)"`)
	inTest := false
	for _, l := range readLines(t, "../../crates/gusset/Cargo.toml") {
		s := strings.TrimSpace(l)
		if strings.HasPrefix(s, "[") {
			inTest = s == "[[test]]"
			continue
		}
		if m := name.FindStringSubmatch(s); m != nil && inTest {
			set[m[1]] = true
		}
	}
	entries, err := os.ReadDir("../../crates/gusset/tests")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		switch {
		case !e.IsDir() && strings.HasSuffix(e.Name(), ".rs"):
			set[strings.TrimSuffix(e.Name(), ".rs")] = true
		case e.IsDir():
			if _, err := os.Stat(filepath.Join("../../crates/gusset/tests", e.Name(), "main.rs")); err == nil {
				set[e.Name()] = true
			}
		}
	}
	var out []string
	for n := range set {
		out = append(out, n)
	}
	slices.Sort(out)
	return out
}

var testFlag = regexp.MustCompile(`--test\s+([A-Za-z0-9_]+)`)

// jobRunBinaries is every `--test X` the named job passes to cargo test.
func jobRunBinaries(lines []string, jobHeader string) map[string]bool {
	run := map[string]bool{}
	for _, job := range splitJobs(lines) {
		if strings.TrimSpace(strings.SplitN(job, "\n", 2)[0]) != jobHeader {
			continue
		}
		for _, b := range runBlocks(strings.Split(job, "\n")) {
			for _, ll := range logicalLines(b.body) {
				if !strings.Contains(ll.text, "cargo test") {
					continue
				}
				for _, m := range testFlag.FindAllStringSubmatch(ll.text, -1) {
					run[m[1]] = true
				}
			}
		}
	}
	return run
}

// asanRunBinaries is every `--test X` the sanitizer job passes to cargo test.
func asanRunBinaries(lines []string) map[string]bool {
	return jobRunBinaries(lines, "sanitizer:")
}

// tsanRunBinaries is every `--test X` the tsan job passes to cargo test.
func tsanRunBinaries(lines []string) map[string]bool {
	return jobRunBinaries(lines, "tsan:")
}

func sanitizerCoverageViolations(jobLabel, excludedName string, binaries []string, run map[string]bool, excluded map[string]string) []string {
	var out []string
	known := map[string]bool{}
	for _, b := range binaries {
		known[b] = true
		reason, isExcluded := excluded[b]
		switch {
		case run[b] && isExcluded:
			out = append(out, b+" is run by the "+jobLabel+" job and also excluded; drop the exclusion")
		case !run[b] && !isExcluded:
			out = append(out, b+" is a test binary the nightly "+jobLabel+" job neither runs nor excludes with a reason")
		case isExcluded && strings.TrimSpace(reason) == "":
			out = append(out, b+" is excluded with an empty reason")
		}
	}
	for b := range run {
		if !known[b] {
			out = append(out, "the "+jobLabel+" job runs --test "+b+", which is no test binary of crates/gusset")
		}
	}
	for b := range excluded {
		if !known[b] {
			out = append(out, excludedName+" names "+b+", which is no test binary of crates/gusset")
		}
	}
	slices.Sort(out)
	return out
}

func asanCoverageViolations(binaries []string, run map[string]bool, excluded map[string]string) []string {
	return sanitizerCoverageViolations("ASan", "asanExcluded", binaries, run, excluded)
}

func TestNightlyASanRunsEveryRustTestBinaryOrNamesWhyNot(t *testing.T) {
	binaries := rustTestBinaries(t)
	run := asanRunBinaries(workflows(t)["nightly.yml"])
	if len(binaries) == 0 || len(run) == 0 {
		t.Fatalf("found %d test binaries and %d in the ASan job: the scan matched nothing, so coverage is unproven", len(binaries), len(run))
	}
	for _, v := range asanCoverageViolations(binaries, run, asanExcluded) {
		t.Error(v)
	}
}

func TestNightlyTSanRunsEveryRustTestBinaryOrNamesWhyNot(t *testing.T) {
	binaries := rustTestBinaries(t)
	run := tsanRunBinaries(workflows(t)["nightly.yml"])
	if len(binaries) == 0 || len(run) == 0 {
		t.Fatalf("found %d test binaries and %d in the TSan job: the scan matched nothing, so coverage is unproven", len(binaries), len(run))
	}
	for _, v := range sanitizerCoverageViolations("TSan", "tsanExcluded", binaries, run, tsanExcluded) {
		t.Error(v)
	}
}

// --- nightly ASan runs --lib on both x86-64 and ARM64 ------------------------

func findJob(lines []string, jobHeader string) string {
	for _, job := range splitJobs(lines) {
		if strings.TrimSpace(strings.SplitN(job, "\n", 2)[0]) == jobHeader {
			return job
		}
	}
	return ""
}

// nightlyASanMatrixAndLibViolations enforces that the nightly `sanitizer` job
// runs on both ubuntu-latest (x86_64-unknown-linux-gnu) and ubuntu-24.04-arm
// (aarch64-unknown-linux-gnu) using ${{ matrix.target }} rather than hardcoded
// x86-64 targets, and runs `cargo test` with `--lib`.
func nightlyASanMatrixAndLibViolations(lines []string) []string {
	job := findJob(lines, "sanitizer:")
	if job == "" {
		return []string{"nightly.yml has no sanitizer: job"}
	}
	var out []string
	for _, want := range []struct {
		needle string
		msg    string
	}{
		{"ubuntu-latest", "sanitizer job does not include ubuntu-latest in its matrix"},
		{"x86_64-unknown-linux-gnu", "sanitizer job does not include x86_64-unknown-linux-gnu in its matrix"},
		{"ubuntu-24.04-arm", "sanitizer job does not include ubuntu-24.04-arm in its matrix"},
		{"aarch64-unknown-linux-gnu", "sanitizer job does not include aarch64-unknown-linux-gnu in its matrix"},
		{"runs-on: ${{ matrix.os }}", "sanitizer job does not set runs-on: ${{ matrix.os }}"},
	} {
		if !strings.Contains(job, want.needle) {
			out = append(out, want.msg)
		}
	}
	hasLib := false
	for _, b := range runBlocks(strings.Split(job, "\n")) {
		for _, ll := range logicalLines(b.body) {
			if strings.Contains(ll.text, "x86_64-unknown-linux-gnu") {
				out = append(out, "sanitizer job run step hardcodes x86_64-unknown-linux-gnu instead of ${{ matrix.target }}: "+strings.TrimSpace(ll.text))
			}
			if strings.Contains(ll.text, "cargo test") && strings.Contains(ll.text, "--lib") && strings.Contains(ll.text, "${{ matrix.target }}") {
				hasLib = true
			}
		}
	}
	if !hasLib {
		out = append(out, "sanitizer job does not run `cargo test ... --target ${{ matrix.target }} --lib`")
	}
	return out
}

func TestNightlyASanRunsLibOnX86AndArm64(t *testing.T) {
	for _, v := range nightlyASanMatrixAndLibViolations(workflows(t)["nightly.yml"]) {
		t.Error(v)
	}
}

// --- matrix race and GOGC=1 cover both shutdown packages ---------------------

// matrixRaceShutdownViolations enforces that the `race` job in matrix.yml
// includes ./tests/shutdown and ./tests/shutdown_incomplete in both the
// `-race` step and the `GOGC=1` step.
func matrixRaceShutdownViolations(lines []string) []string {
	job := findJob(lines, "race:")
	if job == "" {
		return []string{"matrix.yml has no race: job"}
	}
	var out []string
	foundRace := false
	foundGOGC := false
	for _, b := range runBlocks(strings.Split(job, "\n")) {
		for _, ll := range logicalLines(b.body) {
			text := ll.text
			if strings.Contains(text, "go test") && strings.Contains(text, "-race") {
				foundRace = true
				for _, pkg := range []string{"./tests/shutdown", "./tests/shutdown_incomplete"} {
					if !slices.Contains(strings.Fields(text), pkg) {
						out = append(out, "race job -race command omits "+pkg)
					}
				}
			}
			if strings.Contains(text, "GOGC=1") && strings.Contains(text, "go test") {
				foundGOGC = true
				for _, pkg := range []string{"./tests/shutdown", "./tests/shutdown_incomplete"} {
					if !slices.Contains(strings.Fields(text), pkg) {
						out = append(out, "race job GOGC=1 command omits "+pkg)
					}
				}
			}
		}
	}
	if !foundRace {
		out = append(out, "race job has no `go test -race` command")
	}
	if !foundGOGC {
		out = append(out, "race job has no `GOGC=1 go test` command")
	}
	return out
}

func TestMatrixRaceAndGOGCCoverShutdownPackages(t *testing.T) {
	for _, v := range matrixRaceShutdownViolations(workflows(t)["matrix.yml"]) {
		t.Error(v)
	}
}

// --- nightly hammer-tsan uses genuine LLVM libtsan with a planted canary -----

// nightlyHammerTSanViolations enforces that `hammer-tsan` in nightly.yml runs
// on both ubuntu-latest and ubuntu-24.04-arm with `-Zsanitizer=thread`, runs a
// planted data-race canary before the chaos stress loop, and has no references
// to `tsan_go_shim`, `libtsan_go_shim`, or `objcopy --redefine-sym`.
func nightlyHammerTSanViolations(lines []string) []string {
	job := findJob(lines, "hammer-tsan:")
	if job == "" {
		return []string{"nightly.yml has no hammer-tsan: job"}
	}
	var out []string
	for _, forbidden := range []string{"tsan_go_shim", "libtsan_go_shim", "--redefine-sym"} {
		if strings.Contains(job, forbidden) {
			out = append(out, "hammer-tsan job still references forbidden no-op shim workaround "+forbidden)
		}
	}
	for _, want := range []struct {
		needle string
		msg    string
	}{
		{"ubuntu-latest", "hammer-tsan job does not include ubuntu-latest in its matrix"},
		{"x86_64-unknown-linux-gnu", "hammer-tsan job does not include x86_64-unknown-linux-gnu in its matrix"},
		{"ubuntu-24.04-arm", "hammer-tsan job does not include ubuntu-24.04-arm in its matrix"},
		{"aarch64-unknown-linux-gnu", "hammer-tsan job does not include aarch64-unknown-linux-gnu in its matrix"},
		{"runs-on: ${{ matrix.os }}", "hammer-tsan job does not set runs-on: ${{ matrix.os }}"},
		{"-Zsanitizer=thread", "hammer-tsan job does not enable -Zsanitizer=thread"},
		{"GUSSET_TSAN_EXPECT_RACE", "hammer-tsan job does not arm a planted TSan data-race canary (GUSSET_TSAN_EXPECT_RACE)"},
	} {
		if !strings.Contains(job, want.needle) {
			out = append(out, want.msg)
		}
	}
	canaryIdx := strings.Index(job, "GUSSET_TSAN_EXPECT_RACE")
	stressIdx := strings.Index(job, "GUSSET_STRESS")
	if canaryIdx >= 0 && stressIdx >= 0 && canaryIdx > stressIdx {
		out = append(out, "hammer-tsan job runs the planted TSan canary after the stress loop instead of before it")
	}
	return out
}

func TestNightlyHammerTSanRunsGenuineLibtsanWithCanary(t *testing.T) {
	for _, v := range nightlyHammerTSanViolations(workflows(t)["nightly.yml"]) {
		t.Error(v)
	}
	if _, err := os.Stat("../../tools/ci/tsan_shim/tsan_go_shim.c"); err == nil {
		t.Error("tools/ci/tsan_shim/tsan_go_shim.c still exists; the no-op TSan shim must be deleted")
	}
}

// --- every Go FFI test package runs under nightly go test -asan --------------

var requiredGoASanPackages = []string{
	"./tests/pitfalls/",
	"./tests/e2e/",
	"./tests/panic_zoo/",
	"./tests/shutdown/",
	"./tests/shutdown_incomplete/",
}

var (
	minPassedFlag = regexp.MustCompile(`\s-{1,2}min-passed(?:=|\s+)\d+`)
	goTestASan    = regexp.MustCompile(`\bgo\s+test\b[^\n]*\s-asan\b`)
	asanNoLeaks   = regexp.MustCompile(`ASAN_OPTIONS:\s*['"]?[^\n]*detect_leaks=0`)
	tsanExpectEnv = regexp.MustCompile(`GUSSET_TSAN_EXPECT_RACE:\s*['"]?1['"]?\b`)
)

// goASanPackageViolations checks that the nightly sanitizer job keeps the R4
// cross-free negative test and runs every Go FFI test package under
// `go test -asan` wrapped in `cigate test-filtered` with explicit `-min-passed`
// and `-require-pass` floors and `ASAN_OPTIONS: detect_leaks=0`.
func goASanPackageViolations(lines []string) []string {
	jobText := findJob(lines, "sanitizer:")
	if jobText == "" {
		return []string{"nightly.yml is missing the sanitizer job"}
	}

	var out []string
	if !asanNoLeaks.MatchString(jobText) {
		out = append(out, "nightly.yml sanitizer job must set ASAN_OPTIONS with detect_leaks=0 for Go -asan runs")
	}

	hasR4 := false
	covered := map[string]bool{}
	for _, b := range runBlocks(strings.Split(jobText, "\n")) {
		for _, ll := range logicalLines(b.body) {
			text := ll.text
			if goTestASan.MatchString(text) && strings.Contains(text, "TestR4_CrossFreeIsDetectedUnderASan") {
				hasR4 = true
			}
			if !cigateWrapped.MatchString(text) || !goTestASan.MatchString(text) {
				continue
			}
			flags, cmd, hasSep := strings.Cut(text, " -- ")
			if !hasSep || !minPassedFlag.MatchString(flags) || !requirePassFlag.MatchString(flags) {
				continue
			}
			for _, pkg := range requiredGoASanPackages {
				if strings.Contains(cmd, pkg) {
					covered[pkg] = true
				}
			}
		}
	}
	if !hasR4 {
		out = append(out, "nightly.yml sanitizer job must keep the TestR4_CrossFreeIsDetectedUnderASan step under go test -asan")
	}
	for _, pkg := range requiredGoASanPackages {
		if !covered[pkg] {
			out = append(out, "nightly.yml sanitizer job does not run "+pkg+" under `cigate test-filtered -min-passed ... -require-pass ... -- go test -asan`")
		}
	}
	slices.Sort(out)
	return out
}

func TestNightlySanitizerRunsAllGoFFIPackagesUnderASan(t *testing.T) {
	for _, v := range goASanPackageViolations(workflows(t)["nightly.yml"]) {
		t.Error(v)
	}
}

// --- nightly TSan job arms and verifies its planted-fault negative control ---

// tsanNegativeControlViolations checks that the nightly tsan job sets job-wide
// RUSTFLAGS with -Zsanitizer=thread, runs --test tsan_negative_control with
// GUSSET_TSAN_EXPECT_RACE=1, and asserts that tsan_detects_planted_data_race
// actually ran and passed.
func tsanNegativeControlViolations(lines []string) []string {
	jobText := findJob(lines, "tsan:")
	if jobText == "" {
		return []string{"nightly.yml is missing the tsan job"}
	}

	var out []string
	header, _, hasSteps := strings.Cut(jobText, "\n    steps:")
	if !hasSteps || !strings.Contains(header, "-Zsanitizer=thread") {
		out = append(out, "nightly.yml tsan job must set job-wide RUSTFLAGS with -Zsanitizer=thread so the negative control proves the same flag as the test steps")
	}
	if !tsanExpectEnv.MatchString(jobText) {
		out = append(out, "nightly.yml tsan job must set GUSSET_TSAN_EXPECT_RACE=1 to arm tsan_negative_control")
	}

	hasControlRun := false
	hasPassAssert := false
	for _, b := range runBlocks(strings.Split(jobText, "\n")) {
		bodyText := strings.Join(b.body, "\n")
		for _, ll := range logicalLines(b.body) {
			if strings.Contains(ll.text, "cargo test") && strings.Contains(ll.text, "--test tsan_negative_control") {
				hasControlRun = true
				if cigateWrapped.MatchString(ll.text) || strings.Contains(bodyText, "tsan_detects_planted_data_race") {
					hasPassAssert = true
				}
			}
		}
	}
	if !hasControlRun {
		out = append(out, "nightly.yml tsan job does not run --test tsan_negative_control")
	} else if !hasPassAssert {
		out = append(out, "nightly.yml tsan job runs tsan_negative_control without asserting tsan_detects_planted_data_race passed")
	}
	slices.Sort(out)
	return out
}

func TestNightlyTSanRunsNegativeControlArmed(t *testing.T) {
	for _, v := range tsanNegativeControlViolations(workflows(t)["nightly.yml"]) {
		t.Error(v)
	}
}

// --- planted violations ------------------------------------------------------

func TestPlantedCheckWiringViolationsAreCaught(t *testing.T) {
	step := func(shell string, body ...string) []string {
		l := []string{"      - name: s"}
		if shell != "" {
			l = append(l, "        shell: "+shell)
		}
		l = append(l, "        run: |")
		for _, b := range body {
			l = append(l, "          "+b)
		}
		return append(l, "      - name: next", "        run: true")
	}
	goodSanitizer := []string{
		"jobs:",
		"  sanitizer:",
		"    runs-on: ${{ matrix.os }}",
		"    strategy:",
		"      matrix:",
		"        include:",
		"          - os: ubuntu-latest",
		"            target: x86_64-unknown-linux-gnu",
		"          - os: ubuntu-24.04-arm",
		"            target: aarch64-unknown-linux-gnu",
		"    steps:",
		"      - name: lib",
		"        run: |",
		"          set -euo pipefail",
		"          cargo test --locked -p gusset --target ${{ matrix.target }} --lib",
	}
	goodRace := []string{
		"jobs:",
		"  race:",
		"    steps:",
		"      - name: Go Race Detector",
		"        run: go test -race -v . ./internal/... ./tests/shutdown ./tests/shutdown_incomplete",
		"      - name: Aggressive GC Test",
		"        run: GOGC=1 go test -v -count=5 . ./internal/... ./tests/shutdown ./tests/shutdown_incomplete",
	}
	goodHammerTSan := []string{
		"jobs:",
		"  hammer-tsan:",
		"    runs-on: ${{ matrix.os }}",
		"    strategy:",
		"      matrix:",
		"        include:",
		"          - os: ubuntu-latest",
		"            target: x86_64-unknown-linux-gnu",
		"          - os: ubuntu-24.04-arm",
		"            target: aarch64-unknown-linux-gnu",
		"    env:",
		"      RUSTFLAGS: -Zsanitizer=thread",
		"    steps:",
		"      - name: canary",
		"        env:",
		"          GUSSET_TSAN_EXPECT_RACE: '1'",
		"        run: cargo test --locked -p gusset -Zbuild-std --target ${{ matrix.target }} --test rust_hammer_tsan",
		"      - name: hammer",
		"        env:",
		"          GUSSET_STRESS: 5m",
		"        run: cargo test --locked -p gusset -Zbuild-std --target ${{ matrix.target }} --test rust_hammer_tsan",
	}
	tee := "go test ./... | tee out.txt"
	cases := []struct {
		name string
		got  []string
		good []string
	}{
		{"tee with no pipefail", teeWithoutPipefailViolations("x", step("", tee)), teeWithoutPipefailViolations("x", step("", "set -o pipefail", tee))},
		{"pipefail set after the tee", teeWithoutPipefailViolations("x", step("", tee, "set -o pipefail")), nil},
		{"set -e alone is not pipefail", teeWithoutPipefailViolations("x", step("", "set -e", tee)), teeWithoutPipefailViolations("x", step("", "set -euo pipefail", tee))},
		{"tee on a continuation line", teeWithoutPipefailViolations("x", step("", "go test \\", "  ./... | tee out.txt")), teeWithoutPipefailViolations("x", step("", "set -eo pipefail", "go test \\", "  ./... | tee out.txt"))},
		{"single-line run", teeWithoutPipefailViolations("x", []string{"      - run: go test ./... | tee out.txt"}), teeWithoutPipefailViolations("x", []string{"      - shell: bash -o pipefail {0}", "        run: go test ./... | tee out.txt"})},
		{"shell without pipefail", teeWithoutPipefailViolations("x", step("bash -e {0}", tee)), teeWithoutPipefailViolations("x", step("bash -o pipefail {0}", tee))},
		{"stderr-merging pipe into tee", teeWithoutPipefailViolations("x", step("", "go test ./... |& tee out.txt")), teeWithoutPipefailViolations("x", step("", "set -o pipefail", "go test ./... |& tee out.txt"))},
		{"|& tee on a continuation line", teeWithoutPipefailViolations("x", step("", "go test \\", "  ./... |& tee out.txt")), nil},
		{"set +o pipefail before the tee", teeWithoutPipefailViolations("x", step("", "set -o pipefail", "set +o pipefail", tee)), teeWithoutPipefailViolations("x", step("", "set +o pipefail", "set -o pipefail", tee))},
		{"set +eo pipefail before the tee", teeWithoutPipefailViolations("x", step("", "set -eo pipefail", "set +eo pipefail", tee)), nil},
		{"set +o pipefail disarms a pipefail shell", teeWithoutPipefailViolations("x", step("bash -o pipefail {0}", "set +o pipefail", tee)), teeWithoutPipefailViolations("x", step("bash -o pipefail {0}", tee))},
		{"an earlier step's pipefail does not carry over", teeWithoutPipefailViolations("x", append(step("", "set -o pipefail", "true"), step("", tee)...)), nil},
		{"unlisted Fuzz target", fuzzSetViolations(map[string][]string{".": {"FuzzA", "FuzzB"}, "tests/pitfalls": {"FuzzP"}}, map[string][]string{"FUZZ_TARGETS": {"FuzzP"}, "FUZZ_TARGETS_ROOT": {"FuzzA"}}), fuzzSetViolations(map[string][]string{".": {"FuzzA"}, "tests/pitfalls": {"FuzzP"}}, map[string][]string{"FUZZ_TARGETS": {"FuzzP"}, "FUZZ_TARGETS_ROOT": {"FuzzA"}})},
		{"renamed Fuzz target", fuzzSetViolations(map[string][]string{".": {"FuzzARenamed"}, "tests/pitfalls": {"FuzzP"}}, map[string][]string{"FUZZ_TARGETS": {"FuzzP"}, "FUZZ_TARGETS_ROOT": {"FuzzA"}}), nil},
		{"duplicate list entry", fuzzSetViolations(map[string][]string{".": {"FuzzA"}, "tests/pitfalls": {"FuzzP"}}, map[string][]string{"FUZZ_TARGETS": {"FuzzP"}, "FUZZ_TARGETS_ROOT": {"FuzzA", "FuzzA"}}), nil},
		{"Fuzz target in an unmapped directory", fuzzSetViolations(map[string][]string{".": {"FuzzA"}, "tests/pitfalls": {"FuzzP"}, "internal/x": {"FuzzX"}}, map[string][]string{"FUZZ_TARGETS": {"FuzzP"}, "FUZZ_TARGETS_ROOT": {"FuzzA"}}), nil},
		{"missing list variable", fuzzSetViolations(map[string][]string{".": {"FuzzA"}, "tests/pitfalls": {"FuzzP"}}, map[string][]string{"FUZZ_TARGETS": {"FuzzP"}}), nil},
		{"unrun, unexcluded binary", asanCoverageViolations([]string{"a", "b"}, map[string]bool{"a": true}, nil), asanCoverageViolations([]string{"a", "b"}, map[string]bool{"a": true}, map[string]string{"b": "text only"})},
		{"exclusion with no reason", asanCoverageViolations([]string{"a"}, nil, map[string]string{"a": " "}), nil},
		{"stale exclusion of a run binary", asanCoverageViolations([]string{"a"}, map[string]bool{"a": true}, map[string]string{"a": "why"}), nil},
		{"exclusion naming no binary", asanCoverageViolations([]string{"a"}, map[string]bool{"a": true}, map[string]string{"gone": "why"}), nil},
		{"--test naming no binary", asanCoverageViolations([]string{"a"}, map[string]bool{"a": true, "typo": true}, nil), nil},
		{"multiline run without set -euo pipefail", multilineRunWithoutStrictShellViolations("x", step("", "echo hi")), multilineRunWithoutStrictShellViolations("x", step("", "set -euo pipefail", "echo hi"))},
		{"multiline run with only set -o pipefail", multilineRunWithoutStrictShellViolations("x", step("", "set -o pipefail", "echo hi")), multilineRunWithoutStrictShellViolations("x", step("bash -euo pipefail {0}", "echo hi"))},
		{"multiline run with only set -eu", multilineRunWithoutStrictShellViolations("x", step("", "set -eu", "echo hi")), multilineRunWithoutStrictShellViolations("x", step("", "set -o errexit -o nounset -o pipefail", "echo hi"))},
		{"multiline run with set -euo pipefail after a command", multilineRunWithoutStrictShellViolations("x", step("", "echo hi", "set -euo pipefail")), multilineRunWithoutStrictShellViolations("x", []string{"      - name: single", "        run: echo hi"})},
		{"sanitizer omits --lib", nightlyASanMatrixAndLibViolations(strings.Split(strings.Replace(strings.Join(goodSanitizer, "\n"), "--lib", "--test foo", 1), "\n")), nightlyASanMatrixAndLibViolations(goodSanitizer)},
		{"sanitizer omits arm64", nightlyASanMatrixAndLibViolations(strings.Split(strings.Replace(strings.Join(goodSanitizer, "\n"), "ubuntu-24.04-arm", "ubuntu-other", 1), "\n")), nil},
		{"sanitizer hardcodes x86_64 target in run", nightlyASanMatrixAndLibViolations(append(slices.Clone(goodSanitizer), "          cargo test --locked -p gusset --target x86_64-unknown-linux-gnu --test a")), nil},
		{"race omits shutdown_incomplete in -race", matrixRaceShutdownViolations(strings.Split(strings.Replace(strings.Join(goodRace, "\n"), " ./tests/shutdown_incomplete", "", 1), "\n")), matrixRaceShutdownViolations(goodRace)},
		{"race omits shutdown in GOGC=1", matrixRaceShutdownViolations(strings.Split(strings.Replace(strings.Join(goodRace, "\n"), "GOGC=1 go test -v -count=5 . ./internal/... ./tests/shutdown ./tests/shutdown_incomplete", "GOGC=1 go test -v -count=5 . ./internal/...", 1), "\n")), nil},
		{"hammer-tsan references tsan_go_shim", nightlyHammerTSanViolations(append(slices.Clone(goodHammerTSan), "      - run: cc tools/ci/tsan_shim/tsan_go_shim.c")), nightlyHammerTSanViolations(goodHammerTSan)},
		{"hammer-tsan omits canary", nightlyHammerTSanViolations(strings.Split(strings.Replace(strings.Join(goodHammerTSan, "\n"), "GUSSET_TSAN_EXPECT_RACE", "OTHER_ENV", 1), "\n")), nil},
		{"hammer-tsan omits arm64", nightlyHammerTSanViolations(strings.Split(strings.Replace(strings.Join(goodHammerTSan, "\n"), "ubuntu-24.04-arm", "ubuntu-other", 1), "\n")), nil},
		{
			"sanitizer job missing Go FFI ASan packages",
			goASanPackageViolations([]string{
				"jobs:",
				"  sanitizer:",
				"    steps:",
				"      - name: R4",
				"        env:",
				"          ASAN_OPTIONS: detect_leaks=0",
				"        run: go test -asan -run TestR4_CrossFreeIsDetectedUnderASan ./tests/pitfalls/",
			}),
			goASanPackageViolations([]string{
				"jobs:",
				"  sanitizer:",
				"    steps:",
				"      - name: R4",
				"        env:",
				"          ASAN_OPTIONS: detect_leaks=0",
				"        run: |",
				"          set -euo pipefail",
				"          go test -asan -run TestR4_CrossFreeIsDetectedUnderASan ./tests/pitfalls/",
				"          go run ./tools/ci/cigate test-filtered -min-passed 240 -require-pass '^TestA$' -- go test -asan ./tests/pitfalls/",
				"          go run ./tools/ci/cigate test-filtered -min-passed 35 -require-pass '^TestB$' -- go test -asan ./tests/e2e/",
				"          go run ./tools/ci/cigate test-filtered -min-passed 7 -require-pass '^TestC$' -- go test -asan ./tests/panic_zoo/",
				"          go run ./tools/ci/cigate test-filtered -min-passed 2 -require-pass '^TestD$' -- go test -asan ./tests/shutdown/",
				"          go run ./tools/ci/cigate test-filtered -min-passed 1 -require-pass '^TestE$' -- go test -asan ./tests/shutdown_incomplete/",
			}),
		},
		{
			"tsan job missing GUSSET_TSAN_EXPECT_RACE",
			tsanNegativeControlViolations([]string{
				"jobs:",
				"  tsan:",
				"    env:",
				"      RUSTFLAGS: -Zsanitizer=thread",
				"    steps:",
				"      - name: neg",
				"        run: |",
				"          set -euo pipefail",
				"          cargo test --locked -p gusset --test tsan_negative_control",
			}),
			tsanNegativeControlViolations([]string{
				"jobs:",
				"  tsan:",
				"    env:",
				"      RUSTFLAGS: -Zsanitizer=thread",
				"    steps:",
				"      - name: neg",
				"        env:",
				"          GUSSET_TSAN_EXPECT_RACE: '1'",
				"        run: |",
				"          set -euo pipefail",
				"          cargo test --locked -p gusset --test tsan_negative_control | tee out.txt",
				"          grep -qE '^test tsan_detects_planted_data_race \\.\\.\\. ok$' out.txt",
			}),
		},
	}
	for _, c := range cases {
		if len(c.got) == 0 {
			t.Errorf("%s: the planted violation was not caught", c.name)
		}
		if len(c.good) != 0 {
			t.Errorf("%s: the compliant form was flagged: %v", c.name, c.good)
		}
	}
}

// `a || tee f` runs tee only when a fails; nothing is piped, so pipefail is moot.
func TestOrTeeIsNotAPipe(t *testing.T) {
	if teePipe.MatchString("false || tee out.txt") {
		t.Error("`||` matched as a pipe into tee")
	}
	if !teePipe.MatchString("go test |& tee out.txt") || !teePipe.MatchString("go test | sudo tee out.txt") {
		t.Error("`|&` or `| sudo tee` was not matched")
	}
}

func TestMakefileVarsJoinContinuations(t *testing.T) {
	got := makefileVars([]string{"FUZZ_TARGETS_ROOT ?= FuzzA FuzzB \\", "\tFuzzC", "other:"})
	if strings.Join(got["FUZZ_TARGETS_ROOT"], ",") != "FuzzA,FuzzB,FuzzC" {
		t.Errorf("continuation not joined: %v", got)
	}
}
