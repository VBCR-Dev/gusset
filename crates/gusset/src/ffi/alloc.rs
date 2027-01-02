//! Allocator accounting wrapper and stats export (R4).
#![allow(unsafe_code)]

use static_assertions::{assert_eq_align, assert_eq_size, const_assert_eq};
use std::alloc::{GlobalAlloc, Layout};
use std::cell::Cell;
use std::sync::atomic::{AtomicBool, AtomicIsize, AtomicPtr, AtomicU64, AtomicUsize, Ordering};

use std::alloc::{AllocError, Allocator, Global, System};
use std::ptr::NonNull;

/// Whether this build of Gusset implements the stable `std::alloc::Allocator`
/// trait, making [`BufferAlloc`] usable with `Vec::new_in` and
/// `JobOutput::Allocated` available.
///
/// Always `true`: the stable trait needs Rust 1.100, which is the crate's
/// `rust-version`. Kept so code that reports or asserts the capability keeps
/// compiling.
pub const ALLOCATOR_API: bool = true;

/// Alignment of every Rust-owned buffer Go can see (R16).
///
/// `NewBuffer`, promoted results and [`BufferAlloc`] output all share it, so a Go
/// caller may rely on 64-byte alignment whichever path produced the buffer.
pub const BUFFER_ALIGN: usize = 64;

/// What an engine's memory hook reports: memory no Rust allocator sees, such as
/// a Metal heap or Vulkan allocations (see [`set_external_memory_hook`]).
#[derive(Debug, Clone, Copy, Default, PartialEq, Eq)]
pub struct ExternalMemoryStats {
    /// Bytes live in device memory, unified memory included.
    pub device_live_bytes: usize,
    /// The part of `device_live_bytes` that shares physical RAM with the host.
    /// Leave out anything a Rust allocator already counts, such as a staging
    /// buffer: `AdviseMemoryLimit` subtracts this and the host bytes both.
    pub unified_device_bytes: usize,
}

/// Global allocator statistics for cross-language memory management.
///
/// Each field saturates: once it reaches `i64::MAX` (`usize::MAX / 2`) it reads
/// `usize::MAX` and never wraps to a small value. No real heap or allocation count
/// gets near that, and the Go side clamps `live_bytes` to `math.MaxInt64` anyway.
#[repr(C)]
#[derive(Debug, Clone, Copy, Default, PartialEq, Eq)]
pub struct AllocStats {
    /// Currently allocated bytes across the Rust runtime (host heap + Gusset buffers).
    pub live_bytes: usize,
    /// Peak allocated bytes since process start (host heap + Gusset buffers).
    pub peak_bytes: usize,
    /// Total number of allocations made.
    pub alloc_count: usize,
    /// Bytes engines report as live in device memory, which no allocator sees
    /// (see [`set_external_memory_hook`]). Includes `unified_device_bytes`.
    pub device_live_bytes: usize,
    /// The part of `device_live_bytes` that shares physical RAM with the host
    /// (Apple Silicon, integrated GPUs).
    pub unified_device_bytes: usize,
}

#[cfg(target_pointer_width = "64")]
assert_eq_size!(AllocStats, [u8; 40]);
assert_eq_size!(AllocStats, [usize; 5]);
assert_eq_align!(AllocStats, usize);
const_assert_eq!(std::mem::offset_of!(AllocStats, live_bytes), 0);
const_assert_eq!(
    std::mem::offset_of!(AllocStats, peak_bytes),
    std::mem::size_of::<usize>()
);
const_assert_eq!(
    std::mem::offset_of!(AllocStats, alloc_count),
    2 * std::mem::size_of::<usize>()
);
const_assert_eq!(
    std::mem::offset_of!(AllocStats, device_live_bytes),
    3 * std::mem::size_of::<usize>()
);
const_assert_eq!(
    std::mem::offset_of!(AllocStats, unified_device_bytes),
    4 * std::mem::size_of::<usize>()
);

/// A value that owns its cache lines, so nothing else shares one with it.
///
/// 128 bytes, as `pool/ring.rs` pads its `Slot`: Apple cores have 128-byte lines
/// and x86 prefetches lines in pairs. A static of this type is aligned to it.
#[repr(align(128))]
struct Padded<T>(T);

impl<T> Padded<T> {
    const fn new(value: T) -> Self {
        Self(value)
    }
}

impl<T> std::ops::Deref for Padded<T> {
    type Target = T;

    #[inline]
    fn deref(&self) -> &T {
        &self.0
    }
}

/// The counters every allocation and free passes through, process-wide.
///
/// # Layout
///
/// `live` and `count` share one line on purpose: an allocation updates both, so
/// one line moves between cores per allocation instead of two. `peak` is read on
/// every allocation and written only when a new high is reached, so it has a line
/// of its own: a core that reads it keeps it in cache until then.
///
/// # Saturation
///
/// None of the three wraps, and none reads small after reaching the top. A
/// wrapped live total would make `AdviseMemoryLimit` see a saturated Rust heap as
/// nearly empty and raise the Go limit. See [`add_saturating`] for how adds
/// avoid a compare-and-swap loop without giving that up.
///
/// # Reading
///
/// [`Counters::snapshot`] is three independent relaxed loads, live, then peak,
/// then count. It is not an atomic snapshot of the three, and never was.
/// `peak >= live` can fail in one window: an allocation has added to `live` but
/// not yet raised `peak` (the peak is raised after the add, exactly as before).
/// Once the allocating threads are quiescent, `peak` is at least every live total
/// any of them published.
struct Counters {
    hot: Padded<Hot>,
    peak: Padded<AtomicUsize>,
}

struct Hot {
    live: AtomicUsize,
    count: AtomicUsize,
}

/// Counters stop counting here: a stored value at or above this reads as
/// `usize::MAX` (see [`reported`]), and a saturating add never writes a value
/// above it. `usize::MAX / 2` is `i64::MAX` on 64-bit, the same bound
/// `AdviseMemoryLimit` clamps to, so no consumer can tell a saturated counter
/// from one that reached the real `usize::MAX`.
const SATURATED: usize = usize::MAX >> 1;

/// The largest add that may take the `fetch_add` path (see [`add_saturating`]).
/// 256 GiB less one on 64-bit, far above any one allocation a process makes;
/// larger adds take the compare-and-swap path.
const FAST_ADD_MAX: usize = usize::MAX >> 26;

// The headroom `add_saturating` relies on: 2^25 adders each landing one
// `FAST_ADD_MAX` add past `SATURATED` still leave the stored value below
// `usize::MAX`. Changing either constant so that this fails is a compile error.
const _: () = assert!(match (1usize << 25).checked_mul(FAST_ADD_MAX) {
    Some(headroom) => SATURATED.checked_add(headroom).is_some(),
    None => false,
});

/// What a reader sees for a stored value: `usize::MAX` once it has saturated.
#[inline]
fn reported(stored: usize) -> usize {
    if stored >= SATURATED {
        usize::MAX
    } else {
        stored
    }
}

/// Adds `n` to `cell` without ever wrapping, and returns the value stored after
/// the add. A reader of `cell` never observes a wrapped value, between operations
/// or otherwise.
///
/// The add is a single `fetch_add` unless the cell has already reached
/// [`SATURATED`] or `n` is above [`FAST_ADD_MAX`]. Those take the saturating
/// compare-and-swap loop, which never writes a value above [`SATURATED`]. A
/// `fetch_add` that checks first and adds after is not enough on its own: another
/// thread can add between the check and the add, and two adders that each saw room
/// could together overflow. What makes it enough here is headroom.
///
/// # Why the `fetch_add` cannot wrap
///
/// Every `fetch_add` was preceded, on its own thread, by a load that saw a value
/// below `SATURATED`, and adds at most `FAST_ADD_MAX`. Take any instant at which
/// the stored value is above `SATURATED`, and the last earlier instant at which it
/// was not. Between the two it never stopped being above `SATURATED`, so no add
/// started after that earlier instant can pass the check. What can still land is an
/// add whose check came before it: one per thread, because a thread finishes one add
/// before starting the next. The stored value is therefore at most
/// `SATURATED + threads * FAST_ADD_MAX`. The compare-and-swap path cannot push it
/// higher (it never writes above `SATURATED`), and a decrement only lowers it. With
/// `FAST_ADD_MAX = usize::MAX >> 26` that stays below `usize::MAX` for up to 2^25
/// threads adding at once, eight times the 2^22 thread ids Linux hands out. A
/// signal handler that allocates while its thread is between a check and an add
/// counts as another adder.
///
/// A narrower `usize` (every supported target is 64-bit) changes the numbers, not
/// the argument: it saturates sooner and sends more adds down the slow path.
#[inline]
fn add_saturating(cell: &AtomicUsize, n: usize) -> usize {
    let seen = cell.load(Ordering::Relaxed);
    if seen < SATURATED && n <= FAST_ADD_MAX {
        return cell.fetch_add(n, Ordering::Relaxed).saturating_add(n);
    }
    let mut current = seen;
    loop {
        if current >= SATURATED {
            return current;
        }
        let next = current.saturating_add(n).min(SATURATED);
        match cell.compare_exchange_weak(current, next, Ordering::Relaxed, Ordering::Relaxed) {
            Ok(_) => return next,
            Err(actual) => current = actual,
        }
    }
}

impl Counters {
    const fn new() -> Self {
        Self {
            hot: Padded::new(Hot {
                live: AtomicUsize::new(0),
                count: AtomicUsize::new(0),
            }),
            peak: Padded::new(AtomicUsize::new(0)),
        }
    }

    /// Adds `size` to the live total and raises the peak to match. Returns the
    /// live value stored after the add.
    #[inline]
    fn add_live(&self, size: usize) -> usize {
        if size == 0 {
            return self.hot.live.load(Ordering::Relaxed);
        }
        let next = add_saturating(&self.hot.live, size);
        self.raise_peak(next);
        next
    }

    /// Advances the allocation count by `n`, saturating.
    #[inline]
    fn add_count_n(&self, n: usize) {
        if n != 0 {
            add_saturating(&self.hot.count, n);
        }
    }

    /// Advances the allocation count, saturating.
    #[inline]
    fn add_count(&self) {
        self.add_count_n(1);
    }

    /// Takes `size` off the live total, flooring at zero, and returns any
    /// remainder that could not be subtracted because the counter hit zero.
    #[inline]
    fn dec_live_remainder(&self, size: usize) -> usize {
        if size == 0 {
            return 0;
        }
        let mut current = self.hot.live.load(Ordering::Relaxed);
        loop {
            let next = current.saturating_sub(size);
            match self.hot.live.compare_exchange_weak(
                current,
                next,
                Ordering::Relaxed,
                Ordering::Relaxed,
            ) {
                Ok(_) => return size.saturating_sub(current),
                Err(actual) => current = actual,
            }
        }
    }

    /// Takes `size` off the live total, flooring at zero.
    ///
    /// A compare-and-swap loop, not a `fetch_sub`: no headroom argument covers a
    /// subtraction, because nothing bounds how many frees run at once or how large
    /// one is (the `Allocator` contract lets a caller free with a size up to the
    /// block's length, and `count_buffer_dealloc` takes any size). A `fetch_sub`
    /// past zero would wrap to nearly `usize::MAX`, and `AdviseMemoryLimit` would
    /// pin the Go limit at its floor.
    #[cfg(test)]
    #[inline]
    fn dec_live(&self, size: usize) {
        let _ = self.dec_live_remainder(size);
    }

    /// Raises the peak to `live` if it is higher. Read-only in the common case,
    /// where live oscillates below the peak, so it does not bounce the peak's line.
    #[inline]
    fn raise_peak(&self, live: usize) {
        if live > self.peak.load(Ordering::Relaxed) {
            self.peak.fetch_max(live, Ordering::Relaxed);
        }
    }

    /// Reads live, peak, and count (see the type's docs on what that does and
    /// does not promise), each reported as [`reported`] does. External device
    /// fields are populated by [`get_alloc_stats`].
    #[cfg(test)]
    #[inline]
    fn snapshot(&self) -> AllocStats {
        AllocStats {
            live_bytes: reported(self.hot.live.load(Ordering::Relaxed)),
            peak_bytes: reported(self.peak.load(Ordering::Relaxed)),
            alloc_count: reported(self.hot.count.load(Ordering::Relaxed)),
            device_live_bytes: 0,
            unified_device_bytes: 0,
        }
    }
}

/// Set the first time a `Counting` wrapper services an allocation through
/// `GlobalAlloc` (see [`counting_is_active`]).
///
/// `Counting`'s allocator-API path reads it to skip bytes that a counted global
/// allocator below it has already seen, so they are not reported twice. Gusset's
/// buffers do not read it: they allocate from `System` and are always counted
/// (see [`count_buffer_alloc`]).
///
/// Padded: it is read on the allocator-API paths and written once, so it must not
/// sit on a line the counters write on every allocation.
static COUNTING_ACTIVE: Padded<AtomicBool> = Padded::new(AtomicBool::new(false));

#[inline]
fn mark_counting_active() {
    if !COUNTING_ACTIVE.load(Ordering::Relaxed) {
        COUNTING_ACTIVE.store(true, Ordering::Relaxed);
    }
}

/// Reports whether a `Counting` wrapper is installed as the global allocator.
///
/// Inferred: the flag is set by the first allocation any `Counting` serves
/// through `GlobalAlloc`, so a non-global `Counting` called through
/// `GlobalAlloc` sets it too. Only `Counting`'s allocator-API path consults it,
/// to skip bytes a counted global allocator below it already saw; Gusset's own
/// buffers never do (see [`count_buffer_alloc`]).
#[inline]
pub fn counting_is_active() -> bool {
    COUNTING_ACTIVE.load(Ordering::Relaxed)
}

/// Number of per-thread batching slots in the static registry.
/// Threads beyond this count fall back directly to global [`BATCHED`] counters.
const MAX_THREAD_SLOTS: usize = 64;

const _: () = assert!(MAX_THREAD_SLOTS <= u64::BITS as usize);

/// Flush threshold for pending live-byte delta (positive or negative) in a
/// thread-local slot.
const LIVE_FLUSH_THRESHOLD: usize = 4096;

/// Flush threshold for pending allocation-count delta in a thread-local slot.
const COUNT_FLUSH_THRESHOLD: usize = 64;

/// Sentinel values for [`SlotGuard::index`].
const SLOT_UNCLAIMED: usize = usize::MAX;
const SLOT_FALLBACK: usize = usize::MAX - 1;

/// Per-OS-thread write-combining slot for [`BatchedCounters`].
///
/// The owning thread updates `live_delta` via atomic `fetch_add`/`fetch_sub` on
/// its own cache line (no cross-core contention in the common case) and
/// `count_delta` via relaxed load/store (single-writer, monotonic). When a
/// negative flush hits zero on global `counters`, the cold underflow path may
/// atomically drain positive bytes from active slots so cross-thread alloc/free
/// pairs never lose pending allocations to premature zero-saturation.
/// Readers (`host_live_bytes`, `get_alloc_stats`) fold only the slots whose bit
/// is set in [`BatchedCounters::active_mask`] so snapshots scale with active
/// threads instead of scanning all 64 padded cache lines.
struct ThreadSlot {
    live_delta: AtomicIsize,
    count_delta: AtomicUsize,
}

impl ThreadSlot {
    const fn new() -> Self {
        Self {
            live_delta: AtomicIsize::new(0),
            count_delta: AtomicUsize::new(0),
        }
    }
}

/// Process-wide counters paired with a fixed static array of padded per-thread
/// batching slots. Encapsulated as a struct so unit tests can instantiate
/// private registries without colliding with parallel crate tests.
struct BatchedCounters {
    counters: Counters,
    /// Bit `i` is set while `slots[i]` is claimed by a live thread.
    /// Padded onto its own cache line so readers (`snapshot`, `host_live_bytes`)
    /// stay read-only in L1 during steady state and only touch occupied slots.
    active_mask: Padded<AtomicU64>,
    slots: [Padded<ThreadSlot>; MAX_THREAD_SLOTS],
}

impl BatchedCounters {
    const fn new() -> Self {
        Self {
            counters: Counters::new(),
            active_mask: Padded::new(AtomicU64::new(0)),
            slots: [const { Padded::new(ThreadSlot::new()) }; MAX_THREAD_SLOTS],
        }
    }

    #[cold]
    #[inline(never)]
    fn claim_slot(&self) -> Option<usize> {
        let mut mask = self.active_mask.load(Ordering::Relaxed);
        loop {
            let free = !mask;
            if free == 0 {
                return None;
            }
            let idx = free.trailing_zeros() as usize;
            let bit = 1u64 << idx;
            match self.active_mask.compare_exchange_weak(
                mask,
                mask | bit,
                Ordering::AcqRel,
                Ordering::Relaxed,
            ) {
                Ok(_) => return Some(idx),
                Err(actual) => mask = actual,
            }
        }
    }

    fn release_slot(&self, idx: usize) {
        let slot = &self.slots[idx];
        self.flush_slot(slot);
        self.active_mask
            .fetch_and(!(1u64 << idx), Ordering::Release);
    }

    /// Subtracts `size` from `self.counters`. If global `live` hits zero with
    /// a remainder (for example because another thread holds un-flushed positive
    /// allocations in its slot), drains positive deltas from active slots before
    /// saturating any true over-release at zero.
    #[inline]
    fn dec_global_live_with_slot_drain(&self, size: usize) {
        if size == 0 {
            return;
        }
        let remainder = self.counters.dec_live_remainder(size);
        if remainder != 0 {
            self.drain_slots_for_deficit(remainder);
        }
    }

    /// Cold path when a global decrement hits zero with `remainder` still unpaid.
    /// Drains positive `live_delta` from active slots, then retries global
    /// `counters` once in case a slot flushed concurrently during the scan.
    #[cold]
    #[inline(never)]
    fn drain_slots_for_deficit(&self, mut remainder: usize) {
        let mut mask = self.active_mask.load(Ordering::Acquire);
        while mask != 0 && remainder != 0 {
            let idx = mask.trailing_zeros() as usize;
            mask &= mask - 1;
            let slot = &self.slots[idx];
            let mut current = slot.live_delta.load(Ordering::Relaxed);
            while current > 0 && remainder > 0 {
                let take = (current as usize).min(remainder);
                let next = current - (take as isize);
                match slot.live_delta.compare_exchange_weak(
                    current,
                    next,
                    Ordering::Relaxed,
                    Ordering::Relaxed,
                ) {
                    Ok(_) => {
                        remainder -= take;
                        break;
                    }
                    Err(actual) => current = actual,
                }
            }
        }
        if remainder != 0 {
            let _ = self.counters.dec_live_remainder(remainder);
        }
    }

    /// Flushes pending `live_delta` from `slot` into `self.counters`.
    ///
    /// Positive deltas are published to `counters` *before* being subtracted from
    /// `slot.live_delta` so another thread's cold underflow drain can never observe
    /// those bytes missing from both `counters` and `slot`.
    #[cold]
    #[inline(never)]
    fn flush_slot_live(&self, slot: &ThreadSlot) {
        loop {
            let live = slot.live_delta.load(Ordering::Relaxed);
            if live == 0 {
                return;
            }
            if live > 0 {
                self.counters.add_live(live as usize);
                let prev = slot.live_delta.fetch_sub(live, Ordering::Release);
                // If no concurrent drain touched `slot`, `prev == live` and the
                // slot is now 0. If a drain raced and made `slot` negative, loop
                // once to flush that negative delta.
                if prev == live {
                    return;
                }
            } else {
                let taken = slot.live_delta.swap(0, Ordering::AcqRel);
                if taken < 0 {
                    self.dec_global_live_with_slot_drain(taken.unsigned_abs());
                } else if taken > 0 {
                    self.counters.add_live(taken as usize);
                }
                return;
            }
        }
    }

    /// Flushes all pending `live_delta` and `count_delta` from `slot` into
    /// `self.counters`. Must only be called by the thread owning `slot`.
    #[inline]
    fn flush_slot(&self, slot: &ThreadSlot) {
        self.flush_slot_live(slot);
        let count = slot.count_delta.load(Ordering::Relaxed);
        if count != 0 {
            slot.count_delta.store(0, Ordering::Relaxed);
            self.counters.add_count_n(count);
        }
    }

    /// Sums pending `(live_delta, count_delta)` across all currently active
    /// thread slots.
    #[inline]
    fn fold_slot_deltas(&self) -> (i128, usize) {
        let mut mask = self.active_mask.load(Ordering::Acquire);
        let mut live_delta: i128 = 0;
        let mut count_delta: usize = 0;
        while mask != 0 {
            let idx = mask.trailing_zeros() as usize;
            mask &= mask - 1;
            let slot = &self.slots[idx];
            live_delta += slot.live_delta.load(Ordering::Relaxed) as i128;
            count_delta = count_delta.saturating_add(slot.count_delta.load(Ordering::Relaxed));
        }
        (live_delta, count_delta)
    }

    /// Reads `self.counters` folded with all active thread-local slots.
    #[inline]
    fn snapshot(&self) -> AllocStats {
        let global_live = self.counters.hot.live.load(Ordering::Relaxed);
        let global_count = self.counters.hot.count.load(Ordering::Relaxed);
        let (live_delta, count_delta) = self.fold_slot_deltas();
        let live = combine_live(global_live, live_delta);
        self.counters.raise_peak(live);
        let peak = self.counters.peak.load(Ordering::Relaxed).max(live);
        let count = if global_count >= SATURATED {
            global_count
        } else {
            global_count.saturating_add(count_delta)
        };
        AllocStats {
            live_bytes: reported(live),
            peak_bytes: reported(peak),
            alloc_count: reported(count),
            device_live_bytes: 0,
            unified_device_bytes: 0,
        }
    }

    #[inline]
    fn host_live_bytes(&self) -> usize {
        let global_live = self.counters.hot.live.load(Ordering::Relaxed);
        let (live_delta, _) = self.fold_slot_deltas();
        reported(combine_live(global_live, live_delta))
    }

    #[inline]
    fn add_live_in_slot(&self, slot: &ThreadSlot, size: usize) {
        if size > FAST_ADD_MAX {
            self.flush_slot_live(slot);
            self.counters.add_live(size);
            return;
        }
        let prev = slot.live_delta.fetch_add(size as isize, Ordering::Relaxed);
        let next = prev.saturating_add(size as isize);
        if next.unsigned_abs() >= LIVE_FLUSH_THRESHOLD {
            self.flush_slot_live(slot);
        } else if self.counters.peak.load(Ordering::Relaxed) == 0 {
            self.counters.raise_peak(size);
        }
    }

    #[inline]
    fn add_count_in_slot(&self, slot: &ThreadSlot) {
        let next = slot.count_delta.load(Ordering::Relaxed) + 1;
        if next >= COUNT_FLUSH_THRESHOLD {
            slot.count_delta.store(0, Ordering::Relaxed);
            self.counters.add_count_n(next);
        } else {
            slot.count_delta.store(next, Ordering::Relaxed);
        }
    }

    #[inline]
    fn dec_live_in_slot(&self, slot: &ThreadSlot, size: usize) {
        if size > FAST_ADD_MAX {
            self.flush_slot_live(slot);
            self.dec_global_live_with_slot_drain(size);
            return;
        }
        let prev = slot.live_delta.fetch_sub(size as isize, Ordering::Relaxed);
        let next = prev.saturating_sub(size as isize);
        if next.unsigned_abs() >= LIVE_FLUSH_THRESHOLD {
            self.flush_slot_live(slot);
        }
    }
}

static BATCHED: BatchedCounters = BatchedCounters::new();

/// Thread-local guard that claims one entry in [`BATCHED`] on first use
/// and flushes/releases it when the OS thread exits.
struct SlotGuard {
    index: Cell<usize>,
}

impl SlotGuard {
    const fn unclaimed() -> Self {
        Self {
            index: Cell::new(SLOT_UNCLAIMED),
        }
    }

    #[inline]
    fn get_or_claim(&self) -> Option<&'static ThreadSlot> {
        let idx = self.index.get();
        if idx < MAX_THREAD_SLOTS {
            return Some(&BATCHED.slots[idx]);
        }
        if idx == SLOT_FALLBACK {
            return None;
        }
        self.claim_slow()
    }

    #[cold]
    #[inline(never)]
    fn claim_slow(&self) -> Option<&'static ThreadSlot> {
        if let Some(idx) = BATCHED.claim_slot() {
            self.index.set(idx);
            return Some(&BATCHED.slots[idx]);
        }
        self.index.set(SLOT_FALLBACK);
        None
    }
}

impl Drop for SlotGuard {
    fn drop(&mut self) {
        let idx = self.index.get();
        if idx < MAX_THREAD_SLOTS {
            BATCHED.release_slot(idx);
            self.index.set(SLOT_UNCLAIMED);
        }
    }
}

// R7 forbids `thread_local!` for per-goroutine or per-call FFI state because
// goroutines migrate between OS threads. This slot is strictly a per-OS-thread
// write-combining cache for the process-wide allocation counters: it holds no
// goroutine identity, every reader (`host_live_bytes`, `get_alloc_stats`) folds
// all active slots into the global total, and `Drop` flushes on OS thread exit.
thread_local! {
    static THREAD_SLOT: SlotGuard = const { SlotGuard::unclaimed() };
}

/// Combines a global live total with a signed sum of per-thread slot deltas,
/// preserving saturation at [`SATURATED`] and flooring at zero.
#[inline]
fn combine_live(global_live: usize, delta: i128) -> usize {
    if global_live >= SATURATED {
        return global_live;
    }
    if delta >= 0 {
        let add = usize::try_from(delta).unwrap_or(usize::MAX);
        global_live.saturating_add(add)
    } else {
        let sub = usize::try_from(delta.unsigned_abs()).unwrap_or(usize::MAX);
        global_live.saturating_sub(sub)
    }
}

/// Adds `size` to the live counter without wrapping, batching in the calling
/// thread's slot when available (see [`Counters`] and [`add_saturating`]).
#[inline]
fn add_live_bytes(size: usize) {
    if size == 0 {
        return;
    }
    let handled = THREAD_SLOT
        .try_with(|guard| {
            let Some(slot) = guard.get_or_claim() else {
                return false;
            };
            BATCHED.add_live_in_slot(slot, size);
            true
        })
        .unwrap_or(false);
    if !handled {
        BATCHED.counters.add_live(size);
    }
}

/// Advances the allocation count, batching in the calling thread's slot when
/// available.
#[inline]
fn add_alloc_count() {
    let handled = THREAD_SLOT
        .try_with(|guard| {
            let Some(slot) = guard.get_or_claim() else {
                return false;
            };
            BATCHED.add_count_in_slot(slot);
            true
        })
        .unwrap_or(false);
    if !handled {
        BATCHED.counters.add_count();
    }
}

/// Takes `size` off the live counter, flooring at zero and batching in the
/// calling thread's slot when available.
#[inline]
fn dec_live_bytes(size: usize) {
    if size == 0 {
        return;
    }
    let handled = THREAD_SLOT
        .try_with(|guard| {
            let Some(slot) = guard.get_or_claim() else {
                return false;
            };
            BATCHED.dec_live_in_slot(slot, size);
            true
        })
        .unwrap_or(false);
    if !handled {
        BATCHED.dec_global_live_with_slot_drain(size);
    }
}

/// Records `size` freshly allocated bytes that bypassed the global allocator.
///
/// Never skipped, whatever [`counting_is_active`] says: the caller knows these
/// bytes did not pass through an installed `Counting`, so nothing else will
/// count them.
#[inline]
fn count_alloc_always(size: usize) {
    if size != 0 {
        add_live_bytes(size);
        add_alloc_count();
    }
}

/// Moves the live total from `old` to `new` bytes after a resize.
#[inline]
fn count_resize(old: usize, new: usize) {
    if new > old {
        add_live_bytes(new - old);
    } else if old > new {
        dec_live_bytes(old - new);
    }
    add_alloc_count();
}

/// GlobalAlloc wrapper that tracks live bytes, peak bytes, and total allocations.
pub struct Counting<A> {
    inner: A,
}

impl<A> Counting<A> {
    /// Wraps an existing allocator with memory tracking.
    pub const fn new(inner: A) -> Self {
        Self { inner }
    }
}

// SAFETY: `Counting<A>` delegates every `GlobalAlloc` method directly to the
// underlying `A: GlobalAlloc` with identical pointer/layout contracts and only
// updates lock-free atomic accounting counters around those calls.
unsafe impl<A: GlobalAlloc> GlobalAlloc for Counting<A> {
    unsafe fn alloc(&self, layout: Layout) -> *mut u8 {
        mark_counting_active();
        let size = layout.size();
        // SAFETY: Caller upholds `GlobalAlloc::alloc` preconditions for `layout`;
        // forwarded unchanged to `self.inner`.
        let ptr = unsafe { self.inner.alloc(layout) };
        if !ptr.is_null() {
            add_live_bytes(size);
            add_alloc_count();
        }
        ptr
    }

    unsafe fn dealloc(&self, ptr: *mut u8, layout: Layout) {
        mark_counting_active();
        let size = layout.size();
        // SAFETY: Caller upholds `GlobalAlloc::dealloc` preconditions (`ptr` was
        // allocated by `self.inner` with `layout`); forwarded unchanged.
        unsafe { self.inner.dealloc(ptr, layout) };
        dec_live_bytes(size);
    }

    unsafe fn alloc_zeroed(&self, layout: Layout) -> *mut u8 {
        mark_counting_active();
        let size = layout.size();
        // SAFETY: Caller upholds `GlobalAlloc::alloc_zeroed` preconditions for
        // `layout`; forwarded unchanged to `self.inner`.
        let ptr = unsafe { self.inner.alloc_zeroed(layout) };
        if !ptr.is_null() {
            add_live_bytes(size);
            add_alloc_count();
        }
        ptr
    }

    unsafe fn realloc(&self, ptr: *mut u8, layout: Layout, new_size: usize) -> *mut u8 {
        mark_counting_active();
        let old_size = layout.size();
        // SAFETY: Caller upholds `GlobalAlloc::realloc` preconditions for `ptr`,
        // `layout`, and `new_size`; forwarded unchanged to `self.inner`.
        let new_ptr = unsafe { self.inner.realloc(ptr, layout, new_size) };
        if !new_ptr.is_null() {
            count_resize(old_size, new_size);
        }
        new_ptr
    }
}

/// Whether `A` is `std::alloc::Global`, whose allocations already pass through
/// an installed `Counting` global allocator.
#[inline]
fn is_global<A: 'static>() -> bool {
    std::any::TypeId::of::<A>() == std::any::TypeId::of::<Global>()
}

/// Whether `A` is [`BufferAlloc`], which counts every byte itself (by hand, or
/// through an installed `Counting` global allocator). Wrapping it in `Counting`
/// used to add the same bytes a second time.
#[inline]
fn counts_itself<A: 'static>() -> bool {
    std::any::TypeId::of::<A>() == std::any::TypeId::of::<BufferAlloc>()
}

/// `Counting` as a per-collection allocator (`Vec::new_in(Counting::new(System))`).
///
/// Counts into the same process-wide totals `gusset_alloc_stats` exports, so
/// memory an engine keeps in a local arena or a `System`-backed collection is
/// visible to `AdviseMemoryLimit` even though it never touches the global
/// allocator.
///
/// Wrapping `Global` while `Counting` is also the `#[global_allocator]` would count
/// every byte twice, as would wrapping [`BufferAlloc`] (which counts itself); both
/// cases are detected and forwarded uncounted. Any other
/// allocator that itself routes to the global allocator has the same problem and
/// cannot be detected — wrap `System`, an arena, or a pool, not a proxy for
/// `Global`.
///
/// Sizes are counted as the layouts the caller passes. A caller that deallocates
/// with a larger size than it requested (the Allocator contract allows up to the
/// returned block length) leaves the live total low, never wrapped: the
/// subtraction saturates.
// SAFETY: `Counting<A>` forwards every `Allocator` operation unchanged to the
// underlying `A: Allocator` (preserving all memory-block validity, alignment,
// and cloning guarantees) and only updates atomic accounting counters.
unsafe impl<A: Allocator + 'static> Allocator for Counting<A> {
    fn allocate(&self, layout: Layout) -> Result<NonNull<[u8]>, AllocError> {
        let block = self.inner.allocate(layout)?;
        self.count_new(layout.size());
        Ok(block)
    }

    fn allocate_zeroed(&self, layout: Layout) -> Result<NonNull<[u8]>, AllocError> {
        let block = self.inner.allocate_zeroed(layout)?;
        self.count_new(layout.size());
        Ok(block)
    }

    unsafe fn deallocate(&self, ptr: NonNull<u8>, layout: Layout) {
        // SAFETY: Caller upholds `Allocator::deallocate` preconditions for
        // `ptr` and `layout`; forwarded unchanged to `self.inner`.
        unsafe { self.inner.deallocate(ptr, layout) };
        if !self.forwards_to_counted_global() {
            dec_live_bytes(layout.size());
        }
    }

    unsafe fn grow(
        &self,
        ptr: NonNull<u8>,
        old: Layout,
        new: Layout,
    ) -> Result<NonNull<[u8]>, AllocError> {
        // SAFETY: Caller upholds `Allocator::grow` preconditions for `ptr`,
        // `old`, and `new`; forwarded unchanged to `self.inner`.
        let block = unsafe { self.inner.grow(ptr, old, new) }?;
        self.count_moved(old.size(), new.size());
        Ok(block)
    }

    unsafe fn grow_zeroed(
        &self,
        ptr: NonNull<u8>,
        old: Layout,
        new: Layout,
    ) -> Result<NonNull<[u8]>, AllocError> {
        // SAFETY: Caller upholds `Allocator::grow_zeroed` preconditions for
        // `ptr`, `old`, and `new`; forwarded unchanged to `self.inner`.
        let block = unsafe { self.inner.grow_zeroed(ptr, old, new) }?;
        self.count_moved(old.size(), new.size());
        Ok(block)
    }

    unsafe fn shrink(
        &self,
        ptr: NonNull<u8>,
        old: Layout,
        new: Layout,
    ) -> Result<NonNull<[u8]>, AllocError> {
        // SAFETY: Caller upholds `Allocator::shrink` preconditions for `ptr`,
        // `old`, and `new`; forwarded unchanged to `self.inner`.
        let block = unsafe { self.inner.shrink(ptr, old, new) }?;
        self.count_moved(old.size(), new.size());
        Ok(block)
    }
}

impl<A: 'static> Counting<A> {
    #[inline]
    fn forwards_to_counted_global(&self) -> bool {
        counts_itself::<A>() || (is_global::<A>() && counting_is_active())
    }

    #[inline]
    fn count_new(&self, size: usize) {
        if !self.forwards_to_counted_global() {
            count_alloc_always(size);
        }
    }

    #[inline]
    fn count_moved(&self, old: usize, new: usize) {
        if !self.forwards_to_counted_global() {
            count_resize(old, new);
        }
    }
}

/// The allocator behind every Rust-owned buffer Go can see (R16).
///
/// With the stable `Allocator` trait (Rust 1.100+, see [`ALLOCATOR_API`]) an engine
/// builds its output directly in this memory and returns it without a copy:
///
/// ```ignore
/// let mut out: Vec<u8, BufferAlloc> = Vec::new_in(BufferAlloc);
/// out.try_reserve(n).map_err(|e| e.to_string())?;
/// out.extend_from_slice(&header);
/// Ok(JobOutput::from(out))
/// ```
///
/// Gusset adopts that allocation as the result buffer: no `memcpy` on the worker,
/// none on the cgo thread, and the pointer Go reads is the one the engine wrote.
/// A plain `Vec<u8>` result above 4 KiB is copied into a buffer instead, because
/// its memory is not 64-byte aligned and was not allocated with the layout the
/// buffer registry frees with.
///
/// Every block is 64-byte aligned ([`BUFFER_ALIGN`]) whatever the requested
/// alignment, comes from `System` (not the global allocator), and is counted in
/// [`get_alloc_stats`] exactly once, by Gusset, whether or not a `Counting`
/// global allocator is installed.
///
/// Growth that fails reports `AllocError`. Use `try_reserve` for sizes derived
/// from input: an infallible `Vec::push` that cannot allocate aborts the whole
/// process, Go included, and no panic firewall can intercept that. The 1 GiB
/// buffer ceiling is enforced when the output is adopted, not here, for the same
/// reason — refusing inside the allocator would turn an oversized result into an
/// abort instead of an error.
#[derive(Debug, Clone, Copy, Default, PartialEq, Eq, Hash)]
pub struct BufferAlloc;

impl BufferAlloc {
    /// The layout this allocator really uses for `layout`: same size, alignment
    /// raised to [`BUFFER_ALIGN`]. `None` when rounding would overflow `isize`.
    #[inline]
    pub fn buffer_layout(layout: Layout) -> Option<Layout> {
        layout.align_to(BUFFER_ALIGN).ok()
    }
}

// SAFETY: `BufferAlloc` is a stateless ZST (`Copy`) that delegates all
// allocations to `System` with alignment raised to at least `BUFFER_ALIGN`
// (which satisfies every requested alignment) and applies the exact same
// `buffer_layout` transformation on `deallocate`, `grow`, `grow_zeroed`, and
// `shrink`.
unsafe impl Allocator for BufferAlloc {
    fn allocate(&self, layout: Layout) -> Result<NonNull<[u8]>, AllocError> {
        let real = Self::buffer_layout(layout).ok_or(AllocError)?;
        let block = System.allocate(real)?;
        count_buffer_alloc(real.size());
        Ok(block)
    }

    fn allocate_zeroed(&self, layout: Layout) -> Result<NonNull<[u8]>, AllocError> {
        let real = Self::buffer_layout(layout).ok_or(AllocError)?;
        let block = System.allocate_zeroed(real)?;
        count_buffer_alloc(real.size());
        Ok(block)
    }

    unsafe fn deallocate(&self, ptr: NonNull<u8>, layout: Layout) {
        // Cannot fail: the same size rounded successfully when it was allocated.
        // Leaking is the safe answer if it ever did, never a mismatched free.
        if let Some(real) = Self::buffer_layout(layout) {
            // SAFETY: Caller guarantees `ptr` was allocated by `BufferAlloc`
            // with a layout fitting `layout`; `real` applies the same alignment
            // floor used during allocation, so `real` fits the `System` block.
            unsafe { System.deallocate(ptr, real) };
            count_buffer_dealloc(real.size());
        }
    }

    unsafe fn grow(
        &self,
        ptr: NonNull<u8>,
        old: Layout,
        new: Layout,
    ) -> Result<NonNull<[u8]>, AllocError> {
        let (o, n) = Self::pair(old, new)?;
        // SAFETY: Caller upholds `Allocator::grow` preconditions (`n.size() >= o.size()`
        // since `buffer_layout` preserves size), and `o` matches the alignment
        // floor used when `ptr` was allocated from `System`.
        let block = unsafe { System.grow(ptr, o, n) }?;
        count_resize(o.size(), n.size());
        Ok(block)
    }

    unsafe fn grow_zeroed(
        &self,
        ptr: NonNull<u8>,
        old: Layout,
        new: Layout,
    ) -> Result<NonNull<[u8]>, AllocError> {
        let (o, n) = Self::pair(old, new)?;
        // SAFETY: Caller upholds `Allocator::grow_zeroed` preconditions
        // (`n.size() >= o.size()`), and `o` matches the alignment floor used
        // when `ptr` was allocated from `System`.
        let block = unsafe { System.grow_zeroed(ptr, o, n) }?;
        count_resize(o.size(), n.size());
        Ok(block)
    }

    unsafe fn shrink(
        &self,
        ptr: NonNull<u8>,
        old: Layout,
        new: Layout,
    ) -> Result<NonNull<[u8]>, AllocError> {
        let (o, n) = Self::pair(old, new)?;
        // SAFETY: Caller upholds `Allocator::shrink` preconditions
        // (`n.size() <= o.size()`), and `o` matches the alignment floor used
        // when `ptr` was allocated from `System`.
        let block = unsafe { System.shrink(ptr, o, n) }?;
        count_resize(o.size(), n.size());
        Ok(block)
    }
}

impl BufferAlloc {
    #[inline]
    fn pair(old: Layout, new: Layout) -> Result<(Layout, Layout), AllocError> {
        let o = Self::buffer_layout(old).ok_or(AllocError)?;
        let n = Self::buffer_layout(new).ok_or(AllocError)?;
        Ok((o, n))
    }
}

/// The registered hook, a `fn() -> ExternalMemoryStats`, or null for none. An
/// `AtomicPtr` so that installing and reading it neither lock nor allocate.
static EXTERNAL_MEMORY_HOOK: Padded<AtomicPtr<()>> =
    Padded::new(AtomicPtr::new(std::ptr::null_mut()));

/// Installs the process-wide hook that reports device memory, or removes it with
/// `None`, and returns the hook that was there.
///
/// There is one hook for the process, so an engine that finds another installed
/// should call it and add its figures. It runs inside every [`get_alloc_stats`],
/// on the calling thread: return a counter the engine already keeps rather than
/// asking the driver. A hook that panics is reported in the log and counts as
/// zero device bytes for that read.
///
/// A `GlobalAlloc` wrapper that checks a ceiling must use [`host_live_bytes`],
/// which never calls the hook.
pub fn set_external_memory_hook(
    hook: Option<fn() -> ExternalMemoryStats>,
) -> Option<fn() -> ExternalMemoryStats> {
    let new = hook.map_or(std::ptr::null_mut(), |f| f as *mut ());
    let prev = EXTERNAL_MEMORY_HOOK.swap(new, Ordering::AcqRel);
    if prev.is_null() {
        return None;
    }
    // SAFETY: only this function writes the static, and it stores null or a
    // valid `fn() -> ExternalMemoryStats`.
    Some(unsafe { std::mem::transmute::<*mut (), fn() -> ExternalMemoryStats>(prev) })
}

/// Runs the hook behind a firewall of its own, so its panic neither crosses the
/// C boundary nor costs the caller the host counters.
#[cold]
#[inline(never)]
fn call_external_memory_hook(ptr: *mut ()) -> ExternalMemoryStats {
    // SAFETY: `ptr` is non-null and came from `EXTERNAL_MEMORY_HOOK`, which
    // holds only what `set_external_memory_hook` stored.
    let hook = unsafe { std::mem::transmute::<*mut (), fn() -> ExternalMemoryStats>(ptr) };
    match std::panic::catch_unwind(hook) {
        Ok(ext) => ExternalMemoryStats {
            device_live_bytes: reported(ext.device_live_bytes),
            unified_device_bytes: reported(ext.unified_device_bytes.min(ext.device_live_bytes)),
        },
        Err(payload) => {
            crate::ffi::guard::drop_panic_payload(payload);
            crate::ffi::log_event(
                "gusset: the external memory hook panicked; this read reports zero device bytes",
            );
            ExternalMemoryStats::default()
        }
    }
}

/// Live bytes on the Rust host heap: global counter folded with all active
/// thread-local slots, no hook and no allocation, so a `GlobalAlloc` wrapper
/// may call it.
#[inline]
pub fn host_live_bytes() -> usize {
    BATCHED.host_live_bytes()
}

/// Returns current allocator statistics. Gusset itself allocates nothing here,
/// but an external memory hook, if one is installed, runs.
///
/// The host fields are read one after another, not as one atomic snapshot, so
/// under concurrent allocation they can describe slightly different moments (and
/// `peak_bytes` can briefly trail `live_bytes`). Each field is exact until it
/// saturates and then reads `usize::MAX`. The device fields are what the hook
/// set by [`set_external_memory_hook`] returned, or zero without one.
#[inline]
pub fn get_alloc_stats() -> AllocStats {
    let mut stats = BATCHED.snapshot();
    let hook = EXTERNAL_MEMORY_HOOK.load(Ordering::Acquire);
    if !hook.is_null() {
        let ext = call_external_memory_hook(hook);
        stats.device_live_bytes = ext.device_live_bytes;
        stats.unified_device_bytes = ext.unified_device_bytes;
    }
    stats
}

/// Counts `size` bytes of Gusset buffer memory. Always counted here.
///
/// Buffer memory ([`BufferAlloc`] and every `RawBuffer`) comes from `System`,
/// never from the global allocator, so no installed `Counting` sees it and
/// nothing else counts it. That makes the count independent of
/// `COUNTING_ACTIVE`, which is inferred and can flip late (a non-global
/// `Counting` called through `GlobalAlloc`); consulting it at free time left
/// buffers counted forever once it flipped.
#[inline]
pub fn count_buffer_alloc(size: usize) {
    if size != 0 {
        add_live_bytes(size);
        add_alloc_count();
    }
}

/// Uncounts `size` bytes of Gusset buffer memory (see [`count_buffer_alloc`]).
#[inline]
pub fn count_buffer_dealloc(size: usize) {
    if size != 0 {
        dec_live_bytes(size);
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    /// Runs `ffi::alloc::tests::<test>` in a process of its own, for a test that
    /// asserts exact values of the process-wide `COUNTERS`, overwrites them, or
    /// flips `COUNTING_ACTIVE`. Returns true where the body must run, and false
    /// in the parent once the child has passed.
    ///
    /// A lock cannot do this. Tests across the crate allocate buffers, on worker
    /// threads too, so one that never heard of the lock moves the counters
    /// between two reads.
    ///
    /// Miri cannot spawn, and runs one test at a time, so the body runs in place
    /// there and must leave the counters as it found them.
    fn runs_alone(test: &str) -> bool {
        const CHILD: &str = "GUSSET_ALLOC_COUNTERS_CHILD";
        if cfg!(miri) || std::env::var_os(CHILD).is_some() {
            return true;
        }
        let exe = match std::env::current_exe() {
            Ok(p) => p,
            Err(e) => panic!("current_exe: {e}"),
        };
        let name = format!("ffi::alloc::tests::{test}");
        let out = std::process::Command::new(exe)
            .args(["--exact", &name, "--nocapture", "--test-threads=1"])
            .env(CHILD, "1")
            .output();
        let out = match out {
            Ok(o) => o,
            Err(e) => panic!("re-exec failed: {e}"),
        };
        let text = String::from_utf8_lossy(&out.stdout).into_owned()
            + &String::from_utf8_lossy(&out.stderr);
        assert!(out.status.success(), "isolated run failed:\n{text}");
        assert!(
            text.contains("1 passed"),
            "isolated run did not run {name}:\n{text}"
        );
        false
    }

    /// Restores `COUNTING_ACTIVE` on drop so a direct `GlobalAlloc` test on
    /// `Counting::new(System)` does not leave the flag flipped for sibling tests.
    struct RestoreCountingActive(bool);

    impl Drop for RestoreCountingActive {
        fn drop(&mut self) {
            COUNTING_ACTIVE.store(self.0, Ordering::Relaxed);
        }
    }

    /// Runs alone (see [`runs_alone`]): it parks the shared counters at zero and
    /// near `usize::MAX`, which would corrupt any test running beside it.
    #[test]
    fn accounting_is_balanced_saturating_and_peak_monotonic() {
        if !runs_alone("accounting_is_balanced_saturating_and_peak_monotonic") {
            return;
        }
        // Gusset installs no global allocator (DECISIONS 2026-09-20); the
        // adopter does. A library that installed one would count every heap
        // allocation in this binary under the deltas below.
        assert!(
            !counting_is_active(),
            "the library under test must not install a global allocator"
        );

        let before = get_alloc_stats();

        count_buffer_alloc(4096);
        let after_alloc = get_alloc_stats();
        assert_eq!(
            after_alloc.live_bytes,
            before.live_bytes + 4096,
            "an allocation must raise live bytes by exactly its size"
        );
        assert_eq!(
            after_alloc.alloc_count,
            before.alloc_count + 1,
            "allocation count must advance once per allocation"
        );
        assert!(
            after_alloc.peak_bytes >= after_alloc.live_bytes,
            "peak must never read below live"
        );

        count_buffer_dealloc(4096);
        let after_free = get_alloc_stats();
        assert_eq!(
            after_free.live_bytes, before.live_bytes,
            "alloc then free must return live bytes to where they started"
        );
        assert!(
            after_free.peak_bytes >= after_alloc.peak_bytes,
            "peak is a high-water mark and must not fall when memory is released"
        );

        // A free larger than the live total must saturate at zero rather than wrap.
        // `live_bytes` is a usize read by AdviseMemoryLimit as a signed budget; an
        // underflow there would subtract roughly 16 EiB from the Go heap limit.
        let live_now = get_alloc_stats().live_bytes;
        count_buffer_dealloc(live_now.saturating_add(1 << 20));
        assert_eq!(
            get_alloc_stats().live_bytes,
            0,
            "over-release must saturate at zero, never wrap around"
        );

        // `fetch_add` + `wrapping_add` turns a counter near usize::MAX into a
        // small live total. AdviseMemoryLimit then treats a saturated Rust heap
        // as nearly empty and raises the Go limit. Saturation must stick at
        // the top, and this probe must restore the globals before it returns:
        // they are process-wide and a later test reads the delta.
        let saved_live = BATCHED
            .counters
            .hot
            .live
            .swap(usize::MAX - 8, Ordering::Relaxed);
        let saved_peak = BATCHED.counters.peak.swap(0, Ordering::Relaxed);
        let saved_count = BATCHED.counters.hot.count.load(Ordering::Relaxed);
        count_buffer_alloc(64);
        let saturated = get_alloc_stats().live_bytes;
        BATCHED
            .counters
            .hot
            .live
            .store(saved_live, Ordering::Relaxed);
        BATCHED
            .counters
            .peak
            .store(saved_peak.max(saved_live), Ordering::Relaxed);
        BATCHED
            .counters
            .hot
            .count
            .store(saved_count, Ordering::Relaxed);
        assert_eq!(
            saturated,
            usize::MAX,
            "live bytes must saturate at usize::MAX; wrapping reports a tiny heap"
        );
    }

    // The tests below run on private `Counters`, never the process-wide one: the
    // other lib tests allocate buffers, and a test that parks the shared total near
    // usize::MAX or zero would corrupt theirs (and theirs, its).

    /// Threads and iterations for the concurrent tests. Miri runs them too
    /// (nightly.yml), a few orders of magnitude slower.
    const THREADS: usize = 4;
    const ITERS: usize = if cfg!(miri) { 40 } else { 20_000 };

    /// Runs `body` on `THREADS` threads while a reader samples `sample` until they
    /// finish, and returns every sample. The reader is how a value that is wrong
    /// only between two operations gets seen.
    fn race<S: Send>(body: impl Fn(usize) + Sync, sample: impl Fn() -> S + Sync) -> Vec<S> {
        let done = std::sync::atomic::AtomicBool::new(false);
        std::thread::scope(|scope| {
            let reader = scope.spawn(|| {
                let mut seen = Vec::new();
                while !done.load(Ordering::Relaxed) {
                    seen.push(sample());
                    std::thread::yield_now();
                }
                seen.push(sample());
                seen
            });
            let workers: Vec<_> = (0..THREADS)
                .map(|t| {
                    let body = &body;
                    scope.spawn(move || body(t))
                })
                .collect();
            // Every worker is joined and `done` set before anything can panic, so a
            // failing worker cannot leave the reader spinning and hang the scope.
            let joined: Vec<bool> = workers
                .into_iter()
                .map(|worker| worker.join().is_ok())
                .collect();
            done.store(true, Ordering::Relaxed);
            assert!(joined.iter().all(|&ok| ok), "a worker thread panicked");
            let Ok(seen) = reader.join() else {
                panic!("the reader thread panicked");
            };
            seen
        })
    }

    #[test]
    fn counters_do_not_share_a_cache_line() {
        assert_eq!(align_of::<Counters>(), 128);
        assert_eq!(align_of::<Padded<AtomicBool>>(), 128);
        assert_eq!(align_of::<Padded<ThreadSlot>>(), 128);
        assert!(size_of::<Hot>() <= 128);
        assert!(size_of::<ThreadSlot>() <= 128);
        assert!(
            std::mem::offset_of!(Counters, peak) - std::mem::offset_of!(Counters, hot) >= 128,
            "peak is read on every allocation and must not sit on the line the \
             live total and the count are written on"
        );
        // The C ABI struct is untouched by any of this.
        assert_eq!(size_of::<AllocStats>(), 5 * size_of::<usize>());
    }

    /// The hook is process-wide, so the tests that install one take turns.
    static HOOK_TURN: std::sync::Mutex<()> = std::sync::Mutex::new(());

    /// `get_alloc_stats` with `hook` installed, and the hook before it restored.
    fn stats_with(hook: fn() -> ExternalMemoryStats) -> AllocStats {
        let prev = set_external_memory_hook(Some(hook));
        let st = get_alloc_stats();
        assert_eq!(
            set_external_memory_hook(prev).map(|f| f as usize),
            Some(hook as usize),
            "replacing a hook must return it"
        );
        st
    }

    #[test]
    fn external_memory_hook_reports_clamps_and_saturates() {
        let _turn = HOOK_TURN.lock().unwrap_or_else(|e| e.into_inner());
        let device = |st: AllocStats| (st.device_live_bytes, st.unified_device_bytes);

        assert_eq!(
            device(get_alloc_stats()),
            (0, 0),
            "no hook, no device bytes"
        );
        let st = stats_with(|| ExternalMemoryStats {
            device_live_bytes: 64 << 20,
            unified_device_bytes: 48 << 20,
        });
        assert_eq!(device(st), (64 << 20, 48 << 20));
        // Unified memory is part of the device total, so it cannot exceed it.
        let st = stats_with(|| ExternalMemoryStats {
            device_live_bytes: 16 << 20,
            unified_device_bytes: 32 << 20,
        });
        assert_eq!(device(st), (16 << 20, 16 << 20));
        let st = stats_with(|| ExternalMemoryStats {
            device_live_bytes: usize::MAX,
            unified_device_bytes: usize::MAX,
        });
        assert_eq!(device(st), (usize::MAX, usize::MAX));
        assert_eq!(device(get_alloc_stats()), (0, 0), "clearing the hook");
    }

    #[test]
    fn external_memory_hook_panic_is_contained_and_keeps_the_host_counters() {
        let _guard = GLOBAL_ALLOC_TEST_LOCK
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner);
        let _turn = HOOK_TURN.lock().unwrap_or_else(|e| e.into_inner());
        // Peak never falls, so a nonzero one here must survive the panic. A
        // guard around the whole read would return zeroed stats instead.
        count_buffer_alloc(1);
        count_buffer_dealloc(1);
        let st = stats_with(|| panic!("injected external memory hook failure (test)"));
        assert_ne!(st.peak_bytes, 0, "the host counters were lost");
        assert_eq!((st.device_live_bytes, st.unified_device_bytes), (0, 0));
    }

    #[test]
    fn host_live_bytes_never_calls_the_hook() {
        use std::sync::atomic::AtomicUsize;
        static CALLS: AtomicUsize = AtomicUsize::new(0);
        let _turn = HOOK_TURN.lock().unwrap_or_else(|e| e.into_inner());
        let prev = set_external_memory_hook(Some(|| {
            CALLS.fetch_add(1, Ordering::Relaxed);
            ExternalMemoryStats::default()
        }));
        let _ = host_live_bytes();
        let after_host = CALLS.load(Ordering::Relaxed);
        let _ = get_alloc_stats();
        let after_stats = CALLS.load(Ordering::Relaxed);
        set_external_memory_hook(prev);
        assert_eq!(after_host, 0, "an allocator may call host_live_bytes");
        assert_ne!(after_stats, 0, "the hook was never installed");
    }

    #[test]
    fn live_never_wraps_when_adds_start_above_the_saturation_bound() {
        // A saturated heap: every add takes the compare-and-swap path and must leave
        // the total where it is. A plain `fetch_add` wraps it to a small number,
        // which AdviseMemoryLimit reads as an empty heap.
        let start = usize::MAX - 10_000;
        let c = Counters::new();
        c.hot.live.store(start, Ordering::Relaxed);
        let seen = race(
            |_| {
                for _ in 0..ITERS {
                    c.add_live(64);
                }
            },
            || c.hot.live.load(Ordering::Relaxed),
        );
        assert!(
            seen.iter().all(|&v| v >= start),
            "a reader saw the live total below where it started: it wrapped"
        );
        assert_eq!(c.snapshot().live_bytes, usize::MAX);
        assert_eq!(c.snapshot().peak_bytes, usize::MAX);
    }

    #[test]
    fn live_saturates_across_the_bound_while_adds_race() {
        // Adds that start below the bound and cross it together: the `fetch_add`
        // path, with room for the adds already in flight when it is crossed.
        let start = SATURATED - 1_000;
        let c = Counters::new();
        c.hot.live.store(start, Ordering::Relaxed);
        // Each thread has at most one 64-byte add in flight past the bound
        // (add_saturating's argument, with this test's add size for FAST_ADD_MAX).
        let ceiling = SATURATED + THREADS * 64;
        let seen = race(
            |_| {
                for _ in 0..ITERS {
                    c.add_live(64);
                }
            },
            || c.hot.live.load(Ordering::Relaxed),
        );
        assert!(
            seen.iter().all(|&v| v >= start),
            "a reader saw the live total fall below its start: it wrapped"
        );
        assert!(
            seen.iter().all(|&v| v <= ceiling),
            "the live total passed the headroom add_saturating's argument allows"
        );
        let stored = c.hot.live.load(Ordering::Relaxed);
        assert!(stored >= SATURATED, "adds past the bound must reach it");
        assert_eq!(c.snapshot().live_bytes, usize::MAX);
    }

    #[test]
    fn a_large_add_stops_at_the_saturation_bound() {
        // Headroom for the adds in flight only exists if the compare-and-swap path
        // never writes above the bound, whatever the size it is given.
        for size in [usize::MAX, usize::MAX / 2, FAST_ADD_MAX + 1] {
            let c = Counters::new();
            c.hot.live.store(100, Ordering::Relaxed);
            let after = c.add_live(size);
            let stored = c.hot.live.load(Ordering::Relaxed);
            assert!(stored <= SATURATED, "size {size}: stored {stored}");
            assert_eq!(after, stored);
            if size >= SATURATED {
                assert_eq!(c.snapshot().live_bytes, usize::MAX, "size {size}");
            }
        }
    }

    #[test]
    fn a_fast_add_is_exact_below_the_bound() {
        let c = Counters::new();
        assert_eq!(c.add_live(64), 64);
        assert_eq!(c.add_live(FAST_ADD_MAX), 64 + FAST_ADD_MAX);
        assert_eq!(c.add_live(0), 64 + FAST_ADD_MAX);
        assert_eq!(c.snapshot().live_bytes, 64 + FAST_ADD_MAX);
    }

    #[test]
    fn dec_floors_at_zero_while_frees_race() {
        // More bytes freed than were ever counted, from several threads. A
        // `fetch_sub` wraps the total to nearly usize::MAX, which AdviseMemoryLimit
        // reads as a saturated heap and answers by pinning the Go limit to its
        // floor.
        let start = 1_000;
        let c = Counters::new();
        c.hot.live.store(start, Ordering::Relaxed);
        let seen = race(
            |_| {
                for _ in 0..ITERS {
                    c.dec_live(64);
                }
            },
            || c.hot.live.load(Ordering::Relaxed),
        );
        assert!(
            seen.iter().all(|&v| v <= start),
            "a reader saw the live total above where it started: a free wrapped it"
        );
        assert_eq!(c.hot.live.load(Ordering::Relaxed), 0);
    }

    #[test]
    fn alloc_and_free_balance_exactly_under_contention() {
        let c = Counters::new();
        race(
            |_| {
                for _ in 0..ITERS {
                    c.add_live(64);
                    c.add_count();
                    c.dec_live(64);
                }
            },
            || (),
        );
        let stats = c.snapshot();
        assert_eq!(stats.live_bytes, 0);
        assert_eq!(stats.alloc_count, THREADS * ITERS);
    }

    #[test]
    fn peak_is_at_least_every_live_total_a_thread_published() {
        // `add_live` returns the total its own add produced. Once the threads are
        // done, the peak must cover the highest of those: it is raised after the
        // add, so only a quiescent read can promise it.
        let c = Counters::new();
        let highest: Vec<AtomicUsize> = (0..THREADS).map(|_| AtomicUsize::new(0)).collect();
        race(
            |t| {
                for _ in 0..ITERS {
                    let live = c.add_live(64);
                    highest[t].fetch_max(live, Ordering::Relaxed);
                    c.dec_live(64);
                }
            },
            || (),
        );
        let peak = c.peak.load(Ordering::Relaxed);
        for (t, h) in highest.iter().enumerate() {
            let h = h.load(Ordering::Relaxed);
            assert!(peak >= h, "thread {t} saw {h} live bytes, peak is {peak}");
        }
        assert!(peak >= 64, "peak must have moved off zero");
    }

    #[test]
    fn count_never_wraps_when_it_starts_above_the_saturation_bound() {
        let start = usize::MAX - 3;
        let c = Counters::new();
        c.hot.count.store(start, Ordering::Relaxed);
        let seen = race(
            |_| {
                for _ in 0..ITERS {
                    c.add_count();
                }
            },
            || c.hot.count.load(Ordering::Relaxed),
        );
        assert!(
            seen.iter().all(|&v| v >= start),
            "a reader saw the allocation count below where it started: it wrapped"
        );
        assert_eq!(c.snapshot().alloc_count, usize::MAX);
    }

    #[test]
    fn count_saturates_across_the_bound_while_increments_race() {
        let start = SATURATED - 5;
        let c = Counters::new();
        c.hot.count.store(start, Ordering::Relaxed);
        let seen = race(
            |_| {
                for _ in 0..ITERS {
                    c.add_count();
                }
            },
            || c.hot.count.load(Ordering::Relaxed),
        );
        assert!(seen.iter().all(|&v| v >= start));
        let stored = c.hot.count.load(Ordering::Relaxed);
        assert!(
            (SATURATED..=SATURATED + THREADS).contains(&stored),
            "stored {stored}: must stop within the adds already in flight of the bound"
        );
        assert_eq!(c.snapshot().alloc_count, usize::MAX);
    }

    #[test]
    fn counting_global_alloc_methods_and_realloc() {
        if !runs_alone("counting_global_alloc_methods_and_realloc") {
            return;
        }
        let _restore = RestoreCountingActive(COUNTING_ACTIVE.load(Ordering::Relaxed));

        let alloc = Counting::new(System);
        let layout_a = match Layout::from_size_align(64, 16) {
            Ok(l) => l,
            Err(e) => panic!("invalid layout: {e}"),
        };

        let before = get_alloc_stats();

        // GlobalAlloc::alloc + write + GlobalAlloc::realloc (grow, equal, shrink) + dealloc
        // SAFETY: layout_a is non-zero; every pointer returned is checked non-null
        // and deallocated with its matching layout.
        unsafe {
            let p = GlobalAlloc::alloc(&alloc, layout_a);
            assert!(!p.is_null(), "GlobalAlloc::alloc returned null");
            assert!(
                counting_is_active(),
                "GlobalAlloc::alloc must mark counting active"
            );
            std::ptr::write_bytes(p, 0xAB, 64);

            let after_alloc = get_alloc_stats();
            assert_eq!(after_alloc.live_bytes, before.live_bytes + 64);
            assert_eq!(after_alloc.alloc_count, before.alloc_count + 1);

            // Grow: 64 -> 192
            let p_grown = GlobalAlloc::realloc(&alloc, p, layout_a, 192);
            assert!(
                !p_grown.is_null(),
                "GlobalAlloc::realloc (grow) returned null"
            );
            let grown_prefix = std::slice::from_raw_parts(p_grown, 64);
            assert!(
                grown_prefix.iter().all(|&b| b == 0xAB),
                "realloc grow must preserve existing bytes"
            );
            std::ptr::write_bytes(p_grown.add(64), 0xCD, 128);
            let after_grow = get_alloc_stats();
            assert_eq!(after_grow.live_bytes, before.live_bytes + 192);
            assert_eq!(after_grow.alloc_count, before.alloc_count + 2);

            let layout_grown = match Layout::from_size_align(192, 16) {
                Ok(l) => l,
                Err(e) => panic!("invalid layout: {e}"),
            };

            // Equal size: 192 -> 192
            let p_eq = GlobalAlloc::realloc(&alloc, p_grown, layout_grown, 192);
            assert!(
                !p_eq.is_null(),
                "GlobalAlloc::realloc (equal) returned null"
            );
            assert!(
                std::slice::from_raw_parts(p_eq, 64)
                    .iter()
                    .all(|&b| b == 0xAB)
            );
            assert!(
                std::slice::from_raw_parts(p_eq.add(64), 128)
                    .iter()
                    .all(|&b| b == 0xCD)
            );
            let after_eq = get_alloc_stats();
            assert_eq!(after_eq.live_bytes, before.live_bytes + 192);
            assert_eq!(after_eq.alloc_count, before.alloc_count + 3);

            // Shrink: 192 -> 32
            let p_shrunk = GlobalAlloc::realloc(&alloc, p_eq, layout_grown, 32);
            assert!(
                !p_shrunk.is_null(),
                "GlobalAlloc::realloc (shrink) returned null"
            );
            assert!(
                std::slice::from_raw_parts(p_shrunk, 32)
                    .iter()
                    .all(|&b| b == 0xAB)
            );
            let after_shrink = get_alloc_stats();
            assert_eq!(after_shrink.live_bytes, before.live_bytes + 32);
            assert_eq!(after_shrink.alloc_count, before.alloc_count + 4);

            let layout_shrunk = match Layout::from_size_align(32, 16) {
                Ok(l) => l,
                Err(e) => panic!("invalid layout: {e}"),
            };
            GlobalAlloc::dealloc(&alloc, p_shrunk, layout_shrunk);
            assert_eq!(get_alloc_stats().live_bytes, before.live_bytes);

            // GlobalAlloc::alloc_zeroed + dealloc
            let layout_z = match Layout::from_size_align(128, 32) {
                Ok(l) => l,
                Err(e) => panic!("invalid layout: {e}"),
            };
            let pz = GlobalAlloc::alloc_zeroed(&alloc, layout_z);
            assert!(!pz.is_null(), "GlobalAlloc::alloc_zeroed returned null");
            assert!(
                std::slice::from_raw_parts(pz, 128).iter().all(|&b| b == 0),
                "alloc_zeroed must return zero-initialized memory"
            );
            let after_z = get_alloc_stats();
            assert_eq!(after_z.live_bytes, before.live_bytes + 128);
            assert_eq!(after_z.alloc_count, before.alloc_count + 5);

            GlobalAlloc::dealloc(&alloc, pz, layout_z);
            assert_eq!(get_alloc_stats().live_bytes, before.live_bytes);
        }
    }

    #[test]
    fn allocator_api_allocate_zeroed_and_grow_zeroed() {
        if !runs_alone("allocator_api_allocate_zeroed_and_grow_zeroed") {
            return;
        }

        let old_layout = match Layout::from_size_align(48, 8) {
            Ok(l) => l,
            Err(e) => panic!("invalid layout: {e}"),
        };
        let new_layout = match Layout::from_size_align(160, 8) {
            Ok(l) => l,
            Err(e) => panic!("invalid layout: {e}"),
        };

        // 1. BufferAlloc: allocate_zeroed + grow_zeroed + deallocate
        let before_buf = get_alloc_stats();
        let buf_block = match BufferAlloc.allocate_zeroed(old_layout) {
            Ok(b) => b,
            Err(e) => panic!("BufferAlloc::allocate_zeroed failed: {e:?}"),
        };
        assert_eq!(
            (buf_block.as_ptr() as *const u8 as usize) % BUFFER_ALIGN,
            0,
            "BufferAlloc must return 64-byte aligned blocks"
        );
        // SAFETY: buf_block was just allocated with at least 48 zeroed bytes.
        unsafe {
            let slice = std::slice::from_raw_parts_mut(buf_block.as_ptr() as *mut u8, 48);
            assert!(slice.iter().all(|&b| b == 0));
            slice.fill(0x5A);
        }
        assert_eq!(get_alloc_stats().live_bytes, before_buf.live_bytes + 48);

        // SAFETY: buf_block came from BufferAlloc with old_layout.
        let buf_grown = unsafe {
            match BufferAlloc.grow_zeroed(buf_block.cast(), old_layout, new_layout) {
                Ok(b) => b,
                Err(e) => panic!("BufferAlloc::grow_zeroed failed: {e:?}"),
            }
        };
        assert_eq!(
            (buf_grown.as_ptr() as *const u8 as usize) % BUFFER_ALIGN,
            0,
            "BufferAlloc::grow_zeroed must preserve 64-byte alignment"
        );
        // SAFETY: buf_grown is at least 160 bytes; first 48 preserved, rest zeroed.
        unsafe {
            let slice = std::slice::from_raw_parts(buf_grown.as_ptr() as *const u8, 160);
            assert!(slice[..48].iter().all(|&b| b == 0x5A));
            assert!(slice[48..].iter().all(|&b| b == 0));
            BufferAlloc.deallocate(buf_grown.cast(), new_layout);
        }
        assert_eq!(get_alloc_stats().live_bytes, before_buf.live_bytes);

        // 2. Counting<System>: allocate_zeroed + grow_zeroed + deallocate
        let counting = Counting::new(System);
        let before_cnt = get_alloc_stats();
        let cnt_block = match counting.allocate_zeroed(old_layout) {
            Ok(b) => b,
            Err(e) => panic!("Counting<System>::allocate_zeroed failed: {e:?}"),
        };
        // SAFETY: cnt_block was just allocated with at least 48 zeroed bytes.
        unsafe {
            let slice = std::slice::from_raw_parts_mut(cnt_block.as_ptr() as *mut u8, 48);
            assert!(slice.iter().all(|&b| b == 0));
            slice.fill(0x3C);
        }
        assert_eq!(get_alloc_stats().live_bytes, before_cnt.live_bytes + 48);

        // SAFETY: cnt_block came from counting with old_layout.
        let cnt_grown = unsafe {
            match counting.grow_zeroed(cnt_block.cast(), old_layout, new_layout) {
                Ok(b) => b,
                Err(e) => panic!("Counting<System>::grow_zeroed failed: {e:?}"),
            }
        };
        // SAFETY: cnt_grown is at least 160 bytes; first 48 preserved, rest zeroed.
        unsafe {
            let slice = std::slice::from_raw_parts(cnt_grown.as_ptr() as *const u8, 160);
            assert!(slice[..48].iter().all(|&b| b == 0x3C));
            assert!(slice[48..].iter().all(|&b| b == 0));
            counting.deallocate(cnt_grown.cast(), new_layout);
        }
        assert_eq!(get_alloc_stats().live_bytes, before_cnt.live_bytes);
    }

    /// Test helper that binds a thread's operations to a private
    /// [`BatchedCounters`] instance and flushes/releases its slot on `Drop`.
    /// Using private instances ensures these unit tests never collide with
    /// parallel lib tests that allocate buffers against global [`BATCHED`].
    struct ScopedSlot<'a> {
        reg: &'a BatchedCounters,
        index: usize,
    }

    impl<'a> ScopedSlot<'a> {
        fn claim(reg: &'a BatchedCounters) -> Self {
            let index = reg.claim_slot().unwrap_or(SLOT_FALLBACK);
            Self { reg, index }
        }

        fn alloc(&self, size: usize) {
            if size == 0 {
                return;
            }
            if self.index < MAX_THREAD_SLOTS {
                let slot = &self.reg.slots[self.index];
                self.reg.add_live_in_slot(slot, size);
                self.reg.add_count_in_slot(slot);
            } else {
                self.reg.counters.add_live(size);
                self.reg.counters.add_count();
            }
        }

        fn dealloc(&self, size: usize) {
            if size == 0 {
                return;
            }
            if self.index < MAX_THREAD_SLOTS {
                self.reg.dec_live_in_slot(&self.reg.slots[self.index], size);
            } else {
                self.reg.dec_global_live_with_slot_drain(size);
            }
        }
    }

    impl Drop for ScopedSlot<'_> {
        fn drop(&mut self) {
            if self.index < MAX_THREAD_SLOTS {
                self.reg.release_slot(self.index);
                self.index = SLOT_UNCLAIMED;
            }
        }
    }

    #[test]
    fn small_updates_batch_in_thread_slot_until_threshold() {
        let reg = Box::new(BatchedCounters::new());
        let guard = ScopedSlot::claim(&reg);
        let slot_idx = guard.index;
        assert!(
            slot_idx < MAX_THREAD_SLOTS,
            "fresh worker must claim a thread-local batching slot"
        );

        // A small allocation below LIVE_FLUSH_THRESHOLD stays in the thread slot.
        guard.alloc(64);
        assert_eq!(
            reg.slots[slot_idx].live_delta.load(Ordering::Relaxed),
            64,
            "small allocation must accumulate in the thread slot"
        );
        assert_eq!(
            reg.slots[slot_idx].count_delta.load(Ordering::Relaxed),
            1,
            "small allocation count must accumulate in the thread slot"
        );
        assert_eq!(
            reg.counters.hot.live.load(Ordering::Relaxed),
            0,
            "small allocation must not flush to global counters.hot.live"
        );
        assert_eq!(
            reg.counters.hot.count.load(Ordering::Relaxed),
            0,
            "small allocation must not flush to global counters.hot.count"
        );

        // Readers fold active slots so small allocations are immediately visible.
        let after_small = reg.snapshot();
        assert_eq!(after_small.live_bytes, 64);
        assert_eq!(after_small.alloc_count, 1);
        assert_eq!(reg.host_live_bytes(), 64);

        // Crossing LIVE_FLUSH_THRESHOLD (4096) flushes live_delta to global counters.
        guard.alloc(LIVE_FLUSH_THRESHOLD);
        assert_eq!(
            reg.slots[slot_idx].live_delta.load(Ordering::Relaxed),
            0,
            "crossing LIVE_FLUSH_THRESHOLD must flush and reset slot live_delta"
        );
        assert_eq!(
            reg.counters.hot.live.load(Ordering::Relaxed),
            64 + LIVE_FLUSH_THRESHOLD
        );

        // Clean up live bytes (4096 + 64 >= LIVE_FLUSH_THRESHOLD, so flushes immediately).
        guard.dealloc(64 + LIVE_FLUSH_THRESHOLD);
        assert_eq!(reg.counters.hot.live.load(Ordering::Relaxed), 0);

        // Two allocations so far are in count_delta. Run balanced small pairs up
        // to COUNT_FLUSH_THRESHOLD - 1 and verify count stays batched until the
        // 64th operation flushes it.
        let remaining = COUNT_FLUSH_THRESHOLD - 2;
        for _ in 0..(remaining - 1) {
            guard.alloc(64);
            guard.dealloc(64);
        }
        assert_eq!(
            reg.slots[slot_idx].count_delta.load(Ordering::Relaxed),
            COUNT_FLUSH_THRESHOLD - 1
        );
        assert_eq!(reg.counters.hot.count.load(Ordering::Relaxed), 0);

        // The 64th allocation flushes count_delta to global counters.
        guard.alloc(64);
        guard.dealloc(64);
        assert_eq!(
            reg.slots[slot_idx].count_delta.load(Ordering::Relaxed),
            0,
            "reaching COUNT_FLUSH_THRESHOLD must flush and reset slot count_delta"
        );
        assert_eq!(
            reg.counters.hot.count.load(Ordering::Relaxed),
            COUNT_FLUSH_THRESHOLD
        );
    }

    #[test]
    fn thread_exit_flushes_pending_slot_deltas_to_global_counters() {
        let reg = Box::new(BatchedCounters::new());

        // Positive delta below threshold must flush to global counters on slot drop.
        let slot_idx = std::thread::scope(|scope| {
            match scope
                .spawn(|| {
                    let guard = ScopedSlot::claim(&reg);
                    let idx = guard.index;
                    guard.alloc(128);
                    assert!(idx < MAX_THREAD_SLOTS);
                    assert_eq!(reg.slots[idx].live_delta.load(Ordering::Relaxed), 128);
                    assert_eq!(reg.slots[idx].count_delta.load(Ordering::Relaxed), 1);
                    idx
                })
                .join()
            {
                Ok(idx) => idx,
                Err(_) => panic!("producer thread panicked"),
            }
        });

        assert_eq!(
            reg.active_mask.load(Ordering::Acquire) & (1u64 << slot_idx),
            0,
            "exiting thread must release its slot"
        );
        assert_eq!(
            reg.counters.hot.live.load(Ordering::Relaxed),
            128,
            "exiting thread must flush pending positive live_delta to global counters"
        );
        assert_eq!(
            reg.counters.hot.count.load(Ordering::Relaxed),
            1,
            "exiting thread must flush pending count_delta to global counters"
        );

        // Negative delta below threshold must also flush on slot drop and restore live.
        let dec_ok = std::thread::scope(|scope| {
            scope
                .spawn(|| {
                    let guard = ScopedSlot::claim(&reg);
                    let idx = guard.index;
                    guard.dealloc(128);
                    assert!(idx < MAX_THREAD_SLOTS);
                    assert_eq!(reg.slots[idx].live_delta.load(Ordering::Relaxed), -128);
                })
                .join()
                .is_ok()
        });
        assert!(dec_ok, "consumer thread panicked");
        assert_eq!(
            reg.counters.hot.live.load(Ordering::Relaxed),
            0,
            "exiting thread must flush pending negative live_delta to global counters"
        );
    }

    #[test]
    fn slot_exhaustion_falls_back_directly_to_global_counters() {
        let reg = Box::new(BatchedCounters::new());

        // Claim every slot so a newly spawned worker sees a full registry.
        let holders: Vec<ScopedSlot<'_>> = (0..MAX_THREAD_SLOTS)
            .map(|_| ScopedSlot::claim(&reg))
            .collect();
        assert!(holders.iter().all(|g| g.index < MAX_THREAD_SLOTS));

        let fallback = ScopedSlot::claim(&reg);
        assert_eq!(
            fallback.index, SLOT_FALLBACK,
            "thread must enter SLOT_FALLBACK when all slots are in use"
        );

        fallback.alloc(64);
        assert_eq!(
            reg.counters.hot.live.load(Ordering::Relaxed),
            64,
            "fallback alloc must update global counters.hot.live directly"
        );
        assert_eq!(
            reg.counters.hot.count.load(Ordering::Relaxed),
            1,
            "fallback alloc must update global counters.hot.count directly"
        );

        fallback.dealloc(64);
        assert_eq!(
            reg.counters.hot.live.load(Ordering::Relaxed),
            0,
            "fallback dealloc must update global counters.hot.live directly"
        );
    }

    #[test]
    fn batched_alloc_and_free_balance_under_concurrent_readers() {
        let reg = Box::new(BatchedCounters::new());
        let seen = race(
            |_| {
                let guard = ScopedSlot::claim(&reg);
                for _ in 0..ITERS {
                    guard.alloc(64);
                    guard.dealloc(64);
                }
            },
            || (reg.snapshot(), reg.host_live_bytes()),
        );
        // Every worker exited and flushed its slot before `race` returned.
        let after = reg.snapshot();
        assert_eq!(
            after.live_bytes, 0,
            "batched alloc and free must balance to zero net delta after threads exit"
        );
        assert_eq!(
            after.alloc_count,
            THREADS * ITERS,
            "every batched allocation must be accounted for after threads exit"
        );
        assert!(
            seen.iter()
                .all(|(st, host)| st.live_bytes < SATURATED && *host < SATURATED),
            "concurrent readers must never observe wrapped live bytes"
        );
    }

    #[test]
    fn cross_thread_deficit_flush_drains_pending_allocations_without_leak() {
        let reg = Box::new(BatchedCounters::new());
        let alloc_done = std::sync::Barrier::new(2);
        let free_done = std::sync::Barrier::new(2);

        std::thread::scope(|scope| {
            let producer = scope.spawn(|| {
                let guard = ScopedSlot::claim(&reg);
                // 1024 < LIVE_FLUSH_THRESHOLD: stays un-flushed in producer's slot.
                guard.alloc(1024);
                alloc_done.wait();
                // Stay alive while consumer flushes its -1024 deficit on exit.
                free_done.wait();
            });

            alloc_done.wait();
            // Consumer frees the 1024 bytes on a different thread and exits,
            // flushing -1024 against global counters (which is 0).
            let consumer = scope.spawn(|| {
                let guard = ScopedSlot::claim(&reg);
                guard.dealloc(1024);
            });
            assert!(consumer.join().is_ok(), "consumer thread panicked");

            free_done.wait();
            assert!(producer.join().is_ok(), "producer thread panicked");
        });

        assert_eq!(
            reg.snapshot().live_bytes,
            0,
            "cross-thread negative flush must drain pending positive slots instead of saturating and leaking"
        );
    }
}
