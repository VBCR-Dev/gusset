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
