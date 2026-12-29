package ci_test

import (
	"fmt"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// specs/001-*/contracts/abi-exports.md restates the ABI version and the export
// list. Nothing read it, and its heading said version 2 after the ABI moved to 3.

const abiExportsDoc = "../../specs/001-in-process-runtime-contract/contracts/abi-exports.md"

var (
	docAbiVersion  = regexp.MustCompile(`(?m)^# .*\(ABI layout version (\d+)\)\s*$`)
	docExportCount = regexp.MustCompile(`(?m)^## Exports \(exactly (\d+)\)\s*$`)
	docExportRow   = regexp.MustCompile("(?m)^\\|\\s*`([a-z0-9_]+)`\\s*\\|")
	rustAbiVersion = regexp.MustCompile(`(?m)^pub const GUSSET_ABI_VERSION: u32 = (\d+);`)
)

// abiExportsProblems compares the document with exports.txt and with
// GUSSET_ABI_VERSION in the Rust source.
func abiExportsProblems(doc, exportsTxt, rustSrc string) []string {
	want := strings.Fields(exportsTxt)
	if len(want) == 0 {
		return []string{"exports.txt: no symbols"}
	}
	version := rustAbiVersion.FindStringSubmatch(rustSrc)
	if version == nil {
		return []string{"ffi/mod.rs: no GUSSET_ABI_VERSION constant"}
	}

	var problems []string
	if m := docAbiVersion.FindStringSubmatch(doc); m == nil {
		problems = append(problems, "no '(ABI layout version N)' title")
	} else if m[1] != version[1] {
		problems = append(problems, fmt.Sprintf("title says ABI layout version %s, GUSSET_ABI_VERSION is %s", m[1], version[1]))
	}
	if m := docExportCount.FindStringSubmatch(doc); m == nil {
		problems = append(problems, "no '## Exports (exactly N)' heading")
	} else if m[1] != strconv.Itoa(len(want)) {
		problems = append(problems, fmt.Sprintf("heading says %s exports, exports.txt has %d", m[1], len(want)))
	}

	var got []string
	for _, m := range docExportRow.FindAllStringSubmatch(doc, -1) {
		if slices.Contains(got, m[1]) {
			problems = append(problems, "duplicate row "+m[1])
		} else if !slices.Contains(want, m[1]) {
			problems = append(problems, "row "+m[1]+" is not in exports.txt")
		}
		got = append(got, m[1])
	}
	for _, sym := range want {
		if !slices.Contains(got, sym) {
			problems = append(problems, "no row for "+sym)
		}
	}
	return problems
}

func readParitySources(t *testing.T) (doc, exportsTxt, rustSrc string) {
	t.Helper()
	var out [3]string
	for i, p := range []string{abiExportsDoc, "../../internal/ffi/exports.txt", "../../crates/gusset/src/ffi/mod.rs"} {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		out[i] = string(b)
	}
	return out[0], out[1], out[2]
}

func TestSpecABIExportsParity(t *testing.T) {
	doc, exportsTxt, rustSrc := readParitySources(t)
	for _, p := range abiExportsProblems(doc, exportsTxt, rustSrc) {
		t.Errorf("abi-exports.md: %s", p)
	}
}

func TestPlantedABIExportsDriftIsCaught(t *testing.T) {
	doc, exportsTxt, rustSrc := readParitySources(t)
	version := rustAbiVersion.FindString(rustSrc)
	const row = "| `gusset_init` |"
	cases := []struct {
		name, doc, exports, rust, want string
	}{
		{"ABI bumped in Rust only", doc, exportsTxt, strings.Replace(rustSrc, version, "pub const GUSSET_ABI_VERSION: u32 = 99;", 1), "GUSSET_ABI_VERSION is 99"},
		{"title without a version", strings.Replace(doc, "ABI layout version", "ABI", 1), exportsTxt, rustSrc, "no '(ABI layout version N)' title"},
		{"export added to exports.txt only", doc, exportsTxt + "gusset_extra\n", rustSrc, "no row for gusset_extra"},
		{"count not updated", doc, exportsTxt + "gusset_extra\n", rustSrc, "heading says"},
		{"row renamed", strings.Replace(doc, row, "| `gusset_initialise` |", 1), exportsTxt, rustSrc, "row gusset_initialise is not in exports.txt"},
		{"row repeated", strings.Replace(doc, row, row+" x |\n"+row, 1), exportsTxt, rustSrc, "duplicate row gusset_init"},
		{"empty export list", doc, "", rustSrc, "no symbols"},
		{"constant moved", doc, exportsTxt, "", "no GUSSET_ABI_VERSION constant"},
	}
	for _, c := range cases {
		if got := strings.Join(abiExportsProblems(c.doc, c.exports, c.rust), "\n"); !strings.Contains(got, c.want) {
			t.Errorf("%s: want a problem containing %q, got %q", c.name, c.want, got)
		}
	}
}
