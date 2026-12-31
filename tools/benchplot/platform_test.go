package main

import (
	"strings"
	"testing"

	"github.com/bharathvbcr/gusset/tools/internal/benchfile"
)

// A recording filed in the other platform's directory would be printed under a
// heading naming the wrong machine.
func TestCheckPlatformRefusesAMisfiledRecording(t *testing.T) {
	linux := fileProvenance{File: "transport-x.txt", Goos: "linux", Goarch: "amd64"}
	if err := checkPlatform(linux, "linux/amd64"); err != nil {
		t.Fatalf("matching platform refused: %v", err)
	}
	if err := checkPlatform(linux, "darwin/arm64"); err == nil || !strings.Contains(err.Error(), "charted as darwin/arm64") {
		t.Fatalf("misfiled recording: err = %v, want a refusal naming darwin/arm64", err)
	}
	if err := checkPlatform(fileProvenance{File: "bare.txt"}, "darwin/arm64"); err == nil {
		t.Fatal("a recording with no goos/goarch was accepted")
	}
}

// One block carries both platforms, each under its own name, and only the one
// with the extra arms gets their columns.
func TestRenderDocTablesKeepsPlatformsApart(t *testing.T) {
	tm, rm, sm, gm := multiArmSamples()
	full := platformData{name: "linux/amd64", tm: tm, works: discoverWorks(tm), parallel: "4 goroutines",
		raw: rm, sem: sm, gus: gm, concs: []int{32, 2048}}

	pair := full
	pair.name, pair.parallel, pair.sem = "darwin/arm64", "18 goroutines", nil
	pair.tm = nil
	for name, samples := range tm {
		if strings.Contains(name, "/RawCgo/") || strings.Contains(name, "/Gusset/") {
			pair.tm = mergeSamples(pair.tm, map[string][]benchfile.Sample{name: samples})
		}
	}

	block := renderDocTables(pair, full)
	darwin, linux, ok := strings.Cut(block, "does (linux/amd64).**")
	if !ok || !strings.Contains(darwin, "does (darwin/arm64).**") {
		t.Fatalf("block does not head both platforms:\n%s", block)
	}
	for _, want := range []string{"| cgo, 18 goroutines |", "| peak threads, cgo | peak threads, Gusset |",
		"for blocking cgo and **40 MiB** for Gusset, over 30 and 1 extra OS threads"} {
		if !strings.Contains(darwin, want) {
			t.Errorf("two-transport tables missing %q:\n%s", want, darwin)
		}
	}
	if strings.Contains(darwin, "SemCgo") || strings.Contains(darwin, "PureGo") {
		t.Errorf("two-transport tables name a transport that was not recorded:\n%s", darwin)
	}
	for _, want := range []string{"PureGo, serial", "peak threads, SemCgo", ", and **40 MiB** for Gusset, over 30, 1, and 1 extra"} {
		if !strings.Contains(linux, want) {
			t.Errorf("five-transport tables missing %q:\n%s", want, linux)
		}
	}
}

func TestBenchplotRejectsDirtyAndSingleSampleRecordings(t *testing.T) {
	dirty := &benchfile.File{
		Path: "transport-linux-amd64.txt",
		Env:  &benchfile.Env{Raw: map[string]string{"commit-modified": "13", "count": "6"}},
	}
	if err := checkCleanTree(dirty); err == nil || !strings.Contains(err.Error(), "commit-modified: 13") {
		t.Fatalf("checkCleanTree accepted dirty recording: err = %v", err)
	}

	clean := &benchfile.File{
		Path: "transport-linux-amd64.txt",
		Env:  &benchfile.Env{Raw: map[string]string{"commit-modified": "0", "count": "6"}},
	}
	if err := checkCleanTree(clean); err != nil {
		t.Fatalf("checkCleanTree rejected clean recording: %v", err)
	}

	legacy := &benchfile.File{
		Path: "transport-darwin-arm64.txt",
		Env:  &benchfile.Env{Raw: map[string]string{"count": "10"}},
	}
	if err := checkCleanTree(legacy); err != nil {
		t.Fatalf("checkCleanTree rejected historical recording without commit-modified: %v", err)
	}

	singleSample := &benchfile.File{
		Path: "threads-gusset-linux-amd64.txt",
		Env:  &benchfile.Env{Raw: map[string]string{"commit-modified": "0", "count": "1"}},
		Rows: make([]benchfile.Row, 1),
	}
	if err := checkMinPressureSamples(singleSample, minPressureSamples); err == nil || !strings.Contains(err.Error(), "PRESSURE_COUNT=6") {
		t.Fatalf("checkMinPressureSamples accepted count=1 recording: err = %v", err)
	}

	sixSamples := &benchfile.File{
		Path: "threads-gusset-linux-amd64.txt",
		Env:  &benchfile.Env{Raw: map[string]string{"commit-modified": "0", "count": "6"}},
		Rows: make([]benchfile.Row, 6),
	}
	if err := checkMinPressureSamples(sixSamples, minPressureSamples); err != nil {
		t.Fatalf("checkMinPressureSamples rejected count=6 recording: %v", err)
	}

	// Spin-policy gate rejects both dirty trees and >10% calibration mismatches.
	dirtySpin := &benchfile.File{
		Path:   "spin-policy-linux-amd64.txt",
		Env:    &benchfile.Env{Raw: map[string]string{"commit-modified": "14"}},
		ByName: map[string][]benchfile.Sample{},
	}
	if err := validateSpinPolicy(dirtySpin); err == nil || !strings.Contains(err.Error(), "commit-modified: 14") {
		t.Fatalf("validateSpinPolicy accepted dirty recording: err = %v", err)
	}

	mismatchedSpin := &benchfile.File{
		Path: "spin-policy-linux-amd64.txt",
		Env:  &benchfile.Env{Raw: map[string]string{"commit-modified": "0"}},
		ByName: dataset(
			func() (string, []benchfile.Sample) {
				return ns("BenchmarkCrossoverConcurrency/Gusset/conc1/10000it-12us", 20000)
			},
			func() (string, []benchfile.Sample) {
				return ns("BenchmarkCrossoverConcurrency/LowCPU/conc1/10000it-17us", 90000)
			},
		),
	}
	if err := validateSpinPolicy(mismatchedSpin); err == nil || !strings.Contains(err.Error(), "disagree by") {
		t.Fatalf("validateSpinPolicy accepted >10%% calibration mismatch: err = %v", err)
	}

	cleanSpin := &benchfile.File{
		Path: "spin-policy-linux-amd64.txt",
		Env:  &benchfile.Env{Raw: map[string]string{"commit-modified": "0"}},
		ByName: dataset(
			func() (string, []benchfile.Sample) {
				return ns("BenchmarkCrossoverSerial/Gusset/1000it-1290ns", 5000)
			},
			func() (string, []benchfile.Sample) {
				return ns("BenchmarkCrossoverSerial/LowCPU/1000it-1310ns", 85000)
			},
		),
	}
	if err := validateSpinPolicy(cleanSpin); err != nil {
		t.Fatalf("validateSpinPolicy rejected clean calibrated recording: %v", err)
	}
}
