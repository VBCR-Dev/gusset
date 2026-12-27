package ci_test

import (
	"strings"
	"testing"
)

// findWorkflowJob returns the raw text of the named job in a workflow, or ""
// if no job with that id exists.
func findWorkflowJob(lines []string, id string) string {
	for _, job := range splitJobs(lines) {
		jl := strings.Split(job, "\n")
		if jobName(jl) == id {
			return job
		}
	}
	return ""
}

// rustLeadingEdgeArm64Violations checks that rust-leading-edge in
// leading-edge.yml runs on ubuntu-24.04-arm (aarch64-unknown-linux-gnu)
// alongside ubuntu-latest and macos-latest across beta and nightly channels.
func rustLeadingEdgeArm64Violations(lines []string) []string {
	job := findWorkflowJob(lines, "rust-leading-edge")
	if job == "" {
		return []string{"leading-edge.yml: missing rust-leading-edge job"}
	}
	var out []string
	for _, want := range []string{"ubuntu-latest", "ubuntu-24.04-arm", "macos-latest", "beta", "nightly"} {
		if !strings.Contains(job, want) {
			out = append(out, "leading-edge.yml rust-leading-edge: missing "+want)
		}
	}
	return out
}

func TestLeadingEdgeRustGlibcCoversArm64(t *testing.T) {
	lines := workflows(t)["leading-edge.yml"]
	for _, v := range rustLeadingEdgeArm64Violations(lines) {
		t.Error(v)
	}
}

func TestPlantedLeadingEdgeRustGlibcArm64ViolationIsCaught(t *testing.T) {
	const good = `jobs:
  rust-leading-edge:
    runs-on: ${{ matrix.os }}
    strategy:
      matrix:
        os: [ubuntu-latest, ubuntu-24.04-arm, macos-latest]
        channel: [beta, nightly]
    steps:
      - run: true
`
	if v := rustLeadingEdgeArm64Violations(strings.Split(good, "\n")); len(v) != 0 {
		t.Errorf("compliant fixture flagged: %v", v)
	}
	missingArm := strings.Replace(good, ", ubuntu-24.04-arm", "", 1)
	if v := rustLeadingEdgeArm64Violations(strings.Split(missingArm, "\n")); len(v) == 0 {
		t.Error("missing ubuntu-24.04-arm was not caught")
	}
}

// rustLeadingEdgeMuslViolations checks that rust-leading-edge-musl runs across
// ubuntu-latest and ubuntu-24.04-arm for beta and nightly via host checkout +
// docker run (no job-level Alpine container), propagates GUSSET_* env vars via
// --env-file, verifies both x86_64 and aarch64 rustup-init checksums, and runs
// a dynamic musl pass with -C target-feature=-crt-static.
func rustLeadingEdgeMuslViolations(lines []string) []string {
	job := findWorkflowJob(lines, "rust-leading-edge-musl")
	if job == "" {
		return []string{"leading-edge.yml: missing rust-leading-edge-musl job"}
	}
	var out []string
	if strings.Contains(job, "\n    container:") {
		out = append(out, "leading-edge.yml rust-leading-edge-musl: must not use a job-level container (use docker run from the host runner)")
	}
	for _, want := range []string{
		"ubuntu-latest",
		"ubuntu-24.04-arm",
		"beta",
		"nightly",
		"docker run",
		"--env-file",
		"RUSTUP_INIT_SHA256_X86_64_MUSL",
		"RUSTUP_INIT_SHA256_AARCH64_MUSL",
	} {
		if !strings.Contains(job, want) {
			out = append(out, "leading-edge.yml rust-leading-edge-musl: missing "+want)
		}
	}
	// Comment-stripped: the job describes the dynamic pass in prose too.
	var code strings.Builder
	for _, st := range workflowSteps(strings.Split(job, "\n")) {
		code.WriteString(stepCode(st))
	}
	if !strings.Contains(code.String(), "-C target-feature=-crt-static") {
		out = append(out, "leading-edge.yml rust-leading-edge-musl: missing -C target-feature=-crt-static")
	}
	return out
}

func TestLeadingEdgeRustMuslCoversArm64AndDynamicLinkage(t *testing.T) {
	lines := workflows(t)["leading-edge.yml"]
	for _, v := range rustLeadingEdgeMuslViolations(lines) {
		t.Error(v)
	}
}

func TestPlantedLeadingEdgeRustMuslViolationsAreCaught(t *testing.T) {
	const good = `jobs:
  rust-leading-edge-musl:
    runs-on: ${{ matrix.os }}
    strategy:
      matrix:
        os: [ubuntu-latest, ubuntu-24.04-arm]
        channel: [beta, nightly]
    steps:
      - run: |
          docker run --rm -i --env-file /tmp/gusset.env img sh <<'EOF'
          echo "$RUSTUP_INIT_SHA256_X86_64_MUSL"
          echo "$RUSTUP_INIT_SHA256_AARCH64_MUSL"
          export RUSTFLAGS="-C force-frame-pointers=yes -C target-feature=-crt-static"
          EOF
`
	if v := rustLeadingEdgeMuslViolations(strings.Split(good, "\n")); len(v) != 0 {
		t.Errorf("compliant fixture flagged: %v", v)
	}
	for name, bad := range map[string]string{
		"missing arm64":          strings.Replace(good, ", ubuntu-24.04-arm", "", 1),
		"missing -crt-static":    strings.Replace(good, " -C target-feature=-crt-static", "", 1),
		"-crt-static in prose":   strings.Replace(good, "export RUSTFLAGS=", "# export RUSTFLAGS=", 1),
		"missing aarch64 sha256": strings.Replace(good, "RUSTUP_INIT_SHA256_AARCH64_MUSL", "OTHER", 1),
		"missing --env-file":     strings.Replace(good, "--env-file /tmp/gusset.env ", "", 1),
		"job-level container":    strings.Replace(good, "    strategy:\n", "    container: golang:1.27-alpine\n    strategy:\n", 1),
	} {
		if v := rustLeadingEdgeMuslViolations(strings.Split(bad, "\n")); len(v) == 0 {
			t.Errorf("%s: planted violation was not caught", name)
		}
	}
}

// goMuslLeadingEdgeViolations checks that go-musl, the reusable job behind
// go-rc-musl and go-tip-musl, runs across ubuntu-latest and ubuntu-24.04-arm via
// host checkout + docker run (no job-level Alpine container), propagates
// GUSSET_* env vars via --env-file, verifies both x86_64 and aarch64 rustup-init
// checksums, and selects both amd64 and arm64 Go RC archives.
// TestGoLeadingEdgeReusableWorkflowContract checks that both callers use it.
func goMuslLeadingEdgeViolations(lines []string) []string {
	const where = "go-leading-edge-reusable.yml go-musl: "
	job := findWorkflowJob(lines, "go-musl")
	if job == "" {
		return []string{"go-leading-edge-reusable.yml: missing go-musl job"}
	}
	var out []string
	if strings.Contains(job, "\n    container:") {
		out = append(out, where+"must not use a job-level container (use docker run from the host runner)")
	}
	for _, want := range []string{
		"ubuntu-latest",
		"ubuntu-24.04-arm",
		"docker run",
		"--env-file",
		"RUSTUP_INIT_SHA256_X86_64_MUSL",
		"RUSTUP_INIT_SHA256_AARCH64_MUSL",
		"GO_ARCH=amd64",
		"GO_ARCH=arm64",
	} {
		if !strings.Contains(job, want) {
			out = append(out, where+"missing "+want)
		}
	}
	return out
}

func TestLeadingEdgeGoMuslCoversArm64WithDockerRun(t *testing.T) {
	lines := workflows(t)["go-leading-edge-reusable.yml"]
	for _, v := range goMuslLeadingEdgeViolations(lines) {
		t.Error(v)
	}
}

func TestPlantedLeadingEdgeGoMuslViolationsAreCaught(t *testing.T) {
	const good = `jobs:
  go-musl:
    runs-on: ${{ matrix.os }}
    strategy:
      matrix:
        os: [ubuntu-latest, ubuntu-24.04-arm]
    steps:
      - run: |
          docker run --rm -i --env-file /tmp/gusset.env img sh <<'EOF'
          echo "$RUSTUP_INIT_SHA256_X86_64_MUSL"
          GO_ARCH=amd64
          echo "$RUSTUP_INIT_SHA256_AARCH64_MUSL"
          GO_ARCH=arm64
          EOF
`
	if v := goMuslLeadingEdgeViolations(strings.Split(good, "\n")); len(v) != 0 {
		t.Errorf("compliant fixture flagged: %v", v)
	}
	for name, bad := range map[string]string{
		"missing arm64":            strings.Replace(good, ", ubuntu-24.04-arm", "", 1),
		"missing arm64 go archive": strings.Replace(good, "GO_ARCH=arm64", "GO_ARCH=amd64", 1),
		"missing aarch64 sha256":   strings.Replace(good, "RUSTUP_INIT_SHA256_AARCH64_MUSL", "OTHER", 1),
		"missing --env-file":       strings.Replace(good, "--env-file /tmp/gusset.env ", "", 1),
		"job-level container":      strings.Replace(good, "    strategy:\n", "    container: golang:1.27-alpine\n    strategy:\n", 1),
	} {
		if v := goMuslLeadingEdgeViolations(strings.Split(bad, "\n")); len(v) == 0 {
			t.Errorf("%s: planted violation was not caught", name)
		}
	}
}

// jobIfMatrixViolations reports every job-level `if:` that reads the matrix
// context. GitHub does not provide matrix there and rejects the whole workflow
// file, and no pull request check runs the scheduled workflows to notice.
func jobIfMatrixViolations(name string, lines []string) []string {
	var out []string
	for _, job := range splitJobs(lines) {
		jl := strings.Split(job, "\n")
		if cond, _ := jobKey(jl, "if"); strings.Contains(cond, "matrix.") {
			out = append(out, name+" "+jobName(jl)+": job-level if uses the matrix context, which GitHub rejects")
		}
	}
	return out
}

func TestNoJobLevelIfReadsTheMatrix(t *testing.T) {
	for name, lines := range workflows(t) {
		for _, v := range jobIfMatrixViolations(name, lines) {
			t.Error(v)
		}
	}
	planted := "jobs:\n  go-host:\n    if: inputs.target == matrix.os\n    runs-on: ${{ matrix.os }}\n    steps:\n      - if: matrix.os == 'x'\n        run: true\n"
	if v := jobIfMatrixViolations("planted.yml", strings.Split(planted, "\n")); len(v) != 1 {
		t.Errorf("planted job-level matrix if: got %v, want one violation", v)
	}
}
