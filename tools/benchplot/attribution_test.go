package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/gusset/tools/internal/benchfile"
)

// The captions are generated, but two hand-written lines also say which
// toolchain the Linux x86-64 recordings came from. They kept naming Go 1.27.0
// after every file in the directory had been re-recorded on 1.27.5.
func TestHandWrittenLinuxToolchainMatchesRecordings(t *testing.T) {
	root := filepath.Join("..", "..")
	paths, err := filepath.Glob(filepath.Join(root, linuxCrossoverDir, "*.txt"))
	if err != nil || len(paths) == 0 {
		t.Fatalf("no recordings in %s (err %v)", linuxCrossoverDir, err)
	}
	want, host := "", ""
	for _, path := range paths {
		f, err := benchfile.Parse(path)
		if err != nil {
			t.Fatal(err)
		}
		p := extractProvenance(f)
		if want == "" {
			want, host = p.toolchain(), p.Host+" "+p.CPU
		}
		if got := p.toolchain(); got != want {
			t.Errorf("%s was recorded with %s, the others with %s", p.File, got, want)
		}
		// Charts from different hosts are not comparable, and a caption names
		// only its first file's host.
		if got := p.Host + " " + p.CPU; got != host {
			t.Errorf("%s was recorded on %s, the others on %s", p.File, got, host)
		}
	}

	for _, tc := range []struct{ doc, start, end string }{
		{"docs/benchmarks.md", "- **Linux x86-64**", "\n- **"},
		{"docs/choosing.md", "Linux x86-64 crossover, concurrency", "." + "\n"},
	} {
		raw, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(tc.doc)))
		if err != nil {
			t.Fatal(err)
		}
		_, rest, ok := strings.Cut(string(raw), tc.start)
		if !ok {
			t.Errorf("%s: no line starting %q", tc.doc, tc.start)
			continue
		}
		text, _, _ := strings.Cut(rest, tc.end)
		text = strings.ReplaceAll(strings.Join(strings.Fields(text), " "), " / ", ", ")
		if !strings.Contains(text, want) {
			t.Errorf("%s attributes the %s recordings to %q; they were recorded with %s", tc.doc, linuxCrossoverDir, text, want)
		}
	}
}
