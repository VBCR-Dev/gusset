use std::ffi::CString;
use std::os::raw::c_char;
use std::panic::{AssertUnwindSafe, catch_unwind};

#[unsafe(no_mangle)]
pub extern "C" fn rs_noop(x: u64) -> u64 {
    std::hint::black_box(x).wrapping_add(1)
}

/// Fixed-cost CPU work, used as the *same* work unit on both sides of the
/// raw-cgo-versus-Gusset comparison.
///
/// The interesting question about Gusset is not what a noop costs — a noop is
/// where any coordination layer looks worst, and no adopter embeds Rust to do
/// nothing. It is the work duration at which the coordination stops mattering.
/// Answering that needs a dial, and it needs both transports to be turning the
/// identical dial: `gusset::pool::diagnostic_dispatch` mode 11 runs this exact
/// loop, so a difference between the two measurements is transport and nothing
/// else.
///
/// Keep this and mode 11 byte-identical if either changes.
#[unsafe(no_mangle)]
pub extern "C" fn rs_spin(iters: u64) -> u64 {
    let mut acc: u64 = 0;
    for i in 0..iters {
        acc = acc.wrapping_add(i.wrapping_mul(i) ^ acc.rotate_left(7));
    }
    std::hint::black_box(acc)
}

/// Batched: sum-and-square each element in place, returning the sum.
///
/// # Safety
/// `ptr` must be valid for reads and writes of `len` contiguous `u64` values.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn rs_batch(ptr: *mut u64, len: usize) -> u64 {
    let s = unsafe { std::slice::from_raw_parts_mut(ptr, len) };
    let mut acc = 0u64;
    for v in s.iter_mut() {
        *v = v.wrapping_mul(*v).wrapping_add(1);
        acc = acc.wrapping_add(*v);
    }
    acc
}

/// Sum of the squares of up to 4096 bytes, which fits in a `u32`
/// (`4096 * 255^2 < 2^32`), on the widest vector unit this CPU has.
///
/// Mirrors `gusset::pool::sys::sum_squares_chunk` so that `rs_sum_squares` and
/// Gusset diagnostic mode 10 execute byte-identical arithmetic and chunking.
fn sum_squares_chunk(chunk: &[u8]) -> u32 {
    debug_assert!(chunk.len() <= 4096);
    #[cfg(target_arch = "x86_64")]
    {
        if std::is_x86_feature_detected!("avx512bw") {
            // SAFETY: the CPU reports AVX-512BW (and so AVX-512F).
            return unsafe { sum_squares_avx512(chunk) };
        }
        if std::is_x86_feature_detected!("avx2") {
            // SAFETY: the CPU reports AVX2.
            return unsafe { sum_squares_avx2(chunk) };
        }
    }
    sum_squares_portable(chunk)
}

#[inline(always)]
fn sum_squares_portable(chunk: &[u8]) -> u32 {
    chunk.iter().map(|&b| (b as u32) * (b as u32)).sum()
}

#[cfg(target_arch = "x86_64")]
#[target_feature(enable = "avx2")]
fn sum_squares_avx2(chunk: &[u8]) -> u32 {
    sum_squares_portable(chunk)
}

#[cfg(target_arch = "x86_64")]
#[target_feature(enable = "avx512f,avx512bw")]
fn sum_squares_avx512(chunk: &[u8]) -> u32 {
    sum_squares_portable(chunk)
}

/// Zero-copy sum of squares of `len` bytes at `ptr`, chunked in 4096-byte
/// blocks with runtime SIMD multiversioning.
///
/// Byte-identical in arithmetic and 4096-byte chunking to Gusset diagnostic
/// mode 10 (`crates/gusset/src/pool/diagnostic.rs`), so differences between
/// `RawCgo`/`SemCgo` and Gusset measure transport and ownership alone.
///
/// # Safety
/// When `len > 0`, `ptr` must be valid for reads of `len` contiguous bytes.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn rs_sum_squares(ptr: *const u8, len: usize) -> u64 {
    if len == 0 || ptr.is_null() {
        return 0;
    }
    let s = unsafe { std::slice::from_raw_parts(ptr, len) };
    let mut acc = 0u64;
    for chunk in s.chunks(4096) {
        let chunk_sum = sum_squares_chunk(chunk);
        acc = acc.wrapping_add(chunk_sum as u64);
    }
    acc
}

#[repr(C)]
pub struct FfiStatus {
    pub code: i32,
    pub error_msg: *mut c_char,
}

/// The seed document's guard, verbatim in spirit (`unwrap` on `CString::new`).
///
/// R3 forbids `CString::new` and `Result::unwrap` in Gusset's FFI code; this
/// benchmark crate deliberately reproduces that bug for `TestGuardedNUL`.
///
/// # Safety
/// `out_status` must be a valid, aligned, non-null pointer to an `FfiStatus`.
#[unsafe(no_mangle)]
#[allow(clippy::disallowed_methods)]
pub unsafe extern "C" fn rs_guarded_doc(mode: i32, out_status: *mut FfiStatus) -> u64 {
    let mut out: u64 = 0;
    match catch_unwind(AssertUnwindSafe(|| {
        if mode == 1 {
            panic!("plain panic");
        }
        if mode == 2 {
            panic!("panic with embedded NUL \0 byte");
        }
        42u64
    })) {
        Ok(v) => {
            out = v;
            unsafe {
                (*out_status).code = 0;
                (*out_status).error_msg = std::ptr::null_mut();
            }
        }
        Err(err) => {
            let msg = if let Some(s) = err.downcast_ref::<&str>() {
                *s
            } else if let Some(s) = err.downcast_ref::<String>() {
                s.as_str()
            } else {
                "Unknown Rust panic"
            };
            let raw = CString::new(msg).unwrap().into_raw(); // <- doc's bug
            unsafe {
                (*out_status).code = -1;
                (*out_status).error_msg = raw;
            }
        }
    }
    out
}

/// Frees a C string allocated by `rs_guarded_doc`.
///
/// # Safety
/// `p` must be null or a pointer previously returned via `CString::into_raw` in this crate.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn rs_free_string(p: *mut c_char) {
    if !p.is_null() {
        drop(unsafe { CString::from_raw(p) });
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn sum_squares_empty_and_null() {
        assert_eq!(unsafe { rs_sum_squares(std::ptr::null(), 0) }, 0);
        assert_eq!(unsafe { rs_sum_squares(std::ptr::null(), 16) }, 0);
        let empty: [u8; 0] = [];
        assert_eq!(unsafe { rs_sum_squares(empty.as_ptr(), 0) }, 0);
    }

    #[test]
    fn sum_squares_matches_scalar_across_chunks_and_alignment() {
        let mut buf = vec![0u8; 10_000];
        for (i, b) in buf.iter_mut().enumerate() {
            *b = (i.wrapping_mul(37).wrapping_add(13)) as u8;
        }
        for off in 0..4 {
            let sub = &buf[off..];
            let want: u64 = sub.iter().map(|&b| (b as u64) * (b as u64)).sum();
            let got = unsafe { rs_sum_squares(sub.as_ptr(), sub.len()) };
            assert_eq!(got, want, "mismatch at offset {off}");
        }
        let max_bytes = vec![255u8; 70_000];
        let want_max = 70_000u64 * 255 * 255;
        assert_eq!(
            unsafe { rs_sum_squares(max_bytes.as_ptr(), max_bytes.len()) },
            want_max
        );
    }
}
