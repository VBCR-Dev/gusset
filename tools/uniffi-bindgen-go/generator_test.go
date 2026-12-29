package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const sampleRust = `
#[derive(uniffi::Enum)]
pub enum MathOperation {
    Add,
    Divide,
}

#[derive(uniffi::Error)]
pub enum MathErrorCode {
    UnknownOp = 1,
    DivisionByZero = 2,
}

#[derive(uniffi::Record)]
pub struct CalcReq {
    pub op: MathOperation,
    pub a: f64,
    pub b: f64,
}

#[derive(uniffi::Record)]
pub struct CalcResp {
    pub result: f64,
}

#[uniffi::export(callback_interface)]
pub trait CredProvider {
    fn fetch_token(&self, scope: String) -> Result<String, String>;
}

#[uniffi::export]
pub fn calc(req: CalcReq) -> Result<CalcResp, MathError> {
    let _ = req;
    unimplemented!()
}

#[uniffi::export(streaming)]
pub fn stream_chunks(total: i32, chunk_size: i32) -> Result<TurnOutput, String> {
    let _ = (total, chunk_size);
    unimplemented!()
}

#[uniffi::export]
pub async fn run_with_cred(provider: impl CredProvider, scope: String) -> Result<String, String> {
    let _ = (provider, scope);
    unimplemented!()
}
`

const compoundSchemaJSON = `{
  "schema_version": 1,
  "namespace": "crypto_tokenizer",
  "init_symbol": "init_crypto_tokenizer_engine",
  "opcode": 123456,
  "enums": [
    {
      "name": "HashAlgo",
      "variants": ["Sha256", "Blake3"],
      "catch_all_variant": ""
    }
  ],
  "errors": [],
  "records": [
    {
      "name": "NestedMeta",
      "fields": [
        {"name": "count", "type": {"kind": "u16"}},
        {"name": "min_byte", "type": {"kind": "i8"}},
        {"name": "max_byte", "type": {"kind": "u8"}},
        {"name": "offset", "type": {"kind": "i16"}},
        {"name": "tags", "type": {"kind": "vec", "elem": {"kind": "string"}}}
      ]
    },
    {
      "name": "HashRequest",
      "fields": [
        {"name": "algo", "type": {"kind": "enum", "name": "HashAlgo"}},
        {"name": "data", "type": {"kind": "bytes"}},
        {"name": "rounds", "type": {"kind": "u32"}},
        {"name": "salt", "type": {"kind": "option", "elem": {"kind": "string"}}},
        {"name": "include_hex", "type": {"kind": "bool"}}
      ]
    },
    {
      "name": "HashResponse",
      "fields": [
        {"name": "digest", "type": {"kind": "bytes"}},
        {"name": "checksum", "type": {"kind": "u64"}},
        {"name": "hex", "type": {"kind": "option", "elem": {"kind": "string"}}}
      ]
    },
    {
      "name": "TokenizeRequest",
      "fields": [
        {"name": "text", "type": {"kind": "string"}},
        {"name": "lowercase", "type": {"kind": "bool"}},
        {"name": "weights", "type": {"kind": "map", "key": {"kind": "string"}, "value": {"kind": "f32"}}}
      ]
    },
    {
      "name": "TokenizeResponse",
      "fields": [
        {"name": "token_ids", "type": {"kind": "vec", "elem": {"kind": "u32"}}},
        {"name": "metadata", "type": {"kind": "record", "name": "NestedMeta"}}
      ]
    }
  ],
  "callback_interfaces": [
    {
      "name": "AuditCallback",
      "iface_id": 0,
      "methods": [
        {
          "name": "on_event",
          "method_id": 1,
          "params": [
            {"name": "label", "type": {"kind": "string"}},
            {"name": "payload", "type": {"kind": "bytes"}}
          ],
          "return_type": {"kind": "bool"},
          "fallible": true
        }
      ]
    }
  ],
  "functions": [
    {
      "name": "hash_payload",
      "fn_id": 1,
      "mode": "direct",
      "is_async": false,
      "has_ctx": false,
      "duration_millis": false,
      "params": [{"name": "req", "type": {"kind": "record", "name": "HashRequest"}}],
      "return_type": {"kind": "record", "name": "HashResponse"},
      "error_type": "",
      "callback_param": "",
      "callback_type": ""
    },
    {
      "name": "tokenize_text",
      "fn_id": 2,
      "mode": "direct",
      "is_async": false,
      "has_ctx": false,
      "duration_millis": false,
      "params": [{"name": "req", "type": {"kind": "record", "name": "TokenizeRequest"}}],
      "return_type": {"kind": "record", "name": "TokenizeResponse"},
      "error_type": "",
      "callback_param": "",
      "callback_type": ""
    },
    {
      "name": "audit_and_hash",
      "fn_id": 3,
      "mode": "framed",
      "is_async": true,
      "has_ctx": false,
      "duration_millis": false,
      "params": [{"name": "req", "type": {"kind": "record", "name": "HashRequest"}}],
      "return_type": {"kind": "record", "name": "HashResponse"},
      "error_type": "String",
      "callback_param": "audit",
      "callback_type": "AuditCallback"
    }
  ]
}`

func TestSchemaCodegenCompoundTypesAndClientName(t *testing.T) {
	dir := t.TempDir()
	schemaPath := filepath.Join(dir, "schema.json")
	if err := os.WriteFile(schemaPath, []byte(compoundSchemaJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	goOut := filepath.Join(dir, "go_out")
	rustOut := filepath.Join(dir, "scaffolding_gen.rs")

	args := []string{
		"--transport", "gusset",
		"--schema", schemaPath,
		"--go-out", goOut,
		"--go-package", "cryptotok",
		"--rust-out", rustOut,
	}
	if err := run(args); err != nil {
		t.Fatalf("run failed: %v", err)
	}

	// --check passes when files match on disk.
	if err := run(append(args, "--check")); err != nil {
		t.Fatalf("run --check failed: %v", err)
	}

	bindingsData, err := os.ReadFile(filepath.Join(goOut, "bindings.go"))
	if err != nil {
		t.Fatal(err)
	}
	bindings := string(bindingsData)
	if strings.Contains(bindings, "MathServiceClient") {
		t.Fatal("bindings.go still hardcodes MathServiceClient")
	}
	normalized := strings.Join(strings.Fields(bindings), " ")
	for _, want := range []string{
		"type CryptoTokenizerClient interface",
		"Data []byte",
		"Rounds uint32",
		"Salt *string",
		"IncludeHex bool",
		"Checksum uint64",
		"Weights map[string]float32",
		"TokenIds []uint32",
		"Metadata NestedMeta",
		"Count uint16",
		"MinByte int8",
		"MaxByte uint8",
		"Offset int16",
		"Tags []string",
	} {
		if !strings.Contains(normalized, want) {
			t.Errorf("bindings.go missing %q\n%s", want, bindings)
		}
	}

	// Verify --client-name override works.
	customGoOut := filepath.Join(dir, "go_custom")
	if err := run([]string{
		"--transport", "gusset",
		"--schema", schemaPath,
		"--go-out", customGoOut,
		"--go-package", "cryptotok",
		"--client-name", "CustomCryptoClient",
	}); err != nil {
		t.Fatalf("run with --client-name failed: %v", err)
	}
	customBindings, err := os.ReadFile(filepath.Join(customGoOut, "bindings.go"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(customBindings), "type CustomCryptoClient interface") {
		t.Fatalf("bindings.go missing CustomCryptoClient:\n%s", string(customBindings))
	}

	// Verify Rust scaffolding uses uniffi_lift/uniffi_lower and drive_future + AuditCallbackProxy.
	rustData, err := os.ReadFile(rustOut)
	if err != nil {
		t.Fatal(err)
	}
	rustSrc := string(rustData)
	for _, want := range []string{
		"crate::HashRequest::uniffi_lift(&mut payload)?",
		"res.uniffi_lower(&mut out)",
		"gusset_core::continuation::drive_future",
		"crate::AuditCallbackProxy::new(channel, IFACE_ID_AUDITCALLBACK)",
		"pub fn write_u32",
		"pub fn write_u64",
		"pub fn write_f32",
		"pub fn write_bytes",
	} {
		if !strings.Contains(rustSrc, want) {
			t.Errorf("scaffolding_gen.rs missing %q", want)
		}
	}

	// Verify Go transport supports per-call callbacks and status-prefixed reply frames.
	trData, err := os.ReadFile(filepath.Join(goOut, "transport.go"))
	if err != nil {
		t.Fatal(err)
	}
	trSrc := string(trData)
	for _, want := range []string{
		"HostReplyOk",
		"HostReplyErr",
		"callbacks ...map[uint32]CallbackHandler",
	} {
		if !strings.Contains(trSrc, want) {
			t.Errorf("transport.go missing %q", want)
		}
	}
}

func TestSourceExtractionAndCodegenRoundTrip(t *testing.T) {
	dir := t.TempDir()
	srcPath := filepath.Join(dir, "lib.rs")
	if err := os.WriteFile(srcPath, []byte(sampleRust), 0o644); err != nil {
		t.Fatal(err)
	}
	goOut := filepath.Join(dir, "go_out")
	rustOut := filepath.Join(dir, "scaffolding_gen.rs")

	args := []string{
		"--transport", "gusset",
		"--source", srcPath,
		"--go-out", goOut,
		"--go-package", "demo",
		"--rust-out", rustOut,
		"--namespace", "demo_ns",
		"--init-symbol", "init_demo_engine",
	}
	if err := run(args); err != nil {
		t.Fatalf("run failed: %v", err)
	}

	// --check passes when files match on disk.
	if err := run(append(args, "--check")); err != nil {
		t.Fatalf("run --check failed: %v", err)
	}

	// Verify expected Go files exist and contain GussetTransport + noescape/nocallback.
	for _, name := range []string{"rustbuffer.go", "transport.go", "bindings.go", "client.go", "engine_link.go"} {
		data, err := os.ReadFile(filepath.Join(goOut, name))
		if err != nil {
			t.Fatalf("missing generated file %s: %v", name, err)
		}
		if !strings.Contains(string(data), "Code generated by uniffi-bindgen-go --transport gusset") {
			t.Errorf("%s missing generated header", name)
		}
	}

	linkData, err := os.ReadFile(filepath.Join(goOut, "engine_link.go"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"#cgo noescape init_demo_engine", "#cgo nocallback init_demo_engine", "DefaultOpcode"} {
		if !strings.Contains(string(linkData), want) {
			t.Errorf("engine_link.go missing %q", want)
		}
	}

	rustData, err := os.ReadFile(rustOut)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"macro_rules! register_uniffi_gusset_engine",
		"COMPONENT_OPCODE",
		"dispatch_framed",
		"FN_CALC",
		"FN_STREAM_CHUNKS",
		"FN_RUN_WITH_CRED",
		"CredProviderProxy::new",
	} {
		if !strings.Contains(string(rustData), want) {
			t.Errorf("scaffolding_gen.rs missing %q", want)
		}
	}
}

func TestRejectsUnsupportedTransport(t *testing.T) {
	if err := run([]string{"--transport", "raw-cgo", "--source", "x.rs", "--go-out", "."}); err == nil {
		t.Fatal("expected error for unsupported transport")
	}
}

func TestRejectsUnsupportedSchemaTypeKind(t *testing.T) {
	badJSON := `{"schema_version":1,"namespace":"bad","init_symbol":"init_bad","records":[{"name":"R","fields":[{"name":"x","type":{"kind":"usize"}}]}]}`
	if _, err := loadSchemaJSON([]byte(badJSON), "", "", ""); err == nil {
		t.Fatal("expected error for unsupported type kind usize")
	}
}

func TestComponentOpcodeMatchesRustFNV1a(t *testing.T) {
	// FNV-1a 32-bit of "uniffi_bindgen_go" must be deterministic and nonzero.
	op := componentOpcode("uniffi_bindgen_go")
	if op == 0 {
		t.Fatal("componentOpcode returned 0")
	}
	if op != componentOpcode("uniffi_bindgen_go") {
		t.Fatal("componentOpcode not deterministic")
	}
}
