package e2e_test

import (
	"bytes"
	"sync"
	"testing"
	"unsafe"

	"github.com/bharathvbcr/gusset"
)

// testTraceCarrier implements gusset.TraceCarrier for end-to-end trace propagation tests.
type testTraceCarrier struct {
	traceID [16]byte
	spanID  [8]byte
}

func (c *testTraceCarrier) TraceID() [16]byte {
	return c.traceID
}

func (c *testTraceCarrier) SpanID() [8]byte {
	return c.spanID
}

// newTestTraceCarrier generates a deterministic or pseudo-random trace carrier.
func newTestTraceCarrier(seed byte) *testTraceCarrier {
	c := &testTraceCarrier{}
	for i := range c.traceID {
		c.traceID[i] = seed + byte(i)
	}
	for i := range c.spanID {
		c.spanID[i] = seed + byte(i*2)
	}
	return c
}

// is64ByteAligned returns true if the underlying slice pointer is aligned to 64 bytes.
func is64ByteAligned(buf []byte) bool {
	if len(buf) == 0 {
		return true
	}
	ptr := uintptr(unsafe.Pointer(&buf[0]))
	return ptr%64 == 0
}

// computeVectorSumSquaresOracle computes the expected uint64 sum of squares for vector inputs
// matching the diagnostic engine mode 10 vector computation.
func computeVectorSumSquaresOracle(data []byte) uint64 {
	var acc uint64
	for _, b := range data {
		v := uint64(b)
		acc += v * v
	}
	return acc
}

// generateDeterministicBytes fills a slice of length n with deterministic patterned bytes.
func generateDeterministicBytes(n int, seed byte) []byte {
	out := make([]byte, n)
	for i := range n {
		out[i] = byte(i) ^ seed
	}
	return out
}

// assertBytesEqual asserts that got and want match byte-for-byte.
func assertBytesEqual(t *testing.T, got, want []byte, label string) {
	t.Helper()
	if !bytes.Equal(got, want) {
		t.Fatalf("%s mismatch: len(got)=%d, len(want)=%d", label, len(got), len(want))
	}
}

// requireNoError asserts err is nil.
func requireNoError(t *testing.T, err error, action string) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s failed: %v", action, err)
	}
}

// uncollectedReaches returns a call observer and a channel it closes once n
// completed results sit uncollected on the handle. The observer runs after the
// result is stored and its permit returned, so a Submit made after the channel
// closes finds the WithMaxUncollected(n) ceiling reached.
func uncollectedReaches(n int) (<-chan struct{}, func(gusset.CallStats)) {
	reached := make(chan struct{})
	var once sync.Once
	return reached, func(st gusset.CallStats) {
		if st.Uncollected >= n {
			once.Do(func() { close(reached) })
		}
	}
}
