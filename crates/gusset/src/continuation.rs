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
use crate::header::JobContext;
use crate::pool::{JobOutput, MAX_INLINE_INPUT};
use std::collections::HashMap;
use std::sync::Mutex;
use std::sync::atomic::{AtomicBool, AtomicU64, Ordering};
use std::time::{Duration, Instant};

/// Default maximum number of live continuations permitted per handle.
pub const DEFAULT_MAX_CONTINUATIONS: usize = 256;

/// Upper bound for per-handle continuation capacity accepted by `Handle::open_classified`.
pub const MAX_CONTINUATIONS_LIMIT: usize = 1 << 20;

/// Default time-to-live for a suspended continuation before automatic eviction.
pub const DEFAULT_CONTINUATION_TTL: Duration = Duration::from_secs(30);

/// Process-global count of currently live suspended continuations across all handles.
static LIVE_CONTINUATIONS: AtomicU64 = AtomicU64::new(0);

/// Returns the current number of live suspended continuations across all handles.
#[inline]
pub fn live_continuations() -> u64 {
    LIVE_CONTINUATIONS.load(Ordering::Relaxed)
}

#[inline]
fn inc_live_continuations() {
    LIVE_CONTINUATIONS.fetch_add(1, Ordering::Relaxed);
}

#[inline]
fn dec_live_continuations(count: usize) {
    if count > 0 {
        LIVE_CONTINUATIONS.fetch_sub(count as u64, Ordering::Relaxed);
    }
}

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

struct Entry {
    state: Box<dyn Continuation>,
    expires_at: Instant,
    ticket: u64,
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
    /// poisoned, or if the live count has reached `max_live`.
    pub fn insert(
        &self,
        state: Box<dyn Continuation>,
        ttl: Option<Duration>,
    ) -> Result<u64, String> {
        self.insert_inner(None, state, ttl)
    }

    /// Inserts a continuation only if `ctx` has not been cancelled or passed its
    /// deadline, associating the entry with `ctx.ticket()` so `Handle::cancel`
    /// can drop it immediately.
    ///
    /// `ctx.check()` is verified both before and under the entries lock so a
    /// concurrent `Handle::cancel(ticket)` either observes the inserted entry
    /// in `cancel_by_ticket` or causes this check to reject the insert.
    pub fn insert_checked(
        &self,
        ctx: &JobContext,
        state: Box<dyn Continuation>,
        ttl: Option<Duration>,
    ) -> Result<u64, String> {
        self.insert_inner(Some(ctx), state, ttl)
    }

    fn insert_inner(
        &self,
        ctx: Option<&JobContext>,
        state: Box<dyn Continuation>,
        ttl: Option<Duration>,
    ) -> Result<u64, String> {
        if let Some(c) = ctx
            && let Err(reason) = c.check()
        {
            return Err(reason.to_string());
        }
        if self.closed.load(Ordering::Acquire) {
            return Err("gusset: continuation store is closed or poisoned".to_string());
        }
        let now = Instant::now();
        let ttl = ttl.unwrap_or(self.default_ttl);
        let expires_at = now.checked_add(ttl).unwrap_or(now);

        let mut expired = Vec::new();
        let res = {
            let mut guard = self.entries.lock().unwrap_or_else(|e| e.into_inner());
            if self.closed.load(Ordering::Acquire) {
                Err("gusset: continuation store is closed or poisoned".to_string())
            } else if let Some(c) = ctx
                && let Err(reason) = c.check()
            {
                Err(reason.to_string())
            } else {
                let expired_tokens: Vec<u64> = guard
                    .iter()
                    .filter(|(_, e)| e.expires_at <= now)
                    .map(|(&tok, _)| tok)
                    .collect();
                for tok in expired_tokens {
                    if let Some(entry) = guard.remove(&tok) {
                        expired.push(entry);
                    }
                }
                dec_live_continuations(expired.len());
                if guard.len() >= self.max_live {
                    Err(format!(
                        "gusset: continuation limit ({}) reached for handle",
                        self.max_live
                    ))
                } else {
                    let token = self.next_token.fetch_add(1, Ordering::Relaxed);
                    let token = if token == 0 {
                        self.next_token.fetch_add(1, Ordering::Relaxed)
                    } else {
                        token
                    };
                    let ticket = ctx.map_or(0, JobContext::ticket);
                    guard.insert(
                        token,
                        Entry {
                            state,
                            expires_at,
                            ticket,
                        },
                    );
                    inc_live_continuations();
                    Ok(token)
                }
            }
        };
        drop(expired);
        res
    }

    /// Removes and returns the continuation for `token`, or `None` if missing or expired.
    pub fn take(&self, token: u64) -> Option<Box<dyn Continuation>> {
        if token == 0 {
            return None;
        }
        let now = Instant::now();
        let entry = {
            let mut guard = self.entries.lock().unwrap_or_else(|e| e.into_inner());
            let entry = guard.remove(&token)?;
            dec_live_continuations(1);
            entry
        };
        if entry.expires_at <= now {
            drop(entry);
            return None;
        }
        Some(entry.state)
    }

    /// Cancels and drops the continuation for `token`, returning whether one existed.
    pub fn cancel(&self, token: u64) -> bool {
        if token == 0 {
            return false;
        }
        let removed = {
            let mut guard = self.entries.lock().unwrap_or_else(|e| e.into_inner());
            let removed = guard.remove(&token);
            if removed.is_some() {
                dec_live_continuations(1);
            }
            removed
        };
        // The entry holds engine state; its destructor runs after the unlock.
        removed.is_some()
    }

    /// Cancels and drops any continuations associated with `ticket`.
    ///
    /// Returns whether at least one continuation was removed.
    pub fn cancel_by_ticket(&self, ticket: u64) -> bool {
        if ticket == 0 {
            return false;
        }
        let mut removed = Vec::new();
        {
            let mut guard = self.entries.lock().unwrap_or_else(|e| e.into_inner());
            let tokens: Vec<u64> = guard
                .iter()
                .filter(|(_, e)| e.ticket == ticket)
                .map(|(&tok, _)| tok)
                .collect();
            for tok in tokens {
                if let Some(entry) = guard.remove(&tok) {
                    removed.push(entry);
                }
            }
            dec_live_continuations(removed.len());
        }
        !removed.is_empty()
    }

    /// Prunes all expired continuations and returns the number dropped.
    pub fn prune_expired(&self) -> usize {
        let now = Instant::now();
        let mut removed = Vec::new();
        {
            let mut guard = self.entries.lock().unwrap_or_else(|e| e.into_inner());
            let tokens: Vec<u64> = guard
                .iter()
                .filter(|(_, e)| e.expires_at <= now)
                .map(|(&tok, _)| tok)
                .collect();
            for tok in tokens {
                if let Some(entry) = guard.remove(&tok) {
                    removed.push(entry);
                }
            }
            dec_live_continuations(removed.len());
        }
        removed.len()
    }

    /// Drops all live continuations for this handle.
    pub fn clear(&self) {
        let drained = {
            let mut guard = self.entries.lock().unwrap_or_else(|e| e.into_inner());
            let map = std::mem::take(&mut *guard);
            dec_live_continuations(map.len());
            map
        };
        drop(drained);
    }

    /// Marks the store closed/poisoned and drops all live continuations.
    pub fn close_and_clear(&self) {
        self.closed.store(true, Ordering::Release);
        self.clear();
    }
}

impl Drop for ContinuationStore {
    fn drop(&mut self) {
        self.clear();
    }
}

/// Encodes a [`TurnOutput`] into the framed `RustBuffer` response envelope,
/// verifying that `ctx` has not been cancelled or passed its deadline before
/// storing any continuation.
pub fn encode_turn_output_checked(ctx: &JobContext, turn: TurnOutput) -> Result<JobOutput, String> {
    let store = ctx.continuations();
    match turn {
        TurnOutput::Final(JobOutput::Bytes(bytes)) => encode_final_bytes(&bytes),
        TurnOutput::Final(JobOutput::Allocated(bytes)) => encode_final_bytes(&bytes),
        TurnOutput::Final(other) => Ok(other),
        TurnOutput::Chunk { bytes, next } => {
            let token = store.insert_checked(ctx, next, None)?;
            encode_chunk_frame(token, &bytes)
        }
        TurnOutput::HostCall {
            iface_id,
            method_id,
            args,
            next,
        } => {
            let token = store.insert_checked(ctx, next, None)?;
            encode_host_call_frame(token, iface_id, method_id, &args)
        }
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
            encode_turn_output_checked(ctx, turn)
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
            encode_turn_output_checked(ctx, turn)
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
    fn insert_checked_rejects_cancelled_and_expired_context_without_leaking() {
        let store = Arc::new(ContinuationStore::new(4, Duration::from_secs(60)));
        let cancel_flag = Arc::new(AtomicBool::new(true));
        let ctx = JobContext::with_continuations(
            CallHeader::default(),
            Arc::clone(&cancel_flag),
            Arc::clone(&store),
        );
        let drops = Arc::new(AtomicUsize::new(0));

        let err = store.insert_checked(
            &ctx,
            Box::new(CountingCont {
                _drop: DropCounter(Arc::clone(&drops)),
                step: 1,
            }),
            None,
        );
        assert!(err.is_err());
        assert!(store.is_empty());
        assert_eq!(drops.load(Ordering::SeqCst), 1);

        // Expired deadline is also rejected before storing.
        let header = CallHeader {
            timeout_ns: 1,
            ..Default::default()
        };
        let deadline_ctx = JobContext::with_continuations(
            header,
            Arc::new(AtomicBool::new(false)),
            Arc::clone(&store),
        );
        std::thread::sleep(Duration::from_millis(2));
        let err = encode_turn_output_checked(
            &deadline_ctx,
            TurnOutput::Chunk {
                bytes: b"late".to_vec(),
                next: Box::new(CountingCont {
                    _drop: DropCounter(Arc::clone(&drops)),
                    step: 2,
                }),
            },
        );
        assert!(err.is_err());
        assert!(store.is_empty());
        assert_eq!(drops.load(Ordering::SeqCst), 2);
    }

    #[test]
    fn cancel_by_ticket_drops_matching_entry_only() {
        let store = Arc::new(ContinuationStore::new(4, Duration::from_secs(60)));
        let drops = Arc::new(AtomicUsize::new(0));

        let mut ctx1 = JobContext::with_continuations(
            CallHeader::default(),
            Arc::new(AtomicBool::new(false)),
            Arc::clone(&store),
        );
        ctx1.set_ids(1, 101);
        let mut ctx2 = JobContext::with_continuations(
            CallHeader::default(),
            Arc::new(AtomicBool::new(false)),
            Arc::clone(&store),
        );
        ctx2.set_ids(1, 202);

        let _t1 = match store.insert_checked(
            &ctx1,
            Box::new(CountingCont {
                _drop: DropCounter(Arc::clone(&drops)),
                step: 1,
            }),
            None,
        ) {
            Ok(t) => t,
            Err(e) => panic!("insert_checked t1 failed: {e}"),
        };
        let t2 = match store.insert_checked(
            &ctx2,
            Box::new(CountingCont {
                _drop: DropCounter(Arc::clone(&drops)),
                step: 2,
            }),
            None,
        ) {
            Ok(t) => t,
            Err(e) => panic!("insert_checked t2 failed: {e}"),
        };

        assert!(!store.cancel_by_ticket(0));
        assert!(store.cancel_by_ticket(101));
        assert!(!store.cancel_by_ticket(101));
        assert_eq!(drops.load(Ordering::SeqCst), 1);
        assert_eq!(store.len(), 1);
        assert!(store.cancel(t2));
        assert_eq!(drops.load(Ordering::SeqCst), 2);
        assert!(store.is_empty());
    }
}
