package main

import (
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/bharathvbcr/gusset/tools/internal/benchfile"
)

func TestRenderSIMDTableWithAndWithoutCopyIn(t *testing.T) {
	dir := t.TempDir()
	legacy := writeBenchFixture(t, dir, "simd.txt", `# gusset-bench: v1
# gusset-bench-recorded: 2026-09-25T23:25:00Z
# gusset-bench-host: vm
# gusset-bench-count: 2
# gusset-bench-cpu-idle-before: 99.0
# gusset-bench-cpu-idle-after: 99.0
# gusset-bench-min-idle: 60
# gusset-bench-exclusive: yes
goos: linux
goarch: amd64
cpu: Intel(R) Xeon(R) Processor @ 2.80GHz
BenchmarkSumSquares/65536B/GoScalar-4	1000	42000 ns/op	1560 MB/s
BenchmarkSumSquares/65536B/GoScalar-4	1000	43000 ns/op	1524 MB/s
BenchmarkSumSquares/65536B/GoSIMD-4	1000	13500 ns/op	4854 MB/s
BenchmarkSumSquares/65536B/GoSIMD-4	1000	14500 ns/op	4519 MB/s
BenchmarkSumSquares/65536B/Gusset-4	1000	19500 ns/op	3360 MB/s
BenchmarkSumSquares/65536B/Gusset-4	1000	20500 ns/op	3196 MB/s
BenchmarkSumSquares/1048576B/GoScalar-4	100	720000 ns/op	1456 MB/s
BenchmarkSumSquares/1048576B/GoScalar-4	100	730000 ns/op	1436 MB/s
BenchmarkSumSquares/1048576B/GoSIMD-4	100	240000 ns/op	4369 MB/s
BenchmarkSumSquares/1048576B/GoSIMD-4	100	244000 ns/op	4297 MB/s
BenchmarkSumSquares/1048576B/Gusset-4	100	150000 ns/op	6990 MB/s
BenchmarkSumSquares/1048576B/Gusset-4	100	152000 ns/op	6898 MB/s
`)

	legacyTable := renderSIMDTable(legacy, "**Legacy SIMD**", "Gusset → Rust (zero-copy)")
	if strings.Contains(legacyTable, "copy-in") {
		t.Errorf("3-arm legacy table should not include copy-in column:\n%s", legacyTable)
	}
	for _, want := range []string{
		"| 64 KiB |", "| 1 MiB |",
		"42.50 µs (42.00 µs–43.00 µs)",
		"`simd.txt`",
		"recorded 2026-09-25",
	} {
		if !strings.Contains(legacyTable, want) {
			t.Errorf("legacy SIMD table missing %q:\n%s", want, legacyTable)
		}
	}

	copyIn := writeBenchFixture(t, dir, "simd-copyin-linux-amd64-go1.27.0-rust1.100.1.txt", `# gusset-bench: v1
# gusset-bench-recorded: 2026-12-18T12:00:00Z
# gusset-bench-host: devbox
# gusset-bench-count: 2
# gusset-bench-cpu-idle-before: 99.0
# gusset-bench-cpu-idle-after: 99.0
# gusset-bench-min-idle: 60
# gusset-bench-exclusive: yes
goos: linux
goarch: amd64
cpu: Intel(R) Xeon(R) CPU @ 2.30GHz
BenchmarkSumSquares/65536B/GoScalar-4	1000	42000 ns/op	1560 MB/s
BenchmarkSumSquares/65536B/GoScalar-4	1000	43000 ns/op	1524 MB/s
BenchmarkSumSquares/65536B/GoSIMD-4	1000	20000 ns/op	3276 MB/s
BenchmarkSumSquares/65536B/GoSIMD-4	1000	21000 ns/op	3120 MB/s
BenchmarkSumSquares/65536B/Gusset-4	1000	8000 ns/op	8192 MB/s
BenchmarkSumSquares/65536B/Gusset-4	1000	8400 ns/op	7801 MB/s
BenchmarkSumSquares/65536B/GussetCopyIn-4	1000	23000 ns/op	2849 MB/s
BenchmarkSumSquares/65536B/GussetCopyIn-4	1000	25000 ns/op	2621 MB/s
`)

	copyInTable := renderSIMDTable(copyIn, "**Copy-in SIMD**", "Gusset → Rust (zero-copy)")
	for _, want := range []string{
		"| Input | Go scalar | Go SIMD | Gusset → Rust (zero-copy) | Gusset → Rust (copy-in) |",
		"8.20 µs (8.00 µs–8.40 µs)",
		"24.00 µs (23.00 µs–25.00 µs)",
		"`simd-copyin-linux-amd64-go1.27.0-rust1.100.1.txt`",
		"Go 1.27.0, Rust 1.100.1",
	} {
		if !strings.Contains(copyInTable, want) {
			t.Errorf("copy-in SIMD table missing %q:\n%s", want, copyInTable)
		}
	}
}

func TestRenderSIMDCgoBlockIncludesRawCgoSemCgoAndParallel(t *testing.T) {
	dir := t.TempDir()
	var sb strings.Builder
	sb.WriteString(`# gusset-bench: v1
# gusset-bench-recorded: 2026-12-29T12:00:00Z
# gusset-bench-host: devbox
# gusset-bench-count: 6
# gusset-bench-cpu-idle-before: 99.0
# gusset-bench-cpu-idle-after: 99.0
# gusset-bench-min-idle: 60
# gusset-bench-exclusive: yes
goos: linux
goarch: amd64
cpu: Intel(R) Xeon(R) CPU @ 2.30GHz
`)
	addRep := func(name string, ns, cpuNS, bOp, allocs float64) {
		for range 6 {
			fmt.Fprintf(&sb, "%s\t1000\t%.2f ns/op\t%.2f cpu-ns/op\t%.0f B/op\t%.0f allocs/op\n",
				name, ns, cpuNS, bOp, allocs)
		}
	}
	for _, sz := range []struct {
		bytes  int
		inline bool
	}{
		{256, true},
		{4000, true},
		{65536, false},
		{1048576, false},
	} {
		scale := float64(sz.bytes) / 256.0
		szStr := strconv.Itoa(sz.bytes)
		// Serial
		addRep("BenchmarkSumSquares/"+szStr+"B/GoScalar-4", 150*scale, 150*scale, 0, 0)
		addRep("BenchmarkSumSquares/"+szStr+"B/GoSIMD-4", 90*scale, 90*scale, 0, 0)
		addRep("BenchmarkSumSquares/"+szStr+"B/RawCgo-4", 60+24*scale, 60+24*scale, 0, 0)
		addRep("BenchmarkSumSquares/"+szStr+"B/SemCgo-4", 90+24*scale, 90+24*scale, 0, 0)
		if sz.inline {
			addRep("BenchmarkSumSquares/"+szStr+"B/Gusset-4", 3500+24*scale, 5000+24*scale, 8, 1)
		} else {
			addRep("BenchmarkSumSquares/"+szStr+"B/GussetCopy-4", 4000+90*scale, 6000+90*scale, 8, 1)
			addRep("BenchmarkSumSquares/"+szStr+"B/GussetZeroCopy-4", 3500+24*scale, 5000+24*scale, 8, 1)
			addRep("BenchmarkSumSquares/"+szStr+"B/GussetCopyIn-4", 5000+110*scale, 7000+110*scale, 48, 3)
		}
		// Parallel
		addRep("BenchmarkSumSquaresParallel/"+szStr+"B/GoScalar-4", 40*scale, 160*scale, 0, 0)
		addRep("BenchmarkSumSquaresParallel/"+szStr+"B/GoSIMD-4", 25*scale, 100*scale, 0, 0)
		addRep("BenchmarkSumSquaresParallel/"+szStr+"B/RawCgo-4", 20+8*scale, 80+32*scale, 0, 0)
		addRep("BenchmarkSumSquaresParallel/"+szStr+"B/SemCgo-4", 30+8*scale, 120+32*scale, 0, 0)
		if sz.inline {
			addRep("BenchmarkSumSquaresParallel/"+szStr+"B/Gusset-4", 2000+8*scale, 4000+32*scale, 8, 1)
		} else {
			addRep("BenchmarkSumSquaresParallel/"+szStr+"B/GussetCopy-4", 2500+30*scale, 5000+100*scale, 8, 1)
			addRep("BenchmarkSumSquaresParallel/"+szStr+"B/GussetZeroCopy-4", 2000+8*scale, 4000+32*scale, 8, 1)
			addRep("BenchmarkSumSquaresParallel/"+szStr+"B/GussetCopyIn-4", 3000+40*scale, 6000+120*scale, 48, 3)
		}
	}

	f := writeBenchFixture(t, dir, "simd-cgo-linux-amd64-go1.27.5-rust1.100.1.txt", sb.String())
	out := renderSIMDCgoBlock(f)
	for _, want := range []string{
		"| Input | Go scalar | Go SIMD | RawCgo | SemCgo | Gusset (copy) | Gusset (zero-copy) | Gusset (copy-in) |",
		"— (inline)",
		"GB/s",
		"cpu-ns/op",
		"allocs/op",
		"Parallel",
		// By the fixture's formulas at 256 B: serial RawCgo 84 ns against Go
		// SIMD 90 ns, parallel 28 ns against 25 ns.
		"| 256 B | RawCgo | Go SIMD |",
		"`simd-cgo-linux-amd64-go1.27.5-rust1.100.1.txt`",
		"Go 1.27.5, Rust 1.100.1",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("SIMD cgo block missing %q:\n%s", want, out)
		}
	}
}

func TestFastestGoSliceArmsNamesOverlapsAndIgnoresZeroCopy(t *testing.T) {
	const p = "BenchmarkSumSquares/65536B/"
	arm := func(name string, vs ...float64) func() (string, []benchfile.Sample) {
		return func() (string, []benchfile.Sample) { return ns(p+name, vs...) }
	}
	m := dataset(
		arm("GoScalar", 900, 900, 900, 900, 900, 900),
		arm("GoSIMD", 200, 201, 202, 203, 204, 205),
		arm("RawCgo", 100, 101, 102, 103, 104, 110),
		arm("SemCgo", 109, 111, 112, 113, 114, 115),
		arm("GussetCopy", 300, 300, 300, 300, 300, 300),
		arm("GussetZeroCopy", 10, 10, 10, 10, 10, 10),
		arm("GussetCopyIn", 400, 400, 400, 400, 400, 400),
	)
	sz := simdSize{65536, "64 KiB", false}
	if got, want := fastestGoSliceArms(m, "BenchmarkSumSquares", sz), "RawCgo, SemCgo"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	// With five samples there is no interval, so nothing can be called faster.
	for name, s := range m {
		m[name] = s[:5]
	}
	got := fastestGoSliceArms(m, "BenchmarkSumSquares", sz)
	if n := len(strings.Split(got, ", ")); n != 6 {
		t.Errorf("without intervals got %q, want all 6 Go-slice arms", got)
	}
}
