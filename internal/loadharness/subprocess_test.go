package loadharness

import (
	"context"
	"os"
	"testing"
)

const (
	testSubprocessEnvKey    = "GUSSET_LOADHARNESS_TEST_CHILD"
	testSubprocessResultKey = "GUSSET_LOADHARNESS_TEST_RESULT"
)

func BenchmarkSubprocessHelperProbe(b *testing.B) {
	if !IsIsolatedSubprocess(testSubprocessEnvKey) {
		b.Skip("helper benchmark only invoked by TestRunIsolatedBenchmark")
	}
	if err := WriteSubprocessResult(testSubprocessResultKey, SubprocessResult{
		PID:     os.Getpid(),
		NsPerOp: 42.5,
		Metrics: map[string]float64{
			"bench-n": float64(b.N),
		},
	}); err != nil {
		b.Fatalf("WriteSubprocessResult failed: %v", err)
	}
}

func TestRunIsolatedBenchmark_DistinctPIDAndMetrics(t *testing.T) {
	if IsIsolatedSubprocess(testSubprocessEnvKey) {
		return
	}
	res, err := RunIsolatedBenchmark(
		context.Background(),
		testSubprocessEnvKey,
		testSubprocessResultKey,
		"^BenchmarkSubprocessHelperProbe$",
		3,
	)
	if err != nil {
		t.Fatalf("RunIsolatedBenchmark failed: %v", err)
	}
	if res.PID == 0 || res.PID == os.Getpid() {
		t.Fatalf("child PID = %d, want non-zero and != parent PID %d", res.PID, os.Getpid())
	}
	if res.NsPerOp != 42.5 {
		t.Errorf("NsPerOp = %v, want 42.5", res.NsPerOp)
	}
	if got := res.Metrics["bench-n"]; got != 3 {
		t.Errorf("bench-n = %v, want 3", got)
	}
}
