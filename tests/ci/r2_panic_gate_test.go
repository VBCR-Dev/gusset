package ci_test

import (
	"os"
	"strings"
	"testing"
)

const r2RefusalPhrase = "gusset requires panic = 'unwind'"

// The cross job must refuse a release profile override that sets panic=abort,
// asserting the declared R2 compile_error! message. A comment that merely
// contains the command or phrase is not that check: workflowSteps drops YAML
// comments between steps, and stepCode strips shell comments from run bodies.

func TestCrossJobRefusesPanicAbortProfileOverride(t *testing.T) {
	lines := workflows(t)["matrix.yml"]
	if len(lines) == 0 {
		t.Fatal("matrix.yml missing")
	}
	for _, p := range r2PanicGateProblems(workflowSteps(jobLines(lines, "cross"))) {
		t.Error(p)
	}
}

func TestACommentIsNotAnR2PanicAbortCheck(t *testing.T) {
	lines := []string{
		"  cross:",
		"    steps:",
		"      # CARGO_PROFILE_RELEASE_PANIC=abort cargo check --locked -p gusset --release",
		"      # gusset requires panic = 'unwind' (R2)",
		"      - name: looks like an R2 gate",
		"        run: |",
		"          # if CARGO_PROFILE_RELEASE_PANIC=abort cargo check --locked -p gusset --release 2>err.txt; then",
		"          # if ! grep -q \"gusset requires panic = 'unwind'\" err.txt || ! grep -q \"(R2)\" err.txt; then",
		"          # exit 1",
		"          echo still green",
	}
	problems := r2PanicGateProblems(workflowSteps(lines))
	if len(problems) == 0 {
		t.Fatal("a comment containing the R2 check was treated as an executable gate")
	}
}

func TestLibRsDeclaresR2PanicUnwindCompileError(t *testing.T) {
	b, err := os.ReadFile("../../crates/gusset/src/lib.rs")
	if err != nil {
		t.Fatal(err)
	}
	src := string(b)
	if !strings.Contains(src, `#[cfg(not(panic = "unwind"))]`) {
		t.Error(`crates/gusset/src/lib.rs is missing #[cfg(not(panic = "unwind"))] R2 guard`)
	}
	if !strings.Contains(src, r2RefusalPhrase) || !strings.Contains(src, "(R2)") {
		t.Errorf("crates/gusset/src/lib.rs R2 compile_error! must contain %q and %q", r2RefusalPhrase, "(R2)")
	}
}

func TestLibRsGatesContinuationOnUnwindOrKani(t *testing.T) {
	b, err := os.ReadFile("../../crates/gusset/src/lib.rs")
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range continuationGateProblems(string(b)) {
		t.Error(p)
	}
}

func TestPlantedUngatedContinuationIsCaught(t *testing.T) {
	bad := `
#[cfg(any(target_os = "linux", target_os = "macos"))]
pub mod continuation;
#[cfg(any(target_os = "linux", target_os = "macos"))]
pub use continuation::{Continuation};
`
	problems := continuationGateProblems(bad)
	if len(problems) != 2 {
		t.Fatalf("expected 2 problems for ungated continuation mod and re-export, got %d: %v", len(problems), problems)
	}
}

func TestLeadingEdgeJobsRefusePanicAbortAndImmediateAbort(t *testing.T) {
	lines := workflows(t)["leading-edge.yml"]
	if len(lines) == 0 {
		t.Fatal("leading-edge.yml missing")
	}
	for _, p := range leadingEdgeR2Problems(jobLines(lines, "rust-leading-edge"), true) {
		t.Error("rust-leading-edge: " + p)
	}
	for _, p := range leadingEdgeR2Problems(jobLines(lines, "rust-leading-edge-musl"), false) {
		t.Error("rust-leading-edge-musl: " + p)
	}
}

func TestPlantedLeadingEdgeR2GapsAreCaught(t *testing.T) {
	bad := []string{
		"  rust-leading-edge:",
		"    steps:",
		"      - uses: dtolnay/rust-toolchain@e2a55d2ffb04f378e9626c28d38b36d230d1e12f # v1",
		"        with:",
		"          toolchain: ${{ matrix.channel }}",
		"          components: llvm-tools",
		"      - name: Run Rust tests",
		"        run: cargo test --locked --workspace",
	}
	problems := leadingEdgeR2Problems(bad, true)
	if len(problems) < 3 {
		t.Fatalf("expected at least 3 problems for missing rust-src, panic=abort, and panic=immediate-abort checks, got %d: %v", len(problems), problems)
	}
}

func TestNightlyJobRefusesPanicImmediateAbortWithoutSkipping(t *testing.T) {
	lines := workflows(t)["nightly.yml"]
	if len(lines) == 0 {
		t.Fatal("nightly.yml missing")
	}
	for _, p := range nightlyImmediateAbortProblems(workflowSteps(jobLines(lines, "sanitizer"))) {
		t.Error(p)
	}
}

func TestPlantedNightlyImmediateAbortSkipIsCaught(t *testing.T) {
	bad := []string{
		"  sanitizer:",
		"    steps:",
		"      - name: Refuse panic=immediate-abort on nightly (R2)",
		"        run: |",
		"          set -euo pipefail",
		"          if rustc -Zunstable-options -C panic=immediate-abort --print cfg >/dev/null 2>&1; then",
		"            if RUSTFLAGS=\"-Zunstable-options -C panic=immediate-abort\" cargo check --locked -p gusset -Zbuild-std --target x86_64-unknown-linux-gnu 2>err.txt; then",
		"              exit 1",
		"            fi",
		"            if ! grep -q \"gusset requires panic = 'unwind'\" err.txt || ! grep -q \"(R2)\" err.txt; then",
		"              exit 1",
		"            fi",
		"          else",
		"            echo \"pinned nightly does not support -C panic=immediate-abort; skipping\"",
		"          fi",
	}
	if problems := nightlyImmediateAbortProblems(workflowSteps(bad)); len(problems) == 0 {
		t.Fatal("a nightly R2 step that silently skips when -C panic=immediate-abort is unsupported was not caught")
	}
}

func TestMuslJobsRunCUnwindBoundaryAndUnwindReclaim(t *testing.T) {
	wfs := workflows(t)
	matrix := wfs["matrix.yml"]
	if len(matrix) == 0 {
		t.Fatal("matrix.yml missing")
	}
	leadingEdge := wfs["leading-edge.yml"]
	if len(leadingEdge) == 0 {
		t.Fatal("leading-edge.yml missing")
	}

	for _, p := range muslCUnwindProblems("matrix.yml musl", workflowSteps(jobLines(matrix, "musl")), false) {
		t.Error(p)
	}
	for _, p := range muslCUnwindProblems("matrix.yml musl-beta", workflowSteps(jobLines(matrix, "musl-beta")), true) {
		t.Error(p)
	}
	for _, p := range muslCUnwindProblems("leading-edge.yml rust-leading-edge-musl", workflowSteps(jobLines(leadingEdge, "rust-leading-edge-musl")), false) {
		t.Error(p)
	}
}

func TestPlantedMuslMissingCUnwindBoundaryIsCaught(t *testing.T) {
	badSingle := []string{
		"  musl:",
		"    steps:",
		"      - name: test",
		"        run: |",
		"          set -euo pipefail",
		"          # cargo test --locked -p gusset --test rust_c_unwind_boundary",
		"          cargo test --locked -p gusset --test rust_unwind_reclaim",
	}
	if problems := muslCUnwindProblems("fixture musl", workflowSteps(badSingle), false); len(problems) == 0 {
		t.Fatal("missing rust_c_unwind_boundary in musl job was not caught")
	}

	badBeta := []string{
		"  musl-beta:",
		"    steps:",
		"      - name: test",
		"        run: |",
		"          set -euo pipefail",
		"          cargo test --locked -p gusset --test rust_unwind_reclaim",
		"          cargo test --locked -p gusset --test rust_c_unwind_boundary",
		"          export RUSTFLAGS=\"-C force-frame-pointers=yes -C target-feature=-crt-static\"",
		"          cargo test --locked -p gusset --test rust_unwind_reclaim",
	}
	if problems := muslCUnwindProblems("fixture musl-beta", workflowSteps(badBeta), true); len(problems) == 0 {
		t.Fatal("missing rust_c_unwind_boundary in musl-beta -crt-static block was not caught")
	}
}

func continuationGateProblems(src string) []string {
	var problems []string
	targets := []struct {
		label string
		decl  string
	}{
		{"pub mod continuation", "pub mod continuation;"},
		{"pub use continuation", "pub use continuation::{"},
	}
	lines := strings.Split(src, "\n")
	for _, target := range targets {
		found := false
		gated := false
		for i, l := range lines {
			if !strings.Contains(l, target.decl) {
				continue
			}
			found = true
			// Walk backwards only through this item's own attributes/comments,
			// stopping at any previous item declaration (e.g. `pub mod alloc;`).
			start := i
			for j := i - 1; j >= 0; j-- {
				trimmed := strings.TrimSpace(lines[j])
				if trimmed == "" || strings.HasPrefix(trimmed, "//") ||
					strings.HasPrefix(trimmed, "#[") ||
					strings.HasPrefix(trimmed, "any(") ||
					strings.HasPrefix(trimmed, "all(") ||
					strings.HasPrefix(trimmed, "not(") ||
					trimmed == "))]" || trimmed == ")]" {
					start = j
					continue
				}
				break
			}
			window := strings.Join(lines[start:i], "\n")
			if strings.Contains(window, `any(panic = "unwind", kani)`) {
				gated = true
			}
			break
		}
		if !found {
			problems = append(problems, "crates/gusset/src/lib.rs is missing "+target.label)
		} else if !gated {
			problems = append(problems, "crates/gusset/src/lib.rs "+target.label+" must be gated on any(panic = \"unwind\", kani)")
		}
	}
	return problems
}

func leadingEdgeR2Problems(job []string, requireNightlyImmediateAbort bool) []string {
	var problems []string
	steps := workflowSteps(job)
	hasRelease := false
	hasDev := false
	hasImmediateAbort := false
	hasRustSrc := false
	for _, l := range job {
		if !isComment(l) && strings.Contains(l, "components:") && strings.Contains(l, "rust-src") {
			hasRustSrc = true
		}
	}
	for _, st := range steps {
		code := stepCode(st)
		hasR2Checks := strings.Contains(code, `grep -q "`+r2RefusalPhrase+`" err.txt`) &&
			strings.Contains(code, `grep -q "(R2)" err.txt`) &&
			strings.Contains(code, "exit 1")
		if hasR2Checks && strings.Contains(code, "if CARGO_PROFILE_RELEASE_PANIC=abort cargo check --locked -p gusset --release 2>err.txt; then") {
			hasRelease = true
		}
		if hasR2Checks && strings.Contains(code, "if CARGO_PROFILE_DEV_PANIC=abort cargo check --locked -p gusset 2>err.txt; then") {
			hasDev = true
		}
		if hasR2Checks &&
			strings.Contains(code, `RUSTFLAGS="-Zunstable-options -C panic=immediate-abort" cargo check --locked -p gusset`) &&
			strings.Contains(code, "-Zbuild-std") &&
			strings.Contains(code, "rustc -vV") &&
			!strings.Contains(code, "skipping") {
			hasImmediateAbort = true
		}
	}
	if !hasRelease {
		problems = append(problems, "missing R2 refusal check for CARGO_PROFILE_RELEASE_PANIC=abort")
	}
	if !hasDev {
		problems = append(problems, "missing R2 refusal check for CARGO_PROFILE_DEV_PANIC=abort")
	}
	if requireNightlyImmediateAbort {
		if !hasRustSrc {
			problems = append(problems, "missing rust-src component required for -Zbuild-std immediate-abort check")
		}
		if !hasImmediateAbort {
			problems = append(problems, "missing non-skipping nightly R2 refusal check for -C panic=immediate-abort with -Zbuild-std and dynamic host target")
		}
	}
	return problems
}

func nightlyImmediateAbortProblems(steps [][]string) []string {
	for _, st := range steps {
		code := stepCode(st)
		if !strings.Contains(code, `RUSTFLAGS="-Zunstable-options -C panic=immediate-abort" cargo check --locked -p gusset`) {
			continue
		}
		var problems []string
		if !strings.Contains(code, "-Zbuild-std") {
			problems = append(problems, "nightly.yml R2 panic=immediate-abort check must pass -Zbuild-std")
		}
		if !strings.Contains(code, `grep -q "`+r2RefusalPhrase+`" err.txt`) && !strings.Contains(code, `grep -q "requires panic = 'unwind'" err.txt`) {
			problems = append(problems, "nightly.yml R2 panic=immediate-abort check must assert the declared R2 error phrase")
		}
		if !strings.Contains(code, `grep -q "(R2)" err.txt`) {
			problems = append(problems, "nightly.yml R2 panic=immediate-abort check must assert (R2)")
		}
		if strings.Contains(strings.ToLower(code), "skipping") {
			problems = append(problems, "nightly.yml R2 panic=immediate-abort check must exit 1 instead of silently skipping when rustc rejects the flag")
		}
		// Verify that the else branch (when rustc rejects -C panic=immediate-abort) exits 1.
		codeLines := strings.Split(code, "\n")
		elseIdx := -1
		for idx, l := range codeLines {
			if strings.TrimSpace(l) == "else" {
				elseIdx = idx
			}
		}
		if elseIdx >= 0 {
			afterElse := strings.Join(codeLines[elseIdx+1:], "\n")
			if !strings.Contains(afterElse, "exit 1") {
				problems = append(problems, "nightly.yml R2 panic=immediate-abort else branch must exit 1")
			}
		} else if !strings.Contains(code, "if ! rustc -Zunstable-options -C panic=immediate-abort") {
			problems = append(problems, "nightly.yml R2 panic=immediate-abort check must fail when rustc rejects -C panic=immediate-abort")
		}
		return problems
	}
	return []string{"nightly.yml sanitizer job is missing the R2 panic=immediate-abort refusal step"}
}

func muslCUnwindProblems(label string, steps [][]string, requireBothLinkages bool) []string {
	const cUnwindCmd = "cargo test --locked -p gusset --test rust_c_unwind_boundary"
	const reclaimCmd = "cargo test --locked -p gusset --test rust_unwind_reclaim"
	var allCode strings.Builder
	for _, st := range steps {
		allCode.WriteString(stepCode(st))
		allCode.WriteByte('\n')
	}
	code := allCode.String()
	var problems []string
	if requireBothLinkages {
		before, after, ok := strings.Cut(code, "-C target-feature=-crt-static")
		if !ok {
			return []string{label + " is missing the -C target-feature=-crt-static linkage block"}
		}
		if !strings.Contains(before, cUnwindCmd) {
			problems = append(problems, label+" static-pie block is missing "+cUnwindCmd)
		}
		if !strings.Contains(before, reclaimCmd) {
			problems = append(problems, label+" static-pie block is missing "+reclaimCmd)
		}
		if !strings.Contains(after, cUnwindCmd) {
			problems = append(problems, label+" -crt-static block is missing "+cUnwindCmd)
		}
		if !strings.Contains(after, reclaimCmd) {
			problems = append(problems, label+" -crt-static block is missing "+reclaimCmd)
		}
		return problems
	}
	if !strings.Contains(code, cUnwindCmd) {
		problems = append(problems, label+" is missing "+cUnwindCmd)
	}
	if !strings.Contains(code, reclaimCmd) {
		problems = append(problems, label+" is missing "+reclaimCmd)
	}
	return problems
}

func r2PanicGateProblems(steps [][]string) []string {
	needle := "if CARGO_PROFILE_RELEASE_PANIC=abort cargo check --locked -p gusset --release 2>err.txt; then"
	phrase := `grep -q "` + r2RefusalPhrase + `" err.txt`
	rule := `grep -q "(R2)" err.txt`
	for _, st := range steps {
		code := stepCode(st)
		if strings.Contains(code, needle) &&
			strings.Contains(code, phrase) &&
			strings.Contains(code, rule) &&
			strings.Contains(code, "exit 1") {
			return nil
		}
	}
	return []string{
		"cross job no longer fails when CARGO_PROFILE_RELEASE_PANIC=abort succeeds or omits the declared R2 error message",
	}
}
