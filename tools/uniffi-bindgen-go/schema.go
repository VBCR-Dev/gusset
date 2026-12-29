package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
)

// ComponentMetadata is the validated UniFFI component IR loaded from JSON
// schema metadata emitted by gusset-uniffi-schema / gusset-uniffi-macros.
type ComponentMetadata struct {
	SchemaVersion      int                    `json:"schema_version"`
	Namespace          string                 `json:"namespace"`
	InitSymbol         string                 `json:"init_symbol"`
	ClientName         string                 `json:"client_name,omitempty"`
	Opcode             uint32                 `json:"opcode"`
	Enums              []EnumDef              `json:"enums"`
	Errors             []ErrorDef             `json:"errors"`
	Records            []RecordDef            `json:"records"`
	CallbackInterfaces []CallbackInterfaceDef `json:"callback_interfaces"`
	Functions          []FunctionDef          `json:"functions"`
}

// TypeRef is a recursive, validated UniFFI type descriptor.
type TypeRef struct {
	Kind  string   `json:"kind"`
	Name  string   `json:"name,omitempty"`
	Elem  *TypeRef `json:"elem,omitempty"`
	Key   *TypeRef `json:"key,omitempty"`
	Value *TypeRef `json:"value,omitempty"`
}

// EnumDef represents a #[derive(uniffi::Enum)] string enum.
type EnumDef struct {
	Name        string   `json:"name"`
	Variants    []string `json:"variants"`
	CatchAllVar string   `json:"catch_all_variant"`
}

// ErrorDef represents a #[derive(uniffi::Error)] error code enum.
type ErrorDef struct {
	Name       string         `json:"name"`
	CodePrefix string         `json:"code_prefix"`
	Variants   []ErrorVariant `json:"variants"`
}

// ErrorVariant is one error code variant with its explicit numeric wire value.
type ErrorVariant struct {
	Name  string `json:"name"`
	Value int32  `json:"value"`
}

// RecordDef represents a #[derive(uniffi::Record)] struct.
type RecordDef struct {
	Name   string     `json:"name"`
	Fields []FieldDef `json:"fields"`
}

// FieldDef is a typed struct field or function parameter.
type FieldDef struct {
	Name string  `json:"name"`
	Type TypeRef `json:"type"`
}

// CallbackInterfaceDef represents a #[uniffi::export(callback_interface)] trait.
type CallbackInterfaceDef struct {
	Name    string              `json:"name"`
	IfaceID uint32              `json:"iface_id"`
	Methods []CallbackMethodDef `json:"methods"`
}

// CallbackMethodDef is one method on a callback interface.
type CallbackMethodDef struct {
	Name       string     `json:"name"`
	MethodID   uint32     `json:"method_id"`
	Params     []FieldDef `json:"params"`
	ReturnType TypeRef    `json:"return_type"`
	Fallible   bool       `json:"fallible"`
}

// FunctionDef represents a #[uniffi::export] function.
type FunctionDef struct {
	Name           string     `json:"name"`
	FnID           uint8      `json:"fn_id"`
	Mode           string     `json:"mode"` // "direct", "streaming", "framed"
	IsAsync        bool       `json:"is_async"`
	HasCtx         bool       `json:"has_ctx"`
	DurationMillis bool       `json:"duration_millis"`
	Params         []FieldDef `json:"params"`
	ReturnType     TypeRef    `json:"return_type"`
	ErrorType      string     `json:"error_type"` // "" if infallible, "String", or named error type
	CallbackParam  string     `json:"callback_param"`
	CallbackType   string     `json:"callback_type"`
}

func loadSchemaJSON(data []byte, namespaceOverride, initSymbolOverride, clientNameOverride string) (*ComponentMetadata, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var meta ComponentMetadata
	if err := dec.Decode(&meta); err != nil {
		return nil, fmt.Errorf("decode schema JSON: %w", err)
	}
	if meta.SchemaVersion != 1 {
		return nil, fmt.Errorf("unsupported schema_version %d (expected 1)", meta.SchemaVersion)
	}
	if namespaceOverride != "" {
		meta.Namespace = namespaceOverride
	}
	if meta.Namespace == "" {
		return nil, fmt.Errorf("schema missing namespace")
	}
	meta.Opcode = componentOpcode(meta.Namespace)
	if initSymbolOverride != "" {
		meta.InitSymbol = initSymbolOverride
	}
	if meta.InitSymbol == "" {
		meta.InitSymbol = "init_" + meta.Namespace + "_engine"
	}
	if clientNameOverride != "" {
		meta.ClientName = clientNameOverride
	}
	if meta.ClientName == "" {
		meta.ClientName = snakeToPascal(meta.Namespace) + "Client"
	}

	// Recompute callback interface IDs deterministically if unset or namespace overridden.
	for i := range meta.CallbackInterfaces {
		cb := &meta.CallbackInterfaces[i]
		if cb.IfaceID == 0 || namespaceOverride != "" {
			cb.IfaceID = componentOpcode(meta.Namespace + "::" + cb.Name)
		}
	}

	if err := validateMetadata(&meta); err != nil {
		return nil, err
	}
	return &meta, nil
}

func validateMetadata(meta *ComponentMetadata) error {
	records := make(map[string]bool, len(meta.Records))
	for _, r := range meta.Records {
		records[r.Name] = true
	}
	enums := make(map[string]bool, len(meta.Enums))
	for _, e := range meta.Enums {
		enums[e.Name] = true
	}
	callbacks := make(map[string]bool, len(meta.CallbackInterfaces))
	for _, cb := range meta.CallbackInterfaces {
		callbacks[cb.Name] = true
	}

	for _, r := range meta.Records {
		for _, f := range r.Fields {
			if err := validateTypeRef(f.Type, records, enums, false); err != nil {
				return fmt.Errorf("record %s.%s: %w", r.Name, f.Name, err)
			}
		}
	}
	for _, cb := range meta.CallbackInterfaces {
		for _, m := range cb.Methods {
			for _, p := range m.Params {
				if err := validateTypeRef(p.Type, records, enums, false); err != nil {
					return fmt.Errorf("callback %s.%s(%s): %w", cb.Name, m.Name, p.Name, err)
				}
			}
			if err := validateTypeRef(m.ReturnType, records, enums, true); err != nil {
				return fmt.Errorf("callback %s.%s return: %w", cb.Name, m.Name, err)
			}
		}
	}
	for _, fn := range meta.Functions {
		switch fn.Mode {
		case "direct", "streaming", "framed":
		default:
			return fmt.Errorf("fn %s: unsupported mode %q", fn.Name, fn.Mode)
		}
		if fn.CallbackType != "" && !callbacks[fn.CallbackType] {
			return fmt.Errorf("fn %s: unknown callback interface %q", fn.Name, fn.CallbackType)
		}
		for _, p := range fn.Params {
			if err := validateTypeRef(p.Type, records, enums, false); err != nil {
				return fmt.Errorf("fn %s(%s): %w", fn.Name, p.Name, err)
			}
		}
		if err := validateTypeRef(fn.ReturnType, records, enums, true); err != nil {
			return fmt.Errorf("fn %s return: %w", fn.Name, err)
		}
	}
	return nil
}

func validateTypeRef(t TypeRef, records, enums map[string]bool, allowVoid bool) error {
	switch t.Kind {
	case "void", "":
		if !allowVoid {
			return fmt.Errorf("void type is only permitted as a return type")
		}
		return nil
	case "bool", "i8", "u8", "i16", "u16", "i32", "u32", "i64", "u64", "f32", "f64", "string", "bytes":
		return nil
	case "vec", "option":
		if t.Elem == nil {
			return fmt.Errorf("%s type missing elem", t.Kind)
		}
		return validateTypeRef(*t.Elem, records, enums, false)
	case "map":
		if t.Key == nil || t.Value == nil {
			return fmt.Errorf("map type missing key or value")
		}
		if err := validateTypeRef(*t.Key, records, enums, false); err != nil {
			return fmt.Errorf("map key: %w", err)
		}
		if err := validateTypeRef(*t.Value, records, enums, false); err != nil {
			return fmt.Errorf("map value: %w", err)
		}
		return nil
	case "record":
		if !records[t.Name] {
			return fmt.Errorf("unknown record %q", t.Name)
		}
		return nil
	case "enum":
		if !enums[t.Name] {
			return fmt.Errorf("unknown enum %q", t.Name)
		}
		return nil
	default:
		return fmt.Errorf("unsupported UniFFI type kind %q", t.Kind)
	}
}

// extractSchemaFromSources invokes the Rust AST-based gusset-uniffi-schema
// extractor to produce validated JSON metadata without regex parsing.
func extractSchemaFromSources(sources []string, namespace, initSymbol, clientName string) (*ComponentMetadata, error) {
	args := []string{"--namespace", namespace}
	if initSymbol != "" {
		args = append(args, "--init-symbol", initSymbol)
	}
	args = append(args, sources...)

	var cmd *exec.Cmd
	if bin, err := exec.LookPath("gusset-uniffi-schema"); err == nil {
		cmd = exec.Command(bin, args...)
	} else {
		cargoArgs := append([]string{"run", "--quiet", "-p", "gusset-uniffi-schema", "--"}, args...)
		cmd = exec.Command("cargo", cargoArgs...)
		if root, err := findWorkspaceRoot(); err == nil {
			cmd.Dir = root
		}
	}

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("extract schema via gusset-uniffi-schema: %w\n%s", err, strings.TrimSpace(stderr.String()))
	}
	return loadSchemaJSON(stdout.Bytes(), namespace, initSymbol, clientName)
}

func findWorkspaceRoot() (string, error) {
	dir, err := filepath.Abs(".")
	if err != nil {
		return "", err
	}
	for {
		candidate := filepath.Join(dir, "crates", "gusset-uniffi-schema", "Cargo.toml")
		if _, err := exec.Command("test", "-f", candidate).CombinedOutput(); err == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("workspace root not found")
		}
		dir = parent
	}
}

func snakeToPascal(s string) string {
	parts := strings.Split(s, "_")
	var b strings.Builder
	for _, p := range parts {
		if p == "" {
			continue
		}
		b.WriteString(strings.ToUpper(p[:1]))
		if len(p) > 1 {
			b.WriteString(p[1:])
		}
	}
	return b.String()
}

func snakeToCamel(s string) string {
	p := snakeToPascal(s)
	if p == "" {
		return ""
	}
	return strings.ToLower(p[:1]) + p[1:]
}
