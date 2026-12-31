//! Handle-scoped yield-resume continuation store and framed RustBuffer envelope.
//!
//! This module enables streaming results and UniFFI foreign callback interfaces
//! over Gusset's existing single-shot `gusset_submit` / `gusset_take` C ABI
//! without adding any new C exports (R1) or blocking Rust worker threads during
//! Go host callbacks (R5, I4).
//!
//! Every streaming step or host callback executes as a normal turn on the worker
//! pool:
//! - Rust suspends its continuation state in the handle's [`ContinuationStore`]
//!   under a handle-scoped 64-bit token and returns a framed response
//!   ([`FRAME_RESP_CHUNK`] or [`FRAME_RESP_HOST_CALL`]), immediately returning
//!   the worker thread to the pool.
//! - Go delivers the chunk or invokes the foreign callback interface and submits
//!   a [`FRAME_REQ_RESUME`] turn (or [`FRAME_REQ_CANCEL`] on context
//!   cancellation).
//! - Closing or poisoning the [`crate::Handle`] deterministically clears all
//!   live continuations for that handle.

use crate::alloc::BufferAlloc;
use crate::ffi::guard::{
    clear_panic_location, drop_panic_payload, extract_panic_payload, restore_panic_location,
    take_panic_location,
};
use crate::ffi::{LogContext, LogLevel, log_structured};
use crate::header::JobContext;
use crate::pool::{JobOutput, MAX_INLINE_INPUT};
use std::any::Any;
use std::collections::HashMap;
use std::future::Future;
use std::panic::{AssertUnwindSafe, catch_unwind, resume_unwind};
use std::pin::Pin;
use std::sync::atomic::{AtomicBool, AtomicU64, Ordering};
use std::sync::{Arc, Mutex};
use std::task::{Context, Poll, Waker};
use std::time::{Duration, Instant};

/// Default maximum number of live continuations permitted per handle.
pub const DEFAULT_MAX_CONTINUATIONS: usize = 256;

/// Default time-to-live for a suspended continuation before automatic eviction.
pub const DEFAULT_CONTINUATION_TTL: Duration = Duration::from_secs(30);

/// Request frame tag: start a framed UniFFI call (`[0xFE][fn_id: u8][args...]`).
pub const FRAME_REQ_CALL: u8 = 0xFE;

/// Request frame tag: resume a suspended continuation
/// (`[0xFD][token: u64 BE][reply_len: u32 BE][reply...]`).
pub const FRAME_REQ_RESUME: u8 = 0xFD;

/// Request frame tag: cancel and drop a suspended continuation
/// (`[0xFC][token: u64 BE]`).
pub const FRAME_REQ_CANCEL: u8 = 0xFC;

/// Response frame tag: final result (`[0x00][len: u32 BE][bytes...]`).
pub const FRAME_RESP_FINAL: u8 = 0x00;

/// Response frame tag: streaming chunk (`[0x01][token: u64 BE][len: u32 BE][bytes...]`).
pub const FRAME_RESP_CHUNK: u8 = 0x01;

/// Response frame tag: host callback invocation
/// (`[0x02][token: u64 BE][iface_id: u32 BE][method_id: u32 BE][args_len: u32 BE][args...]`).
pub const FRAME_RESP_HOST_CALL: u8 = 0x02;

/// Status prefix byte inside a `FRAME_REQ_RESUME` reply payload indicating a
/// successful Go callback return (`[0x00][serialized_return_bytes...]`).
pub const HOST_REPLY_OK: u8 = 0x00;

/// Status prefix byte inside a `FRAME_REQ_RESUME` reply payload indicating a
/// Go callback error (`[0x01][utf8_error_message...]`).
pub const HOST_REPLY_ERR: u8 = 0x01;

/// Deterministic nonzero engine opcode derived from a UniFFI component namespace.
///
/// Uses 32-bit FNV-1a and maps 0 to 1 so the result is always valid for
/// [`crate::register_engine`] (which refuses opcode 0). The Go code generator
/// (`tools/uniffi-bindgen-go`) uses the exact same algorithm so Rust and Go
/// agree without manual opcode coordination.
pub const fn component_opcode(namespace: &str) -> u32 {
    let bytes = namespace.as_bytes();
    let mut hash: u32 = 0x811c_9dc5;
    let mut i = 0;
    while i < bytes.len() {
        hash ^= bytes[i] as u32;
        hash = hash.wrapping_mul(0x0100_0193);
        i += 1;
    }
    if hash == 0 { 1 } else { hash }
}

/// Output of a single yield-resume turn.
pub enum TurnOutput {
    /// Final response bytes terminating the call.
    Final(JobOutput),
    /// A bounded streaming chunk plus the continuation to produce the next turn.
    Chunk {
        /// Chunk payload bytes to deliver to Go.
        bytes: Vec<u8>,
        /// Continuation resumed when Go pulls the next chunk.
        next: Box<dyn Continuation>,
    },
    /// A foreign callback invocation plus the continuation resumed with Go's reply.
    HostCall {
        /// Deterministic interface identifier.
        iface_id: u32,
        /// Deterministic method identifier within `iface_id`.
        method_id: u32,
        /// Serialized `RustBuffer` arguments for the Go callback method.
        args: Vec<u8>,
        /// Continuation resumed with the serialized Go callback reply.
        next: Box<dyn Continuation>,
    },
}

/// A suspended Rust computation resumed across Gusset turns.
pub trait Continuation: Send {
    /// Executes one turn of the continuation with `input` (empty for stream
    /// pulls, or the serialized reply for a [`TurnOutput::HostCall`]).
    fn resume(self: Box<Self>, ctx: &JobContext, input: &[u8]) -> Result<TurnOutput, String>;
}

/// Token counter ceiling matching `pool::ID_CEILING`.
///
/// Tokens start at 1 and stay strictly below `1 << 62` (~146,000 years at a
/// million continuations per second). Refusing at the ceiling without advancing
/// prevents u64 wraparound from overwriting a live continuation token.
const TOKEN_CEILING: u64 = 1 << 62;

/// Reserves the next continuation token, or refuses without advancing once the
/// token space is exhausted.
fn reserve_token(counter: &AtomicU64) -> Result<u64, String> {
    loop {
        let cur = counter.load(Ordering::Relaxed);
        if cur == 0 || cur >= TOKEN_CEILING {
            return Err(
                "gusset: continuation token space exhausted; refusing to wrap onto a live token"
                    .to_string(),
            );
        }
        match counter.compare_exchange_weak(cur, cur + 1, Ordering::Relaxed, Ordering::Relaxed) {
            Ok(_) => return Ok(cur),
            Err(_) => continue,
        }
    }
}

#[cfg(kani)]
mod kani_proofs {
    use super::*;

    #[kani::proof]
    #[kani::unwind(3)]
    fn verify_reserve_token_ceiling() {
        let initial: u64 = kani::any();
        let counter = AtomicU64::new(initial);
        let res = reserve_token(&counter);

        if initial == 0 || initial >= TOKEN_CEILING {
            assert!(res.is_err());
            assert_eq!(counter.load(Ordering::Relaxed), initial);
        } else {
            let Ok(token) = res else {
                panic!("valid token below ceiling must succeed");
            };
            assert_eq!(token, initial);
            assert!(token >= 1 && token < TOKEN_CEILING);
            assert_eq!(counter.load(Ordering::Relaxed), initial + 1);
        }
    }
}

/// Drops engine-owned states, each behind its own unwind firewall, and returns
/// the first destructor panic for the caller to raise or [`discard_panic`].
///
/// The caller must not hold `entries`: a destructor may re-enter the store. The
/// remaining states are dropped whatever an earlier one did, and the returned
/// panic's own location is left recorded for this thread, not a later one's.
///
/// On a thread that is already unwinding the result is always `None`: a second
/// unwind would abort the process, so every destructor panic is logged instead,
/// and the location of the panic in flight is kept.
fn drop_states(
    states: impl IntoIterator<Item = Box<dyn Continuation>>,
) -> Option<Box<dyn Any + Send>> {
    let unwinding = std::thread::panicking();
    let mut location = if unwinding {
        take_panic_location()
    } else {
        None
    };
    let mut first = None;
    for state in states {
        if let Err(payload) = catch_unwind(AssertUnwindSafe(move || drop(state))) {
            if unwinding || first.is_some() {
                discard_panic(payload);
            } else {
                location = take_panic_location();
                first = Some(payload);
            }
        }
    }
    if let Some(location) = location {
        restore_panic_location(location);
    }
    first
}

/// Drops `states` and lets the first destructor panic continue to the caller.
///
/// Inside a job that caller is the worker's firewall, which reports the panic
/// and poisons the handle (I2).
fn drop_states_and_raise(states: impl IntoIterator<Item = Box<dyn Continuation>>) {
    if let Some(payload) = drop_states(states) {
        resume_unwind(payload);
    }
}

/// Logs a destructor panic that has no caller to report to, and disposes of it.
fn discard_panic(payload: Box<dyn Any + Send>) {
    if let Err(secondary) = catch_unwind(AssertUnwindSafe(move || {
        let (file, line) = take_panic_location().map_or(("unknown_file", 0), |l| (l.file, l.line));
        let msg = extract_panic_payload(payload);
        log_structured(
            LogLevel::Error,
            &format!("gusset: continuation destructor panicked at {file}:{line}: {msg}"),
            &LogContext::default(),
        );
    })) {
        drop_panic_payload(secondary);
        clear_panic_location();
    }
}

/// Extracts expired entries from `entries` without running their destructors
/// while the mutex is held.
fn take_expired(entries: &mut HashMap<u64, Entry>, now: Instant) -> Vec<Box<dyn Continuation>> {
    entries
        .extract_if(|_, e| e.expires_at <= now)
        .map(|(_, entry)| entry.state)
        .collect()
}

struct Entry {
    state: Box<dyn Continuation>,
    expires_at: Instant,
}

/// Handle-scoped table of suspended continuations keyed by 64-bit tokens.
///
/// Enforces an explicit per-handle capacity bound and TTL eviction so abandoned
/// streams or callbacks cannot cause unbounded Rust memory growth.
pub struct ContinuationStore {
    max_live: usize,
    default_ttl: Duration,
    next_token: AtomicU64,
    closed: AtomicBool,
    entries: Mutex<HashMap<u64, Entry>>,
}

impl Drop for ContinuationStore {
    fn drop(&mut self) {
        self.close_and_discard();
    }
}

impl std::fmt::Debug for ContinuationStore {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("ContinuationStore")
            .field("max_live", &self.max_live)
            .field("default_ttl", &self.default_ttl)
            .field("live", &self.len())
            .field("closed", &self.closed.load(Ordering::Acquire))
            .finish()
    }
}

impl Default for ContinuationStore {
    fn default() -> Self {
        Self::new(DEFAULT_MAX_CONTINUATIONS, DEFAULT_CONTINUATION_TTL)
    }
}

impl ContinuationStore {
    /// Creates a new continuation store with the given per-handle cap and TTL.
    pub fn new(max_live: usize, default_ttl: Duration) -> Self {
        Self {
            max_live: max_live.max(1),
            default_ttl,
            next_token: AtomicU64::new(1),
            closed: AtomicBool::new(false),
            entries: Mutex::new(HashMap::new()),
        }
    }

    /// Returns the configured maximum number of live continuations.
    pub fn max_live(&self) -> usize {
        self.max_live
    }

    /// Returns the number of currently stored continuations (including any not yet pruned).
    pub fn len(&self) -> usize {
        let guard = self.entries.lock().unwrap_or_else(|e| e.into_inner());
        guard.len()
    }

    /// Returns true if no continuations are currently stored.
    pub fn is_empty(&self) -> bool {
        self.len() == 0
    }

    /// Inserts a continuation and returns its handle-scoped nonzero 64-bit token.
    ///
    /// Expired entries are pruned first. Refuses if the store has been closed or
    /// poisoned, if the live count has reached `max_live`, if the token space is
    /// exhausted, or if the reserved token collides with a live entry.
    ///
    /// # Panics
    ///
    /// Re-raises a panic from the destructor of a pruned or refused
    /// continuation, after the store is unlocked. If the insert itself had
    /// succeeded, its token is lost and the entry stays until its TTL or
    /// [`close_and_clear`](Self::close_and_clear).
    pub fn insert(
        &self,
        state: Box<dyn Continuation>,
        ttl: Option<Duration>,
    ) -> Result<u64, String> {
        if self.closed.load(Ordering::Acquire) {
            drop_states_and_raise([state]);
            return Err("gusset: continuation store is closed or poisoned".to_string());
        }
        let now = Instant::now();
        let ttl = ttl.unwrap_or(self.default_ttl);
        let expires_at = now.checked_add(ttl).unwrap_or(now);

        let (result, expired, rejected) = {
            let mut guard = self.entries.lock().unwrap_or_else(|e| e.into_inner());
            if self.closed.load(Ordering::Acquire) {
                (
                    Err("gusset: continuation store is closed or poisoned".to_string()),
                    Vec::new(),
                    Some(state),
                )
            } else {
                let expired = take_expired(&mut guard, now);
                if guard.len() >= self.max_live {
                    (
                        Err(format!(
                            "gusset: continuation limit ({}) reached for handle",
                            self.max_live
                        )),
                        expired,
                        Some(state),
                    )
                } else {
                    match reserve_token(&self.next_token) {
                        Err(err) => (Err(err), expired, Some(state)),
                        Ok(token) if guard.contains_key(&token) => (
                            Err(format!(
                                "gusset: continuation token collision ({token}); refusing to overwrite live entry"
                            )),
                            expired,
                            Some(state),
                        ),
                        Ok(token) => {
                            guard.insert(token, Entry { state, expires_at });
                            (Ok(token), expired, None)
                        }
                    }
                }
            }
        };

        drop_states_and_raise(expired.into_iter().chain(rejected));
        result
    }

    /// Removes and returns the continuation for `token`, or `None` if missing or expired.
    ///
    /// # Panics
    ///
    /// Re-raises a panic from an expired continuation's destructor, after the store is unlocked.
    pub fn take(&self, token: u64) -> Option<Box<dyn Continuation>> {
        if token == 0 {
            return None;
        }
        let now = Instant::now();
        let entry = {
            let mut guard = self.entries.lock().unwrap_or_else(|e| e.into_inner());
            guard.remove(&token)
        }?;
        if entry.expires_at <= now {
            drop_states_and_raise([entry.state]);
            return None;
        }
        Some(entry.state)
    }

    /// Cancels and drops the continuation for `token`, returning whether one existed.
    ///
    /// # Panics
    ///
    /// Re-raises a panic from the continuation's destructor, after the store is unlocked.
    pub fn cancel(&self, token: u64) -> bool {
        if token == 0 {
            return false;
        }
        let removed = {
            let mut guard = self.entries.lock().unwrap_or_else(|e| e.into_inner());
            guard.remove(&token)
        };
        if let Some(entry) = removed {
            drop_states_and_raise([entry.state]);
            true
        } else {
            false
        }
    }

    /// Prunes all expired continuations and returns the number dropped.
    ///
    /// # Panics
    ///
    /// Re-raises the first panic from a dropped continuation's destructor, after the store is unlocked
    /// and the others are dropped.
    pub fn prune_expired(&self) -> usize {
        let now = Instant::now();
        let expired = {
            let mut guard = self.entries.lock().unwrap_or_else(|e| e.into_inner());
            take_expired(&mut guard, now)
        };
        let count = expired.len();
        drop_states_and_raise(expired);
        count
    }

    /// Drops all live continuations for this handle.
    ///
    /// # Panics
    ///
    /// Re-raises the first panic from a dropped continuation's destructor, after the store is unlocked
    /// and the others are dropped.
    pub fn clear(&self) {
        drop_states_and_raise(self.drain());
    }

    /// Marks the store closed/poisoned and drops all live continuations.
    ///
    /// # Panics
    ///
    /// Re-raises the first panic from a dropped continuation's destructor, after the store is unlocked
    /// and the others are dropped.
    pub fn close_and_clear(&self) {
        self.closed.store(true, Ordering::Release);
        self.clear();
    }

    /// [`close_and_clear`](Self::close_and_clear) for the paths with no job left
    /// to report to (poisoning, closing the handle, dropping the store): a
    /// destructor panic is logged, never raised.
    pub(crate) fn close_and_discard(&self) {
        self.closed.store(true, Ordering::Release);
        if let Some(payload) = drop_states(self.drain()) {
            discard_panic(payload);
        }
    }

    /// Empties the store without running any destructor under the lock.
    fn drain(&self) -> Vec<Box<dyn Continuation>> {
        let mut guard = self.entries.lock().unwrap_or_else(|e| e.into_inner());
        guard.drain().map(|(_, entry)| entry.state).collect()
    }
}

/// Encodes a [`TurnOutput`] into the framed `RustBuffer` response envelope.
///
/// Payloads larger than [`MAX_INLINE_INPUT`] are written directly into a
/// [`BufferAlloc`]-backed `Vec` (`JobOutput::Allocated`) so Gusset's worker
/// adopts them zero-copy for `Handle.WaitBuffer` / `Handle.CallBuffer`.
pub fn encode_turn_output(
    store: &ContinuationStore,
    turn: TurnOutput,
) -> Result<JobOutput, String> {
    match turn {
        TurnOutput::Final(JobOutput::Bytes(bytes)) => encode_final_bytes(&bytes),
        TurnOutput::Final(JobOutput::Allocated(bytes)) => encode_final_bytes(&bytes),
        TurnOutput::Final(other) => Ok(other),
        TurnOutput::Chunk { bytes, next } => {
            let token = store.insert(next, None)?;
            encode_chunk_frame(token, &bytes)
        }
        TurnOutput::HostCall {
            iface_id,
            method_id,
            args,
            next,
        } => {
            let token = store.insert(next, None)?;
            encode_host_call_frame(token, iface_id, method_id, &args)
        }
    }
}

fn encode_final_bytes(bytes: &[u8]) -> Result<JobOutput, String> {
    let len = u32::try_from(bytes.len())
        .map_err(|_| format!("gusset: final frame exceeds u32 length ({})", bytes.len()))?;
    let total = 1 + 4 + bytes.len();
    if total > MAX_INLINE_INPUT {
        let mut out = Vec::with_capacity_in(total, BufferAlloc);
        out.push(FRAME_RESP_FINAL);
        out.extend_from_slice(&len.to_be_bytes());
        out.extend_from_slice(bytes);
        Ok(JobOutput::Allocated(out))
    } else {
        let mut out = Vec::with_capacity(total);
        out.push(FRAME_RESP_FINAL);
        out.extend_from_slice(&len.to_be_bytes());
        out.extend_from_slice(bytes);
        Ok(JobOutput::Bytes(out))
    }
}

fn encode_chunk_frame(token: u64, bytes: &[u8]) -> Result<JobOutput, String> {
    let len = u32::try_from(bytes.len())
        .map_err(|_| format!("gusset: chunk frame exceeds u32 length ({})", bytes.len()))?;
    let total = 1 + 8 + 4 + bytes.len();
    if total > MAX_INLINE_INPUT {
        let mut out = Vec::with_capacity_in(total, BufferAlloc);
        out.push(FRAME_RESP_CHUNK);
        out.extend_from_slice(&token.to_be_bytes());
        out.extend_from_slice(&len.to_be_bytes());
        out.extend_from_slice(bytes);
        Ok(JobOutput::Allocated(out))
    } else {
        let mut out = Vec::with_capacity(total);
        out.push(FRAME_RESP_CHUNK);
        out.extend_from_slice(&token.to_be_bytes());
        out.extend_from_slice(&len.to_be_bytes());
        out.extend_from_slice(bytes);
        Ok(JobOutput::Bytes(out))
    }
}

fn encode_host_call_frame(
    token: u64,
    iface_id: u32,
    method_id: u32,
    args: &[u8],
) -> Result<JobOutput, String> {
    let len = u32::try_from(args.len())
        .map_err(|_| format!("gusset: host call args exceed u32 length ({})", args.len()))?;
    let total = 1 + 8 + 4 + 4 + 4 + args.len();
    if total > MAX_INLINE_INPUT {
        let mut out = Vec::with_capacity_in(total, BufferAlloc);
        out.push(FRAME_RESP_HOST_CALL);
        out.extend_from_slice(&token.to_be_bytes());
        out.extend_from_slice(&iface_id.to_be_bytes());
        out.extend_from_slice(&method_id.to_be_bytes());
        out.extend_from_slice(&len.to_be_bytes());
        out.extend_from_slice(args);
        Ok(JobOutput::Allocated(out))
    } else {
        let mut out = Vec::with_capacity(total);
        out.push(FRAME_RESP_HOST_CALL);
        out.extend_from_slice(&token.to_be_bytes());
        out.extend_from_slice(&iface_id.to_be_bytes());
        out.extend_from_slice(&method_id.to_be_bytes());
        out.extend_from_slice(&len.to_be_bytes());
        out.extend_from_slice(args);
        Ok(JobOutput::Bytes(out))
    }
}

/// Dispatches a framed yield-resume request (`FRAME_REQ_CALL`, `FRAME_REQ_RESUME`,
/// or `FRAME_REQ_CANCEL`) using the handle's [`ContinuationStore`].
pub fn dispatch_framed<F>(ctx: &JobContext, input: &[u8], start: F) -> Result<JobOutput, String>
where
    F: FnOnce(&JobContext, u8, &[u8]) -> Result<TurnOutput, String>,
{
    if input.is_empty() {
        return Err("gusset: empty framed request".to_string());
    }
    let store = ctx.continuations();
    match input[0] {
        FRAME_REQ_CALL => {
            if input.len() < 2 {
                return Err("gusset: truncated framed call header".to_string());
            }
            let fn_id = input[1];
            let args = &input[2..];
            let turn = start(ctx, fn_id, args)?;
            encode_turn_output(store, turn)
        }
        FRAME_REQ_RESUME => {
            if input.len() < 1 + 8 + 4 {
                return Err("gusset: truncated resume frame".to_string());
            }
            let mut tok_bytes = [0u8; 8];
            tok_bytes.copy_from_slice(&input[1..9]);
            let token = u64::from_be_bytes(tok_bytes);

            let mut len_bytes = [0u8; 4];
            len_bytes.copy_from_slice(&input[9..13]);
            let reply_len = u32::from_be_bytes(len_bytes) as usize;
            if input.len() < 13 + reply_len {
                return Err("gusset: truncated resume reply payload".to_string());
            }
            let reply = &input[13..13 + reply_len];
            let cont = store.take(token).ok_or_else(|| {
                format!("gusset: continuation token {} not found or expired", token)
            })?;
            let turn = cont.resume(ctx, reply)?;
            encode_turn_output(store, turn)
        }
        FRAME_REQ_CANCEL => {
            if input.len() < 1 + 8 {
                return Err("gusset: truncated cancel frame".to_string());
            }
            let mut tok_bytes = [0u8; 8];
            tok_bytes.copy_from_slice(&input[1..9]);
            let token = u64::from_be_bytes(tok_bytes);
            let _ = store.cancel(token);
            encode_final_bytes(&[])
        }
        other => Err(format!("gusset: unknown framed request tag 0x{other:02x}")),
    }
}

struct PendingHostCall {
    iface_id: u32,
    method_id: u32,
    args: Vec<u8>,
}

struct HostCallSlot {
    pending_call: Option<PendingHostCall>,
    reply: Option<Result<Vec<u8>, String>>,
}

/// Handle passed to generated Rust callback proxy structs to yield
/// [`TurnOutput::HostCall`] turns from inside an `async` function without
/// spawning OS threads, using `thread_local!`, or blocking a worker thread.
#[derive(Clone)]
pub struct HostCallChannel {
    slot: Arc<Mutex<HostCallSlot>>,
}

impl std::fmt::Debug for HostCallChannel {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("HostCallChannel").finish_non_exhaustive()
    }
}

impl HostCallChannel {
    /// Creates a new unbound channel for one [`FutureContinuation`].
    pub fn new() -> Self {
        Self {
            slot: Arc::new(Mutex::new(HostCallSlot {
                pending_call: None,
                reply: None,
            })),
        }
    }

    /// Returns a [`HostCallFuture`] that yields a [`TurnOutput::HostCall`] on
    /// its first poll and resolves to Go's reply bytes (or error message) on the
    /// resumed continuation turn.
    pub fn call(&self, iface_id: u32, method_id: u32, args: Vec<u8>) -> HostCallFuture {
        HostCallFuture {
            channel: self.clone(),
            call: Some(PendingHostCall {
                iface_id,
                method_id,
                args,
            }),
        }
    }

    fn submit_call(&self, call: PendingHostCall) {
        let mut guard = self.slot.lock().unwrap_or_else(|e| e.into_inner());
        guard.pending_call = Some(call);
        guard.reply = None;
    }

    fn take_pending_call(&self) -> Option<PendingHostCall> {
        let mut guard = self.slot.lock().unwrap_or_else(|e| e.into_inner());
        guard.pending_call.take()
    }

    fn deliver_reply(&self, reply: Result<Vec<u8>, String>) {
        let mut guard = self.slot.lock().unwrap_or_else(|e| e.into_inner());
        guard.reply = Some(reply);
    }

    fn take_reply(&self) -> Option<Result<Vec<u8>, String>> {
        let mut guard = self.slot.lock().unwrap_or_else(|e| e.into_inner());
        guard.reply.take()
    }
}

impl Default for HostCallChannel {
    fn default() -> Self {
        Self::new()
    }
}

/// Future returned by [`HostCallChannel::call`].
pub struct HostCallFuture {
    channel: HostCallChannel,
    call: Option<PendingHostCall>,
}

impl std::fmt::Debug for HostCallFuture {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("HostCallFuture").finish_non_exhaustive()
    }
}

impl Future for HostCallFuture {
    type Output = Result<Vec<u8>, String>;

    fn poll(mut self: Pin<&mut Self>, _cx: &mut Context<'_>) -> Poll<Self::Output> {
        if let Some(call) = self.call.take() {
            self.channel.submit_call(call);
            return Poll::Pending;
        }
        if let Some(reply) = self.channel.take_reply() {
            return Poll::Ready(reply);
        }
        Poll::Pending
    }
}

/// A `Send` [`Continuation`] adapter that drives a Rust `Future` across
/// Gusset yield-resume turns whenever it awaits a [`HostCallFuture`].
pub struct FutureContinuation {
    future: Pin<Box<dyn Future<Output = Result<JobOutput, String>> + Send>>,
    channel: HostCallChannel,
}

impl FutureContinuation {
    /// Polls the underlying future once and converts the result into a
    /// [`TurnOutput::Final`] or [`TurnOutput::HostCall`].
    fn step(mut self: Box<Self>) -> Result<TurnOutput, String> {
        let waker = Waker::noop();
        let mut cx = Context::from_waker(waker);
        match self.future.as_mut().poll(&mut cx) {
            Poll::Ready(Ok(output)) => Ok(TurnOutput::Final(output)),
            Poll::Ready(Err(err)) => Err(err),
            Poll::Pending => match self.channel.take_pending_call() {
                Some(call) => Ok(TurnOutput::HostCall {
                    iface_id: call.iface_id,
                    method_id: call.method_id,
                    args: call.args,
                    next: self,
                }),
                None => Err(
                    "gusset: async continuation yielded Pending without issuing a HostCall"
                        .to_string(),
                ),
            },
        }
    }
}

impl Continuation for FutureContinuation {
    fn resume(self: Box<Self>, ctx: &JobContext, input: &[u8]) -> Result<TurnOutput, String> {
        ctx.check()?;
        if input.is_empty() {
            return Err("gusset: empty host call reply frame".to_string());
        }
        let reply = match input[0] {
            HOST_REPLY_OK => Ok(input[1..].to_vec()),
            HOST_REPLY_ERR => {
                let msg = std::str::from_utf8(&input[1..])
                    .map_err(|e| format!("gusset: invalid UTF-8 in host callback error: {e}"))?
                    .to_string();
                Err(msg)
            }
            other => {
                return Err(format!(
                    "gusset: unknown host call reply status tag 0x{other:02x}"
                ));
            }
        };
        self.channel.deliver_reply(reply);
        self.step()
    }
}

/// Starts driving an `async` computation that may issue zero or more Go host
/// callbacks via [`HostCallChannel`], returning the first [`TurnOutput`].
///
/// The future is polled synchronously on the current worker thread until it
/// either completes ([`TurnOutput::Final`]) or awaits a [`HostCallFuture`]
/// ([`TurnOutput::HostCall`]), releasing the worker thread immediately.
pub fn drive_future<F, Fut>(build: F) -> Result<TurnOutput, String>
where
    F: FnOnce(HostCallChannel) -> Fut,
    Fut: Future<Output = Result<JobOutput, String>> + Send + 'static,
{
    let channel = HostCallChannel::new();
    let future = Box::pin(build(channel.clone()));
    let cont = Box::new(FutureContinuation { future, channel });
    cont.step()
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::header::CallHeader;
    use std::sync::Arc;
    use std::sync::atomic::AtomicUsize;

    struct DropCounter(Arc<AtomicUsize>);
    impl Drop for DropCounter {
        fn drop(&mut self) {
            self.0.fetch_add(1, Ordering::SeqCst);
        }
    }

    struct CountingCont {
        _drop: DropCounter,
        step: u8,
    }

    impl Continuation for CountingCont {
        fn resume(self: Box<Self>, _ctx: &JobContext, input: &[u8]) -> Result<TurnOutput, String> {
            let mut out = vec![self.step];
            out.extend_from_slice(input);
            Ok(TurnOutput::Final(JobOutput::Bytes(out)))
        }
    }

    #[test]
    fn component_opcode_is_deterministic_and_nonzero() {
        let op1 = component_opcode("uniffi_bindgen_go");
        let op2 = component_opcode("uniffi_bindgen_go");
        assert_eq!(op1, op2);
        assert_ne!(op1, 0);
        assert_ne!(component_opcode(""), 0);
        assert_ne!(
            component_opcode("alpha_service"),
            component_opcode("beta_service")
        );
    }

    #[test]
    fn store_enforces_max_live_and_drops_on_cancel_and_clear() {
        let drops = Arc::new(AtomicUsize::new(0));
        let store = ContinuationStore::new(2, Duration::from_secs(60));

        let t1 = match store.insert(
            Box::new(CountingCont {
                _drop: DropCounter(Arc::clone(&drops)),
                step: 1,
            }),
            None,
        ) {
            Ok(t) => t,
            Err(e) => panic!("insert t1 failed: {e}"),
        };
        let t2 = match store.insert(
            Box::new(CountingCont {
                _drop: DropCounter(Arc::clone(&drops)),
                step: 2,
            }),
            None,
        ) {
            Ok(t) => t,
            Err(e) => panic!("insert t2 failed: {e}"),
        };
        assert_ne!(t1, t2);
        assert_eq!(store.len(), 2);

        // Third insert exceeds max_live = 2.
        let err = store.insert(
            Box::new(CountingCont {
                _drop: DropCounter(Arc::clone(&drops)),
                step: 3,
            }),
            None,
        );
        assert!(err.is_err());
        assert_eq!(drops.load(Ordering::SeqCst), 1);

        // Cancel drops t1 immediately.
        assert!(store.cancel(t1));
        assert!(!store.cancel(t1));
        assert_eq!(drops.load(Ordering::SeqCst), 2);
        assert_eq!(store.len(), 1);

        // Clear drops remaining entry.
        store.close_and_clear();
        assert_eq!(drops.load(Ordering::SeqCst), 3);
        assert!(store.is_empty());

        // Inserting after close_and_clear is refused.
        assert!(
            store
                .insert(
                    Box::new(CountingCont {
                        _drop: DropCounter(Arc::clone(&drops)),
                        step: 4,
                    }),
                    None,
                )
                .is_err()
        );
    }

    #[test]
    fn store_evicts_expired_entries() {
        let drops = Arc::new(AtomicUsize::new(0));
        let store = ContinuationStore::new(1, Duration::from_millis(1));
        let tok = match store.insert(
            Box::new(CountingCont {
                _drop: DropCounter(Arc::clone(&drops)),
                step: 1,
            }),
            Some(Duration::from_nanos(1)),
        ) {
            Ok(t) => t,
            Err(e) => panic!("insert failed: {e}"),
        };
        std::thread::sleep(Duration::from_millis(2));
        assert!(store.take(tok).is_none());
        assert_eq!(drops.load(Ordering::SeqCst), 1);
    }

    #[test]
    fn framed_dispatch_round_trips_chunk_and_final() {
        let store = Arc::new(ContinuationStore::default());
        let ctx = JobContext::with_continuations(
            CallHeader::default(),
            Arc::new(AtomicBool::new(false)),
            Arc::clone(&store),
        );
        let drops = Arc::new(AtomicUsize::new(0));

        // Start call yields a Chunk frame.
        let out = match dispatch_framed(&ctx, &[FRAME_REQ_CALL, 7, b'x'], |_ctx, fn_id, args| {
            assert_eq!(fn_id, 7);
            assert_eq!(args, b"x");
            Ok(TurnOutput::Chunk {
                bytes: b"part1".to_vec(),
                next: Box::new(CountingCont {
                    _drop: DropCounter(Arc::clone(&drops)),
                    step: 9,
                }),
            })
        }) {
            Ok(JobOutput::Bytes(b)) => b,
            other => panic!("unexpected output: {other:?}"),
        };
        assert_eq!(out[0], FRAME_RESP_CHUNK);
        let mut tok_bytes = [0u8; 8];
        tok_bytes.copy_from_slice(&out[1..9]);
        let token = u64::from_be_bytes(tok_bytes);
        assert_eq!(&out[13..], b"part1");
        assert_eq!(store.len(), 1);

        // Resume yields Final frame.
        let mut resume_req = vec![FRAME_REQ_RESUME];
        resume_req.extend_from_slice(&token.to_be_bytes());
        resume_req.extend_from_slice(&2u32.to_be_bytes());
        resume_req.extend_from_slice(b"ok");
        let final_out = match dispatch_framed(&ctx, &resume_req, |_, _, _| {
            unreachable!("start should not be called on resume")
        }) {
            Ok(JobOutput::Bytes(b)) => b,
            other => panic!("unexpected final output: {other:?}"),
        };
        assert_eq!(final_out[0], FRAME_RESP_FINAL);
        assert_eq!(&final_out[5..], b"\x09ok");
        assert!(store.is_empty());
        assert_eq!(drops.load(Ordering::SeqCst), 1);
    }

    #[test]
    fn future_continuation_yields_host_calls_and_handles_error_recovery() {
        let store = Arc::new(ContinuationStore::default());
        let ctx = JobContext::with_continuations(
            CallHeader::default(),
            Arc::new(AtomicBool::new(false)),
            Arc::clone(&store),
        );

        let turn0 = drive_future(|ch| async move {
            let first = ch.call(0x11, 1, b"hello".to_vec()).await?;
            let second = match ch.call(0x11, 2, first).await {
                Ok(v) => v,
                Err(msg) => format!("recovered:{msg}").into_bytes(),
            };
            Ok(JobOutput::Bytes(second))
        });

        let (tok1, next1) = match turn0 {
            Ok(TurnOutput::HostCall {
                iface_id: 0x11,
                method_id: 1,
                args,
                next,
            }) => {
                assert_eq!(args, b"hello");
                let tok = match store.insert(next, None) {
                    Ok(t) => t,
                    Err(e) => panic!("insert failed: {e}"),
                };
                (tok, store.take(tok))
            }
            other => panic!("unexpected turn0: {}", std::any::type_name_of_val(&other)),
        };
        let _ = tok1;
        let cont1 = match next1 {
            Some(c) => c,
            None => panic!("expected continuation 1"),
        };

        // Resume turn 1 with HOST_REPLY_OK + "world".
        let mut ok_reply = vec![HOST_REPLY_OK];
        ok_reply.extend_from_slice(b"world");
        let cont2 = match cont1.resume(&ctx, &ok_reply) {
            Ok(TurnOutput::HostCall {
                iface_id: 0x11,
                method_id: 2,
                args,
                next,
            }) => {
                assert_eq!(args, b"world");
                next
            }
            _ => panic!("expected second HostCall"),
        };

        // Resume turn 2 with HOST_REPLY_ERR + "boom"; future recovers and returns Final.
        let mut err_reply = vec![HOST_REPLY_ERR];
        err_reply.extend_from_slice(b"boom");
        match cont2.resume(&ctx, &err_reply) {
            Ok(TurnOutput::Final(JobOutput::Bytes(bytes))) => {
                assert_eq!(bytes, b"recovered:boom");
            }
            _ => panic!("expected Final recovered output"),
        }
    }

    struct PanicOnDropCont {
        drops: Arc<AtomicUsize>,
    }

    impl Drop for PanicOnDropCont {
        fn drop(&mut self) {
            self.drops.fetch_add(1, Ordering::SeqCst);
            panic!("continuation destructor boom");
        }
    }

    impl Continuation for PanicOnDropCont {
        fn resume(self: Box<Self>, _ctx: &JobContext, _input: &[u8]) -> Result<TurnOutput, String> {
            Ok(TurnOutput::Final(JobOutput::Bytes(Vec::new())))
        }
    }

    /// Runs `f`, which must re-raise a stored destructor's panic with the
    /// location of the destructor and not a later one's (I2).
    fn assert_raises<T>(what: &str, f: impl FnOnce() -> T) {
        crate::ffi::guard::install_panic_hook();
        clear_panic_location();
        let Err(payload) = catch_unwind(AssertUnwindSafe(f)) else {
            panic!("{what}: the destructor's panic was swallowed");
        };
        let file = take_panic_location().map(|l| l.file);
        assert!(
            file.is_some_and(|f| f.ends_with("continuation.rs")),
            "{what}: location {file:?}"
        );
        assert_eq!(
            extract_panic_payload(payload),
            "continuation destructor boom",
            "{what}"
        );
    }

    struct BombPayload;
    impl Drop for BombPayload {
        fn drop(&mut self) {
            panic!("panic payload destructor boom");
        }
    }

    struct BombDropCont {
        drops: Arc<AtomicUsize>,
    }

    impl Drop for BombDropCont {
        fn drop(&mut self) {
            self.drops.fetch_add(1, Ordering::SeqCst);
            std::panic::panic_any(BombPayload);
        }
    }

    impl Continuation for BombDropCont {
        fn resume(self: Box<Self>, _ctx: &JobContext, _input: &[u8]) -> Result<TurnOutput, String> {
            Ok(TurnOutput::Final(JobOutput::Bytes(Vec::new())))
        }
    }

    #[test]
    fn panicking_drop_is_isolated_across_clear_and_close_and_clear() {
        let drops = Arc::new(AtomicUsize::new(0));
        let store = ContinuationStore::new(8, Duration::from_secs(60));

        for _ in 0..3 {
            let res = store.insert(
                Box::new(PanicOnDropCont {
                    drops: Arc::clone(&drops),
                }),
                None,
            );
            assert!(res.is_ok(), "insert failed: {res:?}");
        }

        // Multiple panicking entries must each drop inside their own catch_unwind
        // without aborting or poisoning self.entries.
        assert_raises("clear", || store.clear());
        assert_eq!(drops.load(Ordering::SeqCst), 3);
        assert!(store.is_empty());
        assert!(!store.entries.is_poisoned());

        // Store remains usable after clear; now verify close_and_clear with both
        // normal string panics and a panicking-payload bomb.
        for _ in 0..2 {
            let res = store.insert(
                Box::new(PanicOnDropCont {
                    drops: Arc::clone(&drops),
                }),
                None,
            );
            assert!(res.is_ok(), "insert failed: {res:?}");
        }
        let bomb_res = store.insert(
            Box::new(BombDropCont {
                drops: Arc::clone(&drops),
            }),
            None,
        );
        assert!(bomb_res.is_ok(), "bomb insert failed: {bomb_res:?}");

        store.close_and_discard();
        assert_eq!(drops.load(Ordering::SeqCst), 6);
        assert!(store.is_empty());
        assert!(!store.entries.is_poisoned());
    }

    #[test]
    fn panicking_drop_is_isolated_in_prune_expired_take_and_cancel() {
        let drops = Arc::new(AtomicUsize::new(0));
        let store = ContinuationStore::new(8, Duration::from_secs(60));

        // prune_expired isolates multiple panicking expired entries and leaves live ones.
        let live_tok = match store.insert(
            Box::new(CountingCont {
                _drop: DropCounter(Arc::clone(&drops)),
                step: 1,
            }),
            Some(Duration::from_secs(60)),
        ) {
            Ok(t) => t,
            Err(e) => panic!("insert live failed: {e}"),
        };
        for _ in 0..2 {
            let res = store.insert(
                Box::new(PanicOnDropCont {
                    drops: Arc::clone(&drops),
                }),
                Some(Duration::from_millis(25)),
            );
            assert!(res.is_ok(), "insert expired failed: {res:?}");
        }
        assert_eq!(store.len(), 3);
        std::thread::sleep(Duration::from_millis(35));
        assert_raises("prune_expired", || store.prune_expired());
        assert_eq!(drops.load(Ordering::SeqCst), 2);
        assert!(!store.entries.is_poisoned());
        assert_eq!(store.len(), 1);
        assert!(store.take(live_tok).is_some());
        assert_eq!(drops.load(Ordering::SeqCst), 3);

        // take isolates a panicking destructor on an expired entry.
        let expired_tok = match store.insert(
            Box::new(PanicOnDropCont {
                drops: Arc::clone(&drops),
            }),
            Some(Duration::from_nanos(1)),
        ) {
            Ok(t) => t,
            Err(e) => panic!("insert expired for take failed: {e}"),
        };
        std::thread::sleep(Duration::from_millis(2));
        assert_raises("take", || store.take(expired_tok).is_none());
        assert!(store.take(expired_tok).is_none());
        assert_eq!(drops.load(Ordering::SeqCst), 4);
        assert!(!store.entries.is_poisoned());

        // cancel isolates a panicking destructor.
        let cancel_tok = match store.insert(
            Box::new(PanicOnDropCont {
                drops: Arc::clone(&drops),
            }),
            None,
        ) {
            Ok(t) => t,
            Err(e) => panic!("insert for cancel failed: {e}"),
        };
        assert_raises("cancel", || store.cancel(cancel_tok));
        assert!(!store.cancel(cancel_tok));
        assert_eq!(drops.load(Ordering::SeqCst), 5);
        assert!(!store.entries.is_poisoned());
    }

    #[test]
    fn panicking_drop_is_isolated_in_insert_pruning_and_rejections() {
        let drops = Arc::new(AtomicUsize::new(0));
        let store = ContinuationStore::new(1, Duration::from_secs(60));

        // Expired entry pruned during insert panics in drop: the insert raises it.
        let expired = store.insert(
            Box::new(PanicOnDropCont {
                drops: Arc::clone(&drops),
            }),
            Some(Duration::from_nanos(1)),
        );
        assert!(expired.is_ok(), "insert expired failed: {expired:?}");
        std::thread::sleep(Duration::from_millis(2));

        assert_raises("insert over an expired entry", || {
            store.insert(
                Box::new(CountingCont {
                    _drop: DropCounter(Arc::clone(&drops)),
                    step: 1,
                }),
                None,
            )
        });
        assert_eq!(drops.load(Ordering::SeqCst), 1);
        assert_eq!(store.len(), 1);
        let live_tok = 2;
        assert!(!store.entries.is_poisoned());

        // Capacity rejection drops the rejected panicking continuation outside the mutex.
        assert_raises("insert at capacity", || {
            store.insert(
                Box::new(PanicOnDropCont {
                    drops: Arc::clone(&drops),
                }),
                None,
            )
        });
        assert_eq!(drops.load(Ordering::SeqCst), 2);
        assert!(!store.entries.is_poisoned());
        assert!(store.cancel(live_tok));
        assert_eq!(drops.load(Ordering::SeqCst), 3);

        // Token exhaustion rejection drops the rejected panicking continuation outside the mutex.
        store.next_token.store(TOKEN_CEILING, Ordering::Relaxed);
        assert_raises("insert at the token ceiling", || {
            store.insert(
                Box::new(PanicOnDropCont {
                    drops: Arc::clone(&drops),
                }),
                None,
            )
        });
        assert_eq!(drops.load(Ordering::SeqCst), 4);
        assert_eq!(store.next_token.load(Ordering::Relaxed), TOKEN_CEILING);
        assert!(!store.entries.is_poisoned());

        // Closed rejection drops the rejected panicking continuation safely.
        store.close_and_clear();
        assert_raises("insert into a closed store", || {
            store.insert(
                Box::new(PanicOnDropCont {
                    drops: Arc::clone(&drops),
                }),
                None,
            )
        });
        assert_eq!(drops.load(Ordering::SeqCst), 5);
        assert!(!store.entries.is_poisoned());
    }

    #[test]
    fn standalone_store_drop_isolates_panicking_continuations() {
        let drops = Arc::new(AtomicUsize::new(0));
        {
            let store = ContinuationStore::new(4, Duration::from_secs(60));
            for _ in 0..2 {
                let res = store.insert(
                    Box::new(PanicOnDropCont {
                        drops: Arc::clone(&drops),
                    }),
                    None,
                );
                assert!(res.is_ok(), "insert failed: {res:?}");
            }
        }
        assert_eq!(drops.load(Ordering::SeqCst), 2);

        // Dropping a store during an active unwind must not trigger a double-panic abort.
        let drops_unwind = Arc::clone(&drops);
        let caught = std::panic::catch_unwind(std::panic::AssertUnwindSafe(move || {
            let store = ContinuationStore::new(4, Duration::from_secs(60));
            let res = store.insert(
                Box::new(PanicOnDropCont {
                    drops: drops_unwind,
                }),
                None,
            );
            assert!(res.is_ok(), "insert failed: {res:?}");
            panic!("outer unwind");
        }));
        assert!(caught.is_err());
        assert_eq!(drops.load(Ordering::SeqCst), 3);
    }

    #[test]
    fn reserve_token_enforces_ceiling_without_advancing_and_insert_rejects_collisions() {
        for blocked in [0, TOKEN_CEILING, TOKEN_CEILING + 1, u64::MAX] {
            let counter = AtomicU64::new(blocked);
            assert!(
                reserve_token(&counter).is_err(),
                "expected refusal at {blocked}"
            );
            assert_eq!(
                counter.load(Ordering::Relaxed),
                blocked,
                "counter must not advance when refusing at {blocked}"
            );
        }

        let counter = AtomicU64::new(TOKEN_CEILING - 1);
        assert_eq!(reserve_token(&counter), Ok(TOKEN_CEILING - 1));
        assert_eq!(counter.load(Ordering::Relaxed), TOKEN_CEILING);
        assert!(reserve_token(&counter).is_err());
        assert_eq!(counter.load(Ordering::Relaxed), TOKEN_CEILING);

        // Collision check: if next_token ever matches a live key, insert must refuse
        // without overwriting the live entry and safely drop the rejected continuation.
        let drops = Arc::new(AtomicUsize::new(0));
        let store = ContinuationStore::new(4, Duration::from_secs(60));
        let t1 = match store.insert(
            Box::new(CountingCont {
                _drop: DropCounter(Arc::clone(&drops)),
                step: 42,
            }),
            None,
        ) {
            Ok(t) => t,
            Err(e) => panic!("insert t1 failed: {e}"),
        };
        assert_eq!(t1, 1);

        store.next_token.store(t1, Ordering::Relaxed);
        let err = match store.insert(
            Box::new(CountingCont {
                _drop: DropCounter(Arc::clone(&drops)),
                step: 43,
            }),
            None,
        ) {
            Ok(t) => panic!("collision unexpectedly succeeded with token {t}"),
            Err(e) => e,
        };
        assert!(err.contains("collision"), "unexpected error: {err}");
        assert_eq!(drops.load(Ordering::SeqCst), 1);

        // The same refusal with a panicking destructor raises that panic.
        store.next_token.store(t1, Ordering::Relaxed);
        assert_raises("insert on a token collision", || {
            store.insert(
                Box::new(PanicOnDropCont {
                    drops: Arc::clone(&drops),
                }),
                None,
            )
        });
        assert_eq!(drops.load(Ordering::SeqCst), 2);
        assert_eq!(store.len(), 1);
        assert!(!store.entries.is_poisoned());

        // Original live entry at t1 is preserved.
        let live = store.take(t1);
        assert!(live.is_some());
        drop(live);
        assert_eq!(drops.load(Ordering::SeqCst), 3);
    }

    /// A store call made while an engine panic is unwinding must neither abort
    /// nor replace that panic's recorded location with the destructor's.
    #[test]
    fn destructor_panic_during_an_unwind_keeps_the_original_location() {
        struct CancelOnDrop<'a>(&'a ContinuationStore, u64);
        impl Drop for CancelOnDrop<'_> {
            fn drop(&mut self) {
                assert!(self.0.cancel(self.1));
            }
        }

        crate::ffi::guard::install_panic_hook();
        let drops = Arc::new(AtomicUsize::new(0));
        let store = ContinuationStore::new(4, Duration::from_secs(60));
        let token = match store.insert(
            Box::new(PanicOnDropCont {
                drops: Arc::clone(&drops),
            }),
            None,
        ) {
            Ok(t) => t,
            Err(e) => panic!("insert failed: {e}"),
        };
        let mut line = 0;
        let caught = catch_unwind(AssertUnwindSafe(|| {
            let _cancel = CancelOnDrop(&store, token);
            line = line!() + 1;
            panic!("engine boom");
        }));
        assert_eq!(take_panic_location().map(|l| l.line), Some(line));
        let Err(payload) = caught;
        assert_eq!(extract_panic_payload(payload), "engine boom");
        assert_eq!(drops.load(Ordering::SeqCst), 1);
    }
}
