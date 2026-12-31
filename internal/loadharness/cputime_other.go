//go:build !unix

package loadharness

// CPUTimeNS returns 0 on non-Unix platforms where syscall.Getrusage is absent.
func CPUTimeNS() int64 {
	return 0
}
