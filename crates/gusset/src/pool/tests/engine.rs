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

/// Steady-state `default_dispatch` calls must serve both opcode 0 and nonzero
/// opcodes from the thread-local snapshot without reacquiring the global lock.
#[test]
fn default_dispatch_acquires_no_lock_after_warmup() {
    use crate::header::JobContext;
    use crate::pool::engine::dispatch_lock_acquisitions;
    use crate::pool::{JobOutput, default_dispatch, set_engine_handler};

    let _registry = lock_recover(&REGISTRY_TEST_LOCK);
    const OPCODE: u32 = 9320;
    clear_engine_handlers();
    set_engine_handler(|_ctx, input: &[u8]| Ok(input.to_vec()));
    register_engine(OPCODE, |_ctx, input: &[u8]| Ok(input.to_vec())).must("register");

    let cancel = Arc::new(AtomicBool::new(false));
    let global_ctx = JobContext::new(CallHeader::default(), Arc::clone(&cancel));
    let opcode_ctx = JobContext::new(
        CallHeader {
            reserved: OPCODE,
            ..Default::default()
        },
        cancel,
    );

    // Warm up this thread's TLS cache once.
    match default_dispatch(&global_ctx, b"warm").must("warm global") {
        JobOutput::Bytes(b) => assert_eq!(b, b"warm"),
        other => panic!("unexpected warm output: {other:?}"),
    }

    let before = dispatch_lock_acquisitions();
    for _ in 0..256 {
        match default_dispatch(&global_ctx, b"g").must("steady global") {
            JobOutput::Bytes(b) => assert_eq!(b, b"g"),
            other => panic!("unexpected global output: {other:?}"),
        }
        match default_dispatch(&opcode_ctx, b"o").must("steady opcode") {
            JobOutput::Bytes(b) => assert_eq!(b, b"o"),
            other => panic!("unexpected opcode output: {other:?}"),
        }
    }
    let after = dispatch_lock_acquisitions();
    assert_eq!(
        after,
        before,
        "steady-state default_dispatch must not reacquire the global engine lock \
         (saw {} acquisitions across 512 calls)",
        after - before
    );

    // Also verify zero lock acquisitions on a real pool worker thread after warm-up.
    clear_engine_handlers();
    const WORKER_OPCODE: u32 = 9321;
    register_engine(WORKER_OPCODE, |_ctx, _input: &[u8]| {
        Ok(dispatch_lock_acquisitions().to_le_bytes().to_vec())
    })
    .must("register worker probe");

    let (r, w) = make_pipe();
    let handle = Handle::open(1, w).must("open");
    let header = CallHeader {
        reserved: WORKER_OPCODE,
        ..Default::default()
    };

    let read_acquisitions = |h: &Handle| -> u64 {
        let ticket = h.submit(header, b"", 0).must("submit");
        assert_eq!(read_ticket(r), ticket);
        match h.take(ticket).must("take") {
            JobResult::Ok(bytes) => {
                assert_eq!(bytes.len(), 8);
                let mut arr = [0u8; 8];
                arr.copy_from_slice(&bytes);
                u64::from_le_bytes(arr)
            }
            other => panic!("unexpected worker result: {other:?}"),
        }
    };

    let worker_warm = read_acquisitions(&handle);
    for _ in 0..32 {
        assert_eq!(
            read_acquisitions(&handle),
            worker_warm,
            "worker thread reacquired the global engine lock after warm-up"
        );
    }

    handle.close().must("close");
    clear_engine_handlers();
    // SAFETY: `r` is the read end of the pipe owned by this test.
    unsafe {
        libc::close(r);
    }
}

/// Re-entrant calls to `default_dispatch` from inside a handler must not panic
/// with a `RefCell` borrow error, even if the outer handler mutates the engine
/// table before dispatching again.
#[test]
fn default_dispatch_reentrant_call_does_not_panic() {
    use crate::header::JobContext;
    use crate::pool::{JobOutput, default_dispatch, set_engine_handler};

    let _registry = lock_recover(&REGISTRY_TEST_LOCK);
    const OUTER_OPCODE: u32 = 9322;
    const INNER_OPCODE: u32 = 9323;
    const MUTATING_OPCODE: u32 = 9324;
    clear_engine_handlers();

    register_engine(INNER_OPCODE, |_ctx, input: &[u8]| {
        let mut out = b"inner:".to_vec();
        out.extend_from_slice(input);
        Ok(out)
    })
    .must("register inner");

    register_engine(OUTER_OPCODE, |_ctx, input: &[u8]| {
        let inner_ctx = JobContext::new(
            CallHeader {
                reserved: INNER_OPCODE,
                ..Default::default()
            },
            Arc::new(AtomicBool::new(false)),
        );
        match default_dispatch(&inner_ctx, input) {
            Ok(JobOutput::Bytes(bytes)) => Ok(bytes),
            Ok(other) => Err(format!("unexpected inner output: {other:?}")),
            Err(err) => Err(err.message),
        }
    })
    .must("register outer");

    register_engine(MUTATING_OPCODE, |_ctx, input: &[u8]| {
        // Trigger a generation bump and TLS cache refresh while an outer
        // dispatch is active on the same thread.
        set_engine_handler(|_c, inp: &[u8]| {
            let mut out = b"replaced:".to_vec();
            out.extend_from_slice(inp);
            Ok(out)
        });
        let global_ctx = JobContext::new(CallHeader::default(), Arc::new(AtomicBool::new(false)));
        match default_dispatch(&global_ctx, input) {
            Ok(JobOutput::Bytes(bytes)) => Ok(bytes),
            Ok(other) => Err(format!("unexpected global output: {other:?}")),
            Err(err) => Err(err.message),
        }
    })
    .must("register mutating");

    let outer_ctx = JobContext::new(
        CallHeader {
            reserved: OUTER_OPCODE,
            ..Default::default()
        },
        Arc::new(AtomicBool::new(false)),
    );
    match default_dispatch(&outer_ctx, b"ping").must("reentrant steady") {
        JobOutput::Bytes(b) => assert_eq!(b, b"inner:ping"),
        other => panic!("unexpected outer output: {other:?}"),
    }

    let mutating_ctx = JobContext::new(
        CallHeader {
            reserved: MUTATING_OPCODE,
            ..Default::default()
        },
        Arc::new(AtomicBool::new(false)),
    );
    match default_dispatch(&mutating_ctx, b"pong").must("reentrant mutating") {
        JobOutput::Bytes(b) => assert_eq!(b, b"replaced:pong"),
        other => panic!("unexpected mutating output: {other:?}"),
    }

    clear_engine_handlers();
}

/// `clear_engine_handlers` must invalidate the thread-local snapshot so the
/// very next `default_dispatch` refuses both opcode 0 and nonzero opcodes.
#[test]
fn clear_engine_handlers_invalidates_tls_cached_handlers() {
    use crate::header::JobContext;
    use crate::pool::engine::dispatch_lock_acquisitions;
    use crate::pool::{JobOutput, default_dispatch, set_engine_handler};

    let _registry = lock_recover(&REGISTRY_TEST_LOCK);
    const OPCODE: u32 = 9325;
    clear_engine_handlers();
    set_engine_handler(|_ctx, input: &[u8]| Ok(input.to_vec()));
    register_engine(OPCODE, |_ctx, input: &[u8]| Ok(input.to_vec())).must("register");

    let cancel = Arc::new(AtomicBool::new(false));
    let global_ctx = JobContext::new(CallHeader::default(), Arc::clone(&cancel));
    let opcode_ctx = JobContext::new(
        CallHeader {
            reserved: OPCODE,
            ..Default::default()
        },
        cancel,
    );

    // Populate the current thread's TLS cache with both handlers.
    assert!(matches!(
        default_dispatch(&global_ctx, b"ok").must("global before clear"),
        JobOutput::Bytes(ref b) if b == b"ok"
    ));
    assert!(matches!(
        default_dispatch(&opcode_ctx, b"ok").must("opcode before clear"),
        JobOutput::Bytes(ref b) if b == b"ok"
    ));

    let before_clear = dispatch_lock_acquisitions();
    clear_engine_handlers();

    // The very next call must see the bumped generation, refresh once, and fail closed.
    match default_dispatch(&global_ctx, b"gone") {
        Err(err) => assert!(
            err.message.contains("no engine handler registered"),
            "expected refusal for cleared global handler, got: {err}"
        ),
        Ok(other) => panic!("cleared global handler still ran from TLS cache: {other:?}"),
    }
    let after_first = dispatch_lock_acquisitions();
    assert_eq!(
        after_first,
        before_clear + 1,
        "clearing handlers must trigger exactly one TLS cache refresh"
    );

    // Subsequent call for the cleared nonzero opcode uses the refreshed empty snapshot.
    match default_dispatch(&opcode_ctx, b"gone") {
        Err(err) => assert!(
            err.message.contains("no engine handler registered"),
            "expected refusal for cleared opcode handler, got: {err}"
        ),
        Ok(other) => panic!("cleared opcode handler still ran from TLS cache: {other:?}"),
    }
    assert_eq!(
        dispatch_lock_acquisitions(),
        after_first,
        "second call after clear must reuse the refreshed empty snapshot"
    );
}
