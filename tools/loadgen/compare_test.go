package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func syntheticReport(scenario string, p99NS, p999NS int64, rssSlopeBytesPerMin float64, fdDelta, ringStalls int, errs uint64) Report {
	return Report{
		SchemaVersion: reportSchemaVersion,
		Provenance: Provenance{
			CPUIdleBeforePct: 85.0,
			CPUIdleAfterPct:  84.0,
			CPUIdleMeasured:  true,
		},
		Config: RunConfig{
			Scenario: scenario,
			Mode:     "open",
		},
		Summary: Summary{
			ElapsedSec:    60.0,
			TotalRequests: 10000,
			Succeeded:     10000 - errs,
			Errors:        errs,
			LatencyNS: LatencySummary{
				Count: 10000,
				P50:   p99NS / 4,
				P95:   p99NS / 2,
				P99:   p99NS,
				P999:  p999NS,
				Max:   p999NS * 2,
			},
			RSSSlopeBytesPerMin: rssSlopeBytesPerMin,
			FDStart:             10,
			FDEnd:               10 + fdDelta,
			FDDelta:             fdDelta,
			RingStalls:          ringStalls,
		},
	}
}

func TestCompare_PassingBaselineAndCandidate(t *testing.T) {
	base := syntheticReport("oversubscribed", 5_000_000, 10_000_000, 1024*1024, 0, 0, 0)
	cand := syntheticReport("oversubscribed", 5_500_000, 11_000_000, 2*1024*1024, 2, 0, 0)

	res := EvaluateReport(&base, cand, DefaultComparePolicy())
	if !res.Passed {
		t.Fatalf("expected PASS, got failures: %v", res.Failures)
	}
}

func TestCompare_DetectsRegressionsOnSyntheticFailingReports(t *testing.T) {
	base := syntheticReport("soak-mixed", 5_000_000, 10_000_000, 0, 0, 0, 0)
	policy := DefaultComparePolicy()

	cases := []struct {
		name    string
		cand    Report
		wantSub string
	}{
		{
			name:    "p99 tail latency regression",
			cand:    syntheticReport("soak-mixed", 8_000_000, 11_000_000, 0, 0, 0, 0),
			wantSub: "p99 latency regressed",
		},
		{
			name:    "p99.9 tail latency regression",
			cand:    syntheticReport("soak-mixed", 5_500_000, 20_000_000, 0, 0, 0, 0),
			wantSub: "p99.9 latency regressed",
		},
		{
			name:    "RSS drift slope violation",
			cand:    syntheticReport("soak-mixed", 5_000_000, 10_000_000, 32*1024*1024, 0, 0, 0),
			wantSub: "RSS slope",
		},
		{
			name:    "FD leak violation",
			cand:    syntheticReport("soak-mixed", 5_000_000, 10_000_000, 0, 50, 0, 0),
			wantSub: "open FD delta",
		},
		{
			name:    "ring stall violation",
			cand:    syntheticReport("soak-mixed", 5_000_000, 10_000_000, 0, 0, 2, 0),
			wantSub: "ring stalls",
		},
		{
			name:    "unexpected errors violation",
			cand:    syntheticReport("soak-mixed", 5_000_000, 10_000_000, 0, 0, 0, 3),
			wantSub: "unexpected errors",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			res := EvaluateReport(&base, c.cand, policy)
			if res.Passed {
				t.Fatalf("expected FAIL for %s, got PASS", c.name)
			}
			joined := strings.Join(res.Failures, "; ")
			if !strings.Contains(joined, c.wantSub) {
				t.Errorf("failures %q do not mention %q", joined, c.wantSub)
			}
		})
	}
}

func TestCompareCLI_ExitCodes(t *testing.T) {
	dir := t.TempDir()
	basePath := filepath.Join(dir, "base.json")
	goodPath := filepath.Join(dir, "good.json")
	badPath := filepath.Join(dir, "bad.json")

	writeJSON := func(path string, r Report) {
		t.Helper()
		b, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, b, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	writeJSON(basePath, syntheticReport("oversubscribed", 5_000_000, 10_000_000, 0, 0, 0, 0))
	writeJSON(goodPath, syntheticReport("oversubscribed", 5_200_000, 10_500_000, 0, 0, 0, 0))
	writeJSON(badPath, syntheticReport("oversubscribed", 12_000_000, 30_000_000, 40*1024*1024, 32, 1, 2))

	var out, errBuf bytes.Buffer
	if code := runCLI([]string{"compare", basePath, goodPath}, &out, &errBuf); code != 0 {
		t.Fatalf("compare good exited %d, want 0 (out=%q err=%q)", code, out.String(), errBuf.String())
	}
	if !strings.Contains(out.String(), "[PASS]") {
		t.Errorf("compare good output missing [PASS]: %q", out.String())
	}

	out.Reset()
	errBuf.Reset()
	if code := runCLI([]string{"compare", basePath, badPath}, &out, &errBuf); code != 1 {
		t.Fatalf("compare bad exited %d, want 1 (out=%q err=%q)", code, out.String(), errBuf.String())
	}
	if !strings.Contains(out.String(), "[FAIL]") {
		t.Errorf("compare bad output missing [FAIL]: %q", out.String())
	}
}

func TestComputeRSSSlopeBytesPerMin(t *testing.T) {
	// Linear growth of 1 MiB/sec = 60 MiB/min.
	const mib = 1024 * 1024
	samples := []IntervalSample{
		{ElapsedSec: 1, RSSBytes: 100 * mib}, // warmup sample skipped
		{ElapsedSec: 2, RSSBytes: 110 * mib},
		{ElapsedSec: 3, RSSBytes: 111 * mib},
		{ElapsedSec: 4, RSSBytes: 112 * mib},
		{ElapsedSec: 5, RSSBytes: 113 * mib},
	}
	slope := computeRSSSlopeBytesPerMin(samples)
	want := float64(60 * mib)
	if slope < want*0.99 || slope > want*1.01 {
		t.Fatalf("slope = %.2f bytes/min, want %.2f", slope, want)
	}
}

// noRSSSlopeLimit names the scenarios whose policy must leave the RSS slope
// check off. A large-transfer stress run is too short for a fitted slope to mean
// anything: it moves by hundreds of MiB/min either way on unchanged code.
var noRSSSlopeLimit = map[string]bool{"large-transfer": true}

// TestLargeTransferPolicy_ToleratesNoisyRSSSlope replays the largest slope seen
// in a successful nightly large-transfer run (768.87 MiB/min).
func TestLargeTransferPolicy_ToleratesNoisyRSSSlope(t *testing.T) {
	policy, err := LoadComparePolicy(filepath.Join("policies", "large-transfer.json"))
	if err != nil {
		t.Fatal(err)
	}
	const mib = 1024 * 1024
	good := Report{
		Config: RunConfig{Scenario: "large-transfer", Mode: "open"},
		Summary: Summary{
			TotalRequests:       100,
			Succeeded:           100,
			RSSSlopeBytesPerMin: 768.87 * mib,
		},
	}
	if res := EvaluateReport(nil, good, policy); !res.Passed {
		t.Fatalf("good run rejected: %v", res.Failures)
	}
	good.Summary.RustLiveBytesEnd = 512 * mib
	if res := EvaluateReport(nil, good, policy); res.Passed {
		t.Fatal("run that ends with 512 MiB of Rust live bytes passed")
	}
}

func TestLoadPolicyAndEvaluate_AllScenarios(t *testing.T) {
	policyDir := "policies"
	entries, err := os.ReadDir(policyDir)
	if err != nil {
		t.Fatalf("read %s: %v", policyDir, err)
	}

	seen := make(map[string]bool)
	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) != ".json" {
			continue
		}
		scenario := strings.TrimSuffix(e.Name(), ".json")
		seen[scenario] = true
		path := filepath.Join(policyDir, e.Name())

		t.Run(scenario, func(t *testing.T) {
			policy, err := LoadComparePolicy(path)
			if err != nil {
				t.Fatalf("LoadComparePolicy(%s): %v", path, err)
			}

			// Verify calibrated non-zero bounds are configured.
			if policy.MaxP99MS <= 0 || policy.MaxP999MS <= 0 {
				t.Errorf("policy %s has non-positive latency ceilings: p99=%v p999=%v", path, policy.MaxP99MS, policy.MaxP999MS)
			}
			if off := policy.MaxRSSSlopeMiBPerMin == 0; policy.MaxRSSSlopeMiBPerMin < 0 || off != noRSSSlopeLimit[scenario] {
				t.Errorf("policy %s max_rss_slope_mib_per_min = %v, want off (0): %v", path, policy.MaxRSSSlopeMiBPerMin, noRSSSlopeLimit[scenario])
			}
			if policy.MaxRustLiveBytesEndMiB <= 0 {
				t.Errorf("policy %s has non-positive max_rust_live_bytes_end_mib: %v", path, policy.MaxRustLiveBytesEndMiB)
			}
			if policy.MaxPeakThreads <= 0 {
				t.Errorf("policy %s has non-positive max_peak_threads: %v", path, policy.MaxPeakThreads)
			}
			if policy.MaxDropRatePct <= 0 {
				t.Errorf("policy %s has non-positive max_drop_rate_pct: %v", path, policy.MaxDropRatePct)
			}
			if policy.MinSuccessRatePct <= 0 {
				t.Errorf("policy %s has non-positive min_success_rate_pct: %v", path, policy.MinSuccessRatePct)
			}

			// Synthetic degraded report:
			// 0 successes, 1,000 timeouts, 9,000 drops, 10,000 ms p99/p99.9,
			// 512 MiB/min RSS slope, 2,048 peak threads, 512 MiB rust_live_bytes_end.
			const mib = 1024 * 1024
			degraded := Report{
				SchemaVersion: reportSchemaVersion,
				Provenance: Provenance{
					CPUIdleBeforePct: 85.0,
					CPUIdleAfterPct:  84.0,
					CPUIdleMeasured:  true,
				},
				Config: RunConfig{
					Scenario: scenario,
					Mode:     "open",
				},
				Summary: Summary{
					ElapsedSec:       60.0,
					TotalRequests:    1000,
					Succeeded:        0,
					DeadlineExceeded: 1000,
					Dropped:          9000,
					LatencyNS: LatencySummary{
						Count: 1000,
						P50:   5_000_000_000,
						P95:   9_000_000_000,
						P99:   10_000_000_000,
						P999:  10_000_000_000,
						Max:   10_000_000_000,
					},
					RSSSlopeBytesPerMin: 512 * mib,
					PeakThreads:         2048,
					RustLiveBytesEnd:    512 * mib,
				},
			}

			res := EvaluateReport(nil, degraded, policy)
			if res.Passed {
				t.Fatalf("expected synthetic degraded report to FAIL under policy %s, got PASS", path)
			}
			joined := strings.Join(res.Failures, "; ")
			wants := []string{
				"success rate",
				"drop rate",
				"rust_live_bytes_end",
				"peak threads",
				"p99 latency",
				"p99.9 latency",
			}
			if !noRSSSlopeLimit[scenario] {
				wants = append(wants, "RSS slope")
			}
			for _, want := range wants {
				if !strings.Contains(joined, want) {
					t.Errorf("failures %q missing expected violation %q", joined, want)
				}
			}

			// Verify CLI --policy returns exit code 1 on the degraded report.
			candPath := filepath.Join(t.TempDir(), scenario+"-degraded.json")
			raw, err := json.Marshal(degraded)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(candPath, raw, 0o644); err != nil {
				t.Fatal(err)
			}
			var out, errBuf bytes.Buffer
			if code := runCLI([]string{"compare", "--policy=" + path, candPath}, &out, &errBuf); code != 1 {
				t.Fatalf("compare --policy=%s exited %d, want 1 (out=%q err=%q)", path, code, out.String(), errBuf.String())
			}
		})
	}

	for _, s := range builtinScenarios {
		if !seen[s.Name] {
			t.Errorf("missing policy file %s/%s.json", policyDir, s.Name)
		}
	}

	t.Run("rejects unknown JSON fields", func(t *testing.T) {
		badPath := filepath.Join(t.TempDir(), "typo.json")
		if err := os.WriteFile(badPath, []byte(`{"max_p99_ms": 100, "max_p999_ms_typo": 200}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadComparePolicy(badPath); err == nil || !strings.Contains(err.Error(), "max_p999_ms_typo") {
			t.Fatalf("LoadComparePolicy error = %v, want one naming the unknown field", err)
		}
	})

	t.Run("rejects a policy that omits or nulls a field", func(t *testing.T) {
		full, err := json.Marshal(DefaultComparePolicy())
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(t.TempDir(), "partial.json")
		load := func(edit func(map[string]any)) error {
			t.Helper()
			var fields map[string]any
			if err := json.Unmarshal(full, &fields); err != nil {
				t.Fatal(err)
			}
			edit(fields)
			raw, err := json.Marshal(fields)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, raw, 0o644); err != nil {
				t.Fatal(err)
			}
			_, err = LoadComparePolicy(path)
			return err
		}
		if err := load(func(map[string]any) {}); err != nil {
			t.Fatalf("complete policy rejected: %v", err)
		}
		for name, edit := range map[string]func(map[string]any){
			"omitted": func(f map[string]any) { delete(f, "max_peak_threads") },
			"null":    func(f map[string]any) { f["max_peak_threads"] = nil },
		} {
			if err := load(edit); err == nil || !strings.Contains(err.Error(), "max_peak_threads") {
				t.Errorf("%s max_peak_threads: err = %v, want an error naming the field", name, err)
			}
		}
	})

	t.Run("CLI flags override policy file values", func(t *testing.T) {
		dir := t.TempDir()
		policyPath := filepath.Join(dir, "strict.json")
		strict := DefaultComparePolicy()
		strict.MaxP99MS, strict.MaxP999MS = 1, 2
		rawPolicy, err := json.Marshal(strict)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(policyPath, rawPolicy, 0o644); err != nil {
			t.Fatal(err)
		}
		candPath := filepath.Join(dir, "cand.json")
		cand := syntheticReport("oversubscribed", 5_000_000, 10_000_000, 0, 0, 0, 0)
		raw, err := json.Marshal(cand)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(candPath, raw, 0o644); err != nil {
			t.Fatal(err)
		}

		var out, errBuf bytes.Buffer
		if code := runCLI([]string{"compare", "--policy=" + policyPath, candPath}, &out, &errBuf); code != 1 {
			t.Fatalf("strict policy without override exited %d, want 1", code)
		}

		out.Reset()
		errBuf.Reset()
		if code := runCLI([]string{"compare", "--policy=" + policyPath, "--max-p99-ms=10", "--max-p999-ms=20", candPath}, &out, &errBuf); code != 0 {
			t.Fatalf("policy with CLI override exited %d, want 0 (out=%q err=%q)", code, out.String(), errBuf.String())
		}
	})
}
