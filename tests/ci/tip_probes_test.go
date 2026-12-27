package ci_test

import (
	"path/filepath"
	"strings"
	"testing"
)

// TestTipWorkflowRunsProcmemAndCgoBindingsChecks ensures the weekly Go tip
// workflow delegates to go-leading-edge-reusable.yml, which enforces the Go
// 1.28 /debug/pprof/procmem probe and runs go vet, gussetvet, and unit tests
// under GOEXPERIMENT=cgobindings (Go proposal #81450).
func TestTipWorkflowRunsProcmemAndCgoBindingsChecks(t *testing.T) {
	root := moduleRoot(t)
	tip := string(mustRead(t, filepath.Join(root, ".github", "workflows", "tip.yml")))
	if !strings.Contains(tip, "uses: ./.github/workflows/go-leading-edge-reusable.yml") {
		t.Error("tip.yml does not call ./.github/workflows/go-leading-edge-reusable.yml")
	}
	reusable := string(mustRead(t, filepath.Join(root, ".github", "workflows", "go-leading-edge-reusable.yml")))
	for _, want := range []string{
		"GUSSET_REQUIRE_PROCMEM_PROFILE: '1'",
		"GOEXPERIMENT: cgobindings",
		"go vet ./...",
		"go -C tools/gussetvet run .",
	} {
		if !strings.Contains(reusable, want) {
			t.Errorf("go-leading-edge-reusable.yml is missing %q", want)
		}
	}
}
