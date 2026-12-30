//! Dispatch cost of the diagnostic engine versus a registered handler.
//!
//! Two comparisons, both through the public pool API (no new C export, and this
//! binary is not a staticlib):
//!
//! * opcode 0 on the diagnostic engine versus opcode 0 on a handler registered
//!   with [`set_engine_handler`]. [`register_engine`] refuses opcode 0 because
//!   dispatch never consults the registry for it.
//! * opcode 0 on the diagnostic engine versus a nonzero opcode registered with
//!   [`register_engine`]. A fourth arm, opcode 0 on the diagnostic engine while
//!   a nonzero opcode is registered, is the control for it: it separates "the
//!   registry being non-empty slows opcode 0" from "the registry lookup costs
//!   something".
//!
//! # Interleaving
//!
//! The arms run in rounds, not one after another. Every round runs each arm
//! once, and the order alternates by round (odd rounds as listed, even rounds
//! reversed: ABBA), so a clock ramp or load that arrives mid-run cannot land
//! only on the arm that always runs last. A discarded round 0 comes first, for
//! the frequency ramp. `common::MIN_ROUNDS` is a floor, not a default: benchstat will
//! not quote a confidence interval below 6 samples, and fewer rounds than this
//! cannot tell an order effect from a difference between arms.
//!
//! # Output
//!
//! One `BenchmarkDispatch/<arm>  <iterations>  <value> ns/op` line per round per
//! arm, which is the shape benchstat reads and `tools/internal/benchfile`
//! parses. The lines are grouped by arm, not in execution order: benchfile
//! rejects an arm that resumes after another one, because that is how two
//! processes writing one file looks. The execution order is kept in
//! `# gusset-bench-rust-round-N:` comment lines instead.
//!
//! ```text
//! cargo bench -p gusset --bench dispatch                  # 10 rounds
//! cargo bench -p gusset --bench dispatch -- --rounds 20
//! ```
//!
//! Record it through `bench/record.sh` (`make bench-dispatch`), not by hand:
//! the recorder refuses a loaded or shared machine and stamps the file.

mod common;

use common::parse_args;
use gusset::header::{
    CallHeader, GUSSET_FLAG_DIAGNOSTIC_ENGINE, GUSSET_FLAG_INLINE_COMPLETION, JobContext,
};
use gusset::pool::{Handle, INLINE_RECORD_FLAG};
use gusset::{clear_engine_handlers, register_engine, set_engine_handler};
use std::sync::{Arc, Barrier};
use std::thread;
use std::time::{Duration, Instant};

/// Round-trips timed per sample, unless `--iters` overrides it.
const DEFAULT_ITERS: u32 = 5000;

/// The nonzero opcode the registry arms install.
const NONZERO_OPCODE: u32 = 7;

/// Concurrent worker counts, matching `benches/alloc_counters.rs`.
const WORKER_COUNTS: [usize; 4] = [1, 2, 4, 8];

struct Lane {
    handle: Arc<Handle>,
    read_fd: i32,
}

fn fail(msg: &str) -> ! {
    common::fail("dispatch", msg)
}

fn open_pipe() -> (i32, i32) {
    let mut fds = [0i32; 2];
    // SAFETY: pipe(2) writes two open descriptors into this array.
    let rc = unsafe { libc::pipe(fds.as_mut_ptr()) };
    if rc != 0 {
        fail("pipe failed");
    }
    // SAFETY: fds[0] is a read end this process just created.
    let flags = unsafe { libc::fcntl(fds[0], libc::F_GETFL) };
    if flags < 0 {
        fail("fcntl F_GETFL failed");
    }
    // SAFETY: same descriptor; only O_NONBLOCK is added.
    let set = unsafe { libc::fcntl(fds[0], libc::F_SETFL, flags | libc::O_NONBLOCK) };
    if set < 0 {
        fail("fcntl O_NONBLOCK failed");
    }
    (fds[0], fds[1])
}

fn read_full(fd: i32, buf: &mut [u8]) -> bool {
    let mut got = 0usize;
    let mut spins = 0u32;
    while got < buf.len() {
        // SAFETY: `buf[got..]` is a valid writable slice and `fd` is the pipe read end.
        let n = unsafe {
            libc::read(
                fd,
                buf[got..].as_mut_ptr().cast::<libc::c_void>(),
                buf.len() - got,
            )
        };
        if n > 0 {
            got += n as usize;
            spins = 0;
            continue;
        }
        if n == 0 {
            return false;
        }
        let err = std::io::Error::last_os_error().raw_os_error();
        if err == Some(libc::EINTR) || err == Some(libc::EAGAIN) || err == Some(libc::EWOULDBLOCK) {
            spins = spins.saturating_add(1);
            if spins > 100_000_000 {
                return false;
            }
            std::hint::spin_loop();
            continue;
        }
        return false;
    }
    true
}

fn drain_one(h: &Handle, fd: i32, ticket: u64) {
    let mut word = [0u8; 8];
    if !read_full(fd, &mut word) {
        fail("completion read failed");
    }
    let first = u64::from_ne_bytes(word);
    if first & INLINE_RECORD_FLAG == 0 {
        if first != ticket {
            fail("bare ticket mismatch");
        }
        if let Err(err) = h.take(ticket) {
            fail(&err);
        }
        return;
    }
    if first & !INLINE_RECORD_FLAG != ticket {
        fail("inline ticket mismatch");
    }
    if !read_full(fd, &mut word) {
        fail("inline length read failed");
    }
    let len = u64::from_ne_bytes(word) as usize;
    if len != 1 {
        fail("expected a 1-byte echo");
    }
    let mut body = [0u8; 8];
    if !read_full(fd, &mut body) {
        fail("inline body read failed");
    }
    if body[0] != 0 {
        fail("echo mismatch");
    }
}

fn echo(_ctx: &JobContext, input: &[u8]) -> Result<Vec<u8>, String> {
    Ok(input.to_vec())
}

fn time_roundtrips(h: &Handle, fd: i32, header: CallHeader, iters: u32) -> Duration {
    let payload = [0u8];
    for _ in 0..32 {
        let ticket = match h.submit(header, &payload, 0) {
            Ok(ticket) => ticket,
            Err(err) => fail(&err),
        };
        drain_one(h, fd, ticket);
    }
    let started = Instant::now();
    for _ in 0..iters {
        let ticket = match h.submit(header, &payload, 0) {
            Ok(ticket) => ticket,
            Err(err) => fail(&err),
        };
        drain_one(h, fd, ticket);
    }
    started.elapsed()
}

/// Wall time for `lanes.len()` concurrent workers to each complete `iters`
/// round-trips, from the moment every lane has warmed up until the last one
/// finishes. Matches the barrier pattern in `benches/alloc_counters.rs`.
fn time_concurrent_roundtrips(lanes: &[Lane], header: CallHeader, iters: u32) -> Duration {
    let payload = [0u8];
    let start = Barrier::new(lanes.len() + 1);
    thread::scope(|scope| {
        let callers: Vec<_> = lanes
            .iter()
            .map(|lane| {
                scope.spawn(|| {
                    for _ in 0..32 {
                        let ticket = match lane.handle.submit(header, &payload, 0) {
                            Ok(ticket) => ticket,
                            Err(err) => fail(&err),
                        };
                        drain_one(&lane.handle, lane.read_fd, ticket);
                    }
                    start.wait();
                    for _ in 0..iters {
                        let ticket = match lane.handle.submit(header, &payload, 0) {
                            Ok(ticket) => ticket,
                            Err(err) => fail(&err),
                        };
                        drain_one(&lane.handle, lane.read_fd, ticket);
                    }
                })
            })
            .collect();
        start.wait();
        let started = Instant::now();
        for caller in callers {
            if caller.join().is_err() {
                fail("a dispatch caller thread panicked");
            }
        }
        started.elapsed()
    })
}

/// One measured configuration. Each arm installs the engine state it needs from
/// scratch (the registries are process-global and dispatch prefers a registered
/// engine to the diagnostic flag), so an arm cannot inherit what the arm before
/// it left behind.
#[derive(Clone, Copy)]
enum Arm {
    DiagnosticOpcode0,
    RegisteredOpcode0,
    DiagnosticOpcode0RegistryLoaded,
    RegisteredNonzero,
    RegisteredOpcode0Workers(usize),
    RegisteredNonzeroWorkers(usize),
}

fn build_arms() -> Vec<Arm> {
    let mut arms = vec![
        Arm::DiagnosticOpcode0,
        Arm::RegisteredOpcode0,
        Arm::DiagnosticOpcode0RegistryLoaded,
        Arm::RegisteredNonzero,
    ];
    for workers in WORKER_COUNTS {
        arms.push(Arm::RegisteredOpcode0Workers(workers));
    }
    for workers in WORKER_COUNTS {
        arms.push(Arm::RegisteredNonzeroWorkers(workers));
    }
    arms
}

impl Arm {
    fn name(self) -> String {
        match self {
            Arm::DiagnosticOpcode0 => "diagnostic_opcode0".to_owned(),
            Arm::RegisteredOpcode0 => "registered_opcode0".to_owned(),
            Arm::DiagnosticOpcode0RegistryLoaded => "diagnostic_opcode0_registry_loaded".to_owned(),
            Arm::RegisteredNonzero => "registered_nonzero".to_owned(),
            Arm::RegisteredOpcode0Workers(n) => format!("registered_opcode0_workers_{n}"),
            Arm::RegisteredNonzeroWorkers(n) => format!("registered_nonzero_workers_{n}"),
        }
    }

    /// Leaves exactly this arm's engines installed.
    fn install(self) {
        clear_engine_handlers();
        match self {
            Arm::DiagnosticOpcode0 => {}
            Arm::RegisteredOpcode0 | Arm::RegisteredOpcode0Workers(_) => set_engine_handler(echo),
            Arm::DiagnosticOpcode0RegistryLoaded
            | Arm::RegisteredNonzero
            | Arm::RegisteredNonzeroWorkers(_) => {
                if let Err(err) = register_engine(NONZERO_OPCODE, echo) {
                    fail(&err);
                }
            }
        }
    }

    fn header(self) -> CallHeader {
        let inline = GUSSET_FLAG_INLINE_COMPLETION;
        match self {
            // The diagnostic flag is what routes opcode 0 to the built-in engine;
            // a registered global handler would win over it, which is why
            // `install` clears the registries first.
            Arm::DiagnosticOpcode0 | Arm::DiagnosticOpcode0RegistryLoaded => CallHeader {
                flags: GUSSET_FLAG_DIAGNOSTIC_ENGINE | inline,
                ..CallHeader::default()
            },
            Arm::RegisteredOpcode0 | Arm::RegisteredOpcode0Workers(_) => CallHeader {
                flags: inline,
                ..CallHeader::default()
            },
            Arm::RegisteredNonzero | Arm::RegisteredNonzeroWorkers(_) => CallHeader {
                flags: inline,
                reserved: NONZERO_OPCODE,
                ..CallHeader::default()
            },
        }
    }

    fn concurrent_workers(self) -> Option<usize> {
        match self {
            Arm::RegisteredOpcode0Workers(n) | Arm::RegisteredNonzeroWorkers(n) => Some(n),
            Arm::DiagnosticOpcode0
            | Arm::RegisteredOpcode0
            | Arm::DiagnosticOpcode0RegistryLoaded
            | Arm::RegisteredNonzero => None,
        }
    }
}

fn main() {
    let cfg = parse_args("dispatch", DEFAULT_ITERS);
    let max_workers = WORKER_COUNTS.iter().copied().max().unwrap_or(1);
    let mut lanes = Vec::with_capacity(max_workers);
    for _ in 0..max_workers {
        let (read_fd, write_fd) = open_pipe();
        let handle = match Handle::open(1, write_fd) {
            Ok(handle) => handle,
            Err(err) => fail(&err),
        };
        lanes.push(Lane { handle, read_fd });
    }

    let arms = build_arms();
    let output = common::run_interleaved(
        &cfg,
        &arms,
        |arm| arm.name(),
        |arm, iters| {
            arm.install();
            let header = arm.header();
            match arm.concurrent_workers() {
                Some(workers) => time_concurrent_roundtrips(&lanes[..workers], header, iters),
                None => time_roundtrips(&lanes[0].handle, lanes[0].read_fd, header, iters),
            }
        },
    );
    clear_engine_handlers();

    for lane in lanes {
        if let Err(err) = lane.handle.close() {
            fail(&err);
        }
        // SAFETY: lane.read_fd is the pipe read end from open_pipe, still open.
        unsafe {
            libc::close(lane.read_fd);
        }
    }

    output.print_results("BenchmarkDispatch");
}
