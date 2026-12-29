package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"debug/elf"
	"debug/macho"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/bharathvbcr/gusset/internal/ltostrip"
	"github.com/bharathvbcr/gusset/tools/internal/cliexit"
)

// stripLTOMain runs `gussetseal -strip-lto`: either -o OUT.a IN.a, or -tree DIR.
// It returns the process exit code.
func stripLTOMain(out, tree string, args []string) int {
	return stripLTOMainIO(out, tree, args, os.Stdout, os.Stderr, func(w io.Writer) {
		fmt.Fprintln(w, "usage: gussetseal -strip-lto -o OUT.a IN.a")
		fmt.Fprintln(w, "       gussetseal -strip-lto -tree DIR")
	})
}

func stripLTOMainIO(out, tree string, args []string, stdout, stderr io.Writer, usage func(io.Writer)) int {
	ctx, cancel := context.WithTimeout(context.Background(), toolTimeout)
	defer cancel()
	switch {
	case tree != "" && out == "" && len(args) == 0:
		n, err := ltostrip.StripTree(ctx, tree)
		if err != nil {
			fmt.Fprintf(stderr, "gussetseal: %v\n", err)
			return cliexit.Failed
		}
		fmt.Fprintf(stdout, "gussetseal: stripped LTO sections from %d archive(s) under %s\n", n, tree)
		return cliexit.Clean
	case tree == "" && out != "" && len(args) == 1:
		res, err := ltostrip.Strip(ctx, args[0], out)
		if err != nil {
			fmt.Fprintf(stderr, "gussetseal: %v\n", err)
			return cliexit.Failed
		}
		fmt.Fprintf(stdout, "gussetseal: wrote %s: removed %v from %d of %d members\n", out, res.Removed, res.Stripped, res.Members)
		return cliexit.Clean
	}
	if usage != nil {
		usage(stderr)
	}
	return cliexit.Usage
}

// stageMain runs `gussetseal -stage -o DIR/OUT.a IN.a`: cleans DIR, strips LTO
// sections from IN.a into DIR/OUT.a, verifies every file in DIR with
// ltostrip.Scan, and prints the staged archive's SHA-256 digest to stdout.
func stageMain(out string, args []string, stdout, stderr io.Writer, usage func(io.Writer)) int {
	if out == "" || len(args) != 1 {
		usage(stderr)
		return cliexit.Usage
	}
	ctx, cancel := context.WithTimeout(context.Background(), toolTimeout)
	defer cancel()
	digest, err := stageArchive(ctx, args[0], out)
	if err != nil {
		fmt.Fprintf(stderr, "gussetseal: %v\n", err)
		return cliexit.Failed
	}
	fmt.Fprintln(stdout, digest)
	return cliexit.Clean
}

// stageArchive copies in into a clean staging directory at filepath.Dir(out),
// strips disallowed LTO sections, verifies the staging directory with
// ltostrip.Scan, and returns the 64-character lowercase hex SHA-256 digest of
// the staged archive. It never modifies in.
func stageArchive(ctx context.Context, in, out string) (string, error) {
	info, err := os.Stat(in)
	if err != nil {
		return "", err
	}
	if info.IsDir() {
		return "", fmt.Errorf("%s is a directory, want an archive file", in)
	}
	if info.Size() == 0 {
		return "", fmt.Errorf("%s is empty", in)
	}

	dir := filepath.Dir(out)
	absIn, err := filepath.Abs(in)
	if err != nil {
		return "", err
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	absTmp, _ := filepath.Abs(os.TempDir())
	if dir == "." || absDir == string(filepath.Separator) || (absTmp != "" && absDir == absTmp) {
		return "", fmt.Errorf("refusing to clean unsafe staging directory %q; place the staged archive in a dedicated subdirectory", dir)
	}
	// Strip reads the resolved path: cleaning may remove a link in leads through.
	resolvedIn, err := filepath.EvalSymlinks(absIn)
	if err != nil {
		return "", err
	}
	inside, err := storedUnder(resolvedIn, absDir)
	if err != nil {
		return "", err
	}
	if inside || sameOrInside(absIn, absDir) {
		return "", fmt.Errorf("input archive %s resides inside staging directory %s; staging requires a separate clean directory", in, dir)
	}

	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("cannot create staging directory %s: %w", dir, err)
	}
	if err := cleanDir(dir); err != nil {
		return "", fmt.Errorf("cannot clean staging directory %s: %w", dir, err)
	}

	if _, err := ltostrip.Strip(ctx, resolvedIn, out); err != nil {
		return "", fmt.Errorf("staging %s: %w", in, err)
	}

	if err := localizeUniFFISymbols(ctx, out); err != nil {
		_ = os.Remove(out)
		return "", fmt.Errorf("staging %s: %w", in, err)
	}

	if err := verifyStagedDir(dir); err != nil {
		_ = os.Remove(out)
		return "", fmt.Errorf("staged directory %s failed verification: %w", dir, err)
	}

	data, err := os.ReadFile(out)
	if err != nil {
		return "", fmt.Errorf("cannot read staged archive %s: %w", out, err)
	}
	return fmt.Sprintf("%x", sha256.Sum256(data)), nil
}

// sameOrInside reports whether path equals dir or sits underneath dir.
func sameOrInside(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

// storedUnder reports whether path, which holds no symlink, is stored under dir.
// Directories are compared by identity, so an alias of dir counts, whether a
// symlink, a bind mount or another letter case.
func storedUnder(path, dir string) (bool, error) {
	dirInfo, err := os.Stat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil // nothing to clean yet
	}
	if err != nil {
		return false, err
	}
	for p := filepath.Dir(path); ; p = filepath.Dir(p) {
		info, err := os.Stat(p)
		if err != nil {
			return false, err
		}
		if os.SameFile(info, dirInfo) {
			return true, nil
		}
		if p == filepath.Dir(p) {
			return false, nil
		}
	}
}

// cleanDir removes every entry inside dir without removing dir itself.
func cleanDir(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if err := os.RemoveAll(filepath.Join(dir, e.Name())); err != nil {
			return err
		}
	}
	return nil
}

// verifyStagedDir walks dir and runs ltostrip.Scan on every regular file,
// failing if any file cannot be inspected or carries a disallowed LTO section.
func verifyStagedDir(dir string) error {
	var scanned int
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		scanned++
		findings, err := ltostrip.Scan(path)
		if err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		if len(findings) > 0 {
			var parts []string
			for _, f := range findings {
				parts = append(parts, f.String())
			}
			return fmt.Errorf("%s still carries LTO sections: %s", path, strings.Join(parts, ", "))
		}
		return nil
	})
	if err != nil {
		return err
	}
	if scanned == 0 {
		return errors.New("staging directory is empty")
	}
	return nil
}

func isUpstreamUniFFISymbol(name string) bool {
	trimmed := strings.TrimPrefix(name, "_")
	return strings.HasPrefix(trimmed, "uniffi_") ||
		strings.HasPrefix(trimmed, "ffi_") ||
		strings.HasPrefix(trimmed, "UNIFFI_META")
}

// findLeakedUniFFIGlobals scans every object member of archivePath and returns
// any defined global symbols belonging to upstream UniFFI C scaffolding
// (uniffi_*, ffi_*, UNIFFI_META*).
func findLeakedUniFFIGlobals(archivePath string) ([]string, error) {
	members, err := ltostrip.ReadArchive(archivePath)
	if err != nil {
		return nil, err
	}
	var leaked []string
	for _, m := range members {
		if bytes.HasPrefix(m.Data, []byte("\x7fELF")) {
			f, err := elf.NewFile(bytes.NewReader(m.Data))
			if err != nil {
				return nil, fmt.Errorf("read ELF member %s: %w", m.Name, err)
			}
			syms, err := f.Symbols()
			_ = f.Close()
			if err != nil && !errors.Is(err, elf.ErrNoSymbols) {
				return nil, fmt.Errorf("read ELF symbols in %s: %w", m.Name, err)
			}
			for _, s := range syms {
				bind := elf.ST_BIND(s.Info)
				if s.Section != elf.SHN_UNDEF && (bind == elf.STB_GLOBAL || bind == elf.STB_WEAK) && isUpstreamUniFFISymbol(s.Name) {
					leaked = append(leaked, s.Name)
				}
			}
		} else if len(m.Data) >= 4 {
			if f, err := macho.NewFile(bytes.NewReader(m.Data)); err == nil {
				if f.Symtab != nil {
					for _, s := range f.Symtab.Syms {
						const nExt = 0x01
						const nType = 0x0e
						const nSect = 0x0e
						if (s.Type&nExt) != 0 && (s.Type&nType) == nSect && isUpstreamUniFFISymbol(s.Name) {
							leaked = append(leaked, s.Name)
						}
					}
				}
				_ = f.Close()
			}
		}
	}
	return leaked, nil
}

// localizeUniFFISymbols localizes any upstream UniFFI per-function C export
// symbols (uniffi_*, ffi_*, UNIFFI_META*) in the staged archive so they cannot
// leak into the linked Go binary or violate Gusset's 17-symbol C ABI (R1/R5).
func localizeUniFFISymbols(ctx context.Context, archivePath string) error {
	leaked, err := findLeakedUniFFIGlobals(archivePath)
	if err != nil {
		return fmt.Errorf("scan UniFFI symbols: %w", err)
	}
	if len(leaked) == 0 {
		return nil
	}
	tool, err := ltostrip.FindTool(ctx)
	if err != nil {
		return fmt.Errorf("localize %d upstream UniFFI symbol(s): %w", len(leaked), err)
	}
	absArchive, err := ltostrip.ToolPath(archivePath)
	if err != nil {
		return err
	}
	args := []string{
		"--wildcard",
		"--localize-symbol=uniffi_*",
		"--localize-symbol=ffi_*",
		"--localize-symbol=UNIFFI_META*",
		"--localize-symbol=_uniffi_*",
		"--localize-symbol=_ffi_*",
		"--localize-symbol=_UNIFFI_META*",
		absArchive,
	}
	cmd := exec.CommandContext(ctx, tool, args...)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%s failed localizing UniFFI symbols: %w\n%s", tool, err, strings.TrimSpace(string(out)))
	}
	remaining, err := findLeakedUniFFIGlobals(archivePath)
	if err != nil {
		return fmt.Errorf("re-verify UniFFI symbols: %w", err)
	}
	if len(remaining) > 0 {
		sample := remaining
		if len(sample) > maxReported {
			sample = sample[:maxReported]
		}
		return fmt.Errorf("staged archive still exports %d upstream UniFFI symbol(s): %s", len(remaining), strings.Join(sample, ", "))
	}
	return nil
}
