package ci_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// A changed GUSSET_ABI_VERSION needs a breaking-change marker; a Go test that
// only names the constant does not.
func TestCommitLintBreakingSurface(t *testing.T) {
	script, err := filepath.Abs("../../tools/ci/commit_lint.sh")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, file, body, subject string
		ok                        bool
	}{
		{"bumped in Rust", "mod.rs", "pub const GUSSET_ABI_VERSION: u32 = 4;\n", "feat: x", false},
		{"bumped in the header", "gusset.h", "#define GUSSET_ABI_VERSION 4\n", "feat: x", false},
		{"named in Go", "ffi.go", "package x\n\nvar v = C.GUSSET_ABI_VERSION\n", "feat: x", false},
		{"bumped with a marker", "mod.rs", "pub const GUSSET_ABI_VERSION: u32 = 4;\n", "feat!: x", true},
		{"named in a Go test", "x_test.go", "package x\n\n// see GUSSET_ABI_VERSION\n", "feat: x", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			git := func(args ...string) {
				t.Helper()
				cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.invalid", "-c", "commit.gpgsign=false"}, args...)...)
				cmd.Dir = dir
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("git %v: %v\n%s", args, err, out)
				}
			}
			git("init", "-q")
			git("commit", "-q", "--allow-empty", "-m", "chore: base")
			if err := os.WriteFile(filepath.Join(dir, tc.file), []byte(tc.body), 0o644); err != nil {
				t.Fatal(err)
			}
			git("add", "-A")
			git("commit", "-q", "-m", tc.subject)
			cmd := exec.Command("bash", script, "HEAD~1", "HEAD")
			cmd.Dir = dir
			cmd.Env = append(os.Environ(), "PR_TITLE=")
			out, err := cmd.CombinedOutput()
			if (err == nil) != tc.ok {
				t.Fatalf("err = %v, want ok = %v:\n%s", err, tc.ok, out)
			}
			if !tc.ok && !strings.Contains(string(out), "breaking surface changed (GUSSET_ABI_VERSION)") {
				t.Errorf("refused for another reason:\n%s", out)
			}
		})
	}
}
