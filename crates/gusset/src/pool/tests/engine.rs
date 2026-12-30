use super::{Must, REGISTRY_TEST_LOCK, make_pipe, read_ticket};
use crate::header::CallHeader;
use crate::pool::{
    Handle, JobResult, clear_engine_handlers, has_engine_handler, lock_recover, register_engine,
};
use std::sync::Arc;
use std::sync::atomic::{AtomicBool, Ordering};
use std::thread;

/// Opcode 0 never reaches the registry. Registering it must fail, and the
/// handler must not become the one opcode 0 actually runs.
#[test]
fn register_engine_rejects_opcode_zero() {
    let _registry = lock_recover(&REGISTRY_TEST_LOCK);
    let marker = Arc::new(AtomicBool::new(false));
    let seen = Arc::clone(&marker);
    let err = match register_engine(0, move |_ctx, _input: &[u8]| {
        seen.store(true, Ordering::Release);
        Ok(Vec::<u8>::new())
    }) {
        Ok(()) => panic!("opcode 0 was reported as registered"),
        Err(e) => e,
    };
    assert!(
        err.contains("opcode 0"),
        "refusal must name opcode 0, got: {err}"
    );

    let (r, w) = make_pipe();
    let handle = Handle::open(1, w).must("open");
    let header = CallHeader::default();
    let ticket = handle.submit(header, b"nope", 0).must("submit");
    assert_eq!(read_ticket(r), ticket);
    match handle.take(ticket).must("take") {
        JobResult::Err(err) => assert!(
            err.message.contains("no engine handler registered"),
            "opcode 0 must not run the refused handler, got: {err}"
        ),
        other => panic!("opcode 0 ran a handler: {other:?}"),
    }
    assert!(
        !marker.load(Ordering::Acquire),
        "the refused opcode-0 handler ran"
    );
    handle.close().must("close");
    // SAFETY: `r` is the read end of the pipe owned by this test.
    unsafe {
        libc::close(r);
    }
}

/// A second `register_engine` for the same opcode must not replace the first.
#[test]
fn register_engine_does_not_overwrite_an_opcode() {
    let _registry = lock_recover(&REGISTRY_TEST_LOCK);
    const OPCODE: u32 = 9301;
    // A previous run of this test in the same process (no process-per-test)
    // already holds the opcode. `clear_engine_handlers` is the documented
    // replacement, and this lock keeps that from racing other tests.
    clear_engine_handlers();
    register_engine(OPCODE, |_ctx, _input: &[u8]| Ok(vec![1u8])).must("first");
    let second = register_engine(OPCODE, |_ctx, _input: &[u8]| Ok(vec![2u8]));
    match second {
        Ok(()) => panic!("the second registration replaced the first"),
        Err(e) => assert!(e.contains("already registered"), "got: {e}"),
    }

    let (r, w) = make_pipe();
    let handle = Handle::open(1, w).must("open");
    let header = CallHeader {
        reserved: OPCODE,
        ..Default::default()
    };
    let ticket = handle.submit(header, b"x", 0).must("submit");
    assert_eq!(read_ticket(r), ticket);
    match handle.take(ticket).must("take") {
        JobResult::Ok(bytes) => assert_eq!(bytes, vec![1], "the first handler must still run"),
        other => panic!("unexpected result: {other:?}"),
    }
    handle.close().must("close");
    // SAFETY: `r` is the read end of the pipe owned by this test.
    unsafe {
        libc::close(r);
    }
}

/// Poison is per handle. The engine hook is process-global and stays
/// installed; a second handle still runs it. Clearing the hook (the
/// existing API) drops that state, and the next handle does not work
/// until the adopter registers again. The poisoned handle stays poisoned.
#[test]
fn a_panic_poisons_one_handle_and_leaves_the_global_engine() {
    let _registry = lock_recover(&REGISTRY_TEST_LOCK);
    const OPCODE: u32 = 9303;
    clear_engine_handlers();
    register_engine(OPCODE, |_ctx, input: &[u8]| {
        if input == b"poison-this-handle" {
            panic!("adopter engine fault");
        }
        Ok(input.to_vec())
    })
    .must("register");

    let (r1, w1) = make_pipe();
    let poisoned = Handle::open(1, w1).must("open poisoned");
    let header = CallHeader {
        reserved: OPCODE,
        ..Default::default()
    };
    let ticket = poisoned
        .submit(header, b"poison-this-handle", 0)
        .must("submit");
    assert_eq!(read_ticket(r1), ticket);
    assert!(
        matches!(poisoned.take(ticket).must("take"), JobResult::Panic { .. }),
        "the engine panic must come back as a panic result"
    );
    assert!(
        poisoned.is_poisoned(),
        "the panicking handle must be poisoned"
    );
    assert!(
        has_engine_handler(),
        "the process-global engine must still be installed after a handle is poisoned"
    );

    let (r2, w2) = make_pipe();
    let live = Handle::open(1, w2).must("open live");
    let ticket = live.submit(header, b"still-here", 0).must("submit live");
    assert_eq!(read_ticket(r2), ticket);
    match live.take(ticket).must("take live") {
        JobResult::Ok(bytes) => assert_eq!(bytes, b"still-here"),
        other => {
            panic!("the global engine did not survive the other handle's panic: {other:?}")
        }
    }

    clear_engine_handlers();
    assert!(
        !has_engine_handler(),
        "clear_engine_handlers must drop the hook the adopter installed"
    );
    let ticket = live.submit(header, b"again", 0).must("submit after clear");
    assert_eq!(read_ticket(r2), ticket);
    match live.take(ticket).must("take after clear") {
        JobResult::Err(err) => assert!(
            err.message.contains("no engine handler registered"),
            "the adopter must reinstall explicitly, got: {err}"
        ),
        other => panic!("cleared engine still ran: {other:?}"),
    }

    register_engine(OPCODE, |_ctx, input: &[u8]| Ok(input.to_vec())).must("reinstall");
    let ticket = live.submit(header, b"back", 0).must("submit reinstalled");
    assert_eq!(read_ticket(r2), ticket);
    match live.take(ticket).must("take reinstalled") {
        JobResult::Ok(bytes) => assert_eq!(bytes, b"back"),
        other => panic!("reinstalled engine did not run: {other:?}"),
    }
    match poisoned.submit(header, b"no", 0) {
        Err(e) => assert!(e.contains("poisoned"), "got: {e}"),
        Ok(t) => panic!("poisoned handle accepted ticket {t}"),
    }

    poisoned.close().must("close poisoned");
    live.close().must("close live");
    // SAFETY: `r1` and `r2` are the pipe read ends owned by this test.
    unsafe {
        libc::close(r1);
        libc::close(r2);
    }
}

/// `close` must return while a worker is still inside an engine that
/// ignores cancellation, and must not report that the join succeeded.
#[test]
fn close_returns_while_a_worker_ignores_cancel() {
    let _registry = lock_recover(&REGISTRY_TEST_LOCK);
    const OPCODE: u32 = 9302;
    clear_engine_handlers();
    let entered = Arc::new(AtomicBool::new(false));
    let release = Arc::new(AtomicBool::new(false));
    let entered_c = Arc::clone(&entered);
    let release_c = Arc::clone(&release);
    register_engine(OPCODE, move |_ctx, _input: &[u8]| {
        entered_c.store(true, Ordering::Release);
        while !release_c.load(Ordering::Acquire) {
            thread::sleep(std::time::Duration::from_millis(10));
        }
        Ok(Vec::<u8>::new())
    })
    .must("register");

    let (r, w) = make_pipe();
    let handle = Handle::open(1, w).must("open");
    let header = CallHeader {
        reserved: OPCODE,
        ..Default::default()
    };
    handle.submit(header, b"stuck", 0).must("submit");
    let started = std::time::Instant::now();
    while !entered.load(Ordering::Acquire) {
        assert!(
            started.elapsed() < std::time::Duration::from_secs(2),
            "the engine never started"
        );
        thread::sleep(std::time::Duration::from_millis(5));
    }

    let closing = Arc::clone(&handle);
    let (tx, rx) = std::sync::mpsc::channel();
    thread::spawn(move || {
        let _ = tx.send(closing.close_within(std::time::Duration::from_millis(200)));
    });
    let outcome = rx.recv_timeout(std::time::Duration::from_secs(2));
    // Unblock the worker even when close failed to return, so this test
    // cannot leave a thread behind for the rest of the binary.
    release.store(true, Ordering::Release);
    match outcome {
        Ok(Err(msg)) => assert!(
            msg.contains("workers still running"),
            "close must report the expired budget, got: {msg}"
        ),
        Ok(Ok(())) => panic!("close joined a worker that was still inside the engine"),
        Err(_) => panic!("close did not return within 2s; the join is unbounded"),
    }

    let settle = std::time::Instant::now();
    while handle.in_flight() != 0 && settle.elapsed() < std::time::Duration::from_secs(2) {
        thread::sleep(std::time::Duration::from_millis(10));
    }
    handle.close().must("second close");
    // SAFETY: `r` is the read end of the pipe owned by this test.
    unsafe {
        libc::close(r);
    }
}

#[test]
fn job_error_constructors_and_conversions() {
    use crate::pool::{CancelReason, JobError};

    let e1 = JobError::new(42, "budget exceeded");
    assert_eq!(e1.domain_code, 42);
    assert_eq!(e1.message, "budget exceeded");
    assert_eq!(e1.to_string(), "[42] budget exceeded");

    let e2 = JobError::code(7);
    assert_eq!(e2.domain_code, 7);
    assert!(e2.message.is_empty());
    assert_eq!(e2.to_string(), "domain error 7");

    let e3: JobError = String::from("plain").into();
    assert_eq!(e3.domain_code, 0);
    assert_eq!(e3.message, "plain");
    assert_eq!(e3.to_string(), "plain");

    let e4: JobError = "borrowed".into();
    assert_eq!(e4.domain_code, 0);
    assert_eq!(e4.message, "borrowed");

    let e5: JobError = CancelReason::Explicit.into();
    assert_eq!(e5.domain_code, 0);
    assert_eq!(e5.message, "cancelled: Explicit");
}

#[test]
fn register_typed_engine_preserves_domain_code_and_rejects_duplicates() {
    use crate::pool::{JobError, register_typed_engine};

    enum MyDomainErr {
        DivZero,
        CodeOnly,
    }
    impl From<MyDomainErr> for JobError {
        fn from(err: MyDomainErr) -> Self {
            match err {
                MyDomainErr::DivZero => JobError::new(2, "division by zero"),
                MyDomainErr::CodeOnly => JobError::code(99),
            }
        }
    }

    let _registry = lock_recover(&REGISTRY_TEST_LOCK);
    const OPCODE: u32 = 9310;
    clear_engine_handlers();

    assert!(
        register_typed_engine(0, |_ctx, _in: &[u8]| -> Result<Vec<u8>, MyDomainErr> {
            Ok(Vec::new())
        })
        .is_err()
    );

    register_typed_engine(
        OPCODE,
        |_ctx, input: &[u8]| -> Result<Vec<u8>, MyDomainErr> {
            match input.first().copied() {
                Some(1) => Err(MyDomainErr::DivZero),
                Some(2) => Err(MyDomainErr::CodeOnly),
                _ => Ok(input.to_vec()),
            }
        },
    )
    .must("register typed");

    assert!(
        register_typed_engine(OPCODE, |_ctx, _in: &[u8]| -> Result<Vec<u8>, JobError> {
            Ok(Vec::new())
        })
        .is_err()
    );

    let (r, w) = make_pipe();
    let handle = Handle::open(1, w).must("open");
    let header = CallHeader {
        reserved: OPCODE,
        ..Default::default()
    };

    let t1 = handle.submit(header, &[1], 0).must("submit 1");
    assert_eq!(read_ticket(r), t1);
    match handle.take(t1).must("take 1") {
        JobResult::Err(err) => assert_eq!(err, JobError::new(2, "division by zero")),
        other => panic!("unexpected result: {other:?}"),
    }

    let t2 = handle.submit(header, &[2], 0).must("submit 2");
    assert_eq!(read_ticket(r), t2);
    match handle.take(t2).must("take 2") {
        JobResult::Err(err) => assert_eq!(err, JobError::code(99)),
        other => panic!("unexpected result: {other:?}"),
    }

    handle.close().must("close");
    clear_engine_handlers();
    // SAFETY: `r` is the read end of the pipe owned by this test.
    unsafe {
        libc::close(r);
    }
}

/// A panicking turn poisons its handle and clears handle-scoped continuations
/// (I2). Even when multiple stored continuations panic in `Drop`, the worker
/// must survive, deliver the `JobResult::Panic` completion so Go's waiter
/// permit never strands (I4), and preserve the original engine panic location
/// rather than a swallowed continuation destructor's location.
#[test]
fn engine_panic_poisons_handle_with_panicking_continuations_preserving_i2_i4_and_location() {
    use crate::continuation::{Continuation, TurnOutput};
    use crate::header::JobContext;
    use std::sync::atomic::AtomicUsize;

    struct PanicDropContinuation {
        drops: Arc<AtomicUsize>,
    }

    impl Drop for PanicDropContinuation {
        fn drop(&mut self) {
            self.drops.fetch_add(1, Ordering::SeqCst);
            panic!("stored continuation destructor exploded");
        }
    }

    impl Continuation for PanicDropContinuation {
        fn resume(self: Box<Self>, _ctx: &JobContext, _input: &[u8]) -> Result<TurnOutput, String> {
            Ok(TurnOutput::Final(crate::pool::JobOutput::Bytes(Vec::new())))
        }
    }

    let _registry = lock_recover(&REGISTRY_TEST_LOCK);
    const OPCODE: u32 = 9305;
    clear_engine_handlers();

    let expected_line = Arc::new(AtomicUsize::new(0));
    let expected_line_c = Arc::clone(&expected_line);
    register_engine(
        OPCODE,
        move |_ctx, _input: &[u8]| -> Result<Vec<u8>, String> {
            expected_line_c.store((line!() + 1) as usize, Ordering::Release);
            panic!("engine turn exploded");
        },
    )
    .must("register");

    let (r, w) = make_pipe();
    let handle = Handle::open(1, w).must("open");

    let drops = Arc::new(AtomicUsize::new(0));
    for _ in 0..2 {
        handle
            .continuations()
            .insert(
                Box::new(PanicDropContinuation {
                    drops: Arc::clone(&drops),
                }),
                None,
            )
            .must("insert continuation");
    }
    assert_eq!(handle.continuations().len(), 2);

    let header = CallHeader {
        reserved: OPCODE,
        ..Default::default()
    };
    let ticket = handle.submit(header, b"boom", 0).must("submit");

    // I4: Worker survived panicking continuation drops and delivered the ticket.
    assert_eq!(read_ticket(r), ticket);
    match handle.take(ticket).must("take") {
        JobResult::Panic { msg, file, line } => {
            assert!(
                msg.contains("engine turn exploded"),
                "unexpected panic message: {msg}"
            );
            let want_line = expected_line.load(Ordering::Acquire) as u32;
            assert_eq!(
                line, want_line,
                "original engine panic line was clobbered by continuation drop panic"
            );
            assert!(
                file.is_some_and(|f| f.ends_with("engine.rs")),
                "unexpected panic file: {file:?}"
            );
        }
        other => panic!("expected JobResult::Panic, got: {other:?}"),
    }

    // I2: Handle is poisoned and every stored continuation was dropped.
    assert!(handle.is_poisoned(), "handle must be poisoned after panic");
    assert_eq!(
        drops.load(Ordering::SeqCst),
        2,
        "all stored continuations must be dropped on poison"
    );
    assert!(handle.continuations().is_empty());
    assert!(
        handle.submit(header, b"after-poison", 0).is_err(),
        "poisoned handle must refuse subsequent submissions"
    );

    handle.close().must("close");
    clear_engine_handlers();
    // SAFETY: `r` is the read end of the pipe owned by this test.
    unsafe {
        libc::close(r);
    }
}

/// A stored continuation's destructor that panics inside an ordinary job is a
/// caught panic like any other: the job reports it and the handle is poisoned
/// (I2). Reporting success left the handle in use after engine state failed to
/// tear down. Closing the handle has no job to report to, so it logs instead.
#[test]
fn a_destructor_panic_in_an_ordinary_job_poisons_the_handle() {
    use crate::continuation::{
        Continuation, FRAME_REQ_CALL, FRAME_REQ_CANCEL, FRAME_REQ_RESUME, TurnOutput,
        dispatch_framed,
    };
    use crate::header::JobContext;
    use crate::pool::JobOutput;
    use std::time::Duration;

    /// Panics with its message when dropped; an empty one drops quietly.
    struct Exploding(&'static str);
    impl Drop for Exploding {
        fn drop(&mut self) {
            if !self.0.is_empty() {
                panic!("{}", self.0);
            }
        }
    }
    impl Continuation for Exploding {
        fn resume(self: Box<Self>, _ctx: &JobContext, _input: &[u8]) -> Result<TurnOutput, String> {
            Ok(TurnOutput::Final(JobOutput::Bytes(Vec::new())))
        }
    }

    let _registry = lock_recover(&REGISTRY_TEST_LOCK);
    const OPCODE: u32 = 9306;
    const IN_JOB: &str = "ordinary-job destructor exploded";
    const ON_CLOSE: &str = "close-time destructor exploded";
    const YIELD: u8 = 1;
    const CLEAR: u8 = 2;
    clear_engine_handlers();
    register_engine(OPCODE, |ctx, input: &[u8]| {
        dispatch_framed(ctx, input, |ctx, fn_id, _args| {
            if fn_id == CLEAR {
                ctx.continuations().clear();
                return Ok(TurnOutput::Final(JobOutput::Bytes(Vec::new())));
            }
            Ok(TurnOutput::Chunk {
                bytes: Vec::new(),
                next: Box::new(Exploding(IN_JOB)),
            })
        })
    })
    .must("register");
    let header = CallHeader {
        reserved: OPCODE,
        ..Default::default()
    };

    // (name, message and number of the entries stored first, their TTL, input).
    // Only the refused state panics at the cap: 256 more would only cost Miri time.
    let expired = Some(Duration::from_nanos(1));
    let resume_1 = [FRAME_REQ_RESUME, 0, 0, 0, 0, 0, 0, 0, 1, 0, 0, 0, 0];
    type Case<'a> = (&'a str, &'static str, usize, Option<Duration>, &'a [u8]);
    let cases: [Case<'_>; 5] = [
        (
            "cancel",
            IN_JOB,
            1,
            None,
            &[FRAME_REQ_CANCEL, 0, 0, 0, 0, 0, 0, 0, 1],
        ),
        ("expired resume", IN_JOB, 1, expired, &resume_1),
        (
            "prune on insert",
            IN_JOB,
            1,
            expired,
            &[FRAME_REQ_CALL, YIELD],
        ),
        (
            "refused insert",
            "",
            crate::continuation::DEFAULT_MAX_CONTINUATIONS,
            None,
            &[FRAME_REQ_CALL, YIELD],
        ),
        ("clear", IN_JOB, 2, None, &[FRAME_REQ_CALL, CLEAR]),
    ];
    for (what, stored, fill, ttl, input) in cases {
        let (r, w) = make_pipe();
        let handle = Handle::open(1, w).must("open");
        for _ in 0..fill {
            handle
                .continuations()
                .insert(Box::new(Exploding(stored)), ttl)
                .must("insert");
        }
        thread::sleep(Duration::from_millis(1));

        let ticket = handle.submit(header, input, 0).must("submit");
        assert_eq!(read_ticket(r), ticket, "{what}");
        match handle.take(ticket).must("take") {
            JobResult::Panic { msg, file, line } => {
                assert_eq!(msg, IN_JOB, "{what}");
                assert!(
                    file.is_some_and(|f| f.ends_with("engine.rs")) && line > 0,
                    "{what}: location {file:?}:{line}"
                );
            }
            other => panic!("{what}: a destructor panic was reported as {other:?}"),
        }
        assert!(handle.is_poisoned(), "{what}: the handle must be poisoned");
        assert!(handle.submit(header, input, 0).is_err(), "{what}");
        assert!(handle.continuations().is_empty(), "{what}");
        handle.close().must("close");
        // SAFETY: `r` is the read end of the pipe owned by this test.
        unsafe {
            libc::close(r);
        }
    }

    let (r, w) = make_pipe();
    let handle = Handle::open(1, w).must("open");
    handle
        .continuations()
        .insert(Box::new(Exploding(ON_CLOSE)), None)
        .must("insert");
    let _drain = lock_recover(&crate::ffi::LOG_RING_DRAIN_LOCK);
    handle.close().must("close with a panicking destructor");
    assert!(handle.continuations().is_empty());
    let mut buf = vec![0u8; 65536];
    let mut written = 0usize;
    // SAFETY: `buf` is writable for `buf.len()` bytes, `written` is a valid out pointer.
    unsafe { crate::ffi::gusset_drain_logs(buf.as_mut_ptr(), buf.len(), &mut written) };
    let logs = String::from_utf8_lossy(&buf[..written]);
    assert!(
        logs.lines()
            .any(|l| l.contains(ON_CLOSE) && l.contains("engine.rs:")),
        "the discarded destructor panic was not logged: {logs:?}"
    );
    clear_engine_handlers();
    // SAFETY: `r` is the read end of the pipe owned by this test.
    unsafe {
        libc::close(r);
    }
}
