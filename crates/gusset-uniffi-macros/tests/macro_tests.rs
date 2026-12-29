use gusset_core::continuation::{HOST_REPLY_ERR, HOST_REPLY_OK, drive_future};
use gusset_core::{CallHeader, JobContext, JobOutput, TurnOutput};
use gusset_uniffi_macros as uniffi;
use std::collections::HashMap;
use std::sync::Arc;
use std::sync::atomic::AtomicBool;

#[derive(uniffi::Enum, Debug, PartialEq, Eq)]
pub enum Color {
    Red,
    Green,
    Other(String),
}

#[derive(uniffi::Error, Debug, Clone, Copy, PartialEq, Eq)]
pub enum DemoErrorCode {
    NotFound = 1,
    InvalidInput = 2,
}

#[derive(uniffi::Record, Debug, PartialEq)]
pub struct InnerRecord {
    pub count: u16,
    pub min_b: i8,
    pub max_b: u8,
    pub off: i16,
    pub color: Color,
}

#[derive(uniffi::Record, Debug, PartialEq)]
pub struct FullRecord {
    pub flag: bool,
    pub n32: i32,
    pub u32v: u32,
    pub n64: i64,
    pub u64v: u64,
    pub f32v: f32,
    pub f64v: f64,
    pub text: String,
    pub bytes: Vec<u8>,
    pub ids: Vec<u32>,
    pub opt_some: Option<String>,
    pub opt_none: Option<String>,
    pub scores: HashMap<String, f32>,
    pub inner: InnerRecord,
}

#[uniffi::export(callback_interface)]
pub trait GreeterCallback {
    fn greet(&self, name: String, count: i32) -> Result<String, String>;
}

#[test]
fn record_and_enum_wire_round_trip() {
    let mut scores = HashMap::new();
    scores.insert("alpha".to_string(), 1.5_f32);
    scores.insert("beta".to_string(), -2.25_f32);

    let orig = FullRecord {
        flag: true,
        n32: -42,
        u32v: 4_000_000_000,
        n64: -9_000_000_000_000,
        u64v: 18_000_000_000_000_000_000,
        f32v: 3.25,
        f64v: 6.125,
        text: "hello gusset".to_string(),
        bytes: vec![0xDE, 0xAD, 0xBE, 0xEF],
        ids: vec![1, 2, 3, 999],
        opt_some: Some("present".to_string()),
        opt_none: None,
        scores,
        inner: InnerRecord {
            count: 512,
            min_b: -120,
            max_b: 250,
            off: -1024,
            color: Color::Other("Purple".to_string()),
        },
    };

    let mut wire = Vec::new();
    orig.uniffi_lower(&mut wire);

    let mut cursor = wire.as_slice();
    let decoded = match FullRecord::uniffi_lift(&mut cursor) {
        Ok(v) => v,
        Err(e) => panic!("uniffi_lift failed: {e}"),
    };
    assert!(cursor.is_empty());
    assert_eq!(decoded, orig);
    assert_eq!(DemoErrorCode::InvalidInput.uniffi_code(), 2);
}

#[test]
fn generated_callback_proxy_drives_through_future_continuation() {
    let ctx = JobContext::new(CallHeader::default(), Arc::new(AtomicBool::new(false)));

    let turn0 = drive_future(|ch| async move {
        let proxy = GreeterCallbackProxy::new(ch, 0xCAFE_BABE);
        let first = proxy.greet("go".to_string(), 1).await?;
        let second = match proxy.greet(first, 2).await {
            Ok(v) => v,
            Err(e) => format!("caught:{e}"),
        };
        Ok(JobOutput::Bytes(second.into_bytes()))
    });

    let cont1 = match turn0 {
        Ok(TurnOutput::HostCall {
            iface_id: 0xCAFE_BABE,
            method_id: 1,
            args,
            next,
        }) => {
            // "go" (len 2 BE) + 1i32 BE
            assert_eq!(args, vec![0, 0, 0, 2, b'g', b'o', 0, 0, 0, 1]);
            next
        }
        _ => panic!("expected first HostCall"),
    };

    let mut reply1 = vec![HOST_REPLY_OK];
    reply1.extend_from_slice(&2_i32.to_be_bytes());
    reply1.extend_from_slice(b"hi");
    let cont2 = match cont1.resume(&ctx, &reply1) {
        Ok(TurnOutput::HostCall {
            iface_id: 0xCAFE_BABE,
            method_id: 1,
            args,
            next,
        }) => {
            assert_eq!(args, vec![0, 0, 0, 2, b'h', b'i', 0, 0, 0, 2]);
            next
        }
        _ => panic!("expected second HostCall"),
    };

    let mut reply2 = vec![HOST_REPLY_ERR];
    reply2.extend_from_slice(b"callback failed");
    match cont2.resume(&ctx, &reply2) {
        Ok(TurnOutput::Final(JobOutput::Bytes(out))) => {
            assert_eq!(out, b"caught:callback failed");
        }
        _ => panic!("expected recovered Final output"),
    }
}

#[test]
fn unsupported_record_field_fails_cargo_check_at_exact_field_span() {
    let tmp = std::env::temp_dir().join(format!(
        "gusset_uniffi_macros_compile_fail_{}",
        std::process::id()
    ));
    let _ = std::fs::remove_dir_all(&tmp);
    let src_dir = tmp.join("src");
    if let Err(e) = std::fs::create_dir_all(&src_dir) {
        panic!("create_dir_all failed: {e}");
    }

    let manifest_dir = env!("CARGO_MANIFEST_DIR");
    let cargo_toml = format!(
        "[package]\nname = \"compile_fail_probe\"\nversion = \"0.1.0\"\nedition = \"2024\"\n\n[dependencies]\nuniffi = {{ package = \"gusset-uniffi-macros\", path = {manifest_dir:?} }}\n\n[workspace]\n"
    );
    let lib_rs = "\
#[derive(uniffi::Record)]
pub struct BadRecord {
    pub ok_field: String,
    pub bad_field: usize,
}
";
    if let Err(e) = std::fs::write(tmp.join("Cargo.toml"), cargo_toml) {
        panic!("write Cargo.toml failed: {e}");
    }
    if let Err(e) = std::fs::write(src_dir.join("lib.rs"), lib_rs) {
        panic!("write lib.rs failed: {e}");
    }

    let output = match std::process::Command::new("cargo")
        .arg("check")
        .arg("--offline")
        .arg("--manifest-path")
        .arg(tmp.join("Cargo.toml"))
        .arg("--target-dir")
        .arg(tmp.join("target"))
        .output()
    {
        Ok(o) => o,
        Err(e) => panic!("failed to spawn cargo check: {e}"),
    };

    let _ = std::fs::remove_dir_all(&tmp);

    assert!(
        !output.status.success(),
        "expected cargo check to fail for unsupported field type `usize`"
    );
    let stderr = String::from_utf8_lossy(&output.stderr);
    assert!(
        stderr.contains("unsupported UniFFI type `usize`"),
        "expected unsupported type diagnostic, got:\n{stderr}"
    );
    assert!(
        stderr.contains("src/lib.rs:4:20") || stderr.contains("pub bad_field: usize"),
        "expected diagnostic anchored to bad_field span on line 4, got:\n{stderr}"
    );
}
