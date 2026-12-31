package gusset

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/gusset/internal/ffi"
)

func TestTelemetry_FlagOffPerformsZeroSlotWrites(t *testing.T) {
	h, err := Open(WithPoolSize(2), WithDiagnosticEngine())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	s := h.state
	if s.callFlags&ffi.FlagTelemetry != 0 {
		t.Fatalf("FlagTelemetry must be clear when WithCallObserver is unset; got flags=%#x", s.callFlags)
	}
	if !s.ring.Attached() {
		t.Fatal("expected completion ring to be attached")
	}

	sentinel := ffi.SlotTelemetry{
		QueueDelayNS: 0xDEADBEEFCAFEBABE,
		ExecNS:       0x1122334455667788,
		WorkerID:     0xABCD1234,
		OutcomeFlags: 0x5678EF01,
	}
	for i := uint64(0); i < s.ring.Capacity; i++ {
		s.ring.SetTelemetryForTest(i, sentinel)
	}

	// Run enough calls to wrap through every ring slot multiple times.
	ctx := context.Background()
	for i := 0; i < int(s.ring.Capacity)*3; i++ {
		out, err := h.Call(ctx, []byte{0, byte(i)})
		if err != nil {
			t.Fatalf("Call %d failed: %v", i, err)
		}
		if len(out) != 2 || out[1] != byte(i) {
			t.Fatalf("Call %d unexpected output: %v", i, out)
		}
	}

	for i := uint64(0); i < s.ring.Capacity; i++ {
		if got := s.ring.Telemetry(i, s.ring.Capacity-1); got != sentinel {
			t.Fatalf("slot %d telemetry modified with the flag off: %+v", i, got)
		}
	}
}

func TestTelemetry_NilObserverClearsFlag(t *testing.T) {
	h, err := Open(
		WithPoolSize(1),
		WithDiagnosticEngine(),
		WithCallObserver(func(CallStats) { t.Error("unexpected observer call") }),
		WithCallObserver(nil),
	)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	if h.state.callFlags&ffi.FlagTelemetry != 0 {
		t.Fatalf("WithCallObserver(nil) must clear FlagTelemetry; got %#x", h.state.callFlags)
	}
	if _, err := h.Call(context.Background(), []byte{0, 1}); err != nil {
		t.Fatalf("Call: %v", err)
	}
}

func TestTelemetry_ObserverReceivesTimingsOutcomesAndGauges(t *testing.T) {
	var mu sync.Mutex
	observed := make(map[uint64]CallStats)
	obsCh := make(chan CallStats, 32)

	h, err := Open(
		WithPoolSize(2),
		WithDiagnosticEngine(),
		WithBufferBudget(4096),
		WithCallObserver(func(st CallStats) {
			mu.Lock()
			observed[st.Ticket] = st
			mu.Unlock()
			obsCh <- st
		}),
	)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	if h.state.callFlags&ffi.FlagTelemetry == 0 {
		t.Fatalf("FlagTelemetry must be set when WithCallObserver is configured")
	}

	waitObs := func() CallStats {
		t.Helper()
		select {
		case st := <-obsCh:
			return st
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for CallStats observation")
			return CallStats{}
		}
	}

	ctx := context.Background()

	// Allocate a live buffer so BufBytes gauge is non-zero during calls.
	buf, err := h.NewBuffer(256)
	if err != nil {
		t.Fatalf("NewBuffer: %v", err)
	}
	defer buf.Free()

	// 1. Small inline OK call.
	out, err := h.Call(ctx, []byte{0, 42})
	if err != nil || len(out) != 2 || out[1] != 42 {
		t.Fatalf("inline Call: out=%v err=%v", out, err)
	}
	st := waitObs()
	if !st.TelemetryAvailable {
		t.Fatal("expected TelemetryAvailable=true on ring completion")
	}
	if st.Err != nil {
		t.Fatalf("expected nil Err, got %v", st.Err)
	}
	if st.OutcomeFlags != (TelemetryOutcomeOK | TelemetryOutcomeInline) {
		t.Fatalf("inline outcome flags = %#x, want %#x", st.OutcomeFlags, TelemetryOutcomeOK|TelemetryOutcomeInline)
	}
	if st.WorkerID >= 2 {
		t.Fatalf("unexpected WorkerID %d for pool size 2", st.WorkerID)
	}
	if st.BufBytes < 256 {
		t.Fatalf("BufBytes gauge = %d, want >= 256", st.BufBytes)
	}
	if st.Poisoned {
		t.Fatal("expected Poisoned=false before any panic")
	}

	// 2. Non-inline OK call (> InlineResultMax bytes).
	largeIn := make([]byte, 128)
	largeIn[0] = 0 // diagnostic echo
	out, err = h.Call(ctx, largeIn)
	if err != nil || len(out) != 128 {
		t.Fatalf("non-inline Call: len=%d err=%v", len(out), err)
	}
	st = waitObs()
	if !st.TelemetryAvailable {
		t.Fatal("expected TelemetryAvailable=true on non-inline ring completion")
	}
	if st.OutcomeFlags != TelemetryOutcomeOK {
		t.Fatalf("non-inline outcome flags = %#x, want %#x", st.OutcomeFlags, TelemetryOutcomeOK)
	}

	// 3. Error call (unregistered nonzero opcode; its message fits inline in the
	// 80-byte completion record).
	_, err = h.Call(ContextWithOpcode(ctx, 99999), []byte{0})
	if err == nil {
		t.Fatal("expected error for unregistered opcode")
	}
	st = waitObs()
	if !st.TelemetryAvailable {
		t.Fatal("expected TelemetryAvailable=true on error completion")
	}
	if st.Err == nil {
		t.Fatal("expected non-nil CallStats.Err on error completion")
	}
	wantErrFlags := TelemetryOutcomeErr | TelemetryOutcomeInline
	if st.OutcomeFlags != wantErrFlags {
		t.Fatalf("error outcome flags = %#x, want %#x", st.OutcomeFlags, wantErrFlags)
	}

	// 4. Uncollected gauge: Submit without Wait, observe Uncollected >= 1, then collect.
	t1, err := h.Submit(ctx, []byte{0, 1})
	if err != nil {
		t.Fatalf("Submit 1: %v", err)
	}
	st1 := waitObs()
	if st1.Uncollected < 1 {
		t.Fatalf("expected Uncollected >= 1 after unawaited Submit, got %d", st1.Uncollected)
	}
	if _, err := h.Wait(ctx, t1); err != nil {
		t.Fatalf("Wait 1: %v", err)
	}

	// 4b. A deadline that expires inside the engine (mode 5 polls ctx.check()).
	// Nobody waits on the ticket until it has completed, so Go never cancels it
	// and only Rust's own deadline can stop the job.
	unwaitedCtx, unwaitedCancel := context.WithTimeout(ctx, 15*time.Millisecond)
	defer unwaitedCancel()
	t2, err := h.Submit(unwaitedCtx, []byte{5})
	if err != nil {
		t.Fatalf("Submit mode 5: %v", err)
	}
	st = waitObs()
	if !st.TelemetryAvailable {
		t.Fatal("expected TelemetryAvailable=true on deadline completion")
	}
	deadlineFlags := TelemetryOutcomeCancelled | TelemetryOutcomeDeadline | TelemetryOutcomeInline
	if st.OutcomeFlags != deadlineFlags {
		t.Fatalf("deadline outcome flags = %#x, want %#x", st.OutcomeFlags, deadlineFlags)
	}
	if _, err := h.Wait(ctx, t2); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Wait mode 5: %v, want context.DeadlineExceeded", err)
	}

	// 4c. A waiting caller also cancels the ticket when its context expires, and
	// either signal can reach the engine first: the deadline bit may be absent,
	// the cancelled bit may not.
	waitedCtx, waitedCancel := context.WithTimeout(ctx, 15*time.Millisecond)
	defer waitedCancel()
	_, err = h.Call(waitedCtx, []byte{5})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Call mode 5: %v, want context.DeadlineExceeded", err)
	}
	st = waitObs()
	if !st.TelemetryAvailable {
		t.Fatal("expected TelemetryAvailable=true on cancelled completion")
	}
	cancelledFlags := TelemetryOutcomeCancelled | TelemetryOutcomeInline
	if st.OutcomeFlags != cancelledFlags && st.OutcomeFlags != deadlineFlags {
		t.Fatalf("waited deadline outcome flags = %#x, want %#x or %#x",
			st.OutcomeFlags, cancelledFlags, deadlineFlags)
	}

	// 5. Panic call sets OutcomeFlags = TelemetryOutcomePanic and Poisoned = true.
	_, err = h.Call(ctx, []byte{1})
	if !errors.Is(err, ErrPanic) {
		t.Fatalf("expected ErrPanic, got %v", err)
	}
	st = waitObs()
	if !st.TelemetryAvailable {
		t.Fatal("expected TelemetryAvailable=true on panic completion")
	}
	if st.OutcomeFlags != TelemetryOutcomePanic {
		t.Fatalf("panic outcome flags = %#x, want %#x", st.OutcomeFlags, TelemetryOutcomePanic)
	}
	if !st.Poisoned {
		t.Fatal("expected Poisoned=true after panic")
	}
	if !errors.Is(st.Err, ErrPanic) {
		t.Fatalf("expected CallStats.Err to match ErrPanic, got %v", st.Err)
	}
}

func TestTelemetry_PipeOnlyMarksTelemetryUnavailableButDeliversGauges(t *testing.T) {
	obsCh := make(chan CallStats, 8)
	h, err := Open(
		WithPoolSize(1),
		WithDiagnosticEngine(),
		WithBufferBudget(4096),
		withPipeOnly(),
		WithCallObserver(func(st CallStats) {
			obsCh <- st
		}),
	)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	buf, err := h.NewBuffer(128)
	if err != nil {
		t.Fatalf("NewBuffer: %v", err)
	}
	defer buf.Free()

	out, err := h.Call(context.Background(), []byte{0, 9})
	if err != nil || len(out) != 2 || out[1] != 9 {
		t.Fatalf("Call: out=%v err=%v", out, err)
	}

	select {
	case st := <-obsCh:
		if st.TelemetryAvailable {
			t.Fatal("expected TelemetryAvailable=false on pipe completion")
		}
		if st.QueueDelay != 0 || st.ExecDuration != 0 || st.WorkerID != 0 || st.OutcomeFlags != 0 {
			t.Fatalf("expected zero Rust telemetry fields on pipe completion, got %+v", st)
		}
		if st.BufBytes < 128 {
			t.Fatalf("expected BufBytes >= 128 on pipe completion, got %d", st.BufBytes)
		}
		if st.Err != nil {
			t.Fatalf("expected nil Err, got %v", st.Err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for pipe completion observation")
	}
}

func TestTelemetry_ObserverPanicDoesNotKillDrainPipe(t *testing.T) {
	var calls atomic.Int32
	h, err := Open(
		WithPoolSize(1),
		WithDiagnosticEngine(),
		WithCallObserver(func(CallStats) {
			if calls.Add(1) == 1 {
				panic("observer boom")
			}
		}),
	)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	ctx := context.Background()
	for i := range 3 {
		out, err := h.Call(ctx, []byte{0, byte(i)})
		if err != nil || len(out) != 2 || out[1] != byte(i) {
			t.Fatalf("Call %d after observer panic failed: out=%v err=%v", i, out, err)
		}
	}
	// Call can return before the observer runs for it: the result is handed over
	// first. A drainPipe the panic killed would never reach 3.
	for deadline := time.Now().Add(10 * time.Second); calls.Load() < 3 && time.Now().Before(deadline); {
		time.Sleep(time.Millisecond)
	}
	if got := calls.Load(); got != 3 {
		t.Fatalf("observer invoked %d times, want 3", got)
	}
}

func TestTelemetry_SerialInFlightIsZeroAndInlineSpillDurationIsZero(t *testing.T) {
	obsCh := make(chan CallStats, 64)
	h, err := Open(
		WithPoolSize(2),
		WithDiagnosticEngine(),
		WithCallObserver(func(st CallStats) {
			obsCh <- st
		}),
	)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	waitObs := func() CallStats {
		t.Helper()
		select {
		case st := <-obsCh:
			return st
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for CallStats observation")
			return CallStats{}
		}
	}

	ctx := context.Background()
	for i := range 20 {
		out, err := h.Call(ctx, []byte{0, byte(i)})
		if err != nil || len(out) != 2 || out[1] != byte(i) {
			t.Fatalf("Call %d: out=%v err=%v", i, out, err)
		}
		st := waitObs()
		if st.InFlight != 0 {
			t.Fatalf("serial Call %d: InFlight = %d, want 0", i, st.InFlight)
		}
		if st.SpillDuration != 0 {
			t.Fatalf("serial inline Call %d: SpillDuration = %v, want 0", i, st.SpillDuration)
		}
	}

	// Verify CallBuffer and Submit also report SpillDuration == 0.
	inBuf, err := h.NewBuffer(64 << 10)
	if err != nil {
		t.Fatalf("NewBuffer: %v", err)
	}
	defer inBuf.Free()
	inBuf.Bytes()[0] = 0
	outBuf, err := h.CallBuffer(ctx, inBuf)
	if err != nil {
		t.Fatalf("CallBuffer: %v", err)
	}
	defer outBuf.Free()
	st := waitObs()
	if st.InFlight != 0 {
		t.Fatalf("serial CallBuffer: InFlight = %d, want 0", st.InFlight)
	}
	if st.SpillDuration != 0 {
		t.Fatalf("CallBuffer: SpillDuration = %v, want 0", st.SpillDuration)
	}

	tk, err := h.Submit(ctx, []byte{0, 7})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	st = waitObs()
	if st.InFlight != 0 {
		t.Fatalf("serial Submit: InFlight = %d, want 0", st.InFlight)
	}
	if st.SpillDuration != 0 {
		t.Fatalf("Submit: SpillDuration = %v, want 0", st.SpillDuration)
	}
	if _, err := h.Wait(ctx, tk); err != nil {
		t.Fatalf("Wait: %v", err)
	}

	h.state.mu.Lock()
	pc := h.state.pendingCollect
	h.state.mu.Unlock()
	if pc != 0 {
		t.Fatalf("pendingCollect = %d after all collections, want 0", pc)
	}
}

func TestTelemetry_SpillDurationAndTotalDurationOnCallBytes(t *testing.T) {
	obsCh := make(chan CallStats, 16)
	h, err := Open(
		WithPoolSize(2),
		WithDiagnosticEngine(),
		WithCallObserver(func(st CallStats) {
			obsCh <- st
		}),
	)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	waitObs := func() CallStats {
		t.Helper()
		select {
		case st := <-obsCh:
			return st
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for CallStats observation")
			return CallStats{}
		}
	}

	ctx := context.Background()
	for _, size := range []int{64 << 10, 1 << 20, 4 << 20} {
		in := make([]byte, size)
		in[0] = 0 // diagnostic echo
		in[size-1] = 0x5A

		out, err := h.CallBytes(ctx, in)
		if err != nil {
			t.Fatalf("CallBytes(%d): %v", size, err)
		}
		if len(out) != size || out[size-1] != 0x5A {
			t.Fatalf("CallBytes(%d): len=%d last=%#x", size, len(out), out[len(out)-1])
		}

		st := waitObs()
		if st.InFlight != 0 {
			t.Fatalf("CallBytes(%d): InFlight = %d, want 0", size, st.InFlight)
		}
		if st.SpillDuration <= 0 {
			t.Fatalf("CallBytes(%d): SpillDuration = %v, want > 0", size, st.SpillDuration)
		}
		if st.TotalDuration < st.SpillDuration+st.SemWait {
			t.Fatalf("CallBytes(%d): TotalDuration (%v) < SpillDuration (%v) + SemWait (%v)",
				size, st.TotalDuration, st.SpillDuration, st.SemWait)
		}
	}
}

func TestTelemetry_PendingCollectBackToBackAndConcurrent(t *testing.T) {
	obsCh := make(chan CallStats, 16)
	h, err := Open(
		WithPoolSize(2),
		WithDiagnosticEngine(),
		WithCallObserver(func(st CallStats) {
			obsCh <- st
		}),
	)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	s := h.state
	const t1, t2 uint64 = 1_000_001, 1_000_002
	ch1 := make(chan callResult, 1)
	ch2 := make(chan callResult, 1)

	// Simulate two concurrent waited calls finishing back to back before
	// either waiter runs collectLocked.
	s.sem <- struct{}{}
	s.sem <- struct{}{}
	now := time.Now()
	s.mu.Lock()
	s.semTickets[t1] = struct{}{}
	s.semTickets[t2] = struct{}{}
	s.pending[t1] = ch1
	s.pending[t2] = ch2
	s.callTimings[t1] = callTiming{start: now}
	s.callTimings[t2] = callTiming{start: now}
	s.mu.Unlock()

	s.deliver(t1, callResult{data: []byte{1}}, 0, slotTelemetry{}, false)
	st1 := <-obsCh
	if st1.InFlight != 1 {
		t.Fatalf("first back-to-back completion: InFlight = %d, want 1", st1.InFlight)
	}

	s.deliver(t2, callResult{data: []byte{2}}, 0, slotTelemetry{}, false)
	st2 := <-obsCh
	if st2.InFlight != 0 {
		t.Fatalf("second back-to-back completion: InFlight = %d, want 0", st2.InFlight)
	}

	s.mu.Lock()
	if s.pendingCollect != 2 {
		s.mu.Unlock()
		t.Fatalf("pendingCollect = %d before collection, want 2", s.pendingCollect)
	}
	s.collectLocked(t1)
	if s.pendingCollect != 1 {
		s.mu.Unlock()
		t.Fatalf("pendingCollect = %d after collecting t1, want 1", s.pendingCollect)
	}
	s.collectLocked(t2)
	if s.pendingCollect != 0 {
		s.mu.Unlock()
		t.Fatalf("pendingCollect = %d after collecting t2, want 0", s.pendingCollect)
	}
	s.mu.Unlock()

	// Concurrent live load across multiple goroutines (mixing inline and spilled
	// calls) under -race: InFlight must never reach poolSize, and pendingCollect
	// must settle back to 0.
	const poolSize = 4
	const workers = 8
	const callsPerWorker = 25
	var maxObservedInFlight atomic.Int64
	var observedCount atomic.Int64

	h2, err := Open(
		WithPoolSize(poolSize),
		WithDiagnosticEngine(),
		WithCallObserver(func(st CallStats) {
			observedCount.Add(1)
			for {
				cur := maxObservedInFlight.Load()
				if int64(st.InFlight) <= cur {
					break
				}
				if maxObservedInFlight.CompareAndSwap(cur, int64(st.InFlight)) {
					break
				}
			}
		}),
	)
	if err != nil {
		t.Fatalf("Open h2: %v", err)
	}
	defer h2.Close()

	spillPayload := make([]byte, 8<<10)
	spillPayload[0] = 0
	var wg sync.WaitGroup
	ctx := context.Background()
	for g := range workers {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range callsPerWorker {
				var err error
				if (id+i)%4 == 0 {
					_, err = h2.CallBytes(ctx, spillPayload)
				} else {
					_, err = h2.Call(ctx, []byte{0, byte(i)})
				}
				if err != nil {
					t.Errorf("worker %d call %d: %v", id, i, err)
					return
				}
			}
		}(g)
	}
	wg.Wait()

	wantObs := int64(workers * callsPerWorker)
	for deadline := time.Now().Add(5 * time.Second); observedCount.Load() < wantObs && time.Now().Before(deadline); {
		time.Sleep(time.Millisecond)
	}
	if got := observedCount.Load(); got != wantObs {
		t.Fatalf("observed %d calls, want %d", got, wantObs)
	}
	if got := maxObservedInFlight.Load(); got >= poolSize {
		t.Fatalf("max observed InFlight = %d, want < poolSize (%d)", got, poolSize)
	}
	h2.state.mu.Lock()
	pc := h2.state.pendingCollect
	h2.state.mu.Unlock()
	if pc != 0 {
		t.Fatalf("h2 pendingCollect = %d after drain, want 0", pc)
	}
}

func TestTelemetry_PendingObserveReportsZeroInFlightAndSpillDuration(t *testing.T) {
	obsCh := make(chan CallStats, 8)
	h, err := Open(
		WithPoolSize(2),
		WithDiagnosticEngine(),
		WithCallObserver(func(st CallStats) {
			obsCh <- st
		}),
	)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	waitObs := func() CallStats {
		t.Helper()
		select {
		case st := <-obsCh:
			return st
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for CallStats observation")
			return CallStats{}
		}
	}

	ctx := context.Background()
	// Warm up one call to learn the current monotonic ticket counter.
	if _, err := h.Call(ctx, []byte{0, 1}); err != nil {
		t.Fatalf("warm-up Call: %v", err)
	}
	warmObs := waitObs()
	nextTicket := warmObs.Ticket + 1

	s := h.state
	in := make([]byte, 64<<10)
	in[0] = 0 // diagnostic echo

	// Perform the exact callSpill allocation + copy timing before submitPrepared.
	if !s.enterCgo() {
		t.Fatal("enterCgo failed on open handle")
	}
	callStart := time.Now()
	bufID, slice, err := bufAllocFn(s.ptr, len(in))
	if err != nil {
		s.cgoMu.RUnlock()
		t.Fatalf("bufAllocFn: %v", err)
	}
	copy(slice, in)
	s.cgoMu.RUnlock()
	spillDur := time.Since(callStart)
	if spillDur <= 0 {
		t.Fatalf("expected spillDur > 0, got %v", spillDur)
	}

	// Simulate the fast-worker race: deliver runs for nextTicket while its
	// permit is in s.sem, before submitPrepared inserts into semTickets or
	// callTimings.
	s.sem <- struct{}{}
	s.deliver(nextTicket, callResult{data: []byte{0}}, 0, slotTelemetry{available: true}, false)
	<-s.sem

	s.mu.Lock()
	pending, ok := s.pendingObserve[nextTicket]
	s.mu.Unlock()
	if !ok {
		t.Fatalf("expected pendingObserve entry for ticket %d", nextTicket)
	}
	if pending.stats.InFlight != 0 {
		t.Fatalf("pendingObserve InFlight = %d, want 0", pending.stats.InFlight)
	}

	// Now run submitPrepared with the spill timing; it matches pendingObserve
	// and invokes the observer with SpillDuration and TotalDuration populated.
	gotTicket, _, _, _, _, err := s.submitPrepared(ctx, nil, bufID, nil, &callTiming{start: callStart, spillDur: spillDur}, false)
	if err != nil {
		t.Fatalf("submitPrepared: %v", err)
	}
	if gotTicket != nextTicket {
		t.Fatalf("submitPrepared ticket = %d, want %d", gotTicket, nextTicket)
	}

	st := waitObs()
	if st.Ticket != nextTicket {
		t.Fatalf("observed ticket = %d, want %d", st.Ticket, nextTicket)
	}
	if st.InFlight != 0 {
		t.Fatalf("pendingObserve delivered InFlight = %d, want 0", st.InFlight)
	}
	if st.SpillDuration != spillDur {
		t.Fatalf("pendingObserve SpillDuration = %v, want %v", st.SpillDuration, spillDur)
	}
	if st.TotalDuration < st.SpillDuration {
		t.Fatalf("pendingObserve TotalDuration (%v) < SpillDuration (%v)", st.TotalDuration, st.SpillDuration)
	}
}
