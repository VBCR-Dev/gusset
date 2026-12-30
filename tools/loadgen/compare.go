package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"reflect"
	"strings"
)

// ComparePolicy defines regression and absolute threshold limits for `compare`.
type ComparePolicy struct {
	MaxP99RegressionPct    float64 `json:"max_p99_regression_pct"`
	MaxP999RegressionPct   float64 `json:"max_p999_regression_pct"`
	MaxP99MS               float64 `json:"max_p99_ms"`
	MaxP999MS              float64 `json:"max_p999_ms"`
	MaxRSSSlopeMiBPerMin   float64 `json:"max_rss_slope_mib_per_min"`
	MaxFDDelta             int     `json:"max_fd_delta"`
	MaxRingStalls          int     `json:"max_ring_stalls"`
	MaxUnexpectedErrors    uint64  `json:"max_unexpected_errors"`
	MinCPUIdlePct          float64 `json:"min_cpu_idle_pct"`
	MinSuccessRatePct      float64 `json:"min_success_rate_pct"`
	MaxDropRatePct         float64 `json:"max_drop_rate_pct"`
	MaxRustLiveBytesEndMiB float64 `json:"max_rust_live_bytes_end_mib"`
	MaxPeakThreads         int64   `json:"max_peak_threads"`
}

// DefaultComparePolicy returns conservative default thresholds for nightly CI
// and local release verification.
func DefaultComparePolicy() ComparePolicy {
	return ComparePolicy{
		MaxP99RegressionPct:    25.0,
		MaxP999RegressionPct:   35.0,
		MaxP99MS:               0,
		MaxP999MS:              0,
		MaxRSSSlopeMiBPerMin:   16.0,
		MaxFDDelta:             16,
		MaxRingStalls:          0,
		MaxUnexpectedErrors:    0,
		MinCPUIdlePct:          0,
		MinSuccessRatePct:      0,
		MaxDropRatePct:         0,
		MaxRustLiveBytesEndMiB: 0,
		MaxPeakThreads:         0,
	}
}

// LoadComparePolicy reads a JSON policy file from disk. The file must set every
// ComparePolicy field and no other: several limits read 0 as "off", so an
// omitted field would drop a check without anyone saying so.
func LoadComparePolicy(path string) (ComparePolicy, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return ComparePolicy{}, err
	}
	var policy ComparePolicy
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&policy); err != nil {
		return ComparePolicy{}, fmt.Errorf("parse policy %s: %w", path, err)
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return ComparePolicy{}, fmt.Errorf("parse policy %s: unexpected trailing data", path)
	}

	var set map[string]any
	if err := json.Unmarshal(b, &set); err != nil {
		return ComparePolicy{}, fmt.Errorf("parse policy %s: %w", path, err)
	}
	var missing []string
	for field := range reflect.TypeFor[ComparePolicy]().Fields() {
		if name := field.Tag.Get("json"); set[name] == nil {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		return ComparePolicy{}, fmt.Errorf("policy %s does not set %s", path, strings.Join(missing, ", "))
	}
	return policy, nil
}

// CompareResult holds the pass/fail verdict and detailed diagnostics.
type CompareResult struct {
	Passed              bool     `json:"passed"`
	Scenario            string   `json:"scenario"`
	HasBaseline         bool     `json:"has_baseline"`
	Failures            []string `json:"failures,omitempty"`
	Warnings            []string `json:"warnings,omitempty"`
	P99MS               float64  `json:"p99_ms"`
	P999MS              float64  `json:"p999_ms"`
	P99DeltaPct         float64  `json:"p99_delta_pct,omitempty"`
	P999DeltaPct        float64  `json:"p999_delta_pct,omitempty"`
	RSSSlopeMiB         float64  `json:"rss_slope_mib_per_min"`
	FDDelta             int      `json:"fd_delta"`
	RingStalls          int      `json:"ring_stalls"`
	UnexpectedErr       uint64   `json:"unexpected_errors"`
	SuccessRatePct      float64  `json:"success_rate_pct"`
	DropRatePct         float64  `json:"drop_rate_pct"`
	RustLiveBytesEndMiB float64  `json:"rust_live_bytes_end_mib"`
	PeakThreads         int64    `json:"peak_threads"`
}

// LoadReport reads and parses a JSON loadgen Report from disk.
func LoadReport(path string) (Report, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return Report{}, err
	}
	var r Report
	if err := json.Unmarshal(b, &r); err != nil {
		return Report{}, fmt.Errorf("parse %s: %w", path, err)
	}
	if r.SchemaVersion == 0 {
		return Report{}, fmt.Errorf("%s: missing schema_version (not a loadgen report)", path)
	}
	return r, nil
}

// EvaluateReport evaluates candidate against an optional baseline and policy.
func EvaluateReport(baseline *Report, candidate Report, policy ComparePolicy) CompareResult {
	var successRatePct float64
	if candidate.Summary.TotalRequests > 0 {
		successRatePct = 100.0 * float64(candidate.Summary.Succeeded) / float64(candidate.Summary.TotalRequests)
	}
	var dropRatePct float64
	if totalArrivals := candidate.Summary.TotalRequests + candidate.Summary.Dropped; totalArrivals > 0 {
		dropRatePct = 100.0 * float64(candidate.Summary.Dropped) / float64(totalArrivals)
	}
	rustLiveEndMiB := float64(candidate.Summary.RustLiveBytesEnd) / (1024.0 * 1024.0)

	res := CompareResult{
		Passed:              true,
		Scenario:            candidate.Config.Scenario,
		HasBaseline:         baseline != nil,
		P99MS:               nsToMS(candidate.Summary.LatencyNS.P99),
		P999MS:              nsToMS(candidate.Summary.LatencyNS.P999),
		RSSSlopeMiB:         candidate.Summary.RSSSlopeBytesPerMin / (1024.0 * 1024.0),
		FDDelta:             candidate.Summary.FDDelta,
		RingStalls:          candidate.Summary.RingStalls,
		UnexpectedErr:       candidate.Summary.Errors,
		SuccessRatePct:      successRatePct,
		DropRatePct:         dropRatePct,
		RustLiveBytesEndMiB: rustLiveEndMiB,
		PeakThreads:         candidate.Summary.PeakThreads,
	}

	fail := func(format string, args ...any) {
		res.Passed = false
		res.Failures = append(res.Failures, fmt.Sprintf(format, args...))
	}
	warn := func(format string, args ...any) {
		res.Warnings = append(res.Warnings, fmt.Sprintf(format, args...))
	}

	if candidate.Summary.TotalRequests == 0 {
		fail("candidate recorded 0 total requests")
	}

	// Host noise provenance check.
	if policy.MinCPUIdlePct > 0 {
		if !candidate.Provenance.CPUIdleMeasured {
			warn("host CPU idle could not be measured")
		} else {
			if candidate.Provenance.CPUIdleBeforePct < policy.MinCPUIdlePct {
				fail("host CPU idle before run %.1f%% < min %.1f%%", candidate.Provenance.CPUIdleBeforePct, policy.MinCPUIdlePct)
			}
			if candidate.Provenance.CPUIdleAfterPct < policy.MinCPUIdlePct {
				fail("host CPU idle after run %.1f%% < min %.1f%%", candidate.Provenance.CPUIdleAfterPct, policy.MinCPUIdlePct)
			}
		}
	}

	// Unexpected error check.
	if candidate.Summary.Errors > policy.MaxUnexpectedErrors {
		fail("unexpected errors %d > max %d", candidate.Summary.Errors, policy.MaxUnexpectedErrors)
	}

	// Success rate check.
	if policy.MinSuccessRatePct > 0 && res.SuccessRatePct < policy.MinSuccessRatePct {
		fail("success rate %.2f%% (%d/%d) < min %.2f%%",
			res.SuccessRatePct, candidate.Summary.Succeeded, candidate.Summary.TotalRequests, policy.MinSuccessRatePct)
	}

	// Open-loop arrival drop rate check.
	if policy.MaxDropRatePct > 0 && res.DropRatePct > policy.MaxDropRatePct {
		fail("drop rate %.2f%% (%d dropped) > max %.2f%%",
			res.DropRatePct, candidate.Summary.Dropped, policy.MaxDropRatePct)
	}

	// Ring stall check.
	if candidate.Summary.RingStalls > policy.MaxRingStalls {
		fail("ring stalls %d > max %d", candidate.Summary.RingStalls, policy.MaxRingStalls)
	}

	// FD leak check.
	if candidate.Summary.FDDelta > policy.MaxFDDelta {
		fail("open FD delta %+d (start=%d, end=%d) > max +%d",
			candidate.Summary.FDDelta, candidate.Summary.FDStart, candidate.Summary.FDEnd, policy.MaxFDDelta)
	}

	// RSS slope check (only positive growth is a leak).
	if policy.MaxRSSSlopeMiBPerMin > 0 && res.RSSSlopeMiB > policy.MaxRSSSlopeMiBPerMin {
		fail("RSS slope %.2f MiB/min > max %.2f MiB/min", res.RSSSlopeMiB, policy.MaxRSSSlopeMiBPerMin)
	}

	// Rust allocator live bytes at run end.
	if policy.MaxRustLiveBytesEndMiB > 0 && res.RustLiveBytesEndMiB > policy.MaxRustLiveBytesEndMiB {
		fail("rust_live_bytes_end %.2f MiB > max %.2f MiB", res.RustLiveBytesEndMiB, policy.MaxRustLiveBytesEndMiB)
	}

	// Peak OS thread bound.
	if policy.MaxPeakThreads > 0 && res.PeakThreads > policy.MaxPeakThreads {
		fail("peak threads %d > max %d", res.PeakThreads, policy.MaxPeakThreads)
	}

	// Absolute latency ceilings.
	if policy.MaxP99MS > 0 && res.P99MS > policy.MaxP99MS {
		fail("p99 latency %.3f ms > max %.3f ms", res.P99MS, policy.MaxP99MS)
	}
	if policy.MaxP999MS > 0 && res.P999MS > policy.MaxP999MS {
		fail("p99.9 latency %.3f ms > max %.3f ms", res.P999MS, policy.MaxP999MS)
	}

	// Baseline comparison.
	if baseline != nil {
		if baseline.Config.Scenario != "" && candidate.Config.Scenario != "" &&
			baseline.Config.Scenario != candidate.Config.Scenario {
			warn("scenario mismatch: baseline=%q candidate=%q", baseline.Config.Scenario, candidate.Config.Scenario)
		}
		if baseP99 := baseline.Summary.LatencyNS.P99; baseP99 > 0 {
			delta := 100.0 * float64(candidate.Summary.LatencyNS.P99-baseP99) / float64(baseP99)
			res.P99DeltaPct = delta
			if policy.MaxP99RegressionPct > 0 && delta > policy.MaxP99RegressionPct {
				fail("p99 latency regressed %+.1f%% (baseline=%.3f ms, candidate=%.3f ms, max=%+.1f%%)",
					delta, nsToMS(baseP99), res.P99MS, policy.MaxP99RegressionPct)
			}
		}
		if baseP999 := baseline.Summary.LatencyNS.P999; baseP999 > 0 {
			delta := 100.0 * float64(candidate.Summary.LatencyNS.P999-baseP999) / float64(baseP999)
			res.P999DeltaPct = delta
			if policy.MaxP999RegressionPct > 0 && delta > policy.MaxP999RegressionPct {
				fail("p99.9 latency regressed %+.1f%% (baseline=%.3f ms, candidate=%.3f ms, max=%+.1f%%)",
					delta, nsToMS(baseP999), res.P999MS, policy.MaxP999RegressionPct)
			}
		}
	}

	return res
}

func nsToMS(ns int64) float64 {
	return float64(ns) / 1e6
}

// WriteCompareSummary formats a human-readable pass/fail report to w.
func WriteCompareSummary(w io.Writer, res CompareResult) {
	status := "PASS"
	if !res.Passed {
		status = "FAIL"
	}
	fmt.Fprintf(w, "loadgen compare [%s] scenario=%s\n", status, res.Scenario)
	if res.HasBaseline {
		fmt.Fprintf(w, "  p99:   %.3f ms (%+.1f%% vs baseline)\n", res.P99MS, res.P99DeltaPct)
		fmt.Fprintf(w, "  p99.9: %.3f ms (%+.1f%% vs baseline)\n", res.P999MS, res.P999DeltaPct)
	} else {
		fmt.Fprintf(w, "  p99:   %.3f ms\n", res.P99MS)
		fmt.Fprintf(w, "  p99.9: %.3f ms\n", res.P999MS)
	}
	fmt.Fprintf(w, "  rss_slope: %.2f MiB/min | fd_delta: %+d | ring_stalls: %d | errors: %d\n",
		res.RSSSlopeMiB, res.FDDelta, res.RingStalls, res.UnexpectedErr)
	fmt.Fprintf(w, "  success_rate: %.2f%% | drop_rate: %.2f%% | rust_live_end: %.2f MiB | peak_threads: %d\n",
		res.SuccessRatePct, res.DropRatePct, res.RustLiveBytesEndMiB, res.PeakThreads)
	for _, warn := range res.Warnings {
		fmt.Fprintf(w, "  WARN: %s\n", warn)
	}
	for _, f := range res.Failures {
		fmt.Fprintf(w, "  FAIL: %s\n", f)
	}
}
