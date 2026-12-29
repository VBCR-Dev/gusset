package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/bharathvbcr/gusset/internal/ltostrip"
)

// ltoSource is C that defines sym and carries the LTO section a Rust staticlib's
// std members carry, as this host's objcopy names it.
func ltoSource(sym string) string {
	asm := `.section .llvmbc,\"\",%progbits\n.byte 1,2,3,4\n.text\n`
	if runtime.GOOS == "darwin" {
		asm = `.section __LLVM,__bitcode\n.byte 1,2,3,4\n.text\n`
	}
	return "int " + sym + " = 1;\n__asm__(\"" + asm + "\");\n"
}

func TestStripLTOMain_FileMode(t *testing.T) {
	need(t, "cc", "ar")
	dir := t.TempDir()
	in := archive(t, dir, ltoSource("sym_a"))
	if found, err := ltostrip.Scan(in); err != nil || len(found) == 0 {
		t.Fatalf("setup: the input should carry an LTO section: %v, %v", found, err)
	}
	out := filepath.Join(dir, "out.a")
	if code := stripLTOMain(out, "", []string{in}); code != 0 {
		t.Fatalf("exit %d, want 0", code)
	}
	if found, err := ltostrip.Scan(out); err != nil || len(found) != 0 {
		t.Errorf("the output still carries LTO sections: %v, %v", found, err)
	}
	if found, _ := ltostrip.Scan(in); len(found) == 0 {
		t.Error("the input was modified; -o must leave it alone")
	}
}

func TestStripLTOMain_TreeModeRewritesInPlace(t *testing.T) {
	need(t, "cc", "ar")
	root := t.TempDir()
	nested := filepath.Join(root, "build", "pkg", "out")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	a := archive(t, nested, ltoSource("sym_a"))
	if code := stripLTOMain("", root, nil); code != 0 {
		t.Fatalf("exit %d, want 0", code)
	}
	if found, err := ltostrip.Scan(a); err != nil || len(found) != 0 {
		t.Errorf("the archive under the tree still carries LTO sections: %v, %v", found, err)
	}
}

// Anything that is not exactly one of the two modes is a usage error, never a
// silent no-op.
func TestStripLTOMain_UsageErrors(t *testing.T) {
	dir := t.TempDir()
	for name, c := range map[string]struct {
		out, tree string
		args      []string
	}{
		"nothing":             {},
		"output but no input": {out: filepath.Join(dir, "o.a")},
		"tree and output":     {out: filepath.Join(dir, "o.a"), tree: dir},
		"tree and an input":   {tree: dir, args: []string{"in.a"}},
		"two inputs":          {out: filepath.Join(dir, "o.a"), args: []string{"a.a", "b.a"}},
	} {
		if code := stripLTOMain(c.out, c.tree, c.args); code != 2 {
			t.Errorf("%s: exit %d, want 2", name, code)
		}
	}
}

func TestStageArchive_StripsCleansVerifiesAndHashes(t *testing.T) {
	need(t, "cc", "ar")
	dir := t.TempDir()
	in := archive(t, dir, ltoSource("stage_sym"))
	inBefore, err := os.ReadFile(in)
	if err != nil {
		t.Fatal(err)
	}

	stageDir := filepath.Join(dir, "staged")
	if err := os.MkdirAll(stageDir, 0o755); err != nil {
		t.Fatal(err)
	}
	stale := filepath.Join(stageDir, "libstale.a")
	if err := os.WriteFile(stale, []byte("stale archive"), 0o644); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(stageDir, "libgusset.a")

	digest, err := stageArchive(context.Background(), in, out)
	if err != nil {
		t.Fatalf("stageArchive: %v", err)
	}
	if len(digest) != 64 {
		t.Fatalf("digest = %q (len %d), want 64 hex chars", digest, len(digest))
	}
	if _, err := os.Stat(stale); err == nil {
		t.Error("stale file in staging directory was not cleaned")
	}
	stagedBytes, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	wantDigest := fmt.Sprintf("%x", sha256.Sum256(stagedBytes))
	if digest != wantDigest {
		t.Errorf("digest = %s, want %s", digest, wantDigest)
	}
	if found, err := ltostrip.Scan(out); err != nil || len(found) != 0 {
		t.Errorf("staged archive carries LTO sections: %v (err=%v)", found, err)
	}
	inAfter, err := os.ReadFile(in)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(inBefore, inAfter) {
		t.Error("stageArchive mutated its input archive")
	}
}

func TestStageArchive_FailedStripLeavesNothingToLink(t *testing.T) {
	need(t, "cc", "ar")
	dir := t.TempDir()
	in := archive(t, dir, ltoSource("stage_fail_sym"))
	stageDir := filepath.Join(dir, "staged")
	out := filepath.Join(stageDir, "libgusset.a")
	if err := os.MkdirAll(stageDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(out, []byte("previous build"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OBJCOPY", filepath.Join(dir, "no-such-objcopy"))
	if _, err := stageArchive(context.Background(), in, out); err == nil || !strings.Contains(err.Error(), "no-such-objcopy") {
		t.Fatalf("stageArchive with missing objcopy: err = %v, want error naming no-such-objcopy", err)
	}
	if _, err := os.Stat(out); err == nil {
		t.Error("failed stageArchive left a stale archive in the staging directory")
	}
}

func TestStageMain_UsageAndSafetyErrors(t *testing.T) {
	dir := t.TempDir()
	if code := stageMain("", []string{"in.a"}, io.Discard, io.Discard, func(io.Writer) {}); code != 2 {
		t.Errorf("missing -o: exit %d, want 2", code)
	}
	if code := stageMain(filepath.Join(dir, "staged", "libgusset.a"), nil, io.Discard, io.Discard, func(io.Writer) {}); code != 2 {
		t.Errorf("missing input: exit %d, want 2", code)
	}
	if code := stageMain(filepath.Join(dir, "staged", "libgusset.a"), []string{"a.a", "b.a"}, io.Discard, io.Discard, func(io.Writer) {}); code != 2 {
		t.Errorf("two inputs: exit %d, want 2", code)
	}
	// Refusing to stage into the directory containing the input archive.
	in := filepath.Join(dir, "libin.a")
	if err := os.WriteFile(in, []byte("nonempty"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := stageArchive(context.Background(), in, filepath.Join(dir, "libout.a")); err == nil || !strings.Contains(err.Error(), "resides inside staging directory") {
		t.Errorf("staging into input dir: err = %v, want refusal", err)
	}
}

// Staging empties its directory first, so an input stored there must be refused
// however it is named: the literal path comparison cannot see through symlinks.
func TestStageArchive_RefusesAnInputAliasedIntoTheStagingDir(t *testing.T) {
	for name, tc := range map[string]struct {
		link, target string // a symlink made under the test directory
		in, out      string
	}{
		"staging directory is a symlink":    {"link", "real", "real/libgusset.a", "link/libgusset.a"},
		"staging directory below a symlink": {"link", ".", "real/libgusset.a", "link/real/libgusset.a"},
		"input is a symlink":                {"in.a", "real/libgusset.a", "in.a", "real/libgusset.a"},
		"input below a symlink":             {"link", "real/sub", "link/deep.a", "real/libgusset.a"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			at := func(p string) string { return filepath.Join(dir, filepath.FromSlash(p)) }
			if err := os.MkdirAll(at("real/sub"), 0o755); err != nil {
				t.Fatal(err)
			}
			archives := []string{at("real/libgusset.a"), at("real/sub/deep.a")}
			for _, a := range archives {
				if err := os.WriteFile(a, []byte("nonempty"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Symlink(filepath.FromSlash(tc.target), at(tc.link)); err != nil {
				t.Fatal(err)
			}
			_, err := stageArchive(context.Background(), at(tc.in), at(tc.out))
			if err == nil || !strings.Contains(err.Error(), "resides inside staging directory") {
				t.Errorf("err = %v, want refusal", err)
			}
			for _, a := range archives {
				if _, err := os.Stat(a); err != nil {
					t.Errorf("the refused run deleted a file: %v", err)
				}
			}
		})
	}
}

// Symlinks that do not lead into the staging directory still stage.
func TestStageArchive_StagesASymlinkedInputFromElsewhere(t *testing.T) {
	need(t, "cc", "ar")
	dir := t.TempDir()
	in := archive(t, dir, ltoSource("stage_link_sym"))
	link := filepath.Join(dir, "in.a")
	if err := os.Symlink(in, link); err != nil {
		t.Fatal(err)
	}
	stageDir := filepath.Join(dir, "staged")
	if err := os.MkdirAll(stageDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := stageArchive(context.Background(), link, filepath.Join(stageDir, "libgusset.a")); err != nil {
		t.Fatalf("stageArchive: %v", err)
	}
	if _, err := os.Stat(in); err != nil {
		t.Errorf("input gone: %v", err)
	}

	// Cleaning removes a link the input's name leads through, not the input.
	hop := filepath.Join(stageDir, "hop.a")
	if err := os.Symlink(in, hop); err != nil {
		t.Fatal(err)
	}
	chained := filepath.Join(dir, "chained.a")
	if err := os.Symlink(hop, chained); err != nil {
		t.Fatal(err)
	}
	if _, err := stageArchive(context.Background(), chained, filepath.Join(stageDir, "libgusset.a")); err != nil {
		t.Errorf("stageArchive through a link in the staging directory: %v", err)
	}
}

func TestStripLTOMain_DashPrefixedRelativeOutputDir(t *testing.T) {
	need(t, "cc", "ar")
	dir := t.TempDir()
	in := archive(t, dir, ltoSource("sym_a"))
	t.Chdir(dir)

	if err := os.MkdirAll("--inert-opt-dir", 0o755); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join("--inert-opt-dir", "out.a")
	if code := stripLTOMain(out, "", []string{filepath.Base(in)}); code != 0 {
		t.Fatalf("exit %d, want 0", code)
	}
	if found, err := ltostrip.Scan(out); err != nil || len(found) != 0 {
		t.Fatalf("Scan(%q) = %v, %v; want clean", out, found, err)
	}
}
