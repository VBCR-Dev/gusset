package ci_test

import (
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// Every filtered test step in .github/workflows/ must guard against zero
// matches (via tools/ci/cigate test-filtered, or an explicit pass-count /
// `--- PASS:` assertion in the same step). Without a guard, renaming a test
// turns the CI gate green while executing zero tests.

var (
	goTestRunFlag    = regexp.MustCompile(`\bgo\s+test\b[^\n]*\s-run(?:=|\s+)(\S+)`)
	goBinTestRunFlag = regexp.MustCompile(`\S+\.test\b[^\n]*\s-test\.run(?:=|\s+)(\S+)`)
	cargoLibFilter   = regexp.MustCompile(`\bcargo\s+(?:miri\s+)?test\b[^\n]*--lib\s+([A-Za-z0-9_:]+)`)
	cigateWrapped    = regexp.MustCompile(`\bcigate\s+test-filtered\b`)
	anyTestRunFlag   = regexp.MustCompile(`\s-{1,2}(?:test\.)?run(?:=|\s+)('[^']*'|"[^"]*"|\S+)`)
	requirePassFlag  = regexp.MustCompile(`\s-{1,2}require-pass(?:=|\s+)('[^']*'|"[^"]*"|\S+)`)
	explicitPassChk  = regexp.MustCompile(`--- PASS:|\[ "\$\{passed:-0\}" -eq 0 \]`)
)

func unguardedFilteredTestViolations(name string, lines []string) ([]string, int) {
	var violations []string
	cigateCount := 0
	for _, b := range runBlocks(lines) {
		bodyText := strings.Join(b.body, "\n")
		stepHasExplicitGuard := explicitPassChk.MatchString(bodyText)
		for _, ll := range logicalLines(b.body) {
			text := ll.text
			if cigateWrapped.MatchString(text) {
				cigateCount++
				continue
			}
			// `go test -run '^$'` / `-run=^$` intentionally runs no unit tests
			// (benchmarks or fuzzing only).
			if m := goTestRunFlag.FindStringSubmatch(text); m != nil {
				pat := strings.Trim(m[1], `"'`)
				if pat != "^$" && !stepHasExplicitGuard {
					violations = append(violations, name+":"+strconv.Itoa(b.n)+": unguarded filtered `go test -run`: "+strings.TrimSpace(text))
				}
				continue
			}
			if goBinTestRunFlag.MatchString(text) && !stepHasExplicitGuard {
				violations = append(violations, name+":"+strconv.Itoa(b.n)+": unguarded filtered `.test -test.run`: "+strings.TrimSpace(text))
				continue
			}
			if m := cargoLibFilter.FindStringSubmatch(text); m != nil && !strings.HasPrefix(m[1], "-") && !stepHasExplicitGuard {
				violations = append(violations, name+":"+strconv.Itoa(b.n)+": unguarded filtered `cargo test --lib`: "+strings.TrimSpace(text))
				continue
			}
		}
	}
	return violations, cigateCount
}

func TestEveryFilteredWorkflowTestUsesCigate(t *testing.T) {
	totalCigate := 0
	for name, lines := range workflows(t) {
		violations, count := unguardedFilteredTestViolations(name, lines)
		totalCigate += count
		for _, v := range violations {
			t.Error(v)
		}
	}
	// All 12 previously unguarded filtered test steps across matrix.yml (6),
	// nightly.yml (5), and tip.yml (1) must be wired through cigate test-filtered.
	if totalCigate < 12 {
		t.Errorf("found %d `cigate test-filtered` invocations across workflows, want at least 12", totalCigate)
	}
}

func TestPlantedUnguardedFilteredTestIsCaught(t *testing.T) {
	cases := []struct {
		name string
		bad  []string
		good []string
	}{
		{
			name: "unguarded go test -run",
			bad:  []string{"      - name: s", "        run: go test -run Soak ./tests/pitfalls/"},
			good: []string{"      - name: s", "        run: go run ./tools/ci/cigate test-filtered -- go test -run Soak ./tests/pitfalls/"},
		},
		{
			name: "unguarded compiled .test binary",
			bad:  []string{"      - name: s", "        run: ./hammer.test -test.run Hammer -test.v"},
			good: []string{"      - name: s", "        run: go run ./tools/ci/cigate test-filtered -- ./hammer.test -test.run Hammer -test.v"},
		},
		{
			name: "unguarded cargo test --lib filter",
			bad:  []string{"      - name: s", "        run: cargo test --locked -p gusset --lib worker_stack_is_explicitly_sized_not_inherited"},
			good: []string{"      - name: s", "        run: go run ./tools/ci/cigate test-filtered -- cargo test --locked -p gusset --lib worker_stack_is_explicitly_sized_not_inherited"},
		},
		{
			name: "unguarded cargo miri test --lib filter",
			bad:  []string{"      - name: s", "        run: cargo miri test -p gusset --lib pool::ring"},
			good: []string{"      - name: s", "        run: go run ./tools/ci/cigate test-filtered -- cargo miri test -p gusset --lib pool::ring"},
		},
	}
	for _, c := range cases {
		if badV, _ := unguardedFilteredTestViolations("fixture.yml", c.bad); len(badV) == 0 {
			t.Errorf("%s: planted unguarded filtered test was not caught", c.name)
		}
		if goodV, n := unguardedFilteredTestViolations("fixture.yml", c.good); len(goodV) != 0 || n == 0 {
			t.Errorf("%s: cigate-wrapped form flagged or uncounted: violations=%v count=%d", c.name, goodV, n)
		}
	}
}

// requirePassViolations reports each name in a cigate-wrapped `-run 'A|B'`
// that has no -require-pass of its own. cigate's pass count alone is met by A
// while a renamed B matches nothing. A name needs '^Name$', or '^Name' when it
// is a prefix of no other alternative. It also returns the number of alternation filters it read. A
// grouped filter (`Test(A|B)`) is reported: spell the names out.
func requirePassViolations(name string, lines []string) ([]string, int) {
	var violations []string
	alternations := 0
	for _, b := range runBlocks(lines) {
		for _, ll := range logicalLines(b.body) {
			for _, call := range cigateWrapped.Split(ll.text, -1)[1:] {
				// cigate stops reading its own flags at `--`.
				flags, _, _ := strings.Cut(call, " -- ")
				run := anyTestRunFlag.FindStringSubmatch(call)
				if run == nil || !strings.Contains(run[1], "|") {
					continue
				}
				alternations++
				required := map[string]bool{}
				for _, m := range requirePassFlag.FindAllStringSubmatch(flags, -1) {
					required[strings.Trim(m[1], `"'`)] = true
				}
				alts := strings.Split(strings.Trim(run[1], `"'`), "|")
				for _, alt := range alts {
					test := strings.TrimSuffix(strings.TrimPrefix(alt, "^"), "$")
					// '^TestA' is also met by the alternative TestAB.
					open := required["^"+test] && !slices.ContainsFunc(alts, func(o string) bool {
						return o != alt && strings.HasPrefix(strings.TrimPrefix(o, "^"), test)
					})
					if test == "" || (!required["^"+test+"$"] && !open) {
						violations = append(violations, name+":"+strconv.Itoa(b.n)+": -run alternative "+strconv.Quote(alt)+" has no -require-pass '^"+test+"$'")
					}
				}
			}
		}
	}
	return violations, alternations
}

func TestEveryAlternationFilterRequiresEachName(t *testing.T) {
	total := 0
	for name, lines := range workflows(t) {
		violations, n := requirePassViolations(name, lines)
		total += n
		for _, v := range violations {
			t.Error(v)
		}
	}
	// matrix.yml (4), leading-edge.yml (2), go-leading-edge-reusable.yml (2).
	if total < 8 {
		t.Errorf("read %d alternation filters across workflows, want at least 8", total)
	}
}

func TestPlantedAlternationWithoutRequirePassIsCaught(t *testing.T) {
	const cigate = "go run ./tools/ci/cigate test-filtered "
	good := []struct {
		name string
		step []string
	}{
		{"each name required", runStep("", cigate+`\`, `  -require-pass '^TestA$' -require-pass '^TestB$' \`, `  -- go test -v \`, `  -run 'TestA|TestB' \`, "  ./x/ | tee out")},
		{"a prefix pattern", runStep("", cigate+"-require-pass=^TestA$ --require-pass=^TestB -- go test -run='^TestA$|TestB' .")},
		{"a compiled binary", runStep("", cigate+`-require-pass "^TestA$" -require-pass "^TestB$" -- ./x.test -test.run "TestA|TestB"`)},
	}
	for _, c := range good {
		if v, n := requirePassViolations("fixture.yml", c.step); len(v) != 0 || n != 1 {
			t.Errorf("%s: a compliant step was flagged or not read: violations=%v count=%d", c.name, v, n)
		}
	}
	if v, n := requirePassViolations("fixture.yml", runStep("", cigate+"-- go test -run TestA . | tee out")); len(v) != 0 || n != 0 {
		t.Errorf("a single-name filter was read as an alternation: violations=%v count=%d", v, n)
	}

	bad := []struct {
		name string
		step []string
		want int
	}{
		{"no flag", runStep("", cigate+"-- go test -run 'TestA|TestB' ."), 2},
		{"one name missing", runStep("", cigate+"-require-pass '^TestA$' -- go test -run 'TestA|TestB' ."), 1},
		{"the same name twice", runStep("", cigate+"-require-pass '^TestA$' -require-pass '^TestA$' -- go test -run 'TestA|TestB' ."), 1},
		{"a stale name", runStep("", cigate+"-require-pass '^TestA$' -require-pass '^TestOld$' -- go test -run 'TestA|TestB' ."), 1},
		{"an unanchored pattern", runStep("", cigate+"-require-pass Test -require-pass Test -- go test -run 'TestA|TestB' ."), 2},
		{"flags after the separator", runStep("", cigate+"-- go test -require-pass '^TestA$' -require-pass '^TestB$' -run 'TestA|TestB' ."), 2},
		{"a grouped alternation", runStep("", cigate+"-require-pass '^TestA$' -require-pass '^TestB$' -- go test -run 'Test(A|B)' ."), 2},
		{"an open pattern another name meets", runStep("", cigate+"-require-pass '^TestA' -require-pass '^TestAB$' -- go test -run 'TestA|TestAB' ."), 1},
		{"no separator", runStep("", cigate+"go test -run 'TestA|TestB' ."), 2},
		{"the second call on one line", runStep("", cigate+"-- go test -run TestA . && "+cigate+"-- ./x.test -test.run 'TestA|TestB'"), 2},
	}
	for _, c := range bad {
		if v, _ := requirePassViolations("fixture.yml", c.step); len(v) != c.want {
			t.Errorf("%s: got %d violations (%v), want %d", c.name, len(v), v, c.want)
		}
	}
}

func TestMakefilePrependsGoBinAndUsesCigateInstallPC(t *testing.T) {
	b, err := os.ReadFile("../../Makefile")
	if err != nil {
		t.Fatal(err)
	}
	mk := string(b)
	if !strings.Contains(mk, "GOBIN := $(shell go env GOBIN)") {
		t.Error("Makefile does not resolve GOBIN")
	}
	if !strings.Contains(mk, "export PATH := $(GOBIN):$(PATH)") {
		t.Error("Makefile does not prepend GOBIN to PATH")
	}
	if !strings.Contains(mk, "go run ./tools/ci/cigate install-pc") {
		t.Error("Makefile install target does not delegate gusset.pc generation to cigate install-pc")
	}
	if strings.Contains(mk, "> $(call shq,$(DESTDIR)$(PKGCONFIGDIR))/gusset.pc") {
		t.Error("Makefile still writes gusset.pc via non-atomic shell redirection")
	}
}
