//! Domain logic for the upstream UniFFI + Gusset example.
//! All Go bindings, RustBuffer codecs, dispatch, and C registration shims are
//! generated from upstream `uniffi_meta` by `tools/uniffi-bindgen-go --transport gusset`.

pub mod scaffolding_gen;
#[cfg(test)]
mod tests;
pub mod yield_resume;

use std::collections::HashMap;
use std::fmt;
use std::sync::atomic::{AtomicI64, Ordering};

uniffi::setup_scaffolding!("uniffi_bindgen_go");

pub(crate) static OPERATIONS_COUNTER: AtomicI64 = AtomicI64::new(0);

#[unsafe(no_mangle)]
pub extern "C" fn init_uniffi_engine(opcode: u32) -> i32 {
    gusset_core::guard_ffi_init(|| match yield_resume::register_example_engine(opcode) {
        Ok(()) => 0,
        Err(_) => -1,
    })
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, uniffi::Enum)]
pub enum MathOperation {
    Add,
    Subtract,
    Multiply,
    Divide,
    Power,
    Sqrt,
}

#[derive(Debug, Clone, PartialEq, Eq, uniffi::Error)]
pub enum MathError {
    UnknownOp { message: String },
    DivisionByZero { message: String },
    NegativeRoot { message: String },
    Overflow { message: String },
}

impl fmt::Display for MathError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Self::UnknownOp { message }
            | Self::DivisionByZero { message }
            | Self::NegativeRoot { message }
            | Self::Overflow { message } => f.write_str(message),
        }
    }
}

impl std::error::Error for MathError {}

#[derive(Debug, Clone, PartialEq, uniffi::Record)]
pub struct CalculateRequest {
    pub op: MathOperation,
    pub a: f64,
    pub b: f64,
}

#[derive(Debug, Clone, PartialEq, uniffi::Record)]
pub struct CalculateResponse {
    pub result: f64,
    pub operations_total: i64,
}

#[derive(Debug, Clone, PartialEq, Eq, uniffi::Record)]
pub struct TextTransformRequest {
    pub text: String,
    pub to_uppercase: bool,
    pub reverse: bool,
}

#[derive(Debug, Clone, PartialEq, Eq, uniffi::Record)]
pub struct TextTransformResponse {
    pub transformed: String,
    pub length: i32,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, uniffi::Enum)]
pub enum HashAlgorithm {
    Fnv1a64,
    XorFold32,
}

#[derive(Debug, Clone, PartialEq, Eq, uniffi::Record)]
pub struct HashRequest {
    pub algorithm: HashAlgorithm,
    pub payload: Vec<u8>,
    pub seed: u64,
    pub include_hex: bool,
}

#[derive(Debug, Clone, PartialEq, Eq, uniffi::Record)]
pub struct HashResponse {
    pub digest: Vec<u8>,
    pub checksum: u64,
    pub byte_len: u32,
    pub hex: Option<String>,
}

#[derive(Debug, Clone, PartialEq, Eq, uniffi::Record)]
pub struct TokenSpan {
    pub start: u32,
    pub end: u32,
    pub label: Option<String>,
}

#[derive(Debug, Clone, PartialEq, Eq, uniffi::Record)]
pub struct TokenizeRequest {
    pub text: String,
    pub max_tokens: u32,
    pub lowercase: bool,
    pub tag_overrides: HashMap<String, String>,
}

#[derive(Debug, Clone, PartialEq, Eq, uniffi::Record)]
pub struct TokenizeResponse {
    pub token_ids: Vec<u32>,
    pub spans: Vec<TokenSpan>,
    pub truncated: bool,
    pub metadata: HashMap<String, String>,
    pub warning: Option<String>,
}

#[derive(Debug, Clone, PartialEq, Eq, uniffi::Error)]
pub enum CallbackError {
    Rejected { message: String },
    Transient { message: String },
    Unexpected { message: String },
}

impl fmt::Display for CallbackError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Self::Rejected { message }
            | Self::Transient { message }
            | Self::Unexpected { message } => f.write_str(message),
        }
    }
}

impl std::error::Error for CallbackError {}

impl From<uniffi::UnexpectedUniFFICallbackError> for CallbackError {
    fn from(err: uniffi::UnexpectedUniFFICallbackError) -> Self {
        Self::Unexpected {
            message: err.reason,
        }
    }
}

#[uniffi::export(callback_interface)]
#[async_trait::async_trait]
pub trait HostCallback: Send + Sync {
    async fn on_call(&self, key: String, seq: i32) -> Result<String, CallbackError>;
}

#[uniffi::export]
pub fn calculate(req: CalculateRequest) -> Result<CalculateResponse, MathError> {
    let val = match req.op {
        MathOperation::Add => req.a + req.b,
        MathOperation::Subtract => req.a - req.b,
        MathOperation::Multiply => req.a * req.b,
        MathOperation::Divide if req.b == 0.0 => {
            return Err(MathError::DivisionByZero {
                message: "division by zero".into(),
            });
        }
        MathOperation::Divide => req.a / req.b,
        MathOperation::Sqrt if req.a < 0.0 => {
            return Err(MathError::NegativeRoot {
                message: "cannot compute square root of negative number".into(),
            });
        }
        MathOperation::Sqrt => req.a.sqrt(),
        MathOperation::Power => {
            return Err(MathError::UnknownOp {
                message: "unsupported operation: Power".into(),
            });
        }
    };
    Ok(CalculateResponse {
        result: val,
        operations_total: OPERATIONS_COUNTER.fetch_add(1, Ordering::Relaxed) + 1,
    })
}

#[uniffi::export]
pub fn transform_text(req: TextTransformRequest) -> TextTransformResponse {
    let mut s = if req.to_uppercase {
        req.text.to_uppercase()
    } else {
        req.text
    };
    if req.reverse {
        s = s.chars().rev().collect();
    }
    TextTransformResponse {
        length: s.len() as i32,
        transformed: s,
    }
}

#[uniffi::export]
pub fn hash_payload(req: HashRequest) -> HashResponse {
    let (digest, checksum) = match req.algorithm {
        HashAlgorithm::Fnv1a64 => {
            let mut h: u64 = 0xcbf29ce484222325u64 ^ req.seed;
            for &b in &req.payload {
                h ^= u64::from(b);
                h = h.wrapping_mul(0x100000001b3);
            }
            (h.to_be_bytes().to_vec(), h)
        }
        HashAlgorithm::XorFold32 => {
            let mut acc: u32 = (req.seed as u32) ^ ((req.seed >> 32) as u32);
            for (i, &b) in req.payload.iter().enumerate() {
                acc ^= u32::from(b) << ((i % 4) * 8);
            }
            (acc.to_be_bytes().to_vec(), u64::from(acc))
        }
    };
    let hex = if req.include_hex {
        let mut s = String::with_capacity(digest.len() * 2);
        for b in &digest {
            use std::fmt::Write;
            let _ = write!(&mut s, "{b:02x}");
        }
        Some(s)
    } else {
        None
    };
    HashResponse {
        digest,
        checksum,
        byte_len: req.payload.len() as u32,
        hex,
    }
}

#[uniffi::export]
pub fn tokenize(req: TokenizeRequest) -> TokenizeResponse {
    let source = if req.lowercase {
        req.text.to_lowercase()
    } else {
        req.text
    };
    let mut token_ids = Vec::new();
    let mut spans = Vec::new();
    let mut truncated = false;
    let limit = req.max_tokens as usize;

    let bytes = source.as_bytes();
    let mut i = 0;
    while i < bytes.len() {
        while i < bytes.len() && bytes[i].is_ascii_whitespace() {
            i += 1;
        }
        if i >= bytes.len() {
            break;
        }
        let start = i;
        while i < bytes.len() && !bytes[i].is_ascii_whitespace() {
            i += 1;
        }
        let end = i;
        if limit > 0 && token_ids.len() >= limit {
            truncated = true;
            break;
        }
        let word = &source[start..end];
        let mut id: u32 = 2166136261;
        for &b in word.as_bytes() {
            id ^= u32::from(b);
            id = id.wrapping_mul(16777619);
        }
        token_ids.push(id);
        spans.push(TokenSpan {
            start: start as u32,
            end: end as u32,
            label: req.tag_overrides.get(word).cloned(),
        });
    }

    let mut metadata = HashMap::new();
    metadata.insert("token_count".to_string(), token_ids.len().to_string());
    metadata.insert("input_bytes".to_string(), source.len().to_string());

    let warning = if truncated {
        Some(format!("truncated to {} tokens", req.max_tokens))
    } else {
        None
    };

    TokenizeResponse {
        token_ids,
        spans,
        truncated,
        metadata,
        warning,
    }
}

#[uniffi::export]
pub async fn invoke_host_callbacks(
    callback: Box<dyn HostCallback>,
    key: String,
    count: i32,
) -> Result<String, CallbackError> {
    if count <= 0 {
        return Ok(String::new());
    }
    let mut last = String::new();
    for seq in 0..count {
        last = callback.on_call(key.clone(), seq).await?;
    }
    Ok(last)
}

#[uniffi::export]
pub fn trigger_panic() {
    panic!("uniffi engine: deliberate panic to verify Gusset panic firewall");
}
