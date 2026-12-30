package ci_test

import (
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// TestGoLeadingEdgeReusableWorkflowContract verifies that both
// leading-edge.yml and tip.yml delegate Go RC and Go Tip execution to the
// shared local reusable workflow .github/workflows/go-leading-edge-reusable.yml,
// that the reusable workflow enforces all required probes and gussetvet checks
// without silently falling back to stable Go, and that callers pass one shared
// pinned go-rc-version.
func TestGoLeadingEdgeReusableWorkflowContract(t *testing.T) {
	all := workflows(t)
	reusableLines, ok := all["go-leading-edge-reusable.yml"]
	if !ok {
		t.Fatal("missing .github/workflows/go-leading-edge-reusable.yml")
	}
	reusableText := strings.Join(reusableLines, "\n")

	if !isReusableWorkflow(reusableLines) {
		t.Error("go-leading-edge-reusable.yml must declare a workflow_call trigger")
	}

	for _, want := range []string{
		"GUSSET_REQUIRE_PROCMEM_PROFILE: '1'",
		"GUSSET_REQUIRE_LEAK_PROFILE: '1'",
		"go vet ./...",
		"GOWORK=off go -C tools/gussetvet test -count=1 ./...",
		`go -C tools/gussetvet run . "$(pwd)/internal/ffi"`,
		"go vet -vettool=",
		"GOEXPERIMENT: cgobindings",
		"#81450",
	} {
		if !strings.Contains(reusableText, want) {
			t.Errorf("go-leading-edge-reusable.yml is missing %q", want)
		}
	}

	if strings.Contains(reusableText, "releases[0]") {
		t.Error("go-leading-edge-reusable.yml must not silently fall back to releases[0] when resolving Go RC")
	}
	if strings.Contains(reusableText, "#81662") {
		t.Error("go-leading-edge-reusable.yml still cites #81662 instead of Go proposal #81450")
	}

	// Verify both host and musl jobs in the reusable workflow run plain go vet,
	// gussetvet (test, CLI, -vettool), and GOEXPERIMENT=cgobindings.
	reusableJobs := map[string]string{}
	for _, job := range splitJobs(reusableLines) {
		jl := strings.Split(job, "\n")
		reusableJobs[jobName(jl)] = job
	}
	// go-musl runs inside docker, so it exports the experiment in shell.
	experiment := map[string]string{
		"go-host": "GOEXPERIMENT: cgobindings",
		"go-musl": "export GOEXPERIMENT=cgobindings",
	}
	for _, jn := range []string{"go-host", "go-musl"} {
		body, exists := reusableJobs[jn]
		if !exists {
			t.Errorf("go-leading-edge-reusable.yml is missing job %q", jn)
			continue
		}
		for _, want := range []string{
			"go vet ./...",
			"GOWORK=off go -C tools/gussetvet test -count=1 ./...",
			`go -C tools/gussetvet run . "$(pwd)/internal/ffi"`,
			"go vet -vettool=",
			experiment[jn],
		} {
			if !strings.Contains(body, want) {
				t.Errorf("go-leading-edge-reusable.yml job %s is missing %q", jn, want)
			}
		}
	}

	for _, v := range cgoBindingsVettoolViolations(reusableLines) {
		t.Error(v)
	}
	for _, v := range goHostStaticcheckViolations(reusableLines) {
		t.Error(v)
	}

	// Verify callers in leading-edge.yml and tip.yml wire the reusable workflow.
	const wantUses = "./.github/workflows/go-leading-edge-reusable.yml"
	rcVerRe := regexp.MustCompile(`^\d+\.\d+\.\d+-rc\.\d+$`)
	rcVersions := map[string]string{}

	type callerSpec struct {
		file       string
		job        string
		wantMode   string
		wantTarget string
		wantRC     bool
		maxTimeout int
	}
	specs := []callerSpec{
		{file: "leading-edge.yml", job: "go-rc", wantMode: "rc", wantTarget: "all", wantRC: true, maxTimeout: 60},
		{file: "leading-edge.yml", job: "go-rc-musl", wantMode: "rc", wantTarget: "musl", wantRC: true, maxTimeout: 60},
		{file: "leading-edge.yml", job: "go-tip", wantMode: "tip", wantTarget: "all", wantRC: false, maxTimeout: 90},
		{file: "leading-edge.yml", job: "go-tip-musl", wantMode: "tip", wantTarget: "musl", wantRC: false, maxTimeout: 90},
		{file: "tip.yml", job: "gotip", wantMode: "tip", wantTarget: "linux", wantRC: false, maxTimeout: 90},
	}

	for _, s := range specs {
		lines := all[s.file]
		var jobLines []string
		for _, job := range splitJobs(lines) {
			jl := strings.Split(job, "\n")
			if jobName(jl) == s.job {
				jobLines = jl
				break
			}
		}
		if jobLines == nil {
			t.Errorf("%s: missing job %s", s.file, s.job)
			continue
		}
		if uses, _ := jobKey(jobLines, "uses"); strings.Trim(uses, `"'`) != wantUses {
			t.Errorf("%s %s: uses = %q, want %q", s.file, s.job, uses, wantUses)
		}
		if mode, _ := jobWithKey(jobLines, "mode"); mode != s.wantMode {
			t.Errorf("%s %s: with.mode = %q, want %q", s.file, s.job, mode, s.wantMode)
		}
		if target, _ := jobWithKey(jobLines, "target"); target != s.wantTarget {
			t.Errorf("%s %s: with.target = %q, want %q", s.file, s.job, target, s.wantTarget)
		}
		if tv, _ := jobWithKey(jobLines, "timeout_minutes"); tv == "" {
			t.Errorf("%s %s: missing with.timeout_minutes", s.file, s.job)
		} else if n, err := strconv.Atoi(tv); err != nil || n <= 0 || n > s.maxTimeout {
			t.Errorf("%s %s: with.timeout_minutes = %q, want 1..%d", s.file, s.job, tv, s.maxTimeout)
		}
		rcVer, hasRC := jobWithKey(jobLines, "go-rc-version")
		if s.wantRC {
			if !hasRC || !rcVerRe.MatchString(rcVer) {
				t.Errorf("%s %s: with.go-rc-version = %q, want a pinned X.Y.Z-rc.N version", s.file, s.job, rcVer)
			} else {
				rcVersions[s.file+":"+s.job] = rcVer
			}
		}
	}

	// Ensure go-rc and go-rc-musl pass the exact same go-rc-version.
	if len(rcVersions) == 2 {
		if rcVersions["leading-edge.yml:go-rc"] != rcVersions["leading-edge.yml:go-rc-musl"] {
			t.Errorf("go-rc (%q) and go-rc-musl (%q) drifted on go-rc-version",
				rcVersions["leading-edge.yml:go-rc"], rcVersions["leading-edge.yml:go-rc-musl"])
		}
	}

	// Verify Go proposal #81450 comment in tip.yml and tests/ci/tip_probes_test.go
	// (and that misnumbered #81662 is gone).
	root := moduleRoot(t)
	for _, rel := range []string{
		filepath.Join(".github", "workflows", "tip.yml"),
		filepath.Join("tests", "ci", "tip_probes_test.go"),
	} {
		body := string(mustRead(t, filepath.Join(root, rel)))
		if !strings.Contains(body, "#81450") {
			t.Errorf("%s must cite Go proposal #81450", rel)
		}
		if strings.Contains(body, "#81662") {
			t.Errorf("%s still cites #81662 instead of #81450", rel)
		}
	}
}

func stepHasNonCommentLine(step []string, substr string) bool {
	for _, l := range step {
		if strings.Contains(stripComment(l), substr) {
			return true
		}
	}
	return false
}

func extractHeredocBlock(code, tag string) (string, bool) {
	lines := strings.Split(code, "\n")
	start := -1
	for i, l := range lines {
		if strings.Contains(l, "<<'"+tag+"'") || strings.Contains(l, "<<"+tag) {
			start = i + 1
			break
		}
	}
	if start < 0 {
		return "", false
	}
	for i := start; i < len(lines); i++ {
		if strings.TrimSpace(lines[i]) == tag {
			return strings.Join(lines[start:i], "\n"), true
		}
	}
	return "", false
}

// cgoBindingsVettoolViolations checks that both go-host and go-musl run
// `go vet -vettool=` specifically inside their GOEXPERIMENT=cgobindings vet
// blocks, not only in default mode.
func cgoBindingsVettoolViolations(lines []string) []string {
	var out []string

	hostJob := findWorkflowJob(lines, "go-host")
	if hostJob == "" {
		out = append(out, "go-leading-edge-reusable.yml: missing go-host job")
	} else {
		var foundStep []string
		for _, st := range workflowSteps(strings.Split(hostJob, "\n")) {
			if stepHasNonCommentLine(st, "GOEXPERIMENT: cgobindings") && strings.Contains(stepCode(st), "go vet ./...") {
				foundStep = st
				break
			}
		}
		if foundStep == nil {
			out = append(out, "go-leading-edge-reusable.yml go-host: missing GOEXPERIMENT=cgobindings go vet step")
		} else {
			code := stepCode(foundStep)
			for _, want := range []string{
				`go -C tools/gussetvet run . "$(pwd)/internal/ffi"`,
				"go -C tools/gussetvet build",
				"go vet -vettool=",
			} {
				if !strings.Contains(code, want) {
					out = append(out, "go-leading-edge-reusable.yml go-host cgobindings vet step: missing "+want)
				}
			}
		}
	}

	muslJob := findWorkflowJob(lines, "go-musl")
	if muslJob == "" {
		out = append(out, "go-leading-edge-reusable.yml: missing go-musl job")
	} else {
		var code strings.Builder
		for _, st := range workflowSteps(strings.Split(muslJob, "\n")) {
			code.WriteString(stepCode(st))
		}
		muslCode := code.String()
		_, afterExp, hasExp := strings.Cut(muslCode, "export GOEXPERIMENT=cgobindings")
		if !hasExp {
			out = append(out, "go-leading-edge-reusable.yml go-musl: missing export GOEXPERIMENT=cgobindings")
		} else if block, ok := extractHeredocBlock(afterExp, "BINDINGS_VET"); !ok {
			out = append(out, "go-leading-edge-reusable.yml go-musl: missing BINDINGS_VET block under GOEXPERIMENT=cgobindings")
		} else {
			for _, want := range []string{
				"go vet ./...",
				`go -C tools/gussetvet run . "$(pwd)/internal/ffi"`,
				"go -C tools/gussetvet build",
				"go vet -vettool=",
			} {
				if !strings.Contains(block, want) {
					out = append(out, "go-leading-edge-reusable.yml go-musl BINDINGS_VET: missing "+want)
				}
			}
		}
	}

	return out
}

// goHostStaticcheckViolations checks that go-host ends with a fail-closed
// Staticcheck step guarded by `if: success() || failure()` that sources
// tools/ci/versions.env, installs the pinned staticcheck via `go install`
// (never `tools/ci/lint.sh install`, which rejects macOS and arm64 runners),
// and runs `tools/ci/lint.sh staticcheck`.
func goHostStaticcheckViolations(lines []string) []string {
	const where = "go-leading-edge-reusable.yml go-host: "
	hostJob := findWorkflowJob(lines, "go-host")
	if hostJob == "" {
		return []string{"go-leading-edge-reusable.yml: missing go-host job"}
	}
	var out []string
	steps := workflowSteps(strings.Split(hostJob, "\n"))
	scIdx := -1
	for i, st := range steps {
		code := stepCode(st)
		if strings.Contains(code, "tools/ci/lint.sh install") {
			out = append(out, where+"must not run tools/ci/lint.sh install (install_shellcheck rejects macOS and arm64 runners)")
		}
		if strings.Contains(code, "tools/ci/lint.sh staticcheck") {
			scIdx = i
		}
	}
	if scIdx < 0 {
		return append(out, where+"missing Staticcheck step running tools/ci/lint.sh staticcheck")
	}
	st := steps[scIdx]
	code := stepCode(st)
	if scIdx != len(steps)-1 {
		out = append(out, where+"Staticcheck step must be the final step so export-data failures do not hide earlier results")
	}
	if !stepHasNonCommentLine(st, "if: success() || failure()") {
		out = append(out, where+"Staticcheck step must set if: success() || failure()")
	}
	if stepHasNonCommentLine(st, "continue-on-error: true") {
		out = append(out, where+"Staticcheck step must not set continue-on-error: true")
	}
	if !strings.Contains(code, ". tools/ci/versions.env") && !strings.Contains(code, "source tools/ci/versions.env") {
		out = append(out, where+"Staticcheck step must source tools/ci/versions.env")
	}
	if !strings.Contains(code, "go install") || !strings.Contains(code, "honnef.co/go/tools/cmd/staticcheck@$STATICCHECK_VERSION") {
		out = append(out, where+"Staticcheck step must install honnef.co/go/tools/cmd/staticcheck@$STATICCHECK_VERSION with go install")
	}
	return out
}

func TestPlantedGoLeadingEdgeCgoBindingsVettoolViolationsAreCaught(t *testing.T) {
	const good = `jobs:
  go-host:
    runs-on: ${{ matrix.os }}
    steps:
      - name: Go vet and gussetvet
        run: |
          go vet ./...
          GOWORK=off go -C tools/gussetvet build -o "$GUSSETVET_DIR/gussetvet" .
          go vet -vettool="$GUSSETVET_DIR/gussetvet" ./...
      - name: Go vet and gussetvet under GOEXPERIMENT=cgobindings
        if: success() || failure()
        env:
          GOEXPERIMENT: cgobindings
        run: |
          set -euo pipefail
          go vet ./...
          go -C tools/gussetvet run . "$(pwd)/internal/ffi"
          GUSSETVET_DIR="$(mktemp -d)"
          trap 'rm -rf "$GUSSETVET_DIR"' EXIT
          GOWORK=off go -C tools/gussetvet build -o "$GUSSETVET_DIR/gussetvet" .
          go vet -vettool="$GUSSETVET_DIR/gussetvet" ./...
  go-musl:
    runs-on: ${{ matrix.os }}
    steps:
      - name: Run musl
        run: |
          docker run --rm -i img sh -euo pipefail <<'EOF'
          sh -euo pipefail <<'VET' || rc=1
          go vet ./...
          GOWORK=off go -C tools/gussetvet build -o "$GUSSETVET_DIR/gussetvet" .
          go vet -vettool="$GUSSETVET_DIR/gussetvet" ./...
          VET
          export GOEXPERIMENT=cgobindings
          sh -euo pipefail <<'BINDINGS_VET' || rc=1
          go vet ./...
          go -C tools/gussetvet run . "$(pwd)/internal/ffi"
          GUSSETVET_DIR="$(mktemp -d)"
          trap 'rm -rf "$GUSSETVET_DIR"' EXIT
          GOWORK=off go -C tools/gussetvet build -o "$GUSSETVET_DIR/gussetvet" .
          go vet -vettool="$GUSSETVET_DIR/gussetvet" ./...
          BINDINGS_VET
          EOF
`
	if v := cgoBindingsVettoolViolations(strings.Split(good, "\n")); len(v) != 0 {
		t.Errorf("compliant fixture flagged: %v", v)
	}
	for name, bad := range map[string]string{
		"go-host omits -vettool under cgobindings": strings.Replace(good,
			"          GOWORK=off go -C tools/gussetvet build -o \"$GUSSETVET_DIR/gussetvet\" .\n          go vet -vettool=\"$GUSSETVET_DIR/gussetvet\" ./...\n  go-musl:",
			"  go-musl:", 1),
		"go-host comments out -vettool under cgobindings": strings.Replace(good,
			"          go vet -vettool=\"$GUSSETVET_DIR/gussetvet\" ./...\n  go-musl:",
			"          # go vet -vettool=\"$GUSSETVET_DIR/gussetvet\" ./...\n  go-musl:", 1),
		"go-musl omits -vettool in BINDINGS_VET": strings.Replace(good,
			"          GOWORK=off go -C tools/gussetvet build -o \"$GUSSETVET_DIR/gussetvet\" .\n          go vet -vettool=\"$GUSSETVET_DIR/gussetvet\" ./...\n          BINDINGS_VET",
			"          BINDINGS_VET", 1),
		"go-musl comments out -vettool in BINDINGS_VET": strings.Replace(good,
			"          go vet -vettool=\"$GUSSETVET_DIR/gussetvet\" ./...\n          BINDINGS_VET",
			"          # go vet -vettool=\"$GUSSETVET_DIR/gussetvet\" ./...\n          BINDINGS_VET", 1),
		"go-musl missing BINDINGS_VET block": strings.Replace(good, "BINDINGS_VET", "OTHER_BLOCK", 2),
	} {
		if v := cgoBindingsVettoolViolations(strings.Split(bad, "\n")); len(v) == 0 {
			t.Errorf("%s: planted violation was not caught", name)
		}
	}
}

func TestPlantedGoLeadingEdgeStaticcheckViolationsAreCaught(t *testing.T) {
	const good = `jobs:
  go-host:
    runs-on: ${{ matrix.os }}
    steps:
      - name: Go vet and gussetvet under GOEXPERIMENT=cgobindings
        if: success() || failure()
        env:
          GOEXPERIMENT: cgobindings
        run: |
          go vet ./...
      - name: Staticcheck
        if: success() || failure()
        run: |
          set -euo pipefail
          . tools/ci/versions.env
          echo "toolchain: $(go version) staticcheck: $STATICCHECK_VERSION"
          go install "honnef.co/go/tools/cmd/staticcheck@$STATICCHECK_VERSION"
          tools/ci/lint.sh staticcheck
`
	if v := goHostStaticcheckViolations(strings.Split(good, "\n")); len(v) != 0 {
		t.Errorf("compliant fixture flagged: %v", v)
	}
	for name, bad := range map[string]string{
		"missing staticcheck step": strings.Replace(good, "          tools/ci/lint.sh staticcheck\n", "", 1),
		"commented out staticcheck": strings.Replace(good,
			"          tools/ci/lint.sh staticcheck",
			"          # tools/ci/lint.sh staticcheck", 1),
		"missing versions.env source": strings.Replace(good, "          . tools/ci/versions.env\n", "", 1),
		"missing pinned go install": strings.Replace(good,
			"          go install \"honnef.co/go/tools/cmd/staticcheck@$STATICCHECK_VERSION\"\n", "", 1),
		"uses lint.sh install": strings.Replace(good,
			"          go install \"honnef.co/go/tools/cmd/staticcheck@$STATICCHECK_VERSION\"",
			"          tools/ci/lint.sh install", 1),
		"missing if: success() || failure()": strings.Replace(good,
			"      - name: Staticcheck\n        if: success() || failure()\n",
			"      - name: Staticcheck\n", 1),
		"sets continue-on-error: true": strings.Replace(good,
			"      - name: Staticcheck\n",
			"      - name: Staticcheck\n        continue-on-error: true\n", 1),
		"not final step": good + "      - name: Trailing\n        run: true\n",
	} {
		if v := goHostStaticcheckViolations(strings.Split(bad, "\n")); len(v) == 0 {
			t.Errorf("%s: planted violation was not caught", name)
		}
	}
}
