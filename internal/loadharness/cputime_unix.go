//go:build unix

package loadharness

import "syscall"

// CPUTimeNS returns the process's cumulative user + system CPU time in
// nanoseconds via getrusage(RUSAGE_SELF).
func CPUTimeNS() int64 {
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil {
		return 0
	}
	return ru.Utime.Nano() + ru.Stime.Nano()
}
