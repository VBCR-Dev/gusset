package main

import (
	"bytes"
	"debug/elf"
	"debug/macho"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
)

// ComponentMetadata is the validated UniFFI component IR loaded from upstream
// uniffi_meta binary metadata (embedded in compiled Rust libraries) or a
// uniffi_meta JSON export.
type ComponentMetadata struct {
	Namespace          string
	CrateName          string
	InitSymbol         string
	Opcode             uint32
	Enums              []EnumDef
	Records            []RecordDef
	CallbackInterfaces []CallbackInterfaceDef
	Functions          []FunctionDef
}

// UniFFIType represents an upstream uniffi_meta::Type.
type UniFFIType struct {
	Kind       string      `json:"kind"`
	Name       string      `json:"name,omitempty"`
	ModulePath string      `json:"module_path,omitempty"`
	Inner      *UniFFIType `json:"inner,omitempty"`
	Key        *UniFFIType `json:"key,omitempty"`
	Value      *UniFFIType `json:"value,omitempty"`
}

// EnumDef represents a #[derive(uniffi::Enum)] or #[derive(uniffi::Error)] enum.
type EnumDef struct {
	Name       string        `json:"name"`
	ModulePath string        `json:"module_path,omitempty"`
	IsError    bool          `json:"is_error,omitempty"`
	FlatError  bool          `json:"flat_error,omitempty"`
	Variants   []EnumVariant `json:"variants"`
}

// IsUnitOnly reports whether every variant has zero fields.
func (e *EnumDef) IsUnitOnly() bool {
	for _, v := range e.Variants {
		if len(v.Fields) > 0 {
			return false
		}
	}
	return true
}

// EnumVariant is one variant of a UniFFI enum or error enum.
type EnumVariant struct {
	Name   string     `json:"name"`
	Index  int32      `json:"index,omitempty"` // 1-based UniFFI wire discriminant
	Fields []FieldDef `json:"fields,omitempty"`
}

// RecordDef represents a #[derive(uniffi::Record)] struct.
type RecordDef struct {
	Name       string     `json:"name"`
	ModulePath string     `json:"module_path,omitempty"`
	Fields     []FieldDef `json:"fields"`
}

// FieldDef is a typed struct field, enum variant field, or function parameter.
type FieldDef struct {
	Name string     `json:"name"`
	Type UniFFIType `json:"type"`
}

// CallbackInterfaceDef represents a #[uniffi::export(callback_interface)] trait.
type CallbackInterfaceDef struct {
	Name       string              `json:"name"`
	ModulePath string              `json:"module_path,omitempty"`
	IfaceID    uint32              `json:"iface_id,omitempty"`
	Methods    []CallbackMethodDef `json:"methods"`
}

// CallbackMethodDef is one method on a callback interface.
type CallbackMethodDef struct {
	Name       string      `json:"name"`
	Index      uint32      `json:"index"`
	MethodID   uint32      `json:"method_id,omitempty"`
	IsAsync    bool        `json:"is_async,omitempty"`
	Params     []FieldDef  `json:"params,omitempty"`
	ReturnType *UniFFIType `json:"return_type,omitempty"`
	ErrorType  *UniFFIType `json:"error_type,omitempty"`
}

// FunctionDef represents a #[uniffi::export] free function.
type FunctionDef struct {
	Name               string      `json:"name"`
	ModulePath         string      `json:"module_path,omitempty"`
	FnID               uint8       `json:"fn_id,omitempty"`
	IsAsync            bool        `json:"is_async,omitempty"`
	Params             []FieldDef  `json:"params,omitempty"`
	ReturnType         *UniFFIType `json:"return_type,omitempty"`
	ErrorType          *UniFFIType `json:"error_type,omitempty"`
	CallbackParam      string      `json:"-"`
	CallbackType       string      `json:"-"`
	CallbackParamIndex int         `json:"-"`
}

// HasCallback reports whether this function accepts a foreign callback interface.
func (f *FunctionDef) HasCallback() bool {
	return f.CallbackType != ""
}

// ClientInterfaceName returns the Go client interface name derived from the
// UniFFI component namespace (never hardcoded).
func (m *ComponentMetadata) ClientInterfaceName() string {
	return snakeToPascal(m.Namespace) + "Client"
}

func (m *ComponentMetadata) FindRecord(name string) *RecordDef {
	for i := range m.Records {
		if m.Records[i].Name == name {
			return &m.Records[i]
		}
	}
	return nil
}

func (m *ComponentMetadata) FindEnum(name string) *EnumDef {
	for i := range m.Enums {
		if m.Enums[i].Name == name {
			return &m.Enums[i]
		}
	}
	return nil
}

func (m *ComponentMetadata) FindError(name string) *EnumDef {
	for i := range m.Enums {
		if m.Enums[i].Name == name && m.Enums[i].IsError {
			return &m.Enums[i]
		}
	}
	return nil
}

func (m *ComponentMetadata) FindCallbackInterface(name string) *CallbackInterfaceDef {
	for i := range m.CallbackInterfaces {
		if m.CallbackInterfaces[i].Name == name {
			return &m.CallbackInterfaces[i]
		}
	}
	return nil
}

// Upstream uniffi_meta 0.33.0 metadata item codes (uniffi_meta/src/metadata.rs).
const (
	metaCodeFunc              uint8 = 0
	metaCodeMethod            uint8 = 1
	metaCodeRecord            uint8 = 2
	metaCodeEnum              uint8 = 3
	metaCodeInterface         uint8 = 4
	metaCodeNamespace         uint8 = 6
	metaCodeConstructor       uint8 = 7
	metaCodeUDLFile           uint8 = 8
	metaCodeCallbackInterface uint8 = 9
	metaCodeTraitMethod       uint8 = 10
	metaCodeUniffiTrait       uint8 = 11
	metaCodeTraitInterface    uint8 = 12
	metaCodeObjectTraitImpl   uint8 = 14
	metaCodeCustomType        uint8 = 15

	// Upstream uniffi_meta type codes.
	typeCodeU8                uint8 = 0
	typeCodeU16               uint8 = 1
	typeCodeU32               uint8 = 2
	typeCodeU64               uint8 = 3
	typeCodeI8                uint8 = 4
	typeCodeI16               uint8 = 5
	typeCodeI32               uint8 = 6
	typeCodeI64               uint8 = 7
	typeCodeF32               uint8 = 8
	typeCodeF64               uint8 = 9
	typeCodeBool              uint8 = 10
	typeCodeString            uint8 = 11
	typeCodeOption            uint8 = 12
	typeCodeRecord            uint8 = 13
	typeCodeEnum              uint8 = 14
	typeCodeInterface         uint8 = 16
	typeCodeVec               uint8 = 17
	typeCodeHashMap           uint8 = 18
	typeCodeSystemTime        uint8 = 19
	typeCodeDuration          uint8 = 20
	typeCodeCallbackInterface uint8 = 21
	typeCodeCustom            uint8 = 22
	typeCodeResult            uint8 = 23
	typeCodeTraitInterface    uint8 = 24
	typeCodeBox               uint8 = 26
	typeCodeHashSet           uint8 = 27
	typeCodeUnit              uint8 = 255

	// EnumShape discriminants.
	enumShapeEnum      uint8 = 0
	enumShapeRichError uint8 = 1
	enumShapeFlatError uint8 = 2

	// Literal codes.
	litStr      uint8 = 0
	litInt      uint8 = 1
	litFloat    uint8 = 2
	litBool     uint8 = 3
	litNone     uint8 = 4
	litSome     uint8 = 5
	litEmptySeq uint8 = 6
	litEmptyMap uint8 = 7
	litEmptySet uint8 = 8

	// DefaultValue codes.
	defValueDefault uint8 = 0
	defValueLiteral uint8 = 1
)

// loadMetadataFromJSON parses a uniffi_meta JSON export and validates it.
func loadMetadataFromJSON(path, namespaceOverride, initSymbol string) (*ComponentMetadata, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read metadata JSON %s: %w", path, err)
	}
	return parseMetadataJSON(data, namespaceOverride, initSymbol)
}

type jsonComponentMetadata struct {
	Namespace          string                 `json:"namespace"`
	CrateName          string                 `json:"crate_name,omitempty"`
	Records            []RecordDef            `json:"records,omitempty"`
	Enums              []EnumDef              `json:"enums,omitempty"`
	CallbackInterfaces []CallbackInterfaceDef `json:"callback_interfaces,omitempty"`
	Functions          []FunctionDef          `json:"functions,omitempty"`
	UnsupportedItems   []string               `json:"unsupported_items,omitempty"`
}

func parseMetadataJSON(data []byte, namespaceOverride, initSymbol string) (*ComponentMetadata, error) {
	var raw jsonComponentMetadata
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&raw); err != nil {
		return nil, fmt.Errorf("decode uniffi_meta JSON: %w", err)
	}
	if len(raw.UnsupportedItems) > 0 {
		return nil, fmt.Errorf("unsupported uniffi_meta item(s): %s", strings.Join(raw.UnsupportedItems, ", "))
	}

	ns := raw.Namespace
	if namespaceOverride != "" {
		ns = namespaceOverride
	}
	if ns == "" {
		return nil, fmt.Errorf("metadata JSON has no namespace and --namespace was not provided")
	}

	meta := &ComponentMetadata{
		Namespace:          ns,
		CrateName:          raw.CrateName,
		InitSymbol:         initSymbol,
		Records:            raw.Records,
		Enums:              raw.Enums,
		CallbackInterfaces: raw.CallbackInterfaces,
		Functions:          raw.Functions,
	}
	return finalizeMetadata(meta)
}

// loadMetadataFromLibrary extracts upstream UNIFFI_META_* symbols from a compiled
// Rust library (.a, .rlib, .so, .dylib, .o) and decodes them using the upstream
// uniffi_meta binary format.
func loadMetadataFromLibrary(path, namespaceOverride, initSymbol string) (*ComponentMetadata, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read library %s: %w", path, err)
	}
	blobs, err := extractMetaSymbolsFromBytes(data)
	if err != nil {
		return nil, fmt.Errorf("extract UNIFFI_META symbols from %s: %w", path, err)
	}
	if len(blobs) == 0 {
		return nil, fmt.Errorf("no UNIFFI_META_* symbols found in %s", path)
	}
	return decodeMetaBlobs(blobs, namespaceOverride, initSymbol)
}

type rawMetaSymbol struct {
	name string
	data []byte
}

func isMetadataSymbol(name string) bool {
	name = strings.TrimPrefix(name, "_")
	return strings.HasPrefix(name, "UNIFFI_META")
}

func extractMetaSymbolsFromBytes(data []byte) ([]rawMetaSymbol, error) {
	seen := map[string]bool{}
	var out []rawMetaSymbol
	if err := collectMetaSymbols(data, seen, &out); err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool { return out[i].name < out[j].name })
	return out, nil
}

func collectMetaSymbols(data []byte, seen map[string]bool, out *[]rawMetaSymbol) error {
	if bytes.HasPrefix(data, []byte("!<arch>\n")) {
		return collectFromArchive(data, seen, out)
	}
	if len(data) >= 4 && bytes.Equal(data[:4], []byte{0x7f, 'E', 'L', 'F'}) {
		return collectFromELF(data, seen, out)
	}
	if len(data) >= 4 {
		magic := binary.LittleEndian.Uint32(data[:4])
		if magic == macho.Magic32 || magic == macho.Magic64 || magic == macho.MagicFat ||
			binary.BigEndian.Uint32(data[:4]) == macho.MagicFat {
			return collectFromMachO(data, seen, out)
		}
	}
	return fmt.Errorf("unsupported binary format (expected ar archive, ELF, or Mach-O)")
}

func collectFromArchive(data []byte, seen map[string]bool, out *[]rawMetaSymbol) error {
	pos := 8 // skip "!<arch>\n"
	var gnuNames []byte

	for pos+60 <= len(data) {
		hdr := data[pos : pos+60]
		if hdr[58] != '`' || hdr[59] != '\n' {
			return fmt.Errorf("malformed ar header at offset %d", pos)
		}
		rawName := strings.TrimRight(string(hdr[0:16]), " ")
		sizeStr := strings.TrimSpace(string(hdr[48:58]))
		size, err := strconv.ParseInt(sizeStr, 10, 64)
		if err != nil || size < 0 {
			return fmt.Errorf("malformed ar member size %q at offset %d", sizeStr, pos)
		}
		bodyStart := pos + 60
		bodyEnd := bodyStart + int(size)
		if bodyEnd > len(data) {
			return fmt.Errorf("truncated ar member %q at offset %d", rawName, pos)
		}
		member := data[bodyStart:bodyEnd]
		pos = bodyEnd
		if size%2 == 1 && pos < len(data) {
			pos++
		}

		// GNU extended filename table.
		if rawName == "//" {
			gnuNames = member
			continue
		}
		// Symbol tables.
		if rawName == "/" || rawName == "/SYM64/" || rawName == "__.SYMDEF" || rawName == "__.SYMDEF SORTED" {
			continue
		}

		name := rawName
		// BSD extended filename: #1/<len>
		if after, ok := strings.CutPrefix(rawName, "#1/"); ok {
			nameLen, err := strconv.Atoi(after)
			if err != nil || nameLen < 0 || nameLen > len(member) {
				return fmt.Errorf("malformed BSD ar filename %q", rawName)
			}
			name = strings.TrimRight(string(member[:nameLen]), "\x00")
			member = member[nameLen:]
		} else if after, ok := strings.CutPrefix(rawName, "/"); ok && len(gnuNames) > 0 {
			// GNU extended filename: /<offset>
			off, err := strconv.Atoi(after)
			if err == nil && off >= 0 && off < len(gnuNames) {
				rest := gnuNames[off:]
				if idx := bytes.IndexByte(rest, '\n'); idx >= 0 {
					rest = rest[:idx]
				}
				name = strings.TrimSuffix(string(rest), "/")
			}
		} else {
			name = strings.TrimSuffix(name, "/")
		}

		if name == "__.SYMDEF" || name == "__.SYMDEF SORTED" {
			continue
		}
		// Only inspect ELF or Mach-O object members; skip non-object files (e.g., rustc metadata rmeta).
		if len(member) < 4 {
			continue
		}
		isELF := bytes.Equal(member[:4], []byte{0x7f, 'E', 'L', 'F'})
		mLE := binary.LittleEndian.Uint32(member[:4])
		isMachO := mLE == macho.Magic32 || mLE == macho.Magic64
		if !isELF && !isMachO {
			continue
		}
		if err := collectMetaSymbols(member, seen, out); err != nil {
			return fmt.Errorf("archive member %s: %w", name, err)
		}
	}
	return nil
}

func collectFromELF(data []byte, seen map[string]bool, out *[]rawMetaSymbol) error {
	f, err := elf.NewFile(bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("parse ELF: %w", err)
	}
	defer f.Close()

	syms, err := f.Symbols()
	if err != nil && err != elf.ErrNoSymbols {
		return fmt.Errorf("read ELF symbols: %w", err)
	}
	dynSyms, dynErr := f.DynamicSymbols()
	if dynErr == nil {
		syms = append(syms, dynSyms...)
	}

	sectionCache := map[elf.SectionIndex][]byte{}
	for _, sym := range syms {
		if !isMetadataSymbol(sym.Name) {
			continue
		}
		cleanName := strings.TrimPrefix(sym.Name, "_")
		if seen[cleanName] {
			continue
		}
		if sym.Section == elf.SHN_UNDEF || int(sym.Section) >= len(f.Sections) {
			continue
		}
		sec := f.Sections[sym.Section]
		secData, ok := sectionCache[sym.Section]
		if !ok {
			secData, err = sec.Data()
			if err != nil {
				return fmt.Errorf("read ELF section %s for %s: %w", sec.Name, sym.Name, err)
			}
			sectionCache[sym.Section] = secData
		}
		if sym.Value < sec.Addr {
			continue
		}
		off := sym.Value - sec.Addr
		if off >= uint64(len(secData)) {
			continue
		}
		seen[cleanName] = true
		*out = append(*out, rawMetaSymbol{name: cleanName, data: secData[off:]})
	}
	return nil
}

func collectFromMachO(data []byte, seen map[string]bool, out *[]rawMetaSymbol) error {
	if fat, err := macho.NewFatFile(bytes.NewReader(data)); err == nil {
		defer fat.Close()
		if len(fat.Arches) == 0 {
			return fmt.Errorf("empty Mach-O fat binary")
		}
		arch := fat.Arches[0]
		slice := data[arch.Offset : arch.Offset+arch.Size]
		return collectMetaSymbols(slice, seen, out)
	}
	f, err := macho.NewFile(bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("parse Mach-O: %w", err)
	}
	defer f.Close()
	if f.Symtab == nil {
		return nil
	}
	sectionCache := map[uint8][]byte{}
	for _, sym := range f.Symtab.Syms {
		if !isMetadataSymbol(sym.Name) {
			continue
		}
		cleanName := strings.TrimPrefix(sym.Name, "_")
		if seen[cleanName] {
			continue
		}
		if sym.Sect == 0 || int(sym.Sect) > len(f.Sections) {
			continue
		}
		sec := f.Sections[sym.Sect-1]
		secData, ok := sectionCache[sym.Sect]
		if !ok {
			secData, err = sec.Data()
			if err != nil {
				return fmt.Errorf("read Mach-O section %s for %s: %w", sec.Name, sym.Name, err)
			}
			sectionCache[sym.Sect] = secData
		}
		if sym.Value < sec.Addr {
			continue
		}
		off := sym.Value - sec.Addr
		if off >= uint64(len(secData)) {
			continue
		}
		seen[cleanName] = true
		*out = append(*out, rawMetaSymbol{name: cleanName, data: secData[off:]})
	}
	return nil
}

// metaBinReader decodes one upstream uniffi_meta binary blob (uniffi_meta 0.33.0).
type metaBinReader struct {
	buf []byte
}

func (r *metaBinReader) readU8() (uint8, error) {
	if len(r.buf) < 1 {
		return 0, fmt.Errorf("unexpected EOF reading u8")
	}
	v := r.buf[0]
	r.buf = r.buf[1:]
	return v, nil
}

func (r *metaBinReader) peekU8() (uint8, error) {
	if len(r.buf) < 1 {
		return 0, fmt.Errorf("unexpected EOF peeking u8")
	}
	return r.buf[0], nil
}

func (r *metaBinReader) readU16LE() (uint16, error) {
	if len(r.buf) < 2 {
		return 0, fmt.Errorf("unexpected EOF reading u16")
	}
	v := binary.LittleEndian.Uint16(r.buf[:2])
	r.buf = r.buf[2:]
	return v, nil
}

func (r *metaBinReader) readU32LE() (uint32, error) {
	if len(r.buf) < 4 {
		return 0, fmt.Errorf("unexpected EOF reading u32")
	}
	v := binary.LittleEndian.Uint32(r.buf[:4])
	r.buf = r.buf[4:]
	return v, nil
}

func (r *metaBinReader) readBool() (bool, error) {
	v, err := r.readU8()
	if err != nil {
		return false, err
	}
	return v == 1, nil
}

func (r *metaBinReader) readString() (string, error) {
	n, err := r.readU8()
	if err != nil {
		return "", err
	}
	if len(r.buf) < int(n) {
		return "", fmt.Errorf("unexpected EOF reading string of len %d", n)
	}
	s := string(r.buf[:n])
	r.buf = r.buf[n:]
	return s, nil
}

func (r *metaBinReader) readOptionalString() (string, error) {
	ok, err := r.readBool()
	if err != nil || !ok {
		return "", err
	}
	return r.readString()
}

func (r *metaBinReader) readLongString() (string, error) {
	n, err := r.readU16LE()
	if err != nil {
		return "", err
	}
	if len(r.buf) < int(n) {
		return "", fmt.Errorf("unexpected EOF reading long string of len %d", n)
	}
	s := string(r.buf[:n])
	r.buf = r.buf[n:]
	return s, nil
}

func (r *metaBinReader) readType() (UniFFIType, error) {
	code, err := r.readU8()
	if err != nil {
		return UniFFIType{}, err
	}
	switch code {
	case typeCodeU8:
		return UniFFIType{Kind: "u8"}, nil
	case typeCodeI8:
		return UniFFIType{Kind: "i8"}, nil
	case typeCodeU16:
		return UniFFIType{Kind: "u16"}, nil
	case typeCodeI16:
		return UniFFIType{Kind: "i16"}, nil
	case typeCodeU32:
		return UniFFIType{Kind: "u32"}, nil
	case typeCodeI32:
		return UniFFIType{Kind: "i32"}, nil
	case typeCodeU64:
		return UniFFIType{Kind: "u64"}, nil
	case typeCodeI64:
		return UniFFIType{Kind: "i64"}, nil
	case typeCodeF32:
		return UniFFIType{Kind: "f32"}, nil
	case typeCodeF64:
		return UniFFIType{Kind: "f64"}, nil
	case typeCodeBool:
		return UniFFIType{Kind: "bool"}, nil
	case typeCodeString:
		return UniFFIType{Kind: "string"}, nil
	case typeCodeDuration:
		return UniFFIType{Kind: "duration"}, nil
	case typeCodeSystemTime:
		return UniFFIType{Kind: "timestamp"}, nil
	case typeCodeRecord:
		mp, err := r.readString()
		if err != nil {
			return UniFFIType{}, err
		}
		name, err := r.readString()
		if err != nil {
			return UniFFIType{}, err
		}
		return UniFFIType{Kind: "record", ModulePath: mp, Name: name}, nil
	case typeCodeEnum:
		mp, err := r.readString()
		if err != nil {
			return UniFFIType{}, err
		}
		name, err := r.readString()
		if err != nil {
			return UniFFIType{}, err
		}
		return UniFFIType{Kind: "enum", ModulePath: mp, Name: name}, nil
	case typeCodeInterface:
		mp, err := r.readString()
		if err != nil {
			return UniFFIType{}, err
		}
		name, err := r.readString()
		if err != nil {
			return UniFFIType{}, err
		}
		return UniFFIType{Kind: "object", ModulePath: mp, Name: name}, nil
	case typeCodeTraitInterface:
		mp, err := r.readString()
		if err != nil {
			return UniFFIType{}, err
		}
		name, err := r.readString()
		if err != nil {
			return UniFFIType{}, err
		}
		if _, err := r.readU8(); err != nil {
			return UniFFIType{}, err
		}
		return UniFFIType{Kind: "trait_interface", ModulePath: mp, Name: name}, nil
	case typeCodeCallbackInterface:
		mp, err := r.readString()
		if err != nil {
			return UniFFIType{}, err
		}
		name, err := r.readString()
		if err != nil {
			return UniFFIType{}, err
		}
		return UniFFIType{Kind: "callback_interface", ModulePath: mp, Name: name}, nil
	case typeCodeCustom:
		mp, err := r.readString()
		if err != nil {
			return UniFFIType{}, err
		}
		name, err := r.readString()
		if err != nil {
			return UniFFIType{}, err
		}
		builtin, err := r.readType()
		if err != nil {
			return UniFFIType{}, err
		}
		return UniFFIType{Kind: "custom", ModulePath: mp, Name: name, Inner: &builtin}, nil
	case typeCodeOption:
		inner, err := r.readType()
		if err != nil {
			return UniFFIType{}, err
		}
		return UniFFIType{Kind: "optional", Inner: &inner}, nil
	case typeCodeBox:
		// Box<T> is transparent on the UniFFI wire format.
		return r.readType()
	case typeCodeVec:
		inner, err := r.readType()
		if err != nil {
			return UniFFIType{}, err
		}
		if inner.Kind == "u8" {
			return UniFFIType{Kind: "bytes"}, nil
		}
		return UniFFIType{Kind: "sequence", Inner: &inner}, nil
	case typeCodeHashMap:
		k, err := r.readType()
		if err != nil {
			return UniFFIType{}, err
		}
		v, err := r.readType()
		if err != nil {
			return UniFFIType{}, err
		}
		return UniFFIType{Kind: "map", Key: &k, Value: &v}, nil
	case typeCodeHashSet:
		inner, err := r.readType()
		if err != nil {
			return UniFFIType{}, err
		}
		return UniFFIType{Kind: "set", Inner: &inner}, nil
	default:
		return UniFFIType{}, fmt.Errorf("unexpected uniffi_meta type code %d", code)
	}
}

func (r *metaBinReader) readOptionalType() (*UniFFIType, error) {
	peek, err := r.peekU8()
	if err != nil {
		return nil, err
	}
	if peek == typeCodeUnit {
		_, _ = r.readU8()
		return nil, nil
	}
	t, err := r.readType()
	if err != nil {
		return nil, err
	}
	return &t, nil
}

func (r *metaBinReader) readReturnType() (ret *UniFFIType, throws *UniFFIType, err error) {
	peek, err := r.peekU8()
	if err != nil {
		return nil, nil, err
	}
	if peek == typeCodeUnit {
		_, _ = r.readU8()
		return nil, nil, nil
	}
	if peek == typeCodeResult {
		_, _ = r.readU8()
		ret, err = r.readOptionalType()
		if err != nil {
			return nil, nil, err
		}
		throws, err = r.readOptionalType()
		if err != nil {
			return nil, nil, err
		}
		return ret, throws, nil
	}
	t, err := r.readType()
	if err != nil {
		return nil, nil, err
	}
	return &t, nil, nil
}

func (r *metaBinReader) skipOptionalDefault() error {
	has, err := r.readBool()
	if err != nil || !has {
		return err
	}
	return r.skipDefault()
}

func (r *metaBinReader) skipDefault() error {
	kind, err := r.readU8()
	if err != nil {
		return err
	}
	switch kind {
	case defValueDefault:
		return nil
	case defValueLiteral:
		return r.skipLiteral()
	default:
		return fmt.Errorf("unexpected default value code %d", kind)
	}
}

func (r *metaBinReader) skipOptionalLiteral() error {
	has, err := r.readBool()
	if err != nil || !has {
		return err
	}
	return r.skipLiteral()
}

func (r *metaBinReader) skipLiteral() error {
	kind, err := r.readU8()
	if err != nil {
		return err
	}
	switch kind {
	case litStr, litInt, litFloat:
		_, err = r.readString()
		return err
	case litBool:
		_, err = r.readBool()
		return err
	case litNone, litEmptySeq, litEmptyMap, litEmptySet:
		return nil
	case litSome:
		return r.skipDefault()
	default:
		return fmt.Errorf("unexpected literal kind code %d", kind)
	}
}

func (r *metaBinReader) readFields() ([]FieldDef, error) {
	n, err := r.readU32LE()
	if err != nil {
		return nil, err
	}
	fields := make([]FieldDef, 0, n)
	for range n {
		name, err := r.readString()
		if err != nil {
			return nil, err
		}
		if _, err := r.readOptionalString(); err != nil {
			return nil, err
		}
		ty, err := r.readType()
		if err != nil {
			return nil, err
		}
		if err := r.skipOptionalDefault(); err != nil {
			return nil, err
		}
		if _, err := r.readLongString(); err != nil {
			return nil, err
		}
		fields = append(fields, FieldDef{Name: name, Type: ty})
	}
	return fields, nil
}

func (r *metaBinReader) readInputs() ([]FieldDef, error) {
	n, err := r.readU32LE()
	if err != nil {
		return nil, err
	}
	inputs := make([]FieldDef, 0, n)
	for range n {
		name, err := r.readString()
		if err != nil {
			return nil, err
		}
		ty, err := r.readType()
		if err != nil {
			return nil, err
		}
		// PassBy: by_ref (bool), by_mut_ref (bool)
		if _, err := r.readBool(); err != nil {
			return nil, err
		}
		if _, err := r.readBool(); err != nil {
			return nil, err
		}
		if err := r.skipOptionalDefault(); err != nil {
			return nil, err
		}
		inputs = append(inputs, FieldDef{Name: name, Type: ty})
	}
	return inputs, nil
}

func decodeMetaBlobs(blobs []rawMetaSymbol, namespaceOverride, initSymbol string) (*ComponentMetadata, error) {
	type nsEntry struct {
		crateName string
		name      string
	}
	var namespaces []nsEntry
	var records []RecordDef
	var enums []EnumDef
	var callbacks []CallbackInterfaceDef
	var traitMethods []struct {
		modulePath string
		traitName  string
		method     CallbackMethodDef
	}
	var functions []FunctionDef
	var unsupported []string

	for _, blob := range blobs {
		r := &metaBinReader{buf: blob.data}
		code, err := r.readU8()
		if err != nil {
			return nil, fmt.Errorf("symbol %s: %w", blob.name, err)
		}
		switch code {
		case metaCodeNamespace:
			cn, err := r.readString()
			if err != nil {
				return nil, fmt.Errorf("symbol %s: %w", blob.name, err)
			}
			nm, err := r.readString()
			if err != nil {
				return nil, fmt.Errorf("symbol %s: %w", blob.name, err)
			}
			namespaces = append(namespaces, nsEntry{crateName: cn, name: nm})

		case metaCodeUDLFile:
			// Ignore UDL file stubs.
			continue

		case metaCodeRecord:
			mp, err := r.readString()
			if err != nil {
				return nil, fmt.Errorf("symbol %s: %w", blob.name, err)
			}
			name, err := r.readString()
			if err != nil {
				return nil, fmt.Errorf("symbol %s: %w", blob.name, err)
			}
			if _, err := r.readOptionalString(); err != nil {
				return nil, fmt.Errorf("symbol %s: %w", blob.name, err)
			}
			fields, err := r.readFields()
			if err != nil {
				return nil, fmt.Errorf("symbol %s record %s: %w", blob.name, name, err)
			}
			if _, err := r.readLongString(); err != nil {
				return nil, fmt.Errorf("symbol %s record %s: %w", blob.name, name, err)
			}
			records = append(records, RecordDef{Name: name, ModulePath: mp, Fields: fields})

		case metaCodeEnum:
			mp, err := r.readString()
			if err != nil {
				return nil, fmt.Errorf("symbol %s: %w", blob.name, err)
			}
			name, err := r.readString()
			if err != nil {
				return nil, fmt.Errorf("symbol %s: %w", blob.name, err)
			}
			if _, err := r.readOptionalString(); err != nil {
				return nil, fmt.Errorf("symbol %s: %w", blob.name, err)
			}
			shape, err := r.readU8()
			if err != nil {
				return nil, fmt.Errorf("symbol %s enum %s: %w", blob.name, name, err)
			}
			hasDiscr, err := r.readBool()
			if err != nil {
				return nil, fmt.Errorf("symbol %s enum %s: %w", blob.name, name, err)
			}
			if hasDiscr {
				if _, err := r.readType(); err != nil {
					return nil, fmt.Errorf("symbol %s enum %s discr: %w", blob.name, name, err)
				}
			}
			var isError, flatError bool
			switch shape {
			case enumShapeEnum:
			case enumShapeRichError:
				isError = true
			case enumShapeFlatError:
				isError = true
				flatError = true
			default:
				return nil, fmt.Errorf("symbol %s enum %s: unexpected enum shape %d", blob.name, name, shape)
			}
			nVars, err := r.readU32LE()
			if err != nil {
				return nil, fmt.Errorf("symbol %s enum %s: %w", blob.name, name, err)
			}
			variants := make([]EnumVariant, 0, nVars)
			for idx := range nVars {
				vName, err := r.readString()
				if err != nil {
					return nil, fmt.Errorf("symbol %s enum %s: %w", blob.name, name, err)
				}
				if _, err := r.readOptionalString(); err != nil {
					return nil, fmt.Errorf("symbol %s enum %s: %w", blob.name, name, err)
				}
				var vFields []FieldDef
				if !flatError {
					if err := r.skipOptionalLiteral(); err != nil {
						return nil, fmt.Errorf("symbol %s enum %s variant %s: %w", blob.name, name, vName, err)
					}
					vFields, err = r.readFields()
					if err != nil {
						return nil, fmt.Errorf("symbol %s enum %s variant %s: %w", blob.name, name, vName, err)
					}
				}
				if _, err := r.readLongString(); err != nil {
					return nil, fmt.Errorf("symbol %s enum %s variant %s: %w", blob.name, name, vName, err)
				}
				variants = append(variants, EnumVariant{
					Name:   vName,
					Index:  int32(idx + 1),
					Fields: vFields,
				})
			}
			// non_exhaustive + docstring
			if _, err := r.readBool(); err != nil {
				return nil, fmt.Errorf("symbol %s enum %s: %w", blob.name, name, err)
			}
			if _, err := r.readLongString(); err != nil {
				return nil, fmt.Errorf("symbol %s enum %s: %w", blob.name, name, err)
			}
			enums = append(enums, EnumDef{
				Name:       name,
				ModulePath: mp,
				IsError:    isError,
				FlatError:  flatError,
				Variants:   variants,
			})

		case metaCodeCallbackInterface:
			mp, err := r.readString()
			if err != nil {
				return nil, fmt.Errorf("symbol %s: %w", blob.name, err)
			}
			name, err := r.readString()
			if err != nil {
				return nil, fmt.Errorf("symbol %s: %w", blob.name, err)
			}
			if _, err := r.readLongString(); err != nil {
				return nil, fmt.Errorf("symbol %s callback %s: %w", blob.name, name, err)
			}
			callbacks = append(callbacks, CallbackInterfaceDef{Name: name, ModulePath: mp})

		case metaCodeTraitMethod:
			mp, err := r.readString()
			if err != nil {
				return nil, fmt.Errorf("symbol %s: %w", blob.name, err)
			}
			traitName, err := r.readString()
			if err != nil {
				return nil, fmt.Errorf("symbol %s: %w", blob.name, err)
			}
			index, err := r.readU32LE()
			if err != nil {
				return nil, fmt.Errorf("symbol %s: %w", blob.name, err)
			}
			name, err := r.readString()
			if err != nil {
				return nil, fmt.Errorf("symbol %s: %w", blob.name, err)
			}
			if _, err := r.readOptionalString(); err != nil {
				return nil, fmt.Errorf("symbol %s: %w", blob.name, err)
			}
			isAsync, err := r.readBool()
			if err != nil {
				return nil, fmt.Errorf("symbol %s: %w", blob.name, err)
			}
			inputs, err := r.readInputs()
			if err != nil {
				return nil, fmt.Errorf("symbol %s trait method %s.%s: %w", blob.name, traitName, name, err)
			}
			retTy, throwsTy, err := r.readReturnType()
			if err != nil {
				return nil, fmt.Errorf("symbol %s trait method %s.%s: %w", blob.name, traitName, name, err)
			}
			if _, err := r.readLongString(); err != nil {
				return nil, fmt.Errorf("symbol %s trait method %s.%s: %w", blob.name, traitName, name, err)
			}
			traitMethods = append(traitMethods, struct {
				modulePath string
				traitName  string
				method     CallbackMethodDef
			}{
				modulePath: mp,
				traitName:  traitName,
				method: CallbackMethodDef{
					Name:       name,
					Index:      index,
					MethodID:   index + 1,
					IsAsync:    isAsync,
					Params:     inputs,
					ReturnType: retTy,
					ErrorType:  throwsTy,
				},
			})

		case metaCodeFunc:
			mp, err := r.readString()
			if err != nil {
				return nil, fmt.Errorf("symbol %s: %w", blob.name, err)
			}
			name, err := r.readString()
			if err != nil {
				return nil, fmt.Errorf("symbol %s: %w", blob.name, err)
			}
			if _, err := r.readOptionalString(); err != nil {
				return nil, fmt.Errorf("symbol %s: %w", blob.name, err)
			}
			isAsync, err := r.readBool()
			if err != nil {
				return nil, fmt.Errorf("symbol %s: %w", blob.name, err)
			}
			inputs, err := r.readInputs()
			if err != nil {
				return nil, fmt.Errorf("symbol %s fn %s: %w", blob.name, name, err)
			}
			retTy, throwsTy, err := r.readReturnType()
			if err != nil {
				return nil, fmt.Errorf("symbol %s fn %s: %w", blob.name, name, err)
			}
			if _, err := r.readLongString(); err != nil {
				return nil, fmt.Errorf("symbol %s fn %s: %w", blob.name, name, err)
			}
			functions = append(functions, FunctionDef{
				Name:       name,
				ModulePath: mp,
				IsAsync:    isAsync,
				Params:     inputs,
				ReturnType: retTy,
				ErrorType:  throwsTy,
			})

		case metaCodeInterface, metaCodeTraitInterface, metaCodeMethod, metaCodeConstructor,
			metaCodeUniffiTrait, metaCodeObjectTraitImpl, metaCodeCustomType:
			unsupported = append(unsupported, fmt.Sprintf("%s (code=%d)", blob.name, code))

		default:
			return nil, fmt.Errorf("symbol %s: unsupported uniffi_meta item code %d", blob.name, code)
		}
	}

	if len(unsupported) > 0 {
		return nil, fmt.Errorf("unsupported uniffi_meta item(s): %s", strings.Join(unsupported, ", "))
	}

	// Attach trait methods to their callback interfaces.
	cbByName := map[string]*CallbackInterfaceDef{}
	for i := range callbacks {
		cbByName[callbacks[i].Name] = &callbacks[i]
	}
	for _, tm := range traitMethods {
		cb, ok := cbByName[tm.traitName]
		if !ok {
			return nil, fmt.Errorf("trait method %s.%s references unknown callback interface", tm.traitName, tm.method.Name)
		}
		cb.Methods = append(cb.Methods, tm.method)
	}

	ns := namespaceOverride
	crateName := ""
	if len(namespaces) > 0 {
		if ns == "" {
			ns = namespaces[0].name
			crateName = namespaces[0].crateName
		} else {
			for _, n := range namespaces {
				if n.name == ns || n.crateName == ns {
					crateName = n.crateName
					break
				}
			}
		}
	}
	if ns == "" {
		return nil, fmt.Errorf("no UNIFFI_META_NAMESPACE found and --namespace was not provided")
	}

	meta := &ComponentMetadata{
		Namespace:          ns,
		CrateName:          crateName,
		InitSymbol:         initSymbol,
		Records:            records,
		Enums:              enums,
		CallbackInterfaces: callbacks,
		Functions:          functions,
	}
	return finalizeMetadata(meta)
}

func finalizeMetadata(meta *ComponentMetadata) (*ComponentMetadata, error) {
	if meta.InitSymbol == "" {
		meta.InitSymbol = "init_" + meta.Namespace + "_engine"
	}
	meta.Opcode = componentOpcode(meta.Namespace)

	// Deterministic ordering across platforms/builds.
	sort.Slice(meta.Records, func(i, j int) bool { return meta.Records[i].Name < meta.Records[j].Name })
	sort.Slice(meta.Enums, func(i, j int) bool { return meta.Enums[i].Name < meta.Enums[j].Name })
	sort.Slice(meta.CallbackInterfaces, func(i, j int) bool { return meta.CallbackInterfaces[i].Name < meta.CallbackInterfaces[j].Name })
	sort.Slice(meta.Functions, func(i, j int) bool { return meta.Functions[i].Name < meta.Functions[j].Name })

	for i := range meta.Enums {
		for j := range meta.Enums[i].Variants {
			if meta.Enums[i].Variants[j].Index == 0 {
				meta.Enums[i].Variants[j].Index = int32(j + 1)
			}
		}
	}

	cbMap := map[string]*CallbackInterfaceDef{}
	for i := range meta.CallbackInterfaces {
		cb := &meta.CallbackInterfaces[i]
		if cb.IfaceID == 0 {
			cb.IfaceID = componentOpcode(meta.Namespace + "::" + cb.Name)
		}
		sort.Slice(cb.Methods, func(a, b int) bool {
			if cb.Methods[a].Index != cb.Methods[b].Index {
				return cb.Methods[a].Index < cb.Methods[b].Index
			}
			return cb.Methods[a].Name < cb.Methods[b].Name
		})
		for j := range cb.Methods {
			if cb.Methods[j].MethodID == 0 {
				cb.Methods[j].MethodID = uint32(j + 1)
			}
			// Guardrail: synchronous callback VTables would block Rust worker threads.
			if !cb.Methods[j].IsAsync {
				return nil, fmt.Errorf("callback_interface %s.%s must be async (synchronous callbacks would block Gusset worker threads)", cb.Name, cb.Methods[j].Name)
			}
		}
		cbMap[cb.Name] = cb
	}

	// Validate all types fail-closed.
	for _, rec := range meta.Records {
		for _, f := range rec.Fields {
			if err := validateType(meta, f.Type, false); err != nil {
				return nil, fmt.Errorf("record %s.%s: %w", rec.Name, f.Name, err)
			}
		}
	}
	for _, e := range meta.Enums {
		for _, v := range e.Variants {
			for _, f := range v.Fields {
				if err := validateType(meta, f.Type, false); err != nil {
					return nil, fmt.Errorf("enum %s::%s.%s: %w", e.Name, v.Name, f.Name, err)
				}
			}
		}
	}
	for _, cb := range meta.CallbackInterfaces {
		for _, m := range cb.Methods {
			for _, p := range m.Params {
				if err := validateType(meta, p.Type, false); err != nil {
					return nil, fmt.Errorf("callback %s.%s param %s: %w", cb.Name, m.Name, p.Name, err)
				}
			}
			if m.ReturnType != nil {
				if err := validateType(meta, *m.ReturnType, false); err != nil {
					return nil, fmt.Errorf("callback %s.%s return: %w", cb.Name, m.Name, err)
				}
			}
			if m.ErrorType != nil {
				if m.ErrorType.Kind != "enum" || meta.FindError(m.ErrorType.Name) == nil {
					return nil, fmt.Errorf("callback %s.%s error type %q must be a #[derive(uniffi::Error)] enum", cb.Name, m.Name, m.ErrorType.Name)
				}
			}
		}
	}

	if len(meta.Functions) > 250 {
		return nil, fmt.Errorf("too many exported functions (%d > 250)", len(meta.Functions))
	}

	for i := range meta.Functions {
		fn := &meta.Functions[i]
		fn.FnID = uint8(i + 1)
		var wireParams []FieldDef
		for idx, p := range fn.Params {
			if p.Type.Kind == "callback_interface" {
				if _, ok := cbMap[p.Type.Name]; !ok {
					return nil, fmt.Errorf("fn %s param %s references unknown callback interface %q", fn.Name, p.Name, p.Type.Name)
				}
				if fn.CallbackType != "" {
					return nil, fmt.Errorf("fn %s: multiple callback interface parameters are not supported", fn.Name)
				}
				if !fn.IsAsync {
					return nil, fmt.Errorf("fn %s takes callback interface %s and must be async so Gusset worker threads do not block", fn.Name, p.Type.Name)
				}
				fn.CallbackParam = p.Name
				fn.CallbackType = p.Type.Name
				fn.CallbackParamIndex = idx
				continue
			}
			if err := validateType(meta, p.Type, false); err != nil {
				return nil, fmt.Errorf("fn %s param %s: %w", fn.Name, p.Name, err)
			}
			wireParams = append(wireParams, p)
		}
		fn.Params = wireParams

		if fn.IsAsync && fn.CallbackType == "" {
			return nil, fmt.Errorf("fn %s: async functions without a callback interface parameter are not supported yet", fn.Name)
		}
		if fn.ReturnType != nil {
			if err := validateType(meta, *fn.ReturnType, false); err != nil {
				return nil, fmt.Errorf("fn %s return: %w", fn.Name, err)
			}
		}
		if fn.ErrorType != nil {
			if fn.ErrorType.Kind != "enum" || meta.FindError(fn.ErrorType.Name) == nil {
				return nil, fmt.Errorf("fn %s error type %q must be a #[derive(uniffi::Error)] enum", fn.Name, fn.ErrorType.Name)
			}
		}
	}

	return meta, nil
}

func validateType(meta *ComponentMetadata, t UniFFIType, allowCallback bool) error {
	switch t.Kind {
	case "u8", "i8", "u16", "i16", "u32", "i32", "u64", "i64", "f32", "f64", "bool", "string", "bytes":
		return nil
	case "optional", "sequence":
		if t.Inner == nil {
			return fmt.Errorf("%s missing inner type", t.Kind)
		}
		return validateType(meta, *t.Inner, false)
	case "map":
		if t.Key == nil || t.Value == nil {
			return fmt.Errorf("map missing key or value type")
		}
		// Go map keys must be comparable.
		switch t.Key.Kind {
		case "u8", "i8", "u16", "i16", "u32", "i32", "u64", "i64", "bool", "string":
		case "enum":
			e := meta.FindEnum(t.Key.Name)
			if e == nil || !e.IsUnitOnly() {
				return fmt.Errorf("unsupported non-comparable map key enum %q", t.Key.Name)
			}
		default:
			return fmt.Errorf("unsupported map key type %q", t.Key.Kind)
		}
		return validateType(meta, *t.Value, false)
	case "record":
		if meta.FindRecord(t.Name) == nil {
			return fmt.Errorf("unknown record type %q", t.Name)
		}
		return nil
	case "enum":
		if meta.FindEnum(t.Name) == nil {
			return fmt.Errorf("unknown enum type %q", t.Name)
		}
		return nil
	case "callback_interface":
		if !allowCallback {
			return fmt.Errorf("callback_interface %q is only supported as a top-level async function parameter", t.Name)
		}
		if meta.FindCallbackInterface(t.Name) == nil {
			return fmt.Errorf("unknown callback_interface %q", t.Name)
		}
		return nil
	default:
		return fmt.Errorf("unsupported UniFFI type kind %q", t.Kind)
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
