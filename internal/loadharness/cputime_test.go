package loadharness

import (
	"runtime"
	"testing"
)

func TestCPUTimeNS_AdvancesUnderWork(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("CPUTimeNS uses getrusage on Unix")
	}
	before := CPUTimeNS()
	var acc uint64
	for i := range uint64(5_000_000) {
		acc += i * 3
	}
	runtime.KeepAlive(acc)
	after := CPUTimeNS()
	if after <= before {
		t.Fatalf("CPUTimeNS did not advance: before=%d after=%d", before, after)
	}
}
