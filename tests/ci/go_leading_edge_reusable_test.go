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

	if hostBody, exists := reusableJobs["go-host"]; exists {
		for _, want := range []string{
			"aarch64-apple-darwin",
			"x86_64-apple-darwin",
			"arch -x86_64 /usr/bin/true",
			"rustup target add x86_64-apple-darwin",
			`-exec "arch -x86_64"`,
		} {
			if !strings.Contains(hostBody, want) {
				t.Errorf("go-leading-edge-reusable.yml job go-host is missing Rosetta requirement %q", want)
			}
		}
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
