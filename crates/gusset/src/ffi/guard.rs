//! Panic firewall and FFI boundary guard (R1, R2, R3).
#![allow(unsafe_code)]

use super::status::{
    FFI_BAD_ARG, FFI_ERR, FFI_KIND_ENGINE, FFI_KIND_SHUTDOWN, FFI_OK, FFI_PANIC, FfiStatus,
};
use crate::pool::{JobError, PoolError};
use std::cell::UnsafeCell;
use std::marker::PhantomData;
use std::panic::{AssertUnwindSafe, catch_unwind, set_hook, take_hook};
use std::ptr;
use std::sync::atomic::{AtomicUsize, Ordering};
use std::sync::{Mutex, Once};
use std::thread;

/// Panic location with static lifetime guarantees (R3).
#[derive(Debug, Clone, Copy)]
pub struct PanicLocation {
    /// Static string pointer to the source file name.
    pub file: &'static str,
    /// Source line number.
    pub line: u32,
}

const MAX_INTERNED_FILES: usize = 1024;
const FILE_ARENA_BYTES: usize = 64 * 1024;

/// Append-only static byte arena for interned panic file paths.
///
/// Bytes in `0..used` are written once under `FILE_INTERN_TABLE`'s lock and
/// never mutated again. Access goes exclusively through `UnsafeCell::get()`
/// without ever forming `&mut [u8; N]`, so previously returned `&'static str`
/// slices remain valid under Stacked Borrows / Miri while later paths append
/// into disjoint tail bytes.
struct FileStringArena<const N: usize> {
    bytes: UnsafeCell<[u8; N]>,
}

// SAFETY: Writes to unwritten tail bytes are serialized by the companion
// `FileInternTable` mutex; once published in `0..used`, bytes are immutable
// for the rest of the process lifetime.
unsafe impl<const N: usize> Sync for FileStringArena<N> {}

impl<const N: usize> FileStringArena<N> {
    const fn new() -> Self {
        Self {
            bytes: UnsafeCell::new([0u8; N]),
        }
    }
}

struct FileInternTable<const MAX_FILES: usize> {
    entries: [(usize, usize); MAX_FILES],
    count: usize,
    used: usize,
}

impl<const MAX_FILES: usize> FileInternTable<MAX_FILES> {
    const fn new() -> Self {
        Self {
            entries: [(0, 0); MAX_FILES],
            count: 0,
            used: 0,
        }
    }

    fn intern<const ARENA_BYTES: usize>(
        &mut self,
        arena: &'static FileStringArena<ARENA_BYTES>,
        file: &str,
    ) -> &'static str {
        if file.is_empty() {
            return "";
        }
        let base = arena.bytes.get() as *const u8;
        for &(start, len) in &self.entries[..self.count] {
            // SAFETY: `start..start+len` is within `ARENA_BYTES`, was initialized
            // from a valid `&str`, and is never mutated again; `arena` is `'static`.
            let slice = unsafe { std::slice::from_raw_parts(base.add(start), len) };
            // SAFETY: `slice` was copied verbatim from a valid UTF-8 `&str`.
            let existing = unsafe { std::str::from_utf8_unchecked(slice) };
            if existing == file {
                return existing;
            }
        }
        let len = file.len();
        let Some(end) = self.used.checked_add(len) else {
            return "unknown_file";
        };
        if self.count >= MAX_FILES || end > ARENA_BYTES {
            return "unknown_file";
        }
        let start = self.used;
        // SAFETY: `start..end` is within `ARENA_BYTES`, disjoint from all
        // previously handed-out `0..start` slices, and serialized by our mutex.
        let dst = unsafe { (arena.bytes.get() as *mut u8).add(start) };
        // SAFETY: `file` is readable for `len` bytes, `dst` is writable for `len`
        // bytes inside the static arena, and the two regions do not overlap.
        unsafe {
            ptr::copy_nonoverlapping(file.as_ptr(), dst, len);
        }
        self.entries[self.count] = (start, len);
        self.count += 1;
        self.used = end;
        // SAFETY: `dst..dst+len` now holds an exact copy of valid UTF-8 `file`
        // inside a `'static` arena and will never be mutated again.
        let slice = unsafe { std::slice::from_raw_parts(dst as *const u8, len) };
        // SAFETY: `slice` was copied verbatim from valid UTF-8 `file`.
        unsafe { std::str::from_utf8_unchecked(slice) }
    }
}

static FILE_STRING_ARENA: FileStringArena<FILE_ARENA_BYTES> = FileStringArena::new();
static FILE_INTERN_TABLE: Mutex<FileInternTable<MAX_INTERNED_FILES>> =
    Mutex::new(FileInternTable::new());

/// Interns a file path string into a process-lifetime static string without
/// allocating on the heap.
///
/// `Location::file()` borrows from the hook's argument, so the string is copied
/// once per distinct panic site into a fixed-capacity static byte arena. When
/// either the entry table or byte arena is full, this degrades gracefully to
/// `"unknown_file"` without allocating or panicking.
pub fn intern_file_string(file: &str) -> &'static str {
    if file.is_empty() {
        return "";
    }
    let mut table = FILE_INTERN_TABLE.lock().unwrap_or_else(|e| e.into_inner());
    table.intern(&FILE_STRING_ARENA, file)
}
/// Inline UTF-8 byte budget for a panic file path stored in the thread-local slot.
const MAX_PANIC_FILE_BYTES: usize = 256;

/// Copies up to `dst.len()` bytes of `src`, truncating on a UTF-8 character
/// boundary so the stored prefix is always valid UTF-8.
fn copy_utf8_prefix(src: &str, dst: &mut [u8]) -> usize {
    let end = src.floor_char_boundary(dst.len());
    dst[..end].copy_from_slice(&src.as_bytes()[..end]);
    end
}

/// Per-thread panic location slot and guard-nesting depth.
///
/// Strictly `const`-initialized with no `Drop` implementation so TLS teardown
/// cannot allocate, run arbitrary code, or fail during thread exit.
struct ThreadPanicState {
    file_buf: [u8; MAX_PANIC_FILE_BYTES],
    file_len: usize,
    line: u32,
    has_location: bool,
    guard_depth: u32,
}

impl ThreadPanicState {
    const fn new() -> Self {
        Self {
            file_buf: [0u8; MAX_PANIC_FILE_BYTES],
            file_len: 0,
            line: 0,
            has_location: false,
            guard_depth: 0,
        }
    }
}

const _: () = assert!(!std::mem::needs_drop::<ThreadPanicState>());

// R7 policy exception (reviewed in DECISIONS.md):
// Go goroutines migrate across OS threads between FFI calls, so persistent
// cross-call state in `thread_local!` is forbidden. `THREAD_PANIC_STATE` is
// strictly intra-call: `clear_panic_location()` runs on every guarded entry,
// `PanicGuardScope` always returns `guard_depth` to 0 on exit, and
// `ThreadPanicState` is `const`-initialized with no `Drop` implementation.
// Because a Rust panic unwinds synchronously on the exact OS thread that raised
// it, a Go goroutine can never migrate between the panic hook and its enclosing
// `catch_unwind`.
thread_local! {
    static THREAD_PANIC_STATE: UnsafeCell<ThreadPanicState> =
        const { UnsafeCell::new(ThreadPanicState::new()) };
}

#[inline]
fn with_thread_panic_state<R>(
    f: impl FnOnce(&UnsafeCell<ThreadPanicState>) -> R,
) -> Result<R, std::thread::AccessError> {
    THREAD_PANIC_STATE.try_with(f)
}

/// Count of live recorded panic locations across all threads.
///
/// Updated only when a guarded panic records a new location or when
/// `take_panic_location` / `clear_panic_location` consumes a pending one, so
/// non-panicking FFI and worker fast paths perform zero global atomic operations.
static ACTIVE_PANIC_LOCATIONS: AtomicUsize = AtomicUsize::new(0);

/// RAII scope marking the current OS thread as inside a Gusset panic firewall.
///
/// `install_panic_hook` records panic locations into `THREAD_PANIC_STATE` only
/// while `guard_depth > 0`, ensuring non-Gusset panics in the host process incur
/// zero recording overhead and never leave entries behind.
pub(crate) struct PanicGuardScope {
    // Prevent moving across OS threads, which would unbalance `guard_depth`.
    _not_send: PhantomData<*mut ()>,
}

impl PanicGuardScope {
    pub(crate) fn enter() -> Self {
        let _ = with_thread_panic_state(|cell| {
            // SAFETY: `cell` is thread-local and this closure performs only a
            // non-panicking scalar update without re-entering `THREAD_PANIC_STATE`.
            let state = unsafe { &mut *cell.get() };
            state.guard_depth = state.guard_depth.saturating_add(1);
        });
        Self {
            _not_send: PhantomData,
        }
    }
}

impl Drop for PanicGuardScope {
    fn drop(&mut self) {
        let _ = with_thread_panic_state(|cell| {
            // SAFETY: `cell` is thread-local and this closure performs only a
            // non-panicking scalar update without re-entering `THREAD_PANIC_STATE`.
            let state = unsafe { &mut *cell.get() };
            state.guard_depth = state.guard_depth.saturating_sub(1);
        });
    }
}

/// Records a panic location for the current thread when inside a `PanicGuardScope`,
/// without locking or allocating.
fn record_panic_location(file: &str, line: u32) {
    let _ = with_thread_panic_state(|cell| {
        // SAFETY: `cell` is thread-local and this closure performs only
        // non-panicking leaf operations without re-entering `THREAD_PANIC_STATE`.
        let state = unsafe { &mut *cell.get() };
        if state.guard_depth == 0 {
            return;
        }
        let was_present = state.has_location;
        state.file_len = copy_utf8_prefix(file, &mut state.file_buf);
        state.line = line;
        state.has_location = true;
        if !was_present {
            ACTIVE_PANIC_LOCATIONS.fetch_add(1, Ordering::Relaxed);
        }
    });
}

/// Takes and clears the raw recorded panic location for the current thread
/// without allocating.
fn take_panic_location_raw() -> Option<([u8; MAX_PANIC_FILE_BYTES], usize, u32)> {
    with_thread_panic_state(|cell| {
        // SAFETY: `cell` is thread-local and this closure performs only
        // non-panicking copies/writes without re-entering `THREAD_PANIC_STATE`.
        let state = unsafe { &mut *cell.get() };
        if !state.has_location {
            return None;
        }
        state.has_location = false;
        let file_buf = state.file_buf;
        let file_len = state.file_len;
        let line = state.line;
        state.file_len = 0;
        state.line = 0;
        ACTIVE_PANIC_LOCATIONS.fetch_sub(1, Ordering::Relaxed);
        Some((file_buf, file_len, line))
    })
    .ok()
    .flatten()
}

/// Clears any recorded panic location for the current thread without interning
/// or allocating.
///
/// On the steady-state fast path (`has_location == false`), this performs no
/// global atomic operations and no slot scans.
pub(crate) fn clear_panic_location() {
    let _ = with_thread_panic_state(|cell| {
        // SAFETY: `cell` is thread-local and this closure performs only
        // non-panicking leaf operations without re-entering `THREAD_PANIC_STATE`.
        let state = unsafe { &mut *cell.get() };
        if state.has_location {
            state.has_location = false;
            state.file_len = 0;
            state.line = 0;
            ACTIVE_PANIC_LOCATIONS.fetch_sub(1, Ordering::Relaxed);
        }
    });
}

/// Puts back a location taken with [`take_panic_location`], replacing any that
/// is recorded now, for a panic about to be re-raised with `resume_unwind`
/// (which runs no hook) or still in flight.
pub(crate) fn restore_panic_location(location: PanicLocation) {
    PANIC_LOCATIONS.record(thread::current().id(), location.file, location.line);
}

fn intern_file_string_guarded(file: &str) -> &'static str {
    match catch_unwind(AssertUnwindSafe(|| intern_file_string(file))) {
        Ok(interned) => interned,
        Err(payload) => {
            drop_panic_payload(payload);
            clear_panic_location();
            "unknown_file"
        }
    }
}

/// Takes the last recorded panic location on the current thread.
pub fn take_panic_location() -> Option<PanicLocation> {
    let (file_buf, file_len, line) = take_panic_location_raw()?;
    let file = match std::str::from_utf8(&file_buf[..file_len]) {
        Ok(s) => intern_file_string_guarded(s),
        Err(_) => "unknown_file",
    };
    Some(PanicLocation { file, line })
}

/// Installs the Gusset global panic hook once (R2).
///
/// Records source location into the current thread's lock-free, allocation-free
/// thread-local slot when inside a `PanicGuardScope`, and skips chained hooks
/// on `"gusset-w"` workers.
pub fn install_panic_hook() {
    // A `Once`, not a flag swapped before the hook exists: with the flag, a
    // second caller (another handle opening, gusset_init) returned while the
    // first was still between swap and set_hook, and a panic in that window
    // was caught with no location. `call_once_force` blocks concurrent callers
    // until the hook is in, and retries after a failed attempt rather than
    // poisoning every later call.
    static INSTALL: Once = Once::new();
    INSTALL.call_once_force(|_| {
        // Record the location, then call the hook we replaced on every thread
        // but a worker. libtest prints assertion failures through its hook.
        //
        // The hook itself is lock-free and allocation-free (it writes only to
        // `THREAD_PANIC_STATE`). Pre-warm `FILE_INTERN_TABLE` once here so macOS's
        // std Mutex does not allocate its pthread mutex on first `take_panic_location`.
        drop(FILE_INTERN_TABLE.lock().unwrap_or_else(|e| e.into_inner()));
        let previous = take_hook();
        set_hook(Box::new(move |info| {
            if let Some(l) = info.location() {
                record_panic_location(l.file(), l.line());
            }
            if !thread::current()
                .name()
                .is_some_and(|n| n.starts_with("gusset-w"))
            {
                previous(info);
            }
        }));
    });
}

/// Number of panic locations currently remembered. Test and diagnostic use.
pub fn panic_location_count() -> usize {
    ACTIVE_PANIC_LOCATIONS.load(Ordering::Relaxed)
}

const MAX_PANIC_PAYLOAD_BYTES: usize = 32 * 1024;

fn truncate_payload(mut s: String) -> String {
    if s.len() > MAX_PANIC_PAYLOAD_BYTES {
        let cutoff = s.floor_char_boundary(MAX_PANIC_PAYLOAD_BYTES);
        s.truncate(cutoff);
        s.push_str("... [truncated]");
    }
    s
}

/// Drops a caught panic payload without letting its destructor unwind.
///
/// The payload is engine-chosen: `panic_any(T)` where `T::drop` panics is a
/// legal Rust program. Dropping it after `catch_unwind` has returned is outside
/// every firewall, so the second panic unwound the worker thread and its ticket
/// never completed. A payload thrown by that destructor is leaked, not dropped:
/// it may be another bomb, and recursing into it has no bound.
pub fn drop_panic_payload(payload: Box<dyn std::any::Any + Send>) {
    if let Err(second) = catch_unwind(AssertUnwindSafe(move || drop(payload))) {
        // The ordinary `panic!` payloads cannot panic when dropped. Forgetting
        // them leaked a box on every panicking destructor (Miri flags it).
        if second.is::<&'static str>() || second.is::<String>() {
            let _ = catch_unwind(AssertUnwindSafe(move || drop(second)));
        } else {
            std::mem::forget(second);
        }
        // The destructor's panic recorded its own location for this thread.
        // Callers take the engine's location before disposing of the payload,
        // so this one is stale and must not be reported for the next panic.
        clear_panic_location();
    }
}

/// Extracts a string representation from an arbitrary panic payload without unwrapping (R3).
///
/// Consumes the payload and disposes of it through [`drop_panic_payload`]. Take
/// the panic location first: disposal discards any location its own panic records.
pub fn extract_panic_payload(payload: Box<dyn std::any::Any + Send>) -> String {
    let msg = match catch_unwind(AssertUnwindSafe(|| describe_panic_payload(&*payload))) {
        Ok(s) => s,
        Err(desc_err) => {
            drop_panic_payload(desc_err);
            clear_panic_location();
            match catch_unwind(AssertUnwindSafe(|| {
                "Unknown Rust panic payload (description panicked)".to_string()
            })) {
                Ok(s) => s,
                Err(alloc_err) => {
                    drop_panic_payload(alloc_err);
                    clear_panic_location();
                    String::new()
                }
            }
        }
    };
    drop_panic_payload(payload);
    msg
}

/// Executes an FFI initialization or reset closure behind Gusset's panic firewall (I2, R2).
///
/// Use this inside adopter `extern "C"` entry points that return an `i32` status code
/// (such as engine registration or reset functions). Any panic raised by `f` is caught
/// before it can unwind across the `extern "C"` boundary and abort the host process.
///
/// On panic, the payload is extracted and disposed of safely via [`extract_panic_payload`]
/// (preventing a second abort if the payload's `Drop` implementation itself panics),
/// recorded to the Gusset diagnostic log ring, and [`FFI_PANIC`] is returned.
///
/// On normal completion, the closure's `i32` return value is forwarded unchanged.
pub fn guard_ffi_init<F: FnOnce() -> i32>(f: F) -> i32 {
    clear_panic_location();
    let res = {
        let _guard = PanicGuardScope::enter();
        catch_unwind(AssertUnwindSafe(f))
    };
    match res {
        Ok(code) => code,
        Err(payload) => {
            clear_panic_location();
            let msg = extract_panic_payload(payload);
            super::log_event(&format!("gusset: ffi init panicked: {}", msg));
            FFI_PANIC
        }
    }
}

/// Executes a void FFI entry point closure behind Gusset's panic firewall (I2, R2).
///
/// Use this inside adopter `extern "C"` entry points that do not return a status code.
/// Any panic raised by `f` is caught before it can unwind across the `extern "C"`
/// boundary and abort the host process.
///
/// On panic, the payload is extracted and disposed of safely via [`extract_panic_payload`]
/// (preventing a second abort if the payload's `Drop` implementation itself panics)
/// and recorded to the Gusset diagnostic log ring.
pub fn guard_ffi_void<F: FnOnce()>(f: F) {
    clear_panic_location();
    let res = {
        let _guard = PanicGuardScope::enter();
        catch_unwind(AssertUnwindSafe(f))
    };
    if let Err(payload) = res {
        clear_panic_location();
        let msg = extract_panic_payload(payload);
        super::log_event(&format!("gusset: ffi void entry point panicked: {}", msg));
    }
}

fn describe_panic_payload(payload: &(dyn std::any::Any + Send)) -> String {
    if let Some(s) = payload.downcast_ref::<&str>() {
        truncate_payload((*s).to_string())
    } else if let Some(s) = payload.downcast_ref::<String>() {
        truncate_payload(s.clone())
    } else if let Some(s) = payload.downcast_ref::<Box<str>>() {
        truncate_payload(s.to_string())
    } else if let Some(s) = payload.downcast_ref::<std::borrow::Cow<'static, str>>() {
        truncate_payload(s.to_string())
    } else if let Some(e) = payload.downcast_ref::<Box<dyn std::error::Error + Send + Sync>>() {
        truncate_payload(e.to_string())
    } else if let Some(e) = payload.downcast_ref::<Box<dyn std::error::Error + Send>>() {
        truncate_payload(e.to_string())
    } else if let Some(i) = payload.downcast_ref::<i32>() {
        format!("panic payload (i32): {}", i)
    } else if let Some(u) = payload.downcast_ref::<u32>() {
        format!("panic payload (u32): {}", u)
    } else if let Some(i) = payload.downcast_ref::<i64>() {
        format!("panic payload (i64): {}", i)
    } else if let Some(u) = payload.downcast_ref::<u64>() {
        format!("panic payload (u64): {}", u)
    } else if let Some(u) = payload.downcast_ref::<usize>() {
        format!("panic payload (usize): {}", u)
    } else if let Some(i) = payload.downcast_ref::<isize>() {
        format!("panic payload (isize): {}", i)
    } else if let Some(b) = payload.downcast_ref::<bool>() {
        format!("panic payload (bool): {}", b)
    } else {
        "Unknown Rust panic payload".to_string()
    }
}

/// Structured error passed through ffi_guard_code to populate FfiStatus (R1, R2, R3).
#[derive(Debug, Clone)]
pub struct FfiError {
    /// Return status code (FFI_ERR, FFI_PANIC, FFI_POISONED, FFI_BAD_ARG).
    pub code: i32,
    /// Runtime error kind discriminator (FFI_KIND_*).
    pub kind: u32,
    /// Caller-defined domain error code (`0` for untyped errors).
    pub domain_code: u32,
    /// Detailed error message.
    pub msg: String,
    /// Source file path where error occurred.
    pub file: Option<&'static str>,
    /// Source line number where error occurred.
    pub line: u32,
}

/// An `FFI_ERR` with no source location.
///
/// Only a caught panic has a location worth reporting. This used to stamp a
/// file named `gusset.rs`, which does not exist, with this function's own line,
/// and Go printed it to users as "(at gusset.rs:204)".
impl From<String> for FfiError {
    fn from(msg: String) -> Self {
        Self {
            code: FFI_ERR,
            kind: FFI_KIND_ENGINE,
            domain_code: 0,
            msg,
            file: None,
            line: 0,
        }
    }
}

/// A domain error from an engine carries its `domain_code` across `FfiStatus`.
impl From<JobError> for FfiError {
    fn from(err: JobError) -> Self {
        Self {
            code: FFI_ERR,
            kind: FFI_KIND_ENGINE,
            domain_code: err.domain_code,
            msg: err.message,
            file: None,
            line: 0,
        }
    }
}

/// A pool refusal keeps its class: the caller's argument is `FFI_BAD_ARG`, the
/// rest `FFI_ERR` (`DECISIONS.md` 2026-10-24). Shutdown refusals carry
/// `FFI_KIND_SHUTDOWN` so Go matches `ErrShutdown` without parsing `msg`.
impl From<PoolError> for FfiError {
    fn from(err: PoolError) -> Self {
        match err {
            PoolError::BadArg(msg) => Self {
                code: FFI_BAD_ARG,
                kind: FFI_KIND_ENGINE,
                domain_code: 0,
                msg,
                file: None,
                line: 0,
            },
            PoolError::ShuttingDown(msg) => Self {
                code: FFI_ERR,
                kind: FFI_KIND_SHUTDOWN,
                domain_code: 0,
                msg,
                file: None,
                line: 0,
            },
            PoolError::Failed(msg) => Self::from(msg),
        }
    }
}

impl From<&str> for FfiError {
    fn from(msg: &str) -> Self {
        Self::from(msg.to_string())
    }
}

/// Runs `build` inside `catch_unwind` to construct an error `FfiStatus`.
///
/// If message truncation or heap allocation panics, disposes of the caught
/// payload, clears any stale panic location from the secondary unwind, and
/// returns a null-message `FfiStatus` preserving `code`, `kind`, `file`, `file_len`,
/// and `line` (preserving R4 heap-ownership rules for `FfiStatus::free_msg`).
pub(crate) fn build_guarded_status<F>(
    code: i32,
    kind: u32,
    file: *const u8,
    file_len: usize,
    line: u32,
    build: F,
) -> FfiStatus
where
    F: FnOnce() -> FfiStatus,
{
    let res = {
        let _guard = PanicGuardScope::enter();
        catch_unwind(AssertUnwindSafe(build))
    };
    match res {
        Ok(st) => st,
        Err(payload) => {
            drop_panic_payload(payload);
            clear_panic_location();
            FfiStatus::null_msg(code, kind, file, file_len, line)
        }
    }
}

/// Constructs an error `FfiStatus` inside `catch_unwind`, falling back to a
/// null-message status that preserves `code`, `file`, `file_len`, and `line`.
pub(crate) fn guarded_new_err(
    code: i32,
    msg: &[u8],
    file: *const u8,
    file_len: usize,
    line: u32,
) -> FfiStatus {
    build_guarded_status(code, FFI_KIND_ENGINE, file, file_len, line, || {
        FfiStatus::new_err(code, msg, file, file_len, line)
    })
}

/// Executes a closure behind the panic firewall, populates `status` (R1, R2, R3)
/// and returns the failure code, whatever `status` is.
///
/// The status is optional in every export. Reading the code back out of it
/// left a caller that passes NULL with no code at all, and every export then
/// reported `FFI_BAD_ARG` for an engine error or a caught panic alike — a C
/// host never learned its handle was poisoned (I2).
///
/// # Safety
///
/// The caller must ensure that `status` is either null or points to valid, writable
/// memory for an `FfiStatus` struct.
pub unsafe fn ffi_guard_code<F, R>(status: *mut FfiStatus, f: F) -> Result<R, i32>
where
    F: FnOnce() -> Result<R, FfiError>,
{
    if !status.is_null() {
        // SAFETY: `status` is checked non-null and the caller guarantees it
        // points to valid, writable memory for an `FfiStatus`.
        unsafe {
            ptr::write(status, FfiStatus::ok());
        }
    }

    // Go reuses OS threads across cgo calls; drop any location an earlier,
    // already-handled panic on this thread left behind (see execute_unit).
    clear_panic_location();
    let unwind_result = {
        let _guard = PanicGuardScope::enter();
        catch_unwind(AssertUnwindSafe(f))
    };

    match unwind_result {
        Ok(Ok(val)) => {
            if !status.is_null() {
                // SAFETY: `status` is non-null, initialized to `FfiStatus::ok()`
                // above, and uniquely writable for this call per the caller contract.
                unsafe {
                    (*status).code = FFI_OK;
                }
            }
            Ok(val)
        }
        Ok(Err(ffi_err)) => {
            let code = ffi_err.code;
            let kind = ffi_err.kind;
            let domain_code = ffi_err.domain_code;
            if !status.is_null() {
                // No location is a null file, not a placeholder name: the
                // field is read as a path in this crate.
                let (file_ptr, file_len) = match ffi_err.file {
                    Some(f) => (f.as_ptr(), f.len()),
                    None => (ptr::null(), 0),
                };
                let line = ffi_err.line;
                let msg = ffi_err.msg;
                // Capped like a panic payload. An engine's Err(String) is as
                // unbounded as its input, and Go reads at most 64 KiB of a
                // status message, cutting wherever that lands.
                let mut st =
                    build_guarded_status(code, kind, file_ptr, file_len, line, move || {
                        let truncated = truncate_payload(msg);
                        FfiStatus::new_err_with_kind(
                            code,
                            kind,
                            truncated.as_bytes(),
                            file_ptr,
                            file_len,
                            line,
                        )
                    });
                // Set after the build so it survives the null-message fallback.
                st.domain_code = domain_code;
                // SAFETY: `status` is non-null and valid for writing an
                // `FfiStatus`; the previous value written above (`FfiStatus::ok()`)
                // owns no heap message.
                unsafe {
                    ptr::write(status, st);
                }
            }
            Err(code)
        }
        Err(panic_payload) => {
            // Location first: disposing of the payload can panic again and record
            // the destructor's location over the one that caused this failure.
            let loc = take_panic_location();
            let msg = match catch_unwind(AssertUnwindSafe(|| extract_panic_payload(panic_payload)))
            {
                Ok(m) => Some(m),
                Err(p) => {
                    drop_panic_payload(p);
                    clear_panic_location();
                    None
                }
            };
            if !status.is_null() {
                let (file_ptr, file_len, line) = if let Some(l) = loc {
                    (l.file.as_ptr(), l.file.len(), l.line)
                } else {
                    (ptr::null(), 0, 0)
                };
                let st = match msg {
                    Some(m) => guarded_new_err(FFI_PANIC, m.as_bytes(), file_ptr, file_len, line),
                    None => {
                        FfiStatus::null_msg(FFI_PANIC, FFI_KIND_ENGINE, file_ptr, file_len, line)
                    }
                };
                // SAFETY: `status` is non-null and valid for writing an
                // `FfiStatus`; the previous `FfiStatus::ok()` owns no heap message.
                unsafe {
                    ptr::write(status, st);
                }
            }
            Err(FFI_PANIC)
        }
    }
}

/// Pointer-level tests of the firewall and of status message ownership. Pure
/// and thread-free, so the nightly Miri job runs them.
#[cfg(test)]
mod tests {
    use super::*;
    use crate::ffi::gusset_status_free;
    use crate::ffi::status::FFI_BAD_ARG;

    fn msg_of(st: &FfiStatus) -> String {
        if st.msg.is_null() {
            return String::new();
        }
        // SAFETY: `st.msg` is checked non-null and points to `st.msg_len` live
        // bytes allocated by `FfiStatus::new_err` and not yet freed.
        let bytes = unsafe { std::slice::from_raw_parts(st.msg, st.msg_len) };
        String::from_utf8_lossy(bytes).into_owned()
    }

    #[test]
    fn the_code_survives_a_null_status() {
        // SAFETY: `ffi_guard_code` explicitly accepts a null `status` pointer.
        let r: Result<(), i32> = unsafe {
            ffi_guard_code(ptr::null_mut(), || {
                Err(FfiError {
                    code: FFI_BAD_ARG,
                    kind: FFI_KIND_ENGINE,
                    domain_code: 0,
                    msg: "x".to_string(),
                    file: None,
                    line: 0,
                })
            })
        };
        assert_eq!(r, Err(FFI_BAD_ARG));
        // SAFETY: `ffi_guard_code` explicitly accepts a null `status` pointer.
        let r: Result<(), i32> =
            unsafe { ffi_guard_code(ptr::null_mut(), || -> Result<(), FfiError> { panic!("p") }) };
        assert_eq!(r, Err(FFI_PANIC));
        // SAFETY: `ffi_guard_code` explicitly accepts a null `status` pointer.
        let r = unsafe { ffi_guard_code(ptr::null_mut(), || Ok(7u8)) };
        assert_eq!(r, Ok(7));
    }

    #[test]
    fn a_status_message_is_freed_once_and_a_second_free_is_a_no_op() {
        let mut st = FfiStatus::ok();
        // SAFETY: `&mut st` is a valid, writable stack `FfiStatus`.
        let r: Result<(), i32> =
            unsafe { ffi_guard_code(&mut st, || Err(FfiError::from("engine said no"))) };
        assert_eq!(r, Err(FFI_ERR));
        assert_eq!(st.code, FFI_ERR);
        assert_eq!(msg_of(&st), "engine said no");
        // SAFETY: `st` was initialized by `ffi_guard_code` above.
        unsafe { gusset_status_free(&mut st) };
        assert!(st.msg.is_null());
        assert_eq!(st.msg_len, 0);
        // Miri reports a double free here if the first call left the pointer.
        // SAFETY: `st` was cleared to null/0 by the first `gusset_status_free`.
        unsafe { gusset_status_free(&mut st) };
        // SAFETY: `gusset_status_free` explicitly accepts a null pointer.
        unsafe { gusset_status_free(ptr::null_mut()) };
    }

    #[test]
    fn non_string_and_self_destructing_payloads_are_contained() {
        let mut st = FfiStatus::ok();
        // SAFETY: `&mut st` is a valid, writable stack `FfiStatus`.
        let _: Result<(), i32> = unsafe {
            ffi_guard_code(&mut st, || -> Result<(), FfiError> {
                std::panic::panic_any(7u8)
            })
        };
        assert_eq!(st.code, FFI_PANIC);
        assert_eq!(msg_of(&st), "Unknown Rust panic payload");
        // SAFETY: `st` was initialized by `ffi_guard_code` above.
        unsafe { gusset_status_free(&mut st) };

        struct Bomb;
        impl Drop for Bomb {
            fn drop(&mut self) {
                panic!("payload destructor");
            }
        }
        // SAFETY: `&mut st` is a valid, writable stack `FfiStatus`.
        let _: Result<(), i32> = unsafe {
            ffi_guard_code(&mut st, || -> Result<(), FfiError> {
                std::panic::panic_any(Bomb)
            })
        };
        assert_eq!(st.code, FFI_PANIC);
        // SAFETY: `st` was initialized by `ffi_guard_code` above.
        unsafe { gusset_status_free(&mut st) };
    }

    #[test]
    fn an_error_message_is_capped_on_a_char_boundary() {
        let mut st = FfiStatus::ok();
        // SAFETY: `&mut st` is a valid, writable stack `FfiStatus`.
        let _: Result<(), i32> = unsafe {
            ffi_guard_code(&mut st, || -> Result<(), FfiError> {
                Err(FfiError::from("€".repeat(20_000)))
            })
        };
        // SAFETY: `ffi_guard_code` populated `st.msg` with `st.msg_len` live bytes.
        let bytes = unsafe { std::slice::from_raw_parts(st.msg, st.msg_len) };
        assert!(bytes.len() <= MAX_PANIC_PAYLOAD_BYTES + "... [truncated]".len());
        assert!(std::str::from_utf8(bytes).is_ok());
        // SAFETY: `st` was initialized by `ffi_guard_code` above.
        unsafe { gusset_status_free(&mut st) };
    }

    /// A status names a source location only when it has a real one. Engine
    /// errors, bad arguments and poison used to carry `gusset.rs`, `ffi.rs` and
    /// `handle.rs` — none of which exist — and Go printed "(at gusset.rs:204)".
    #[test]
    fn only_a_caught_panic_carries_a_source_location() {
        fn assert_no_location(st: &FfiStatus, what: &str) {
            assert!(st.file.is_null(), "{what}: file must be null");
            assert_eq!(st.file_len, 0, "{what}: file_len");
            assert_eq!(st.line, 0, "{what}: line");
        }

        let mut st = FfiStatus::ok();
        // SAFETY: `&mut st` is a valid, writable stack `FfiStatus`.
        let _: Result<(), i32> =
            unsafe { ffi_guard_code(&mut st, || Err(FfiError::from("engine said no"))) };
        assert_eq!(st.code, FFI_ERR);
        assert_no_location(&st, "engine error");
        // SAFETY: `st` was initialized by `ffi_guard_code` above.
        unsafe { gusset_status_free(&mut st) };

        let mut st = FfiStatus::bad_arg("handle is null");
        assert_no_location(&st, "bad_arg");
        // SAFETY: `st` was constructed by `FfiStatus::bad_arg`.
        unsafe { gusset_status_free(&mut st) };

        let mut st = FfiStatus::poisoned("handle is poisoned");
        assert_no_location(&st, "poisoned");
        // SAFETY: `st` was constructed by `FfiStatus::poisoned`.
        unsafe { gusset_status_free(&mut st) };

        // The panic path still reports where it happened: this file.
        install_panic_hook();
        let mut st = FfiStatus::ok();
        // SAFETY: `&mut st` is a valid, writable stack `FfiStatus`.
        let _: Result<(), i32> =
            unsafe { ffi_guard_code(&mut st, || -> Result<(), FfiError> { panic!("located") }) };
        assert_eq!(st.code, FFI_PANIC);
        assert!(!st.file.is_null(), "a caught panic must keep its location");
        // SAFETY: `st.file` was asserted non-null and points to a `'static`
        // interned UTF-8 string of length `st.file_len`.
        let file = unsafe { std::slice::from_raw_parts(st.file, st.file_len) };
        let file = String::from_utf8_lossy(file);
        assert!(file.ends_with("ffi/guard.rs"), "panic location: {file}");
        assert!(st.line > 0);
        // SAFETY: `st` was initialized by `ffi_guard_code` above.
        unsafe { gusset_status_free(&mut st) };
    }

    #[test]
    fn panic_payload_broadened_types_and_nested_bombs() {
        let mut st = FfiStatus::ok();

        // 1. Box<str>
        // SAFETY: `&mut st` is a valid, writable stack `FfiStatus`.
        let _: Result<(), i32> = unsafe {
            ffi_guard_code(&mut st, || -> Result<(), FfiError> {
                std::panic::panic_any(Box::<str>::from("boxed str payload"))
            })
        };
        assert_eq!(st.code, FFI_PANIC);
        assert_eq!(msg_of(&st), "boxed str payload");
        // SAFETY: `st` was initialized by `ffi_guard_code` above.
        unsafe { gusset_status_free(&mut st) };

        // 2. i32
        // SAFETY: `&mut st` is a valid, writable stack `FfiStatus`.
        let _: Result<(), i32> = unsafe {
            ffi_guard_code(&mut st, || -> Result<(), FfiError> {
                std::panic::panic_any(42i32)
            })
        };
        assert_eq!(st.code, FFI_PANIC);
        assert_eq!(msg_of(&st), "panic payload (i32): 42");
        // SAFETY: `st` was initialized by `ffi_guard_code` above.
        unsafe { gusset_status_free(&mut st) };

        // 3. Double-panic destructor bomb with non-string secondary payload
        struct RecursiveBomb;
        impl Drop for RecursiveBomb {
            fn drop(&mut self) {
                struct InnerBomb;
                impl Drop for InnerBomb {
                    fn drop(&mut self) {
                        panic!("inner bomb panic");
                    }
                }
                std::panic::panic_any(InnerBomb);
            }
        }
        // SAFETY: `&mut st` is a valid, writable stack `FfiStatus`.
        let _: Result<(), i32> = unsafe {
            ffi_guard_code(&mut st, || -> Result<(), FfiError> {
                std::panic::panic_any(RecursiveBomb)
            })
        };
        assert_eq!(st.code, FFI_PANIC);
        // SAFETY: `st` was initialized by `ffi_guard_code` above.
        unsafe { gusset_status_free(&mut st) };
    }

    /// Integer overflow must panic even under `--release` (`overflow-checks = true`
    /// in `[profile.release]`) and stay contained by the R2 panic firewall.
    #[test]
    fn integer_overflow_panics_and_is_contained_by_firewall() {
        let mut st = FfiStatus::ok();
        // SAFETY: `&mut st` is a valid, writable stack `FfiStatus`.
        let res = unsafe {
            ffi_guard_code(&mut st, || -> Result<u64, FfiError> {
                let x = std::hint::black_box(u64::MAX);
                let y = std::hint::black_box(1u64);
                Ok(x + y)
            })
        };
        assert_eq!(
            res,
            Err(FFI_PANIC),
            "integer overflow must panic and be caught by ffi_guard_code (not wrap silently)"
        );
        assert_eq!(st.code, FFI_PANIC);
        let msg = msg_of(&st);
        assert!(
            msg.contains("overflow"),
            "expected overflow panic message, got: {msg}"
        );
        // SAFETY: `st` was initialized by `ffi_guard_code` above.
        unsafe { gusset_status_free(&mut st) };
    }

    fn drain_all_logs() -> String {
        let mut drained = Vec::new();
        loop {
            let mut buf = vec![0u8; 65536];
            let mut written = 0usize;
            // SAFETY: `buf` is writable for `buf.len()` bytes and `written` is a valid out pointer.
            unsafe { crate::ffi::gusset_drain_logs(buf.as_mut_ptr(), buf.len(), &mut written) };
            if written == 0 {
                break;
            }
            drained.extend_from_slice(&buf[..written]);
        }
        String::from_utf8_lossy(&drained).into_owned()
    }

    #[test]
    fn guard_ffi_init_forwards_return_code_and_contains_panics() {
        assert_eq!(guard_ffi_init(|| FFI_OK), FFI_OK);
        assert_eq!(guard_ffi_init(|| -1), -1);
        assert_eq!(guard_ffi_init(|| 42), 42);

        let _drain = crate::ffi::LOG_RING_DRAIN_LOCK
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner);
        let _ = drain_all_logs();

        let rc = guard_ffi_init(|| -> i32 {
            panic!("ordinary init panic");
        });
        assert_eq!(rc, FFI_PANIC);

        let logs = drain_all_logs();
        assert!(
            logs.lines()
                .any(|l| l.contains("gusset: ffi init panicked: ordinary init panic")),
            "expected init panic diagnostic in log ring, got: {logs:?}"
        );
    }

    #[test]
    fn guard_ffi_init_contains_drop_bomb_and_nested_bombs() {
        struct DropBomb;
        impl Drop for DropBomb {
            fn drop(&mut self) {
                panic!("drop bomb destructor panic");
            }
        }

        struct RecursiveBomb;
        impl Drop for RecursiveBomb {
            fn drop(&mut self) {
                struct InnerBomb;
                impl Drop for InnerBomb {
                    fn drop(&mut self) {
                        panic!("inner bomb destructor panic");
                    }
                }
                std::panic::panic_any(InnerBomb);
            }
        }

        let _drain = crate::ffi::LOG_RING_DRAIN_LOCK
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner);
        let _ = drain_all_logs();

        let rc = guard_ffi_init(|| -> i32 {
            std::panic::panic_any(DropBomb);
        });
        assert_eq!(rc, FFI_PANIC);

        let rc = guard_ffi_init(|| -> i32 {
            std::panic::panic_any(RecursiveBomb);
        });
        assert_eq!(rc, FFI_PANIC);

        let logs = drain_all_logs();
        assert!(
            logs.lines()
                .any(|l| l.contains("gusset: ffi init panicked: ")),
            "expected DropBomb diagnostic in log ring, got: {logs:?}"
        );
    }

    #[test]
    fn guard_ffi_void_runs_closure_and_contains_panics_and_drop_bombs() {
        let mut ran = false;
        guard_ffi_void(|| {
            ran = true;
        });
        assert!(ran);

        struct DropBomb;
        impl Drop for DropBomb {
            fn drop(&mut self) {
                panic!("void drop bomb destructor panic");
            }
        }

        struct RecursiveBomb;
        impl Drop for RecursiveBomb {
            fn drop(&mut self) {
                struct InnerBomb;
                impl Drop for InnerBomb {
                    fn drop(&mut self) {
                        panic!("void inner bomb destructor panic");
                    }
                }
                std::panic::panic_any(InnerBomb);
            }
        }

        let _drain = crate::ffi::LOG_RING_DRAIN_LOCK
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner);
        let _ = drain_all_logs();

        guard_ffi_void(|| {
            panic!("ordinary void panic");
        });
        guard_ffi_void(|| {
            std::panic::panic_any(DropBomb);
        });
        guard_ffi_void(|| {
            std::panic::panic_any(RecursiveBomb);
        });

        let logs = drain_all_logs();
        assert!(
            logs.lines()
                .any(|l| l.contains("gusset: ffi void entry point panicked: ordinary void panic")),
            "expected void panic diagnostic in log ring, got: {logs:?}"
        );
    }

    #[test]
    fn thread_panic_slot_records_truncates_overwrites_and_respects_guard_depth() {
        clear_panic_location();

        // 1. Unmarked thread (guard_depth == 0) skips recording completely.
        record_panic_location("unguarded.rs", 10);
        assert!(
            take_panic_location_raw().is_none(),
            "record_panic_location must skip when guard_depth == 0"
        );

        // 2. Inside PanicGuardScope, multi-byte UTF-8 file paths longer than
        // MAX_PANIC_FILE_BYTES truncate cleanly on a char boundary without allocating.
        {
            let _guard = PanicGuardScope::enter();
            let long_path = "€".repeat(MAX_PANIC_FILE_BYTES);
            record_panic_location(&long_path, 42);
            let Some((buf, len, line)) = take_panic_location_raw() else {
                panic!("recorded location missing inside guard scope");
            };
            assert_eq!(line, 42);
            assert!(len <= MAX_PANIC_FILE_BYTES);
            assert_eq!(len % 3, 0, "3-byte UTF-8 char must not be split");
            assert!(std::str::from_utf8(&buf[..len]).is_ok());
            assert!(take_panic_location_raw().is_none());

            // 3. Overwriting an existing recorded location updates in place
            // without double-counting ACTIVE_PANIC_LOCATIONS.
            record_panic_location("a.rs", 10);
            record_panic_location("b.rs", 20);
            let Some((buf, len, line)) = take_panic_location_raw() else {
                panic!("updated location missing");
            };
            assert_eq!(&buf[..len], b"b.rs");
            assert_eq!(line, 20);
            assert!(take_panic_location_raw().is_none());

            // 4. clear_panic_location resets pending location cleanly.
            record_panic_location("stale.rs", 99);
            clear_panic_location();
            assert!(take_panic_location_raw().is_none());
        }

        // 5. After PanicGuardScope drops, guard_depth is back to 0 and recording
        // is skipped again.
        record_panic_location("after_drop.rs", 7);
        assert!(take_panic_location_raw().is_none());
    }

    #[test]
    fn nested_panic_guard_scope_restores_depth_on_normal_exit_and_unwind() {
        let depth = || {
            with_thread_panic_state(|cell| {
                // SAFETY: `cell` is thread-local and read-only here.
                unsafe { (*cell.get()).guard_depth }
            })
            .unwrap_or(0)
        };

        assert_eq!(depth(), 0);
        {
            let _outer = PanicGuardScope::enter();
            assert_eq!(depth(), 1);
            let _ = catch_unwind(AssertUnwindSafe(|| {
                let _inner = PanicGuardScope::enter();
                assert_eq!(depth(), 2);
                panic!("nested unwind");
            }));
            assert_eq!(depth(), 1, "inner scope drop must restore depth on unwind");
            clear_panic_location();
        }
        assert_eq!(depth(), 0, "outer scope drop must return depth to 0");
    }

    #[test]
    fn unguarded_panic_does_not_record_when_hook_is_installed() {
        install_panic_hook();
        clear_panic_location();

        let _ = catch_unwind(AssertUnwindSafe(|| {
            panic!("non-gusset panic");
        }));
        assert!(
            take_panic_location().is_none(),
            "non-gusset panic with guard_depth == 0 must not record a location"
        );
    }

    #[test]
    fn guarded_status_falls_back_to_null_message_and_frees_safely() {
        install_panic_hook();
        let file = "crates/gusset/src/ffi/guard.rs";

        // 1. Injected panic inside status builder preserves code and location
        // and falls back to a null message.
        let mut st = build_guarded_status(
            FFI_ERR,
            FFI_KIND_SHUTDOWN,
            file.as_ptr(),
            file.len(),
            77,
            || {
                panic!("simulated status allocation panic");
            },
        );
        assert_eq!(st.code, FFI_ERR);
        assert_eq!(st.kind, FFI_KIND_SHUTDOWN);
        assert!(st.msg.is_null());
        assert_eq!(st.msg_len, 0);
        assert_eq!(st.file, file.as_ptr());
        assert_eq!(st.file_len, file.len());
        assert_eq!(st.line, 77);
        assert!(
            take_panic_location().is_none(),
            "secondary panic location must be cleared"
        );
        // Safe to pass to gusset_status_free multiple times (R4).
        // SAFETY: `st` was initialized above by this test.
        unsafe { gusset_status_free(&mut st) };
        // SAFETY: a second free is a no-op: the first cleared `st`.
        unsafe { gusset_status_free(&mut st) };

        // 2. Panicking Drop payload thrown by builder is also contained.
        struct DropBomb;
        impl Drop for DropBomb {
            fn drop(&mut self) {
                panic!("drop bomb in guarded status");
            }
        }
        let mut st = build_guarded_status(FFI_BAD_ARG, FFI_KIND_ENGINE, ptr::null(), 0, 0, || {
            std::panic::panic_any(DropBomb);
        });
        assert_eq!(st.code, FFI_BAD_ARG);
        assert!(st.msg.is_null());
        assert_eq!(st.msg_len, 0);
        assert!(st.file.is_null());
        assert_eq!(st.file_len, 0);
        assert_eq!(st.line, 0);
        assert!(
            take_panic_location().is_none(),
            "drop bomb panic location must be cleared"
        );
        // SAFETY: `st` was initialized above and is freed exactly once here.
        unsafe { gusset_status_free(&mut st) };
    }

    #[test]
    fn static_file_interner_deduplicates_and_handles_overflow_gracefully() {
        static SMALL_ARENA_COUNT: FileStringArena<64> = FileStringArena::new();
        let mut by_count = FileInternTable::<2>::new();
        assert_eq!(by_count.intern(&SMALL_ARENA_COUNT, ""), "");
        let a1 = by_count.intern(&SMALL_ARENA_COUNT, "src/a.rs");
        let a2 = by_count.intern(&SMALL_ARENA_COUNT, "src/a.rs");
        assert_eq!(a1, "src/a.rs");
        assert_eq!(a1.as_ptr(), a2.as_ptr());
        let b = by_count.intern(&SMALL_ARENA_COUNT, "src/b.rs");
        assert_eq!(b, "src/b.rs");
        // Entry table full: degrades gracefully to "unknown_file".
        assert_eq!(
            by_count.intern(&SMALL_ARENA_COUNT, "src/c.rs"),
            "unknown_file"
        );
        // Already-interned entries remain valid and deduplicated.
        assert_eq!(
            by_count.intern(&SMALL_ARENA_COUNT, "src/a.rs").as_ptr(),
            a1.as_ptr()
        );

        static SMALL_ARENA_BYTES: FileStringArena<10> = FileStringArena::new();
        let mut by_bytes = FileInternTable::<8>::new();
        let first = by_bytes.intern(&SMALL_ARENA_BYTES, "123456");
        assert_eq!(first, "123456");
        // Exceeds remaining 4 bytes in static arena: degrades gracefully.
        assert_eq!(by_bytes.intern(&SMALL_ARENA_BYTES, "78901"), "unknown_file");
        // Fits in remaining 4 bytes.
        assert_eq!(by_bytes.intern(&SMALL_ARENA_BYTES, "7890"), "7890");
    }

    #[test]
    fn domain_code_comes_only_from_a_job_error() {
        type Outcome = Result<(), FfiError>;
        let run = |f: fn() -> Outcome| {
            // A leftover code from an earlier call must not survive this one.
            let mut st = FfiStatus::ok();
            st.domain_code = 99;
            // SAFETY: `st` is a valid local that owns no message.
            let rc = unsafe { ffi_guard_code(&mut st, f) };
            let got = (rc.err().unwrap_or(FFI_OK), st.domain_code, msg_of(&st));
            // SAFETY: the guard initialised `st`.
            unsafe { gusset_status_free(&mut st) };
            got
        };

        let typed = run(|| Err(JobError::new(u32::MAX, "typed").into()));
        assert_eq!(typed, (FFI_ERR, u32::MAX, "typed".to_string()));
        let code_only = run(|| Err(JobError::code(7).into()));
        assert_eq!(code_only, (FFI_ERR, 7, String::new()));

        assert_eq!(run(|| Ok(())).1, 0);
        assert_eq!(run(|| Err(FfiError::from("plain"))).1, 0);
        assert_eq!(run(|| Err(PoolError::BadArg("bad".into()).into())).1, 0);
        let panicked = run(|| panic!("boom"));
        assert_eq!((panicked.0, panicked.1), (FFI_PANIC, 0));
    }
}
