package main_test

import (
	"os/exec"
	"slices"
	"strings"
	"testing"
)

// TestParityCgoCallsOutsideExportList: both modes report the same missing
// directives on C calls that are not Gusset exports, and C.malloc once, under
// its source name and not cmd/cgo's _CMalloc.
func TestParityCgoCallsOutsideExportList(t *testing.T) {
	if out, err := exec.Command("go", "env", "CGO_ENABLED").Output(); err != nil || strings.TrimSpace(string(out)) != "1" {
		t.Skip("cgo is disabled")
	}
	mod := makeVetModule(t, map[string]string{
		"go.mod": "module example.com/paritycgo\n\ngo 1.27\n",
		"p/probe.go": `package p

/*
#include <stdlib.h>
#include <unistd.h>
static int local_fn(void) { return 1; }
*/
import "C"

func F() int {
	_ = C.malloc(8)
	_ = C.getpid()
	return int(C.local_fn())
}
`,
	})
	bin := getGussetvetBin(t)

	cli := exec.Command(bin, "./...")
	cli.Dir = mod
	cliOut, err := cli.CombinedOutput()
	if err == nil {
		t.Fatalf("CLI exited 0:\n%s", cliOut)
	}
	vet := exec.Command("go", "vet", "-vettool="+bin, "./...")
	vet.Dir = mod
	vetOut, err := vet.CombinedOutput()
	if err == nil {
		t.Fatalf("vettool exited 0:\n%s", vetOut)
	}

	var want []string
	for _, sym := range []string{"malloc", "getpid", "local_fn"} {
		want = append(want, "#cgo nocallback "+sym, "#cgo noescape "+sym)
	}
	slices.Sort(want)
	for mode, out := range map[string]string{"CLI": string(cliOut), "vettool": string(vetOut)} {
		if got := missingDirectives(out); !slices.Equal(got, want) {
			t.Errorf("%s: missing directives = %q, want %q\n%s", mode, got, want, out)
		}
	}
}

func missingDirectives(out string) []string {
	var got []string
	for line := range strings.Lines(out) {
		if _, rest, ok := strings.Cut(line, "missing '"); ok {
			directive, _, _ := strings.Cut(rest, "'")
			got = append(got, directive)
		}
	}
	slices.Sort(got)
	return got
}

// TestCLIWarnsOnTypeErrors: a package that does not type-check is still
// checked, but the CLI says that the typed checks had partial information.
func TestCLIWarnsOnTypeErrors(t *testing.T) {
	mod := makeVetModule(t, map[string]string{
		"go.mod":      "module example.com/broken\n\ngo 1.27\n",
		"p/broken.go": "package p\n\nimport \"example.com/broken/missing\"\n\nvar X = missing.Y\n",
		"q/ok.go":     "package q\n\nvar X = 1\n",
	})
	_, stderr, _ := runGussetvet(t, mod+"/...")
	if n := strings.Count(stderr, "load or type error"); n != 1 || !strings.Contains(stderr, "/p has ") {
		t.Fatalf("want one type-error warning, for p only; stderr:\n%s", stderr)
	}
}
