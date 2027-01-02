//! End-to-end verification of the process-global thread-local batching slot
//! (`THREAD_SLOT` + `BATCHED`) across OS thread exits and cross-thread
//! alloc/free pairs.
//!
//! Separate binary: the counters are process-global, so running in isolation
//! guarantees no sibling test mutates `live_bytes` or `alloc_count` concurrently.

use gusset::alloc::{count_buffer_alloc, count_buffer_dealloc, get_alloc_stats, host_live_bytes};
use std::sync::Barrier;

#[test]
fn global_tls_slot_batches_flushes_on_exit_and_drains_cross_thread_deficits() {
    let base = get_alloc_stats();
    assert_eq!(host_live_bytes(), base.live_bytes);

    // 1. Sub-threshold allocation on a spawned thread is immediately visible
    //    to readers via slot folding and persists after thread exit (`SlotGuard::drop`).
    let alloc_done = Barrier::new(2);
    let read_done = Barrier::new(2);
    std::thread::scope(|scope| {
        let producer = scope.spawn(|| {
            count_buffer_alloc(128);
            alloc_done.wait();
            read_done.wait();
        });
        alloc_done.wait();
        let mid = get_alloc_stats();
        assert_eq!(mid.live_bytes, base.live_bytes + 128);
        assert_eq!(mid.alloc_count, base.alloc_count + 1);
        assert_eq!(host_live_bytes(), base.live_bytes + 128);
        read_done.wait();
        assert!(producer.join().is_ok(), "producer thread panicked");
    });

    // After producer exited and dropped its TLS `SlotGuard`, counters remain exact.
    let after_exit = get_alloc_stats();
    assert_eq!(after_exit.live_bytes, base.live_bytes + 128);
    assert_eq!(after_exit.alloc_count, base.alloc_count + 1);

    // 2. Deallocating on a different thread and exiting flushes the negative
    //    delta and restores live_bytes to baseline.
    let dec_ok = std::thread::spawn(|| {
        count_buffer_dealloc(128);
    })
    .join()
    .is_ok();
    assert!(dec_ok, "consumer thread panicked");
    assert_eq!(get_alloc_stats().live_bytes, base.live_bytes);

    // 3. Cross-thread deficit drain: producer holds un-flushed +1024 while
    //    consumer frees 1024 and exits against a 0 global live counter.
    let p_ready = Barrier::new(2);
    let c_done = Barrier::new(2);
    std::thread::scope(|scope| {
        let producer = scope.spawn(|| {
            count_buffer_alloc(1024);
            p_ready.wait();
            c_done.wait();
        });
        p_ready.wait();
        let consumer = scope.spawn(|| {
            count_buffer_dealloc(1024);
        });
        assert!(consumer.join().is_ok(), "deficit consumer panicked");
        c_done.wait();
        assert!(producer.join().is_ok(), "deficit producer panicked");
    });
    assert_eq!(get_alloc_stats().live_bytes, base.live_bytes);
    assert_eq!(get_alloc_stats().alloc_count, base.alloc_count + 2);
}
