//! Pure-Rust chaos hammer and ThreadSanitizer canary (I1, I2, I4, R2, R9, R10).
//!
//! Replaces the old `tools/ci/tsan_shim/tsan_go_shim.c` workaround with a
//! pure-Rust chaos hammer that links directly against LLVM `libtsan` under
//! `RUSTFLAGS=-Zsanitizer=thread` with `-Zbuild-std --locked`.
//!
//! - `rust_hammer_tsan_canary`: when `GUSSET_TSAN_EXPECT_RACE=1`, re-executes
//!   itself with `GUSSET_TSAN_PLANT_RACE=1` and asserts that LLVM `libtsan`
//!   exits non-zero and prints `WARNING: ThreadSanitizer: data race`. Without
//!   `GUSSET_TSAN_EXPECT_RACE=1`, returns cleanly without executing UB.
//! - `rust_hammer_boundary_under_chaos`: exercises concurrent `gusset_handle_open`,
//!   `gusset_submit`, `gusset_take`, `gusset_buf_alloc`, `gusset_buf_free`,
//!   `gusset_cancel`, `gusset_cancel_all`, poison (diagnostic panic modes),
//!   `gusset_alloc_stats`, `gusset_drain_logs`, and `gusset_handle_close` across
//!   threads. Supports `GUSSET_HAMMER_SEED` (decimal `u64`) for deterministic
//!   workload replay and `GUSSET_STRESS` (e.g. `5m`, `30s`, `500ms`) for duration.

#![allow(unsafe_code)]

use gusset::ffi::alloc::AllocStats;
use gusset::ffi::status::{FFI_ERR, FFI_OK, FFI_PANIC, FFI_POISONED, FfiStatus};
use gusset::ffi::{
    gusset_alloc_stats, gusset_buf_alloc, gusset_buf_free, gusset_cancel, gusset_cancel_all,
    gusset_drain_logs, gusset_handle_close, gusset_handle_open, gusset_status_free, gusset_submit,
    gusset_take,
};
use gusset::header::{CallHeader, GUSSET_FLAG_DIAGNOSTIC_ENGINE, GUSSET_FLAG_TAKE_COPY_OUT};
use gusset::pool::{Handle, TAKE_OWNED_FLAG};
use std::cell::UnsafeCell;
use std::collections::HashMap;
use std::process::Command;
use std::ptr;
use std::sync::atomic::{AtomicBool, AtomicU64, Ordering};
use std::sync::{Arc, Barrier, Mutex, RwLock};
use std::thread;
use std::time::{Duration, Instant, SystemTime, UNIX_EPOCH};

mod common;
use common::{make_pipe, read_ticket_within};

const EXPECT_ENV: &str = "GUSSET_TSAN_EXPECT_RACE";
const PLANT_ENV: &str = "GUSSET_TSAN_PLANT_RACE";
const SEED_ENV: &str = "GUSSET_HAMMER_SEED";
const STRESS_ENV: &str = "GUSSET_STRESS";

struct SharedCell(UnsafeCell<usize>);
// SAFETY: intentionally unsynchronized for the TSan canary child process;
// only executed when `GUSSET_TSAN_PLANT_RACE=1` under `-Zsanitizer=thread`.
unsafe impl Sync for SharedCell {}

fn plant_data_race() {
    let cell = Arc::new(SharedCell(UnsafeCell::new(0)));
    let barrier = Arc::new(Barrier::new(2));

    let c1 = Arc::clone(&cell);
    let b1 = Arc::clone(&barrier);
    let t1 = thread::spawn(move || {
        b1.wait();
        for i in 1..=10_000usize {
            // SAFETY: deliberate unsynchronized write to trigger LLVM libtsan.
            unsafe {
                ptr::write_volatile(c1.0.get(), i);
            }
        }
    });

    let c2 = Arc::clone(&cell);
    let b2 = Arc::clone(&barrier);
    let t2 = thread::spawn(move || {
        b2.wait();
        let mut acc = 0usize;
        for _ in 1..=10_000usize {
            // SAFETY: deliberate unsynchronized read racing `t1`'s write.
            let v = unsafe { ptr::read_volatile(c2.0.get()) };
            acc = acc.wrapping_add(v);
        }
        std::hint::black_box(acc);
    });

    let _ = t1.join();
    let _ = t2.join();
}

#[test]
fn rust_hammer_tsan_canary() {
    if std::env::var(PLANT_ENV).as_deref() == Ok("1") {
        plant_data_race();
        return;
    }

    if std::env::var(EXPECT_ENV).as_deref() != Ok("1") {
        return;
    }

    let exe = match std::env::current_exe() {
        Ok(p) => p,
        Err(e) => panic!("failed to locate current test executable: {e}"),
    };

    let output = match Command::new(&exe)
        .arg("--exact")
        .arg("rust_hammer_tsan_canary")
        .arg("--nocapture")
        .env(PLANT_ENV, "1")
        .env_remove(EXPECT_ENV)
        .output()
    {
        Ok(o) => o,
        Err(e) => panic!("failed to spawn TSan canary child: {e}"),
    };

    let combined = format!(
        "{}\n{}",
        String::from_utf8_lossy(&output.stdout),
        String::from_utf8_lossy(&output.stderr)
    );

    assert!(
        !output.status.success(),
        "planted data race exited successfully under TSan; LLVM libtsan is not active.\noutput:\n{combined}"
    );
    assert!(
        combined.contains("WARNING: ThreadSanitizer: data race"),
        "child exited non-zero ({:?}) but did not emit 'WARNING: ThreadSanitizer: data race'.\noutput:\n{combined}",
        output.status
    );
}

/// Small deterministic PRNG (SplitMix64) so the chaos hammer needs no extra crate
/// dependencies and replays cleanly from `GUSSET_HAMMER_SEED`.
struct Rng {
    state: u64,
}

impl Rng {
    fn new(seed: u64, stream: u64) -> Self {
        let mut r = Self {
            state: seed ^ stream.wrapping_mul(0x9E37_79B9_7F4A_7C15),
        };
        let _ = r.next_u64();
        r
    }

    fn next_u64(&mut self) -> u64 {
        self.state = self.state.wrapping_add(0x9E37_79B9_7F4A_7C15);
        let mut z = self.state;
        z = (z ^ (z >> 30)).wrapping_mul(0xBF58_476D_1CE4_E5B9);
        z = (z ^ (z >> 27)).wrapping_mul(0x94D0_49BB_1331_11EB);
        z ^ (z >> 31)
    }

    fn range(&mut self, upper: u64) -> u64 {
        if upper == 0 {
            0
        } else {
            self.next_u64() % upper
        }
    }
}

fn parse_seed() -> u64 {
    match std::env::var(SEED_ENV) {
        Ok(v) if !v.is_empty() => match v.parse::<u64>() {
            Ok(seed) => seed,
            Err(e) => panic!("{SEED_ENV}={v:?} is not a valid decimal u64: {e}"),
        },
        _ => SystemTime::now()
            .duration_since(UNIX_EPOCH)
            .map(|d| d.as_nanos() as u64)
            .unwrap_or(0x5EED_CAFE_BABE_1234),
    }
}

fn parse_duration() -> Duration {
    let raw = match std::env::var(STRESS_ENV) {
        Ok(v) if !v.is_empty() => v,
        _ => return Duration::from_secs(1),
    };
    parse_go_duration(&raw).unwrap_or_else(|| {
        panic!("{STRESS_ENV}={raw:?} is not a valid duration (e.g. 5m, 30s, 500ms)")
    })
}

fn parse_go_duration(s: &str) -> Option<Duration> {
    if let Some(v) = s.strip_suffix("ms") {
        return v.parse::<u64>().ok().map(Duration::from_millis);
    }
    if let Some(v) = s.strip_suffix("us") {
        return v.parse::<u64>().ok().map(Duration::from_micros);
    }
    if let Some(v) = s.strip_suffix("ns") {
        return v.parse::<u64>().ok().map(Duration::from_nanos);
    }
    if let Some(v) = s.strip_suffix('s') {
        return v.parse::<u64>().ok().map(Duration::from_secs);
    }
    if let Some(v) = s.strip_suffix('m') {
        return v
            .parse::<u64>()
            .ok()
            .and_then(|m| m.checked_mul(60))
            .map(Duration::from_secs);
    }
    if let Some(v) = s.strip_suffix('h') {
        return v
            .parse::<u64>()
            .ok()
            .and_then(|h| h.checked_mul(3600))
            .map(Duration::from_secs);
    }
    None
}

fn free_status(st: &mut FfiStatus) {
    // SAFETY: `st` was initialized by a `gusset_*` FFI call or zeroed.
    unsafe {
        gusset_status_free(st);
    }
}

/// Shared FFI handle guarded by an `RwLock<bool>` so concurrent lanes can race
/// `gusset_submit`, `gusset_take`, `gusset_buf_alloc`, `gusset_buf_free`,
/// `gusset_cancel`, and `gusset_cancel_all` while `gusset_handle_close` waits
/// for in-flight FFI calls to exit before freeing `raw` (mirroring Go's `cgoMu`).
struct LiveHandle {
    raw: *mut Handle,
    rw: RwLock<bool>,
    poisoned: AtomicBool,
    expected_echo: Mutex<HashMap<u64, Vec<u8>>>,
    reader: Mutex<Option<thread::JoinHandle<()>>>,
    read_fd: i32,
}

// SAFETY: `GussetHandle` is thread-safe per Gusset's FFI contract and `raw` is
// never dereferenced after `rw` transitions to `false` and `gusset_handle_close` runs.
unsafe impl Send for LiveHandle {}
// SAFETY: same as `Send`.
unsafe impl Sync for LiveHandle {}

struct HammerMetrics {
    ops: AtomicU64,
    opens: AtomicU64,
    closes: AtomicU64,
    echo_ok: AtomicU64,
    poison_seen: AtomicU64,
    corruption: AtomicU64,
}

impl HammerMetrics {
    fn new() -> Self {
        Self {
            ops: AtomicU64::new(0),
            opens: AtomicU64::new(0),
            closes: AtomicU64::new(0),
            echo_ok: AtomicU64::new(0),
            poison_seen: AtomicU64::new(0),
            corruption: AtomicU64::new(0),
        }
    }
}

fn open_live_handle(pool_size: u32, metrics: &Arc<HammerMetrics>) -> Arc<LiveHandle> {
    let (read_fd, write_fd) = make_pipe();
    let mut raw: *mut Handle = ptr::null_mut();
    let mut status = FfiStatus::ok();
    // SAFETY: `write_fd` is a valid pipe write end; `raw` and `status` are valid out-pointers.
    let rc = unsafe { gusset_handle_open(pool_size, write_fd as usize, &mut raw, &mut status) };
    if rc != FFI_OK || raw.is_null() {
        free_status(&mut status);
        // SAFETY: open failed so caller still owns both pipe descriptors.
        unsafe {
            libc::close(read_fd);
            libc::close(write_fd);
        }
        panic!("gusset_handle_open(pool_size={pool_size}) failed with rc={rc}");
    }
    metrics.opens.fetch_add(1, Ordering::Relaxed);

    let live = Arc::new(LiveHandle {
        raw,
        rw: RwLock::new(true),
        poisoned: AtomicBool::new(false),
        expected_echo: Mutex::new(HashMap::new()),
        reader: Mutex::new(None),
        read_fd,
    });

    let reader_live = Arc::clone(&live);
    let reader_metrics = Arc::clone(metrics);
    let reader = thread::spawn(move || {
        let mut scratch = [0u8; 512];
        let mut counter = 0u64;
        loop {
            let Some(ticket) = read_ticket_within(reader_live.read_fd, Duration::from_millis(50))
            else {
                let open = *reader_live.rw.read().unwrap_or_else(|e| e.into_inner());
                if !open {
                    break;
                }
                continue;
            };
            if ticket == 0 {
                continue;
            }
            counter = counter.wrapping_add(1);
            let guard = reader_live.rw.read().unwrap_or_else(|e| e.into_inner());
            if !*guard {
                break;
            }

            let mut out_buf_id = 0u64;
            let mut out_ptr: *mut u8 = if counter.is_multiple_of(2) {
                scratch.as_mut_ptr()
            } else {
                ptr::null_mut()
            };
            let mut out_len: usize = if counter.is_multiple_of(2) {
                scratch.len()
            } else {
                0
            };
            let mut st = FfiStatus::ok();
            // SAFETY: `reader_live.raw` is open while `guard` is held; all out-pointers are valid.
            let rc = unsafe {
                gusset_take(
                    reader_live.raw,
                    ticket,
                    &mut out_buf_id,
                    &mut out_ptr,
                    &mut out_len,
                    &mut st,
                )
            };
            match rc {
                FFI_OK => {
                    let expected = reader_live
                        .expected_echo
                        .lock()
                        .unwrap_or_else(|e| e.into_inner())
                        .remove(&ticket);
                    if let Some(want) = expected {
                        let got: &[u8] = if out_len == 0 {
                            &[]
                        } else {
                            // SAFETY: `out_ptr` is valid for `out_len` bytes until freed or `scratch` reused.
                            unsafe { std::slice::from_raw_parts(out_ptr, out_len) }
                        };
                        if got != want.as_slice() {
                            reader_metrics.corruption.fetch_add(1, Ordering::Relaxed);
                        } else {
                            reader_metrics.echo_ok.fetch_add(1, Ordering::Relaxed);
                        }
                    }
                    if out_buf_id != 0 {
                        let id = out_buf_id & !TAKE_OWNED_FLAG;
                        let mut free_st = FfiStatus::ok();
                        // SAFETY: `reader_live.raw` is open under `guard` and `id` came from `gusset_take`.
                        let _ = unsafe { gusset_buf_free(reader_live.raw, id, &mut free_st) };
                        free_status(&mut free_st);
                    }
                }
                FFI_PANIC | FFI_POISONED => {
                    reader_live.poisoned.store(true, Ordering::Release);
                    reader_metrics.poison_seen.fetch_add(1, Ordering::Relaxed);
                    free_status(&mut st);
                }
                FFI_ERR => {
                    free_status(&mut st);
                }
                other => {
                    free_status(&mut st);
                    panic!("unexpected gusset_take rc={other} for ticket={ticket}");
                }
            }
            drop(guard);
        }
    });

    *live.reader.lock().unwrap_or_else(|e| e.into_inner()) = Some(reader);
    live
}

fn close_live_handle(live: &Arc<LiveHandle>, metrics: &Arc<HammerMetrics>) {
    {
        let mut guard = live.rw.write().unwrap_or_else(|e| e.into_inner());
        if !*guard {
            return;
        }
        *guard = false;
        let mut st = FfiStatus::ok();
        // SAFETY: `live.raw` is exclusively owned for close under the write lock.
        let _ = unsafe { gusset_handle_close(live.raw, &mut st) };
        free_status(&mut st);
    }
    metrics.closes.fetch_add(1, Ordering::Relaxed);
    if let Some(reader) = live.reader.lock().unwrap_or_else(|e| e.into_inner()).take() {
        let _ = reader.join();
    }
    // SAFETY: `read_fd` is owned by `LiveHandle` and the reader thread has exited.
    unsafe {
        libc::close(live.read_fd);
    }
}

fn run_chaos_step(live: &Arc<LiveHandle>, rng: &mut Rng, metrics: &Arc<HammerMetrics>) {
    let guard = live.rw.read().unwrap_or_else(|e| e.into_inner());
    if !*guard {
        return;
    }
    metrics.ops.fetch_add(1, Ordering::Relaxed);

    let op = rng.range(8);
    let mut header = CallHeader {
        flags: GUSSET_FLAG_DIAGNOSTIC_ENGINE,
        ..Default::default()
    };
    if rng.range(2) == 0 {
        header.flags |= GUSSET_FLAG_TAKE_COPY_OUT;
    }

    match op {
        // 0..=1: inline echo with byte-for-byte verification
        0 | 1 => {
            let len = 1 + (rng.range(256) as usize);
            let mut payload = vec![0u8; len];
            payload[0] = 0; // diagnostic echo
            for b in &mut payload[1..] {
                *b = (rng.next_u64() & 0xFF) as u8;
            }
            let mut ticket = 0u64;
            let mut st = FfiStatus::ok();
            // SAFETY: `live.raw` is open under `guard`; pointers are valid for the call.
            let rc = unsafe {
                gusset_submit(
                    live.raw,
                    &header,
                    payload.as_ptr(),
                    payload.len(),
                    0,
                    &mut ticket,
                    &mut st,
                )
            };
            if rc == FFI_OK {
                live.expected_echo
                    .lock()
                    .unwrap_or_else(|e| e.into_inner())
                    .insert(ticket, payload);
            } else {
                if rc == FFI_POISONED {
                    live.poisoned.store(true, Ordering::Release);
                }
                free_status(&mut st);
            }
        }
        // 2: buffer alloc + submit by buffer_id (and free on submit failure)
        2 => {
            let len = 64 + (rng.range(8192) as usize);
            let mut buf_id = 0u64;
            let mut buf_ptr: *mut u8 = ptr::null_mut();
            let mut st = FfiStatus::ok();
            // SAFETY: `live.raw` is open under `guard`; out pointers are valid.
            let rc = unsafe { gusset_buf_alloc(live.raw, len, &mut buf_id, &mut buf_ptr, &mut st) };
            if rc != FFI_OK {
                if rc == FFI_POISONED {
                    live.poisoned.store(true, Ordering::Release);
                }
                free_status(&mut st);
                return;
            }
            // SAFETY: `buf_ptr` is valid for `len` writable bytes until submitted or freed.
            unsafe {
                let slice = std::slice::from_raw_parts_mut(buf_ptr, len);
                slice[0] = 0; // diagnostic echo
                for (i, b) in slice[1..].iter_mut().enumerate() {
                    *b = ((i as u64 ^ buf_id) & 0xFF) as u8;
                }
            }
            let mut ticket = 0u64;
            let mut sub_st = FfiStatus::ok();
            // SAFETY: `live.raw` is open under `guard`; `buf_id` was allocated on `live.raw`.
            let sub_rc = unsafe {
                gusset_submit(
                    live.raw,
                    &header,
                    ptr::null(),
                    0,
                    buf_id,
                    &mut ticket,
                    &mut sub_st,
                )
            };
            if sub_rc != FFI_OK {
                if sub_rc == FFI_POISONED {
                    live.poisoned.store(true, Ordering::Release);
                }
                free_status(&mut sub_st);
                let mut free_st = FfiStatus::ok();
                // SAFETY: submit failed so caller still owns `buf_id`.
                let _ = unsafe { gusset_buf_free(live.raw, buf_id, &mut free_st) };
                free_status(&mut free_st);
            }
        }
        // 3: buffer alloc + immediate free (and double-free idempotence stress)
        3 => {
            let len = 1 + (rng.range(4096) as usize);
            let mut buf_id = 0u64;
            let mut buf_ptr: *mut u8 = ptr::null_mut();
            let mut st = FfiStatus::ok();
            // SAFETY: `live.raw` is open under `guard`.
            let rc = unsafe { gusset_buf_alloc(live.raw, len, &mut buf_id, &mut buf_ptr, &mut st) };
            if rc == FFI_OK {
                let mut free_st = FfiStatus::ok();
                // SAFETY: `buf_id` was allocated on `live.raw`.
                let _ = unsafe { gusset_buf_free(live.raw, buf_id, &mut free_st) };
                free_status(&mut free_st);
            } else {
                free_status(&mut st);
            }
        }
        // 4: cooperative sleep + explicit `gusset_cancel`
        4 => {
            let payload = [5u8, 4u8]; // mode 5: cooperative sleep
            let mut ticket = 0u64;
            let mut st = FfiStatus::ok();
            // SAFETY: `live.raw` is open under `guard`.
            let rc = unsafe {
                gusset_submit(
                    live.raw,
                    &header,
                    payload.as_ptr(),
                    payload.len(),
                    0,
                    &mut ticket,
                    &mut st,
                )
            };
            if rc == FFI_OK {
                let mut cancel_st = FfiStatus::ok();
                // SAFETY: `live.raw` is open under `guard`.
                let _ = unsafe { gusset_cancel(live.raw, ticket, &mut cancel_st) };
                free_status(&mut cancel_st);
            } else {
                free_status(&mut st);
            }
        }
        // 5: short deadline expiry on cooperative work
        5 => {
            header.timeout_ns = 1_000_000; // 1 ms
            let payload = [5u8, 5u8];
            let mut ticket = 0u64;
            let mut st = FfiStatus::ok();
            // SAFETY: `live.raw` is open under `guard`.
            let rc = unsafe {
                gusset_submit(
                    live.raw,
                    &header,
                    payload.as_ptr(),
                    payload.len(),
                    0,
                    &mut ticket,
                    &mut st,
                )
            };
            if rc != FFI_OK {
                free_status(&mut st);
            }
        }
        // 6: `gusset_cancel_all`, `gusset_alloc_stats`, and `gusset_drain_logs`
        6 => {
            let mut st = FfiStatus::ok();
            // SAFETY: `live.raw` is open under `guard`.
            let _ = unsafe { gusset_cancel_all(live.raw, &mut st) };
            free_status(&mut st);

            let mut stats = AllocStats {
                live_bytes: 0,
                peak_bytes: 0,
                alloc_count: 0,
                device_live_bytes: 0,
                unified_device_bytes: 0,
            };
            // SAFETY: `stats` is a valid writable `AllocStats`.
            unsafe {
                gusset_alloc_stats(&mut stats);
            }
            let mut log_buf = [0u8; 256];
            let mut written = 0usize;
            // SAFETY: `log_buf` and `written` are valid writable pointers.
            unsafe {
                gusset_drain_logs(log_buf.as_mut_ptr(), log_buf.len(), &mut written);
            }
        }
        // 7: deliberate panic to poison the handle (modes 1, 2, 3)
        _ => {
            let mode = 1 + (rng.range(3) as u8);
            let payload = [mode];
            let mut ticket = 0u64;
            let mut st = FfiStatus::ok();
            // SAFETY: `live.raw` is open under `guard`.
            let rc = unsafe {
                gusset_submit(
                    live.raw,
                    &header,
                    payload.as_ptr(),
                    payload.len(),
                    0,
                    &mut ticket,
                    &mut st,
                )
            };
            if rc != FFI_OK {
                if rc == FFI_POISONED {
                    live.poisoned.store(true, Ordering::Release);
                }
                free_status(&mut st);
            }
        }
    }
}

#[test]
fn rust_hammer_boundary_under_chaos() {
    let seed = parse_seed();
    let dur = parse_duration();
    eprintln!("rust-hammer: GUSSET_HAMMER_SEED={seed} GUSSET_STRESS={dur:?}");

    const SLOTS: usize = 3;
    const LANES_PER_SLOT: usize = 4;

    let metrics = Arc::new(HammerMetrics::new());
    let stop = Arc::new(AtomicBool::new(false));
    let mut slots: Vec<Arc<RwLock<Arc<LiveHandle>>>> = Vec::with_capacity(SLOTS);
    for i in 0..SLOTS {
        let mut r = Rng::new(seed, i as u64);
        let pool_size = 1 + (r.range(4) as u32);
        slots.push(Arc::new(RwLock::new(open_live_handle(pool_size, &metrics))));
    }

    let mut handles = Vec::new();
    for (si, slot) in slots.iter().enumerate() {
        for lane in 0..LANES_PER_SLOT {
            let slot_c = Arc::clone(slot);
            let stop_c = Arc::clone(&stop);
            let metrics_c = Arc::clone(&metrics);
            let mut rng = Rng::new(seed, 1000 + (si * LANES_PER_SLOT + lane) as u64);
            handles.push(thread::spawn(move || {
                while !stop_c.load(Ordering::Relaxed) {
                    let live = Arc::clone(&slot_c.read().unwrap_or_else(|e| e.into_inner()));
                    run_chaos_step(&live, &mut rng, &metrics_c);
                }
            }));
        }

        // Churn thread: periodically replaces and closes the live handle,
        // or replaces immediately when a panic poisoned it.
        let slot_c = Arc::clone(slot);
        let stop_c = Arc::clone(&stop);
        let metrics_c = Arc::clone(&metrics);
        let mut rng = Rng::new(seed, 9000 + si as u64);
        handles.push(thread::spawn(move || {
            while !stop_c.load(Ordering::Relaxed) {
                let wait_ms = 10 + rng.range(40);
                let wake_at = Instant::now() + Duration::from_millis(wait_ms);
                while Instant::now() < wake_at && !stop_c.load(Ordering::Relaxed) {
                    let poisoned = slot_c
                        .read()
                        .unwrap_or_else(|e| e.into_inner())
                        .poisoned
                        .load(Ordering::Acquire);
                    if poisoned {
                        break;
                    }
                    thread::sleep(Duration::from_millis(2));
                }
                if stop_c.load(Ordering::Relaxed) {
                    break;
                }
                let pool_size = 1 + (rng.range(4) as u32);
                let fresh = open_live_handle(pool_size, &metrics_c);
                let old = {
                    let mut w = slot_c.write().unwrap_or_else(|e| e.into_inner());
                    std::mem::replace(&mut *w, fresh)
                };
                close_live_handle(&old, &metrics_c);
            }
        }));
    }

    thread::sleep(dur);
    stop.store(true, Ordering::Release);

    for h in handles {
        if let Err(e) = h.join() {
            panic!("chaos hammer thread panicked: {e:?}");
        }
    }

    for slot in &slots {
        let live = Arc::clone(&slot.read().unwrap_or_else(|e| e.into_inner()));
        close_live_handle(&live, &metrics);
    }

    let ops = metrics.ops.load(Ordering::Relaxed);
    let opens = metrics.opens.load(Ordering::Relaxed);
    let closes = metrics.closes.load(Ordering::Relaxed);
    let echo_ok = metrics.echo_ok.load(Ordering::Relaxed);
    let poison_seen = metrics.poison_seen.load(Ordering::Relaxed);
    let corruption = metrics.corruption.load(Ordering::Relaxed);

    eprintln!(
        "rust-hammer: done ops={ops} opens={opens} closes={closes} echo_ok={echo_ok} poison_seen={poison_seen} corruption={corruption}"
    );
    assert_eq!(
        corruption, 0,
        "rust chaos hammer detected {corruption} corrupted echo payload(s); replay: GUSSET_HAMMER_SEED={seed} GUSSET_STRESS={dur:?}"
    );
    assert_eq!(
        opens, closes,
        "every opened handle must be closed (opens={opens}, closes={closes})"
    );
    assert!(
        ops > 0,
        "chaos hammer executed zero operations; replay: GUSSET_HAMMER_SEED={seed}"
    );
}
