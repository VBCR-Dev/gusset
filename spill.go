package gusset

import "errors"

const (
	// spillMaxRetainBytes is the largest spill buffer retained in spillPool
	// after a call completes. Outlier payloads above this size are freed on
	// completion so one large call does not pin idle off-heap memory for the
	// life of the handle.
	spillMaxRetainBytes = 4 << 20 // 4 MiB

	// spillMaxWasteRatio bounds how much larger than the requested payload a
	// cached spill buffer may be when reused (n <= cap <= n*spillMaxWasteRatio).
	spillMaxWasteRatio = 2
)

// spillBuf represents one Rust-owned spill buffer allocated for Handle.Call /
// Handle.CallBytes payloads above MaxInlineBytes.
type spillBuf struct {
	id       uint64
	data     []byte
	budgeted int64
}

func (s *handleState) canRetainSpillLocked(sb spillBuf) bool {
	return sb.id != 0 &&
		!s.closed.Load() &&
		!s.drainExited.Load() &&
		!s.poisoned.Load() &&
		len(sb.data) <= spillMaxRetainBytes &&
		len(s.spillPool) < cap(s.sem)
}

// popMatchingSpillLocked pops the smallest idle spill buffer whose capacity is
// at least n and at most n*spillMaxWasteRatio. Caller must hold s.mu.
func (s *handleState) popMatchingSpillLocked(n int) (spillBuf, bool) {
	maxCap := uint64(n) * spillMaxWasteRatio
	bestIdx := -1
	bestCap := 0
	for i, sb := range s.spillPool {
		c := len(sb.data)
		if c >= n && uint64(c) <= maxCap && (bestIdx == -1 || c < bestCap) {
			bestIdx = i
			bestCap = c
		}
	}
	if bestIdx == -1 {
		return spillBuf{}, false
	}
	sb := s.spillPool[bestIdx]
	last := len(s.spillPool) - 1
	s.spillPool[bestIdx] = s.spillPool[last]
	s.spillPool[last] = spillBuf{}
	s.spillPool = s.spillPool[:last]
	return sb, true
}

// popIdleSpillLocked pops one idle spill buffer for eviction. Caller must hold s.mu.
func (s *handleState) popIdleSpillLocked() (spillBuf, bool) {
	if len(s.spillPool) == 0 {
		return spillBuf{}, false
	}
	last := len(s.spillPool) - 1
	sb := s.spillPool[last]
	s.spillPool[last] = spillBuf{}
	s.spillPool = s.spillPool[:last]
	return sb, true
}

// drainSpillPoolLocked removes and returns all idle cached spill buffers.
// Caller must hold s.mu.
func (s *handleState) drainSpillPoolLocked() []spillBuf {
	if len(s.spillPool) == 0 {
		return nil
	}
	out := s.spillPool
	s.spillPool = nil
	return out
}

// freeSpillBuf frees a spill buffer in Rust and releases its WithBufferBudget
// charge. Must NOT be called while holding s.mu (acquires cgoMu.RLock).
func (s *handleState) freeSpillBuf(sb spillBuf) {
	if sb.id != 0 {
		_ = s.bufFree(sb.id)
	}
	s.releaseBudget(sb.budgeted)
}

// reserveBudgetWithSpillEvict claims n bytes of the handle's buffer budget,
// evicting and freeing idle cached spill buffers on demand if needed to make
// headroom. Must NOT be called while holding s.mu.
func (s *handleState) reserveBudgetWithSpillEvict(n int64) bool {
	if s.reserveBudget(n) {
		return true
	}
	if n <= 0 || s.bufBudget <= 0 || n > s.bufBudget {
		return false
	}
	for {
		s.mu.Lock()
		sb, ok := s.popIdleSpillLocked()
		s.mu.Unlock()
		if !ok {
			return s.reserveBudget(n)
		}
		s.freeSpillBuf(sb)
		if s.reserveBudget(n) {
			return true
		}
	}
}

// acquireSpillBuf borrows a fitting idle spill buffer from spillPool or
// allocates a fresh Rust buffer of size n (evicting idle buffers as needed to
// respect both PoolSize and WithBufferBudget bounds). On success,
// s.spillCheckedOut has been incremented and the caller owns the returned
// spillBuf until it is registered in spillInFlight or released.
func (s *handleState) acquireSpillBuf(n int) (spillBuf, error) {
	s.mu.Lock()
	if s.closed.Load() || s.drainExited.Load() {
		s.mu.Unlock()
		return spillBuf{}, s.closedErr()
	}
	if s.poisoned.Load() {
		s.mu.Unlock()
		return spillBuf{}, errHandlePoisoned
	}
	if sb, ok := s.popMatchingSpillLocked(n); ok {
		s.spillCheckedOut++
		s.mu.Unlock()
		return sb, nil
	}
	// Keep total live spill buffers (idle + checked out) bounded by cap(s.sem)
	// even when WithBufferBudget is unlimited.
	var evicted spillBuf
	if len(s.spillPool)+s.spillCheckedOut >= cap(s.sem) && len(s.spillPool) > 0 {
		evicted, _ = s.popIdleSpillLocked()
	}
	s.mu.Unlock()

	if evicted.id != 0 {
		s.freeSpillBuf(evicted)
	}

	var charge int64
	if s.bufBudget > 0 {
		if !s.reserveBudgetWithSpillEvict(int64(n)) {
			return spillBuf{}, ErrBufferBudget
		}
		charge = int64(n)
	}
	if !s.enterCgo() {
		s.releaseBudget(charge)
		return spillBuf{}, ErrClosed
	}
	if s.poisoned.Load() {
		s.cgoMu.RUnlock()
		s.releaseBudget(charge)
		return spillBuf{}, errHandlePoisoned
	}
	bufID, slice, err := bufAllocFn(s.ptr, n)
	s.cgoMu.RUnlock()
	if err != nil {
		s.releaseBudget(charge)
		if errors.Is(err, ErrPanic) || errors.Is(err, ErrPoisoned) {
			s.latchPoisoned()
		}
		return spillBuf{}, err
	}

	s.mu.Lock()
	s.spillCheckedOut++
	s.mu.Unlock()
	return spillBuf{id: bufID, data: slice, budgeted: charge}, nil
}

// finishCheckedOutSpillLocked decrements spillCheckedOut and either returns sb
// to spillPool or returns sb to the caller to free after unlocking s.mu.
// Caller must hold s.mu.
func (s *handleState) finishCheckedOutSpillLocked(sb spillBuf, forceFree bool) spillBuf {
	if s.spillCheckedOut > 0 {
		s.spillCheckedOut--
	}
	if !forceFree && s.canRetainSpillLocked(sb) {
		s.spillPool = append(s.spillPool, sb)
		return spillBuf{}
	}
	return sb
}

// releaseCheckedOutSpill returns a checked-out spill buffer that was never
// registered in spillInFlight (e.g. submit failed) to spillPool, or frees it.
// Must NOT be called while holding s.mu.
func (s *handleState) releaseCheckedOutSpill(sb spillBuf, forceFree bool) {
	s.mu.Lock()
	toFree := s.finishCheckedOutSpillLocked(sb, forceFree)
	s.mu.Unlock()
	if toFree.id != 0 {
		s.freeSpillBuf(toFree)
	}
}

// reclaimSpillLocked reclaims a ticket's spill buffer from spillInFlight once
// its Rust worker has completed. When deferFreeToWaiter is true (delivering to
// a live waiter channel), retainable buffers are returned to spillPool
// immediately while non-retainable buffers stay in spillInFlight for
// collectLocked to free before releasing the pool permit. Caller must hold s.mu.
func (s *handleState) reclaimSpillLocked(ticket uint64, deferFreeToWaiter bool) spillBuf {
	if len(s.spillInFlight) == 0 {
		return spillBuf{}
	}
	sb, ok := s.spillInFlight[ticket]
	if !ok {
		return spillBuf{}
	}
	if s.canRetainSpillLocked(sb) {
		delete(s.spillInFlight, ticket)
		if s.spillCheckedOut > 0 {
			s.spillCheckedOut--
		}
		s.spillPool = append(s.spillPool, sb)
		return spillBuf{}
	}
	if deferFreeToWaiter {
		return spillBuf{}
	}
	delete(s.spillInFlight, ticket)
	if s.spillCheckedOut > 0 {
		s.spillCheckedOut--
	}
	return sb
}
