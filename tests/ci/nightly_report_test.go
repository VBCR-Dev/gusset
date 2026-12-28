package ci_test

import (
	"path/filepath"
	"strings"
	"testing"
)

type reportScriptCheck struct {
	want string
	why  string
}

// reportScriptProblems checks that a workflow's report job passes `needs`
// through env instead of interpolating `${{ toJSON(needs) }}` inline in
// JavaScript, and that issue lookup uses bounded pagination while filtering out
// pull requests.
func reportScriptProblems(workflowName, content string, extra ...reportScriptCheck) []string {
	checks := []reportScriptCheck{
		{"NEEDS_JSON: ${{ toJSON(needs) }}", "pass needs via step env instead of inline JS interpolation"},
		{"JSON.parse(process.env.NEEDS_JSON)", "read needs from process.env.NEEDS_JSON"},
		{"!i.pull_request", "skip pull requests: the issues API lists them"},
		{"github.paginate.iterator", "use bounded iterator pagination instead of unbounded github.paginate"},
		{"MAX_PAGES", "bound issue lookup pagination"},
	}
	checks = append(checks, extra...)

	var out []string
	for _, c := range checks {
		if !strings.Contains(content, c.want) {
			out = append(out, workflowName+" report job lacks `"+c.want+"`: "+c.why)
		}
	}
	if strings.Contains(content, "github.paginate(") {
		out = append(out, workflowName+" still calls unbounded github.paginate(...)")
	}
	for line := range strings.SplitSeq(content, "\n") {
		if strings.Contains(line, "toJSON(needs)") && !strings.Contains(line, "NEEDS_JSON:") {
			out = append(out, workflowName+" interpolates toJSON(needs) outside NEEDS_JSON env: "+strings.TrimSpace(line))
		}
	}
	return out
}

// nightlyReportProblems checks that nightly.yml passes `needs` through env
// instead of interpolating `${{ toJSON(needs) }}` inline in JavaScript, and
// that issue lookup uses bounded pagination while filtering out pull requests.
func nightlyReportProblems(nightly string) []string {
	return reportScriptProblems("nightly.yml", nightly, reportScriptCheck{
		want: "i.title.startsWith(prefix)",
		why:  "reuse the nightly issue by title prefix",
	})
}

// leadingEdgeReportProblems checks that leading-edge.yml passes `needs` through
// env instead of interpolating `${{ toJSON(needs) }}` inline in JavaScript, and
// that issue lookup matches by exact title with bounded pagination while
// filtering out pull requests.
func leadingEdgeReportProblems(leadingEdge string) []string {
	return reportScriptProblems("leading-edge.yml", leadingEdge, reportScriptCheck{
		want: "i.title === title",
		why:  "reuse the leading-edge issue by exact title",
	})
}

func TestNightlyReportIsHardenedAndBounded(t *testing.T) {
	nightly := string(mustRead(t, filepath.Join(moduleRoot(t), ".github", "workflows", "nightly.yml")))
	for _, p := range nightlyReportProblems(nightly) {
		t.Error(p)
	}
}

func TestLeadingEdgeReportIsHardenedAndBounded(t *testing.T) {
	leadingEdge := string(mustRead(t, filepath.Join(moduleRoot(t), ".github", "workflows", "leading-edge.yml")))
	for _, p := range leadingEdgeReportProblems(leadingEdge) {
		t.Error(p)
	}
}

func TestPlantedLooseNightlyReportIsCaught(t *testing.T) {
	loose := `
      - uses: actions/github-script@3a2844b7e9c422d3c10d287c895573f7108da1b3 # v9.0.0
        with:
          script: |
            for (const [name, job] of Object.entries(${{ toJSON(needs) }})) {}
            const open = await github.paginate(github.rest.issues.listForRepo, {});
            const existing = open.find((i) => i.title.startsWith(prefix));
`
	if got := nightlyReportProblems(loose); len(got) != 7 {
		t.Errorf("loose nightly report: got %d problems %v, want 7", len(got), got)
	}
}

func TestPlantedLooseLeadingEdgeReportIsCaught(t *testing.T) {
	loose := `
      - uses: actions/github-script@3a2844b7e9c422d3c10d287c895573f7108da1b3 # v9.0.0
        with:
          script: |
            for (const [name, job] of Object.entries(${{ toJSON(needs) }})) {}
            const MAX_PAGES = 5;
            for await (const page of github.paginate.iterator(github.rest.issues.listForRepo, {})) {
              tracking = page.data.find((i) => !i.pull_request && i.title === title);
            }
`
	got := leadingEdgeReportProblems(loose)
	if len(got) != 3 {
		t.Fatalf("inline toJSON(needs) leading-edge report: got %d problems %v, want 3", len(got), got)
	}
	joined := strings.Join(got, "\n")
	for _, want := range []string{
		"NEEDS_JSON: ${{ toJSON(needs) }}",
		"JSON.parse(process.env.NEEDS_JSON)",
		"interpolates toJSON(needs) outside NEEDS_JSON env",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("inline toJSON(needs) leading-edge report: missing %q in:\n%s", want, joined)
		}
	}
}
