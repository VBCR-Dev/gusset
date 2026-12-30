package main

import (
	"strings"
	"testing"

	"github.com/bharathvbcr/gusset/tools/internal/benchfile"
)

func spinSample(name string, wall, cpu float64) (string, []benchfile.Sample) {
	samples := make([]benchfile.Sample, 6)
	for i := range samples {
		samples[i] = benchfile.Sample{"ns/op": wall, "cpu-ns/op": cpu}
	}
	return name, samples
}

func TestRenderSpinPolicyTables(t *testing.T) {
	wakeupSamples := func(wall, cpu, wake float64) []benchfile.Sample {
		samples := make([]benchfile.Sample, 6)
		for i := range samples {
			samples[i] = benchfile.Sample{"ns/op": wall, "cpu-ns/op": cpu, "wakeup-ns/op": wake}
		}
		return samples
	}

	m := dataset(
		func() (string, []benchfile.Sample) {
			return spinSample("BenchmarkCrossoverSerial/Gusset/noop", 3500, 10000)
		},
		func() (string, []benchfile.Sample) {
			return spinSample("BenchmarkCrossoverSerial/LowCPU/noop", 80000, 95000)
		},
		func() (string, []benchfile.Sample) {
			return spinSample("BenchmarkCrossoverSerial/Gusset/1000it-1290ns", 5100, 14000)
		},
		func() (string, []benchfile.Sample) {
			return spinSample("BenchmarkCrossoverSerial/LowCPU/1000it-1290ns", 86000, 109000)
		},
		func() (string, []benchfile.Sample) {
			return spinSample("BenchmarkCrossoverSerial/Gusset/1450it-1890ns", 5600, 15800)
		},
		func() (string, []benchfile.Sample) {
			return spinSample("BenchmarkCrossoverSerial/LowCPU/1450it-1890ns", 87000, 111000)
		},
		func() (string, []benchfile.Sample) {
			return spinSample("BenchmarkCrossoverSerial/Gusset/10000it-12us", 20000, 56000)
		},
		func() (string, []benchfile.Sample) {
			return spinSample("BenchmarkCrossoverSerial/LowCPU/10000it-12us", 90000, 105000)
		},
		func() (string, []benchfile.Sample) {
			return spinSample("BenchmarkCrossoverConcurrency/Gusset/conc1/10000it-12us", 20000, 56000)
		},
		func() (string, []benchfile.Sample) {
			return spinSample("BenchmarkCrossoverConcurrency/LowCPU/conc1/10000it-12us", 90000, 105000)
		},
		func() (string, []benchfile.Sample) {
			return spinSample("BenchmarkCrossoverConcurrency/Gusset/conc2/10000it-12us", 22000, 48000)
		},
		func() (string, []benchfile.Sample) {
			return spinSample("BenchmarkCrossoverConcurrency/LowCPU/conc2/10000it-12us", 45000, 55000)
		},
		func() (string, []benchfile.Sample) {
			return "BenchmarkCoLocatedWakeup/SpinBalanced", wakeupSamples(750000, 2100000, 550000)
		},
		func() (string, []benchfile.Sample) {
			return "BenchmarkCoLocatedWakeup/SpinLowCPU", wakeupSamples(255000, 365000, 55000)
		},
	)

	caption := "*Provenance: `spin-policy-linux-amd64-go1.27.5-rust1.100.1.txt` — host `devbox` (linux/amd64), Go 1.27.5, Rust 1.100.1, recorded 2026-12-29.*\n"
	out := renderSpinPolicyTables(m, caption)
	for _, want := range []string{
		"Spin policy comparison",
		"| noop | 3.50 µs ± 0% (3.50 µs–3.50 µs) | 10.00 µs ± 0% (10.00 µs–10.00 µs) (2.86×) | 80.00 µs ± 0% (80.00 µs–80.00 µs) | 95.00 µs ± 0% (95.00 µs–95.00 µs) (1.19×) |",
		"| 1.3 µs |",
		"| 1.9 µs |",
		"| 12 µs | 20.00 µs ± 0% (20.00 µs–20.00 µs) | 56.00 µs ± 0% (56.00 µs–56.00 µs) (2.80×) | 90.00 µs ± 0% (90.00 µs–90.00 µs) | 105.00 µs ± 0% (105.00 µs–105.00 µs) (1.17×) |",
		"Concurrency sweep (`12 µs` work per call)",
		"| 1 | 20.00 µs ± 0% (20.00 µs–20.00 µs) | 56.00 µs ± 0% (56.00 µs–56.00 µs) | 90.00 µs ± 0% (90.00 µs–90.00 µs) | 105.00 µs ± 0% (105.00 µs–105.00 µs) |",
		"| 2 | 22.00 µs ± 0% (22.00 µs–22.00 µs) | 48.00 µs ± 0% (48.00 µs–48.00 µs) | 45.00 µs ± 0% (45.00 µs–45.00 µs) | 55.00 µs ± 0% (55.00 µs–55.00 µs) |",
		"Co-located goroutine wakeup latency",
		"| `SpinBalanced` | 550.00 µs ± 0% (550.00 µs–550.00 µs) | 2.1 ms ± 0% (2.1 ms–2.1 ms) |",
		"| `SpinLowCPU` | 55.00 µs ± 0% (55.00 µs–55.00 µs) | 365.00 µs ± 0% (365.00 µs–365.00 µs) |",
		caption,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
}
