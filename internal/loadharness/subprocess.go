package loadharness

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
)

// SubprocessResult carries structured benchmark metrics collected inside an
// isolated child test process back to its parent benchmark.
type SubprocessResult struct {
	PID     int                `json:"pid"`
	NsPerOp float64            `json:"ns_per_op"`
	Metrics map[string]float64 `json:"metrics"`
}

// IsIsolatedSubprocess reports whether the current process was re-executed as
// an isolated child via RunIsolatedBenchmark.
func IsIsolatedSubprocess(envKey string) bool {
	return os.Getenv(envKey) == "1"
}

// WriteSubprocessResult writes res as JSON to the file path stored in
// envResultKey. It is a no-op if envResultKey is unset.
func WriteSubprocessResult(envResultKey string, res SubprocessResult) error {
	path := os.Getenv(envResultKey)
	if path == "" {
		return nil
	}
	if res.PID == 0 {
		res.PID = os.Getpid()
	}
	raw, err := json.Marshal(res)
	if err != nil {
		return fmt.Errorf("marshal subprocess result: %w", err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		return fmt.Errorf("write subprocess result %s: %w", path, err)
	}
	return nil
}

// RunIsolatedBenchmark re-executes the current test binary in a fresh OS
// process for a single benchmark pattern and exact iteration count benchN,
// isolating process-wide high-water marks such as OS thread counts.
func RunIsolatedBenchmark(ctx context.Context, envKey, envResultKey, benchPattern string, benchN int) (SubprocessResult, error) {
	exe, err := os.Executable()
	if err != nil {
		return SubprocessResult{}, fmt.Errorf("resolve executable: %w", err)
	}
	tmpDir, err := os.MkdirTemp("", "gusset-loadharness-*")
	if err != nil {
		return SubprocessResult{}, fmt.Errorf("create temp dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	resPath := filepath.Join(tmpDir, "result.json")
	args := []string{
		"-test.run=^$",
		"-test.bench=" + benchPattern,
		"-test.benchtime=" + strconv.Itoa(max(benchN, 1)) + "x",
		"-test.count=1",
	}
	cmd := exec.CommandContext(ctx, exe, args...)
	cmd.Env = append(os.Environ(),
		envKey+"=1",
		envResultKey+"="+resPath,
		"GOMAXPROCS="+strconv.Itoa(runtime.GOMAXPROCS(0)),
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return SubprocessResult{}, fmt.Errorf("isolated benchmark %s failed: %w\noutput:\n%s", benchPattern, err, string(out))
	}

	raw, err := os.ReadFile(resPath)
	if err != nil {
		return SubprocessResult{}, fmt.Errorf("read isolated benchmark result %s: %w\noutput:\n%s", resPath, err, string(out))
	}
	var res SubprocessResult
	if err := json.Unmarshal(raw, &res); err != nil {
		return SubprocessResult{}, fmt.Errorf("decode isolated benchmark result: %w", err)
	}
	return res, nil
}
