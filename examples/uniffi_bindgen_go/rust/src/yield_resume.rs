//! Gusset-specific streaming and cancellation extension demos alongside the
//! upstream UniFFI generated dispatch handler.

use std::time::{Duration, Instant};

use gusset_core::alloc::{count_buffer_alloc, count_buffer_dealloc};
use gusset_core::continuation::{
    FRAME_REQ_CALL, FRAME_REQ_CANCEL, FRAME_REQ_RESUME, dispatch_framed,
};
use gusset_core::{
    Continuation, JobContext, JobError, JobOutput, TurnOutput, register_typed_engine,
};

pub const FN_EXT_EXECUTE_SLOW_JOB: u8 = 240;
pub const FN_EXT_STREAM_BYTES: u8 = 241;
pub const FN_EXT_STREAM_WITH_RETAINED_STATE: u8 = 242;
pub const FN_EXT_SINGLE_SHOT_BYTES: u8 = 243;
pub const FN_EXT_PANIC_ON_RESUME: u8 = 244;

/// Registers the example engine combining generated UniFFI dispatch with
/// Gusset streaming/cancellation extension opcodes.
pub fn register_example_engine(opcode: u32) -> Result<(), String> {
    register_typed_engine(opcode, dispatch_with_extensions)
}

pub fn dispatch_with_extensions(ctx: &JobContext, input: &[u8]) -> Result<JobOutput, JobError> {
    if input.is_empty() {
        return Err(JobError::from("uniffi: empty payload"));
    }
    match input[0] {
        FRAME_REQ_CALL | FRAME_REQ_RESUME | FRAME_REQ_CANCEL => {
            dispatch_framed(ctx, input, dispatch_framed_with_extensions).map_err(JobError::from)
        }
        FN_EXT_EXECUTE_SLOW_JOB => {
            let mut payload = &input[1..];
            let duration_millis = read_i32(&mut payload).map_err(JobError::from)?;
            execute_slow_job(ctx, duration_millis)
        }
        _ => crate::scaffolding_gen::dispatch_direct(ctx, input),
    }
}

fn dispatch_framed_with_extensions(
    ctx: &JobContext,
    fn_id: u8,
    mut payload: &[u8],
) -> Result<TurnOutput, String> {
    match fn_id {
        FN_EXT_STREAM_BYTES => {
            let total_bytes = read_i32(&mut payload)?;
            let chunk_size = read_i32(&mut payload)?;
            stream_bytes(total_bytes, chunk_size)
        }
        FN_EXT_STREAM_WITH_RETAINED_STATE => {
            let total_bytes = read_i32(&mut payload)?;
            let chunk_size = read_i32(&mut payload)?;
            let retained_bytes = read_i32(&mut payload)?;
            stream_with_retained_state(total_bytes, chunk_size, retained_bytes)
        }
        FN_EXT_SINGLE_SHOT_BYTES => {
            let total_bytes = read_i32(&mut payload)?;
            single_shot_bytes(total_bytes)
        }
        FN_EXT_PANIC_ON_RESUME => panic_on_resume(),
        _ => crate::scaffolding_gen::dispatch_framed_start(ctx, fn_id, payload),
    }
}

fn read_i32(input: &mut &[u8]) -> Result<i32, String> {
    if input.len() < 4 {
        return Err("underflow reading i32".to_string());
    }
    let b = [input[0], input[1], input[2], input[3]];
    *input = &input[4..];
    Ok(i32::from_be_bytes(b))
}

fn execute_slow_job(ctx: &JobContext, duration_millis: i32) -> Result<JobOutput, JobError> {
    let (start, total) = (
        Instant::now(),
        Duration::from_millis(duration_millis.max(0) as u64),
    );
    while start.elapsed() < total {
        ctx.check()?;
        std::thread::sleep(Duration::from_millis(10));
    }
    let elapsed_millis = start.elapsed().as_millis() as i64;
    let status = "completed";
    let mut out = Vec::with_capacity(8 + 4 + status.len());
    out.extend_from_slice(&elapsed_millis.to_be_bytes());
    out.extend_from_slice(&(status.len() as i32).to_be_bytes());
    out.extend_from_slice(status.as_bytes());
    Ok(out.into())
}

/// Retained byte buffer accounted in `gusset_alloc_stats` so mid-stream
/// cancellation and handle-poison tests can verify deterministic release.
struct TrackedScratch(Vec<u8>);

impl TrackedScratch {
    fn new(len: usize) -> Self {
        if len > 0 {
            count_buffer_alloc(len);
        }
        Self(vec![0xAB; len])
    }
}

impl Drop for TrackedScratch {
    fn drop(&mut self) {
        if !self.0.is_empty() {
            count_buffer_dealloc(self.0.len());
        }
    }
}

struct ByteStreamCont {
    remaining: usize,
    chunk_size: usize,
    offset: usize,
    _scratch: TrackedScratch,
}

impl ByteStreamCont {
    fn next_turn(mut self) -> TurnOutput {
        if self.remaining == 0 {
            return TurnOutput::Final(JobOutput::Bytes(Vec::new()));
        }
        let n = self.remaining.min(self.chunk_size);
        let mut chunk = vec![0u8; n];
        for (i, b) in chunk.iter_mut().enumerate() {
            *b = ((self.offset + i) & 0xFF) as u8;
        }
        self.remaining -= n;
        self.offset += n;
        if self.remaining == 0 {
            TurnOutput::Chunk {
                bytes: chunk,
                next: Box::new(DoneCont),
            }
        } else {
            TurnOutput::Chunk {
                bytes: chunk,
                next: Box::new(self),
            }
        }
    }
}

impl Continuation for ByteStreamCont {
    fn resume(self: Box<Self>, ctx: &JobContext, _input: &[u8]) -> Result<TurnOutput, String> {
        ctx.check()?;
        Ok((*self).next_turn())
    }
}

struct DoneCont;
impl Continuation for DoneCont {
    fn resume(self: Box<Self>, _ctx: &JobContext, _input: &[u8]) -> Result<TurnOutput, String> {
        Ok(TurnOutput::Final(JobOutput::Bytes(Vec::new())))
    }
}

pub fn stream_bytes(total_bytes: i32, chunk_size: i32) -> Result<TurnOutput, String> {
    if total_bytes < 0 || chunk_size <= 0 {
        return Err("invalid stream_bytes parameters".to_string());
    }
    let cont = ByteStreamCont {
        remaining: total_bytes as usize,
        chunk_size: chunk_size as usize,
        offset: 0,
        _scratch: TrackedScratch::new(0),
    };
    Ok(cont.next_turn())
}

pub fn stream_with_retained_state(
    total_bytes: i32,
    chunk_size: i32,
    retained_bytes: i32,
) -> Result<TurnOutput, String> {
    if total_bytes < 0 || chunk_size <= 0 || retained_bytes < 0 {
        return Err("invalid stream_with_retained_state parameters".to_string());
    }
    let cont = ByteStreamCont {
        remaining: total_bytes as usize,
        chunk_size: chunk_size as usize,
        offset: 0,
        _scratch: TrackedScratch::new(retained_bytes as usize),
    };
    Ok(cont.next_turn())
}

pub fn single_shot_bytes(total_bytes: i32) -> Result<TurnOutput, String> {
    if total_bytes < 0 {
        return Err("invalid single_shot_bytes parameter".to_string());
    }
    let n = total_bytes as usize;
    let mut data = vec![0u8; n];
    for (i, b) in data.iter_mut().enumerate() {
        *b = (i & 0xFF) as u8;
    }
    Ok(TurnOutput::Final(JobOutput::Bytes(data)))
}

struct PanicOnResumeCont;
impl Continuation for PanicOnResumeCont {
    fn resume(self: Box<Self>, _ctx: &JobContext, _input: &[u8]) -> Result<TurnOutput, String> {
        panic!("uniffi engine: deliberate panic on resumed continuation turn");
    }
}

pub fn panic_on_resume() -> Result<TurnOutput, String> {
    Ok(TurnOutput::Chunk {
        bytes: b"first-chunk".to_vec(),
        next: Box::new(PanicOnResumeCont),
    })
}
