package ci_test

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strconv"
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

// rosettaStepViolations checks every step of a job with a Rosetta leg, not the
// job as a whole: one step that forgets its GOARCH or cargo target runs natively
// on that leg and passes without testing x86_64-apple-darwin.
func rosettaStepViolations(where, job string) []string {
	var out []string
	for _, st := range workflowSteps(strings.Split(job, "\n")) {
		name := where + strings.TrimSpace(st[0]) + ": "
		code := strings.ReplaceAll(stepCode(st), "\\\n", " ")
		wired := func(env string) bool {
			return slices.ContainsFunc(st, func(l string) bool {
				return strings.HasPrefix(strings.TrimSpace(l), env+": ${{ matrix.")
			})
		}

		if rosettaCargoCmd.MatchString(code) {
			if !wired("TARGET_TRIPLE") {
				out = append(out, name+"runs cargo or go generate without TARGET_TRIPLE from the matrix")
			}
			if !strings.Contains(code, `export CARGO_BUILD_TARGET="$TARGET_TRIPLE"`) && !strings.Contains(code, "--target ") {
				out = append(out, name+"runs cargo or go generate without passing on TARGET_TRIPLE")
			}
		}

		// GOWORK=off lines build or test the gussetvet tool itself, for the host.
		var root []string
		for l := range strings.SplitSeq(code, "\n") {
			if rosettaGoCmd.MatchString(l) && !strings.Contains(l, "GOWORK=off") {
				root = append(root, l)
			}
		}
		if len(root) == 0 {
			continue
		}
		if !wired("TARGET_GOARCH") {
			out = append(out, name+"runs go test or go vet without TARGET_GOARCH from the matrix")
		}
		_, branch, ok := strings.Cut(code, `if [ -n "$TARGET_GOARCH" ]; then`)
		if !ok {
			out = append(out, name+"runs go test or go vet with no TARGET_GOARCH branch")
			continue
		}
		if i := rosettaBranchEnd.FindStringIndex(branch); i != nil {
			branch = branch[:i[0]]
		}
		cmds := 0
		for l := range strings.SplitSeq(branch, "\n") {
			if !rosettaGoCmd.MatchString(l) {
				continue
			}
			cmds++
			if !strings.Contains(l, "CGO_ENABLED=1") || !strings.Contains(l, "GOARCH=$TARGET_GOARCH") && !strings.Contains(l, `GOARCH="$TARGET_GOARCH"`) {
				out = append(out, name+"Rosetta branch does not set CGO_ENABLED=1 and GOARCH: "+strings.TrimSpace(l))
			}
			if goTestCmd.MatchString(l) && !strings.Contains(l, `-exec "arch -x86_64"`) {
				out = append(out, name+"Rosetta branch does not run under arch -x86_64: "+strings.TrimSpace(l))
			}
		}
		if cmds == 0 || cmds != len(root)-cmds {
			out = append(out, fmt.Sprintf("%sRosetta branch runs %d of the %d native go commands", name, cmds, len(root)-cmds))
		}
	}
	return out
}

var (
	rosettaCargoCmd  = regexp.MustCompile(`(?m)(?:^|\s)(?:cargo (?:build|test|check)|go generate)\s`)
	rosettaGoCmd     = regexp.MustCompile(`(?:^|\s)go (?:test|vet|-C tools/gussetvet run)\s`)
	rosettaBranchEnd = regexp.MustCompile(`(?m)^\s*(?:else|fi)\s*$`)
)

// formatExpr evaluates a GitHub Actions format() template: {N} is an argument,
// {{ and }} are literal braces, and any other brace fails the workflow run.
func formatExpr(tmpl string, args ...string) (string, error) {
	var b strings.Builder
	for i := 0; i < len(tmpl); i++ {
		c := tmpl[i]
		if c != '{' && c != '}' {
			b.WriteByte(c)
			continue
		}
		if i+1 < len(tmpl) && tmpl[i+1] == c {
			b.WriteByte(c)
			i++
			continue
		}
		end := strings.IndexByte(tmpl[i:], '}')
		if c == '}' || end < 0 {
			return "", fmt.Errorf("unescaped %q at byte %d of format string %s", c, i, tmpl)
		}
		n, err := strconv.Atoi(tmpl[i+1 : i+end])
		if err != nil || n < 0 || n >= len(args) {
			return "", fmt.Errorf("bad placeholder %s in format string %s", tmpl[i:i+end+1], tmpl)
		}
		b.WriteString(args[n])
		i += end
	}
	return b.String(), nil
}

var formatCall = regexp.MustCompile(`format\('([^']*)', inputs\.target\)`)

// goHostTargetFormatError evaluates the matrix go-host builds for a target that
// is a runner OS name, which no scheduled caller passes.
func goHostTargetFormatError(job string) error {
	m := formatCall.FindStringSubmatch(job)
	if m == nil {
		return fmt.Errorf("no format('...', inputs.target) call in go-host")
	}
	text, err := formatExpr(m[1], "ubuntu-latest")
	if err != nil {
		return err
	}
	var legs []map[string]string
	if err := json.Unmarshal([]byte(text), &legs); err != nil {
		return fmt.Errorf("matrix is not JSON: %w: %s", err, text)
	}
	if len(legs) != 1 || legs[0]["os"] != "ubuntu-latest" || legs[0]["label"] != "ubuntu-latest" {
		return fmt.Errorf("matrix = %v, want one ubuntu-latest leg", legs)
	}
	return nil
}

func TestLeadingEdgeGoHostAcceptsARunnerOSTarget(t *testing.T) {
	if err := goHostTargetFormatError(findWorkflowJob(workflows(t)["go-leading-edge-reusable.yml"], "go-host")); err != nil {
		t.Error(err)
	}
	for _, bad := range []string{
		`format('[{"os":"{0}","label":"{0}"}]', inputs.target)`,
		`format('[{{"os":"{0}","label":"{0}"}]', inputs.target)`,
		`format('[{{"os":"{1}","label":"{0}"}}]', inputs.target)`,
		`format('[{{"os":"macos-latest","label":"{0}"}}]', inputs.target)`,
	} {
		if goHostTargetFormatError(bad) == nil {
			t.Errorf("planted format call was not caught: %s", bad)
		}
	}
}

// rustLeadingEdgeRosettaViolations checks that rust-leading-edge in
// leading-edge.yml includes dedicated macos-latest Rosetta legs for
// x86_64-apple-darwin alongside native aarch64-apple-darwin across both beta
// and nightly, fails closed when Rosetta is unavailable, installs the
// x86_64-apple-darwin Rust target on both the active channel and toolchain
// 1.97, runs Go tests under Rosetta with CGO_ENABLED=1 and GOARCH, passes
// R14_TARGET, and gives each leg a distinct R14 stderr artifact name.
func rustLeadingEdgeRosettaViolations(lines []string) []string {
	const where = "leading-edge.yml rust-leading-edge: "
	job := findWorkflowJob(lines, "rust-leading-edge")
	if job == "" {
		return []string{"leading-edge.yml: missing rust-leading-edge job"}
	}
	var out []string
	for _, want := range []string{
		"macos-latest",
		"aarch64-apple-darwin",
		"x86_64-apple-darwin",
		"amd64",
		"beta",
		"nightly",
	} {
		if !strings.Contains(job, want) {
			out = append(out, where+"missing "+want)
		}
	}
	var code strings.Builder
	for _, st := range workflowSteps(strings.Split(job, "\n")) {
		code.WriteString(stepCode(st))
	}
	body := code.String()
	for _, want := range []string{
		"arch -x86_64 /usr/bin/true",
		"rustup target add x86_64-apple-darwin",
		"rustup target add --toolchain 1.97 x86_64-apple-darwin",
		"CARGO_BUILD_TARGET",
		"CGO_ENABLED=1",
		"GOARCH=",
		`-exec "arch -x86_64"`,
		"R14_TARGET=",
	} {
		if !strings.Contains(body, want) {
			out = append(out, where+"missing "+want)
		}
	}
	if strings.Contains(job, "r14-leading-edge-stderr-${{ matrix.os }}-${{ matrix.channel }}") {
		out = append(out, where+"R14 stderr artifact name collides across aarch64 and x86_64 macos-latest legs")
	}
	return append(out, rosettaStepViolations(where, job)...)
}

func TestLeadingEdgeRustCoversMacOSRosetta(t *testing.T) {
	lines := workflows(t)["leading-edge.yml"]
	for _, v := range rustLeadingEdgeRosettaViolations(lines) {
		t.Error(v)
	}
}

func TestPlantedLeadingEdgeRustRosettaViolationsAreCaught(t *testing.T) {
	const good = `jobs:
  rust-leading-edge:
    name: Rust ${{ matrix.channel }} (${{ matrix.target.label }})
    runs-on: ${{ matrix.target.os }}
    strategy:
      matrix:
        target:
          - os: ubuntu-latest
            label: ubuntu-latest
            artifact_suffix: ubuntu-latest
            rust_target: ''
            goarch: ''
          - os: ubuntu-24.04-arm
            label: ubuntu-24.04-arm
            artifact_suffix: ubuntu-24.04-arm
            rust_target: ''
            goarch: ''
          - os: macos-latest
            label: macos-latest, aarch64-apple-darwin
            artifact_suffix: macos-latest-aarch64
            rust_target: ''
            goarch: ''
          - os: macos-latest
            label: macos-latest, x86_64-apple-darwin Rosetta
            artifact_suffix: macos-latest-x86_64
            rust_target: x86_64-apple-darwin
            goarch: amd64
        channel: [beta, nightly]
    steps:
      - name: Verify Rosetta
        if: matrix.target.rust_target == 'x86_64-apple-darwin'
        run: |
          arch -x86_64 /usr/bin/true || exit 1
          rustup target add x86_64-apple-darwin
          rustup target add --toolchain 1.97 x86_64-apple-darwin
      - name: Build and test
        env:
          TARGET_TRIPLE: ${{ matrix.target.rust_target }}
          TARGET_GOARCH: ${{ matrix.target.goarch }}
        run: |
          if [ -n "$TARGET_TRIPLE" ]; then
            export CARGO_BUILD_TARGET="$TARGET_TRIPLE"
          fi
          cargo build --locked --release
          if [ -n "$TARGET_GOARCH" ]; then
            CGO_ENABLED=1 GOARCH="$TARGET_GOARCH" go test -v -exec "arch -x86_64" ./...
          else
            go test -v ./...
          fi
          export R14_TARGET="$TARGET_TRIPLE"
      - name: Keep R14 stderr
        if: failure()
        uses: actions/upload-artifact@cf430e030ddbb5b0abf93d22962f4752f3646cd9 # v7.0.2
        with:
          name: r14-leading-edge-stderr-${{ matrix.target.artifact_suffix }}-${{ matrix.channel }}
          path: bench/r14/target/**/*.stderr
`
	if v := rustLeadingEdgeRosettaViolations(strings.Split(good, "\n")); len(v) != 0 {
		t.Errorf("compliant fixture flagged: %v", v)
	}
	for name, bad := range map[string]string{
		"missing x86_64 leg":          strings.ReplaceAll(good, "x86_64-apple-darwin", "aarch64-apple-darwin"),
		"missing aarch64 label":       strings.Replace(good, "aarch64-apple-darwin", "native", 1),
		"missing rosetta probe":       strings.Replace(good, "arch -x86_64 /usr/bin/true", "true", 1),
		"rosetta probe in comment":    strings.Replace(good, "arch -x86_64 /usr/bin/true", "# arch -x86_64 /usr/bin/true", 1),
		"missing rust target add":     strings.Replace(good, "rustup target add x86_64-apple-darwin", "true", 1),
		"missing 1.97 target add":     strings.Replace(good, "rustup target add --toolchain 1.97 x86_64-apple-darwin", "true", 1),
		"missing CARGO_BUILD_TARGET":  strings.Replace(good, "CARGO_BUILD_TARGET", "OTHER_TARGET", 1),
		"missing -exec arch -x86_64":  strings.Replace(good, `-exec "arch -x86_64"`, "", 1),
		"missing R14_TARGET":          strings.Replace(good, "R14_TARGET=", "OTHER=", 1),
		"go test step not wired":      strings.Replace(good, "          TARGET_GOARCH: ${{ matrix.target.goarch }}\n", "", 1),
		"cargo step not wired":        strings.Replace(good, "          TARGET_TRIPLE: ${{ matrix.target.rust_target }}\n", "", 1),
		"second step runs natively":   good + "      - name: More\n        run: go test ./...\n",
		"second step drops -exec":     good + "      - name: More\n        env:\n          TARGET_GOARCH: ${{ matrix.target.goarch }}\n        run: |\n          if [ -n \"$TARGET_GOARCH\" ]; then\n            CGO_ENABLED=1 GOARCH=\"$TARGET_GOARCH\" go test ./...\n          else\n            go test ./...\n          fi\n",
		"second step drops GOARCH":    good + "      - name: More\n        env:\n          TARGET_GOARCH: ${{ matrix.target.goarch }}\n        run: |\n          if [ -n \"$TARGET_GOARCH\" ]; then\n            CGO_ENABLED=1 go vet ./...\n          else\n            go vet ./...\n          fi\n",
		"second step stages the host": good + "      - name: More\n        run: go generate ./internal/ffi\n",
		"colliding R14 artifact name": strings.Replace(good, "r14-leading-edge-stderr-${{ matrix.target.artifact_suffix }}-${{ matrix.channel }}", "r14-leading-edge-stderr-${{ matrix.os }}-${{ matrix.channel }}", 1),
	} {
		if v := rustLeadingEdgeRosettaViolations(strings.Split(bad, "\n")); len(v) == 0 {
			t.Errorf("%s: planted violation was not caught", name)
		}
	}
}

// goHostLeadingEdgeRosettaViolations checks that go-host in
// go-leading-edge-reusable.yml schedules a dedicated x86_64-apple-darwin
// Rosetta leg alongside native aarch64-apple-darwin when inputs.target == 'all'
// (while keeping inputs.target == 'linux' Linux-only), fails closed if Rosetta
// is unavailable, installs the x86_64-apple-darwin Rust target, honors
// CARGO_BUILD_TARGET, and runs Go tests with CGO_ENABLED=1, GOARCH, and
// -exec "arch -x86_64".
func goHostLeadingEdgeRosettaViolations(lines []string) []string {
	const where = "go-leading-edge-reusable.yml go-host: "
	job := findWorkflowJob(lines, "go-host")
	if job == "" {
		return []string{"go-leading-edge-reusable.yml: missing go-host job"}
	}
	var out []string
	for _, want := range []string{
		"ubuntu-latest",
		"ubuntu-24.04-arm",
		"macos-latest",
		"aarch64-apple-darwin",
		"x86_64-apple-darwin",
		"amd64",
	} {
		if !strings.Contains(job, want) {
			out = append(out, where+"missing "+want)
		}
	}
	// Ensure the linux-only branch (used by tip.yml) does not schedule macOS.
	for _, l := range strings.Split(job, "\n") {
		if strings.Contains(l, "inputs.target == 'linux'") {
			_, after, ok := strings.Cut(l, "inputs.target == 'linux'")
			if ok {
				branch, _, _ := strings.Cut(after, "||")
				if strings.Contains(branch, "macos-latest") || strings.Contains(branch, "x86_64-apple-darwin") {
					out = append(out, where+"inputs.target == 'linux' branch must not schedule macOS legs")
				}
			}
		}
	}
	var code strings.Builder
	for _, st := range workflowSteps(strings.Split(job, "\n")) {
		code.WriteString(stepCode(st))
	}
	body := code.String()
	for _, want := range []string{
		"arch -x86_64 /usr/bin/true",
		"rustup target add x86_64-apple-darwin",
		"CARGO_BUILD_TARGET",
		"CGO_ENABLED=1",
		"GOARCH=",
		`-exec "arch -x86_64"`,
	} {
		if !strings.Contains(body, want) {
			out = append(out, where+"missing "+want)
		}
	}
	return append(out, rosettaStepViolations(where, job)...)
}

func TestLeadingEdgeGoHostCoversMacOSRosetta(t *testing.T) {
	lines := workflows(t)["go-leading-edge-reusable.yml"]
	for _, v := range goHostLeadingEdgeRosettaViolations(lines) {
		t.Error(v)
	}
}

func TestPlantedLeadingEdgeGoHostRosettaViolationsAreCaught(t *testing.T) {
	const good = `jobs:
  go-host:
    name: Go Leading-Edge (${{ matrix.label }})
    if: inputs.target != 'musl'
    runs-on: ${{ matrix.os }}
    strategy:
      matrix:
        include: ${{ fromJSON(inputs.target == 'all' && '[{"os":"ubuntu-latest","label":"ubuntu-latest","rust_target":"","goarch":""},{"os":"ubuntu-24.04-arm","label":"ubuntu-24.04-arm","rust_target":"","goarch":""},{"os":"macos-latest","label":"macos-latest, aarch64-apple-darwin","rust_target":"","goarch":""},{"os":"macos-latest","label":"macos-latest, x86_64-apple-darwin Rosetta","rust_target":"x86_64-apple-darwin","goarch":"amd64"}]' || inputs.target == 'linux' && '[{"os":"ubuntu-latest","label":"ubuntu-latest","rust_target":"","goarch":""},{"os":"ubuntu-24.04-arm","label":"ubuntu-24.04-arm","rust_target":"","goarch":""}]' || format('[{{"os":"{0}","label":"{0}","rust_target":"","goarch":""}}]', inputs.target)) }}
    steps:
      - name: Verify Rosetta
        if: matrix.rust_target == 'x86_64-apple-darwin'
        run: |
          arch -x86_64 /usr/bin/true || exit 1
          rustup target add x86_64-apple-darwin
      - name: Build and test
        env:
          TARGET_TRIPLE: ${{ matrix.rust_target }}
          TARGET_GOARCH: ${{ matrix.goarch }}
        run: |
          if [ -n "$TARGET_TRIPLE" ]; then
            export CARGO_BUILD_TARGET="$TARGET_TRIPLE"
          fi
          cargo build --locked --release
          if [ -n "$TARGET_GOARCH" ]; then
            CGO_ENABLED=1 GOARCH="$TARGET_GOARCH" go test -v -exec "arch -x86_64" ./...
          else
            go test -v ./...
          fi
`
	if v := goHostLeadingEdgeRosettaViolations(strings.Split(good, "\n")); len(v) != 0 {
		t.Errorf("compliant fixture flagged: %v", v)
	}
	for name, bad := range map[string]string{
		"missing x86_64 leg":          strings.ReplaceAll(good, "x86_64-apple-darwin", "aarch64-apple-darwin"),
		"missing aarch64 label":       strings.Replace(good, "aarch64-apple-darwin", "native", 1),
		"missing rosetta probe":       strings.Replace(good, "arch -x86_64 /usr/bin/true", "true", 1),
		"rosetta probe in comment":    strings.Replace(good, "arch -x86_64 /usr/bin/true", "# arch -x86_64 /usr/bin/true", 1),
		"missing rust target add":     strings.Replace(good, "rustup target add x86_64-apple-darwin", "true", 1),
		"missing CARGO_BUILD_TARGET":  strings.Replace(good, "CARGO_BUILD_TARGET", "OTHER_TARGET", 1),
		"missing -exec arch -x86_64":  strings.Replace(good, `-exec "arch -x86_64"`, "", 1),
		"go test step not wired":      strings.Replace(good, "          TARGET_GOARCH: ${{ matrix.goarch }}\n", "", 1),
		"cargo step not wired":        strings.Replace(good, "          TARGET_TRIPLE: ${{ matrix.rust_target }}\n", "", 1),
		"second step runs natively":   good + "      - name: More\n        run: go test ./...\n",
		"second step drops -exec":     good + "      - name: More\n        env:\n          TARGET_GOARCH: ${{ matrix.goarch }}\n        run: |\n          if [ -n \"$TARGET_GOARCH\" ]; then\n            CGO_ENABLED=1 GOARCH=\"$TARGET_GOARCH\" go test ./...\n          else\n            go test ./...\n          fi\n",
		"second step drops GOARCH":    good + "      - name: More\n        env:\n          TARGET_GOARCH: ${{ matrix.goarch }}\n        run: |\n          if [ -n \"$TARGET_GOARCH\" ]; then\n            CGO_ENABLED=1 go vet ./...\n          else\n            go vet ./...\n          fi\n",
		"second step stages the host": good + "      - name: More\n        run: go generate ./internal/ffi\n",
		"macos leaked into linux":     strings.Replace(good, `inputs.target == 'linux' && '[{"os":"ubuntu-latest"`, `inputs.target == 'linux' && '[{"os":"macos-latest"`, 1),
	} {
		if v := goHostLeadingEdgeRosettaViolations(strings.Split(bad, "\n")); len(v) == 0 {
			t.Errorf("%s: planted violation was not caught", name)
		}
	}
}

// rustLeadingEdgeMuslViolations checks that rust-leading-edge-musl runs across
// ubuntu-latest and ubuntu-24.04-arm for beta and nightly via host checkout +
// docker run (no job-level Alpine container), propagates GUSSET_* env vars via
// --env-file, verifies both x86_64 and aarch64 rustup-init checksums, and runs
// a dynamic musl pass with -C target-feature=-crt-static.
func rustLeadingEdgeMuslViolations(lines []string) []string {
	job := findWorkflowJob(lines, "rust-leading-edge-musl")
	if job == "" {
		return []string{"leading-edge.yml: missing rust-leading-edge-musl job"}
	}
	var out []string
	if strings.Contains(job, "\n    container:") {
		out = append(out, "leading-edge.yml rust-leading-edge-musl: must not use a job-level container (use docker run from the host runner)")
	}
	for _, want := range []string{
		"ubuntu-latest",
		"ubuntu-24.04-arm",
		"beta",
		"nightly",
		"docker run",
		"--env-file",
		"RUSTUP_INIT_SHA256_X86_64_MUSL",
		"RUSTUP_INIT_SHA256_AARCH64_MUSL",
	} {
		if !strings.Contains(job, want) {
			out = append(out, "leading-edge.yml rust-leading-edge-musl: missing "+want)
		}
	}
	// Comment-stripped: the job describes the dynamic pass in prose too.
	var code strings.Builder
	for _, st := range workflowSteps(strings.Split(job, "\n")) {
		code.WriteString(stepCode(st))
	}
	if !strings.Contains(code.String(), "-C target-feature=-crt-static") {
		out = append(out, "leading-edge.yml rust-leading-edge-musl: missing -C target-feature=-crt-static")
	}
	return out
}

func TestLeadingEdgeRustMuslCoversArm64AndDynamicLinkage(t *testing.T) {
	lines := workflows(t)["leading-edge.yml"]
	for _, v := range rustLeadingEdgeMuslViolations(lines) {
		t.Error(v)
	}
}

func TestPlantedLeadingEdgeRustMuslViolationsAreCaught(t *testing.T) {
	const good = `jobs:
  rust-leading-edge-musl:
    runs-on: ${{ matrix.os }}
    strategy:
      matrix:
        os: [ubuntu-latest, ubuntu-24.04-arm]
        channel: [beta, nightly]
    steps:
      - run: |
          docker run --rm -i --env-file /tmp/gusset.env img sh <<'EOF'
          echo "$RUSTUP_INIT_SHA256_X86_64_MUSL"
          echo "$RUSTUP_INIT_SHA256_AARCH64_MUSL"
          export RUSTFLAGS="-C force-frame-pointers=yes -C target-feature=-crt-static"
          EOF
`
	if v := rustLeadingEdgeMuslViolations(strings.Split(good, "\n")); len(v) != 0 {
		t.Errorf("compliant fixture flagged: %v", v)
	}
	for name, bad := range map[string]string{
		"missing arm64":          strings.Replace(good, ", ubuntu-24.04-arm", "", 1),
		"missing -crt-static":    strings.Replace(good, " -C target-feature=-crt-static", "", 1),
		"-crt-static in prose":   strings.Replace(good, "export RUSTFLAGS=", "# export RUSTFLAGS=", 1),
		"missing aarch64 sha256": strings.Replace(good, "RUSTUP_INIT_SHA256_AARCH64_MUSL", "OTHER", 1),
		"missing --env-file":     strings.Replace(good, "--env-file /tmp/gusset.env ", "", 1),
		"job-level container":    strings.Replace(good, "    strategy:\n", "    container: golang:1.27-alpine\n    strategy:\n", 1),
	} {
		if v := rustLeadingEdgeMuslViolations(strings.Split(bad, "\n")); len(v) == 0 {
			t.Errorf("%s: planted violation was not caught", name)
		}
	}
}

// goMuslLeadingEdgeViolations checks that go-musl, the reusable job behind
// go-rc-musl and go-tip-musl, runs across ubuntu-latest and ubuntu-24.04-arm via
// host checkout + docker run (no job-level Alpine container), propagates
// GUSSET_* env vars via --env-file, verifies both x86_64 and aarch64 rustup-init
// checksums, and selects both amd64 and arm64 Go RC archives.
// TestGoLeadingEdgeReusableWorkflowContract checks that both callers use it.
func goMuslLeadingEdgeViolations(lines []string) []string {
	const where = "go-leading-edge-reusable.yml go-musl: "
	job := findWorkflowJob(lines, "go-musl")
	if job == "" {
		return []string{"go-leading-edge-reusable.yml: missing go-musl job"}
	}
	var out []string
	if strings.Contains(job, "\n    container:") {
		out = append(out, where+"must not use a job-level container (use docker run from the host runner)")
	}
	for _, want := range []string{
		"ubuntu-latest",
		"ubuntu-24.04-arm",
		"docker run",
		"--env-file",
		"RUSTUP_INIT_SHA256_X86_64_MUSL",
		"RUSTUP_INIT_SHA256_AARCH64_MUSL",
		"GO_ARCH=amd64",
		"GO_ARCH=arm64",
	} {
		if !strings.Contains(job, want) {
			out = append(out, where+"missing "+want)
		}
	}
	return out
}

func TestLeadingEdgeGoMuslCoversArm64WithDockerRun(t *testing.T) {
	lines := workflows(t)["go-leading-edge-reusable.yml"]
	for _, v := range goMuslLeadingEdgeViolations(lines) {
		t.Error(v)
	}
}

func TestPlantedLeadingEdgeGoMuslViolationsAreCaught(t *testing.T) {
	const good = `jobs:
  go-musl:
    runs-on: ${{ matrix.os }}
    strategy:
      matrix:
        os: [ubuntu-latest, ubuntu-24.04-arm]
    steps:
      - run: |
          docker run --rm -i --env-file /tmp/gusset.env img sh <<'EOF'
          echo "$RUSTUP_INIT_SHA256_X86_64_MUSL"
          GO_ARCH=amd64
          echo "$RUSTUP_INIT_SHA256_AARCH64_MUSL"
          GO_ARCH=arm64
          EOF
`
	if v := goMuslLeadingEdgeViolations(strings.Split(good, "\n")); len(v) != 0 {
		t.Errorf("compliant fixture flagged: %v", v)
	}
	for name, bad := range map[string]string{
		"missing arm64":            strings.Replace(good, ", ubuntu-24.04-arm", "", 1),
		"missing arm64 go archive": strings.Replace(good, "GO_ARCH=arm64", "GO_ARCH=amd64", 1),
		"missing aarch64 sha256":   strings.Replace(good, "RUSTUP_INIT_SHA256_AARCH64_MUSL", "OTHER", 1),
		"missing --env-file":       strings.Replace(good, "--env-file /tmp/gusset.env ", "", 1),
		"job-level container":      strings.Replace(good, "    strategy:\n", "    container: golang:1.27-alpine\n    strategy:\n", 1),
	} {
		if v := goMuslLeadingEdgeViolations(strings.Split(bad, "\n")); len(v) == 0 {
			t.Errorf("%s: planted violation was not caught", name)
		}
	}
}

// jobIfMatrixViolations reports every job-level `if:` that reads the matrix
// context. GitHub does not provide matrix there and rejects the whole workflow
// file, and no pull request check runs the scheduled workflows to notice.
func jobIfMatrixViolations(name string, lines []string) []string {
	var out []string
	for _, job := range splitJobs(lines) {
		jl := strings.Split(job, "\n")
		if cond, _ := jobKey(jl, "if"); strings.Contains(cond, "matrix.") {
			out = append(out, name+" "+jobName(jl)+": job-level if uses the matrix context, which GitHub rejects")
		}
	}
	return out
}

func TestNoJobLevelIfReadsTheMatrix(t *testing.T) {
	for name, lines := range workflows(t) {
		for _, v := range jobIfMatrixViolations(name, lines) {
			t.Error(v)
		}
	}
	planted := "jobs:\n  go-host:\n    if: inputs.target == matrix.os\n    runs-on: ${{ matrix.os }}\n    steps:\n      - if: matrix.os == 'x'\n        run: true\n"
	if v := jobIfMatrixViolations("planted.yml", strings.Split(planted, "\n")); len(v) != 1 {
		t.Errorf("planted job-level matrix if: got %v, want one violation", v)
	}
}
