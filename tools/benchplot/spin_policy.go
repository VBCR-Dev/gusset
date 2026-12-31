package main

import (
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/bharathvbcr/gusset/tools/internal/benchfile"
)

// discoverSpinWorks pulls the serial work sizes from a spin-policy recording
// (BenchmarkCrossoverSerial/Gusset/...), ascending by iteration count.
func discoverSpinWorks(m map[string][]benchfile.Sample) []workPoint {
	const pre = "BenchmarkCrossoverSerial/Gusset/"
	var out []workPoint
	for name := range m {
		if !strings.HasPrefix(name, pre) {
			continue
		}
		frag := strings.TrimPrefix(name, pre)
		if frag == "noop" {
			out = append(out, workPoint{iters: 0, label: "noop"})
			continue
		}
		parts := strings.SplitN(frag, "it-", 2)
		if len(parts) != 2 {
			continue
		}
		n, err := strconv.Atoi(parts[0])
		if err != nil {
			continue
		}
		out = append(out, workPoint{iters: n, label: humanDuration(parts[1])})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].iters < out[j].iters })
	if len(out) < 2 {
		fatal(fmt.Errorf("found %d work sizes in spin-policy results; need at least 2", len(out)))
	}
	return out
}

// discoverSpinConcurrencies pulls the concurrency levels from
// BenchmarkCrossoverConcurrency/Gusset/conc<N>/... in ascending order.
func discoverSpinConcurrencies(m map[string][]benchfile.Sample) []int {
	const pre = "BenchmarkCrossoverConcurrency/Gusset/conc"
	seen := map[int]bool{}
	for name := range m {
		if !strings.HasPrefix(name, pre) {
			continue
		}
		rest := strings.TrimPrefix(name, pre)
		concStr, _, ok := strings.Cut(rest, "/")
		if !ok {
			continue
		}
		if n, err := strconv.Atoi(concStr); err == nil {
			seen[n] = true
		}
	}
	out := make([]int, 0, len(seen))
	for c := range seen {
		out = append(out, c)
	}
	sort.Ints(out)
	return out
}

// validateSpinPolicy checks that a spin-policy recording was captured from a
// clean working tree and that its arms agree on the deterministic rs_spin loop
// calibration within calibrationTolerance.
func validateSpinPolicy(f *benchfile.File) error {
	if err := checkCleanTree(f); err != nil {
		return err
	}
	if err := checkCalibrationAgreement(f.ByName); err != nil {
		return err
	}
	return nil
}

// loadSpinPolicy reads, validates, and builds the provenance caption for the
// committed spin-policy recording in dir.
func loadSpinPolicy(dir string) (*benchfile.File, string) {
	f := mustLoadFile(mustOne(dir, "spin-policy-*.txt"))
	if err := validateSpinPolicy(f); err != nil {
		fatal(err)
	}
	return f, formatCaption(extractProvenance(f))
}

// fmtCPUWithCoresCISpread renders CPU time per op with its 95% CI and min–max
// spread alongside the implied active core count (cpu-ns/op divided by wall
// ns/op).
func fmtCPUWithCoresCISpread(cpuSt sampleStats, cpuSum statSummary, wallMed float64) string {
	cell := fmtDurCISpread(cpuSt, cpuSum)
	if wallMed <= 0 {
		return cell
	}
	return fmt.Sprintf("%s (%.2f×)", cell, cpuSt.med/wallMed)
}

// renderSpinPolicyTables renders the R15 spin-policy comparison tables
// (SpinBalanced vs SpinLowCPU) from the committed spin-policy recording,
// including 95% confidence intervals, min–max spread, high-variance warnings,
// and provenance.
func renderSpinPolicyTables(sm map[string][]benchfile.Sample, caption string) string {
	works := discoverSpinWorks(sm)
	concs := discoverSpinConcurrencies(sm)

	var b strings.Builder
	b.WriteString("\n**Spin policy comparison (`SpinBalanced` vs `SpinLowCPU`).** " +
		"Medians with 95% confidence intervals (`± %`) and `(min–max)` spread from the committed spin-policy recording (`make bench-spin-policy`), showing wall-clock `ns/op` and process CPU time `cpu-ns/op` (`CPU / wall` in parentheses is the average active core count per call).\n\n")
	b.WriteString("| work per call | SpinBalanced wall | SpinBalanced CPU (cores) | SpinLowCPU wall | SpinLowCPU CPU (cores) |\n")
	b.WriteString("| --- | ---: | ---: | ---: | ---: |\n")
	var serialFlagged []highSpreadNote
	for _, w := range works {
		bwName, bwSt := statsByIters(sm, "BenchmarkCrossoverSerial/Gusset/", w.iters, "ns/op")
		bwSum := summarizeByIters(sm, "BenchmarkCrossoverSerial/Gusset/", w.iters, "ns/op")
		bcName, bcSt := statsByIters(sm, "BenchmarkCrossoverSerial/Gusset/", w.iters, "cpu-ns/op")
		bcSum := summarizeByIters(sm, "BenchmarkCrossoverSerial/Gusset/", w.iters, "cpu-ns/op")
		lwName, lwSt := statsByIters(sm, "BenchmarkCrossoverSerial/LowCPU/", w.iters, "ns/op")
		lwSum := summarizeByIters(sm, "BenchmarkCrossoverSerial/LowCPU/", w.iters, "ns/op")
		lcName, lcSt := statsByIters(sm, "BenchmarkCrossoverSerial/LowCPU/", w.iters, "cpu-ns/op")
		lcSum := summarizeByIters(sm, "BenchmarkCrossoverSerial/LowCPU/", w.iters, "cpu-ns/op")
		for _, item := range []highSpreadNote{
			{bwName, bwSt}, {bcName + " (cpu-ns/op)", bcSt},
			{lwName, lwSt}, {lcName + " (cpu-ns/op)", lcSt},
		} {
			if item.stats.isHighSpread() {
				serialFlagged = append(serialFlagged, item)
			}
		}
		b.WriteString(fmt.Sprintf("| %s | %s | %s | %s | %s |\n",
			w.label,
			fmtDurCISpread(bwSt, bwSum),
			fmtCPUWithCoresCISpread(bcSt, bcSum, bwSt.med),
			fmtDurCISpread(lwSt, lwSum),
			fmtCPUWithCoresCISpread(lcSt, lcSum, lwSt.med)))
	}
	b.WriteString(renderHighSpreadNote(serialFlagged))

	if len(concs) > 0 {
		// Find the 10_000-iteration (~10 µs) work size label for the concurrency table.
		const concIters = 10_000
		concLabel := "10k iters"
		for _, w := range works {
			if w.iters == concIters {
				concLabel = w.label
				break
			}
		}
		b.WriteString(fmt.Sprintf("\n**Concurrency sweep (`%s` work per call).** Medians with 95%% confidence intervals (`± %%`) and `(min–max)` spread for wall-clock and CPU time per call across `1/2/4/8` concurrent callers.\n\n", concLabel))
		b.WriteString("| callers | SpinBalanced wall | SpinBalanced CPU | SpinLowCPU wall | SpinLowCPU CPU |\n")
		b.WriteString("| ---: | ---: | ---: | ---: | ---: |\n")
		var concFlagged []highSpreadNote
		for _, c := range concs {
			gp := fmt.Sprintf("BenchmarkCrossoverConcurrency/Gusset/conc%d/", c)
			lp := fmt.Sprintf("BenchmarkCrossoverConcurrency/LowCPU/conc%d/", c)
			bwName, bwSt := statsByIters(sm, gp, concIters, "ns/op")
			bwSum := summarizeByIters(sm, gp, concIters, "ns/op")
			bcName, bcSt := statsByIters(sm, gp, concIters, "cpu-ns/op")
			bcSum := summarizeByIters(sm, gp, concIters, "cpu-ns/op")
			lwName, lwSt := statsByIters(sm, lp, concIters, "ns/op")
			lwSum := summarizeByIters(sm, lp, concIters, "ns/op")
			lcName, lcSt := statsByIters(sm, lp, concIters, "cpu-ns/op")
			lcSum := summarizeByIters(sm, lp, concIters, "cpu-ns/op")
			for _, item := range []highSpreadNote{
				{bwName, bwSt}, {bcName + " (cpu-ns/op)", bcSt},
				{lwName, lwSt}, {lcName + " (cpu-ns/op)", lcSt},
			} {
				if item.stats.isHighSpread() {
					concFlagged = append(concFlagged, item)
				}
			}
			b.WriteString(fmt.Sprintf("| %d | %s | %s | %s | %s |\n",
				c,
				fmtDurCISpread(bwSt, bwSum),
				fmtDurCISpread(bcSt, bcSum),
				fmtDurCISpread(lwSt, lwSum),
				fmtDurCISpread(lcSt, lcSum)))
		}
		b.WriteString(renderHighSpreadNote(concFlagged))
	}

	if _, ok := sm["BenchmarkCoLocatedWakeup/SpinBalanced"]; ok {
		b.WriteString("\n**Co-located goroutine wakeup latency.** Medians with 95% confidence intervals (`± %`) and `(min–max)` spread for wakeup overshoot of a goroutine sleeping 200 µs alongside continuous serial Gusset calls.\n\n")
		b.WriteString("| policy | wakeup overshoot | CPU time / cycle |\n")
		b.WriteString("| --- | ---: | ---: |\n")
		var wakeFlagged []highSpreadNote
		for _, policy := range []string{"SpinBalanced", "SpinLowCPU"} {
			key := "BenchmarkCoLocatedWakeup/" + policy
			wakeSt := mustStats(sm, key, "wakeup-ns/op")
			wakeSum := mustSummarize(sm, key, "wakeup-ns/op")
			cpuSt := mustStats(sm, key, "cpu-ns/op")
			cpuSum := mustSummarize(sm, key, "cpu-ns/op")
			if wakeSt.isHighSpread() {
				wakeFlagged = append(wakeFlagged, highSpreadNote{key + " (wakeup-ns/op)", wakeSt})
			}
			if cpuSt.isHighSpread() {
				wakeFlagged = append(wakeFlagged, highSpreadNote{key + " (cpu-ns/op)", cpuSt})
			}
			b.WriteString(fmt.Sprintf("| `%s` | %s | %s |\n",
				policy,
				fmtDurCISpread(wakeSt, wakeSum),
				fmtDurCISpread(cpuSt, cpuSum)))
		}
		b.WriteString(renderHighSpreadNote(wakeFlagged))
	}

	if caption != "" {
		b.WriteString("\n" + caption)
	}

	return b.String()
}
