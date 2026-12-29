//! Steady-state `ffi_guard_code` fast-path latency before and after 256 Gusset
//! and 256 non-Gusset lifetime panics.
//!
//! # Interleaving
//!
//! Uses `common::run_interleaved` (ABBA ordering across `common::MIN_ROUNDS` = 10
//! rounds with a discarded round 0 warmup) to compare:
//! - `fresh`: baseline `ffi_guard_code` fast-path calls.
//! - `cleared256`: `ffi_guard_code` after 256 guarded Gusset panics on spawned threads.
//! - `occupied256`: `ffi_guard_code` after 256 non-Gusset panics on spawned threads.
//!
//! ```text
//! cargo bench -p gusset --bench panic_guard                  # 10 rounds
//! cargo bench -p gusset --bench panic_guard -- --rounds 20
//! ```

#![allow(unsafe_code)]

mod common;

use common::parse_args;
use gusset::ffi::guard::{FfiError, ffi_guard_code, install_panic_hook, panic_location_count};
use gusset::ffi::gusset_status_free;
use gusset::ffi::status::{FFI_PANIC, FfiStatus};
use std::hint::black_box;
use std::thread;
use std::time::{Duration, Instant};

/// `ffi_guard_code` calls timed per sample, unless `--iters` overrides it.
const DEFAULT_ITERS: u32 = 500_000;

/// Number of panics triggered to exercise steady-state behavior beyond the
/// former 256-slot global table capacity.
const PANIC_COUNT: usize = 256;

#[derive(Clone, Copy)]
enum Arm {
    Fresh,
    Cleared256,
    Occupied256,
}

impl Arm {
    fn name(self) -> &'static str {
        match self {
            Self::Fresh => "fresh",
            Self::Cleared256 => "cleared256",
            Self::Occupied256 => "occupied256",
        }
    }
}

const ARMS: [Arm; 3] = [Arm::Fresh, Arm::Cleared256, Arm::Occupied256];

fn fail(msg: &str) -> ! {
    common::fail("panic_guard", msg)
}

fn trigger_gusset_panics(count: usize) {
    for _ in 0..count {
        let handle = thread::spawn(|| {
            let mut st = FfiStatus::ok();
            // SAFETY: `&mut st` is a valid, writable stack `FfiStatus`.
            let rc: Result<(), i32> = unsafe {
                ffi_guard_code(&mut st, || -> Result<(), FfiError> {
                    panic!("steady-state gusset panic");
                })
            };
            if rc != Err(FFI_PANIC) {
                fail("expected FFI_PANIC from guarded panic");
            }
            // SAFETY: `st` was populated by `ffi_guard_code` and is freed once here.
            unsafe { gusset_status_free(&mut st) };
        });
        if handle.join().is_err() {
            fail("gusset panic seeder thread failed");
        }
    }
}

fn trigger_non_gusset_panics(count: usize) {
    for _ in 0..count {
        let handle = thread::spawn(|| {
            let _ = std::panic::catch_unwind(|| {
                panic!("steady-state non-gusset panic");
            });
        });
        if handle.join().is_err() {
            fail("non-gusset panic seeder thread failed");
        }
    }
}

fn time_guard_fast_path(arm: Arm, iters: u32) -> Duration {
    match arm {
        Arm::Fresh => {}
        Arm::Cleared256 => trigger_gusset_panics(PANIC_COUNT),
        Arm::Occupied256 => {
            trigger_non_gusset_panics(PANIC_COUNT);
            if panic_location_count() != 0 {
                fail("non-Gusset panics left active panic_location_count > 0");
            }
        }
    }

    let mut st = FfiStatus::ok();
    let started = Instant::now();
    for i in 0..iters {
        // SAFETY: `&mut st` is a valid, writable stack `FfiStatus`; the Ok path
        // allocates no message so no `gusset_status_free` is needed.
        let res = unsafe { ffi_guard_code(&mut st, || Ok(black_box(i))) };
        if res.is_err() {
            fail("ffi_guard_code returned unexpected error");
        }
    }
    started.elapsed()
}

fn main() {
    install_panic_hook();
    // Silence stderr panic output from the 256 non-Gusset panics in the bench
    // binary? No — `install_panic_hook` chains `previous`, which is the default
    // hook; keep stdout clean for `benchfile` output while letting stderr be
    // redirected by the caller if desired.
    let cfg = parse_args("panic_guard", DEFAULT_ITERS);
    let output = common::run_interleaved(
        &cfg,
        &ARMS,
        |arm| arm.name(),
        |&arm, iters| time_guard_fast_path(arm, iters),
    );
    output.print_results("BenchmarkPanicGuard");
}
