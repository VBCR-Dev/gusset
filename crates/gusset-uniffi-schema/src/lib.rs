//! AST-based UniFFI schema validator and deterministic JSON metadata extractor
//! shared between `gusset-uniffi-macros` (compile-time validation and codegen)
//! and `tools/uniffi-bindgen-go` (Go + Rust scaffolding generation).

use std::collections::{HashMap, HashSet};
use std::fmt::Write as _;
use std::path::Path;
use syn::spanned::Spanned;

/// Deterministic nonzero 32-bit FNV-1a opcode matching
/// `crates/gusset/src/continuation.rs::component_opcode`.
pub const fn component_opcode(namespace: &str) -> u32 {
    let bytes = namespace.as_bytes();
    let mut hash: u32 = 0x811c_9dc5;
    let mut i = 0;
    while i < bytes.len() {
        hash ^= bytes[i] as u32;
        hash = hash.wrapping_mul(0x0100_0193);
        i += 1;
    }
    if hash == 0 { 1 } else { hash }
}

/// Supported UniFFI type representation.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum TypeRef {
    Void,
    Bool,
    I8,
    U8,
    I16,
    U16,
    I32,
    U32,
    I64,
    U64,
    F32,
    F64,
    String,
    Bytes,
    Vec(Box<TypeRef>),
    Option(Box<TypeRef>),
    Map {
        key: Box<TypeRef>,
        value: Box<TypeRef>,
    },
    Named(String),
}

impl TypeRef {
    /// Returns true if this type is valid as a `HashMap` key.
    pub fn is_valid_map_key(&self) -> bool {
        matches!(
            self,
            TypeRef::String
                | TypeRef::Bool
                | TypeRef::I8
                | TypeRef::U8
                | TypeRef::I16
                | TypeRef::U16
                | TypeRef::I32
                | TypeRef::U32
                | TypeRef::I64
                | TypeRef::U64
                | TypeRef::Named(_)
        )
    }
}

/// A named field or function parameter.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct FieldSchema {
    pub name: String,
    pub ty: TypeRef,
}

/// A `#[derive(uniffi::Record)]` struct.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct RecordSchema {
    pub name: String,
    pub fields: Vec<FieldSchema>,
}

/// A `#[derive(uniffi::Enum)]` enum.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct EnumSchema {
    pub name: String,
    pub variants: Vec<String>,
    pub catch_all_variant: Option<String>,
}

/// One variant of a `#[derive(uniffi::Error)]` enum.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ErrorVariantSchema {
    pub name: String,
    pub value: i32,
}

/// A `#[derive(uniffi::Error)]` enum.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ErrorSchema {
    pub name: String,
    pub code_prefix: String,
    pub variants: Vec<ErrorVariantSchema>,
}

/// One method on a `#[uniffi::export(callback_interface)]` trait.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct CallbackMethodSchema {
    pub name: String,
    pub method_id: u32,
    pub params: Vec<FieldSchema>,
    pub return_type: TypeRef,
    pub fallible: bool,
}

/// A `#[uniffi::export(callback_interface)]` trait.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct CallbackInterfaceSchema {
    pub name: String,
    pub iface_id: u32,
    pub methods: Vec<CallbackMethodSchema>,
}

/// Export mode of a `#[uniffi::export]` function.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum FunctionMode {
    Direct,
    Streaming,
    Framed,
}

impl FunctionMode {
    pub fn as_str(self) -> &'static str {
        match self {
            FunctionMode::Direct => "direct",
            FunctionMode::Streaming => "streaming",
            FunctionMode::Framed => "framed",
        }
    }
}

/// A `#[uniffi::export]` function.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct FunctionSchema {
    pub name: String,
    pub fn_id: u8,
    pub mode: FunctionMode,
    pub is_async: bool,
    pub has_ctx: bool,
    pub duration_millis: bool,
    pub params: Vec<FieldSchema>,
    pub return_type: TypeRef,
    pub error_type: Option<String>,
    pub callback_param: Option<String>,
    pub callback_type: Option<String>,
}

/// Parsed arguments inside `#[uniffi::export(...)]`.
#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub struct ExportAttrArgs {
    pub callback_interface: bool,
    pub streaming: bool,
    pub framed: bool,
    pub duration_millis: bool,
    pub returns: Option<String>,
}

/// Complete validated UniFFI component schema IR.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ComponentSchema {
    pub namespace: String,
    pub init_symbol: String,
    pub opcode: u32,
    pub enums: Vec<EnumSchema>,
    pub errors: Vec<ErrorSchema>,
    pub records: Vec<RecordSchema>,
    pub callback_interfaces: Vec<CallbackInterfaceSchema>,
    pub functions: Vec<FunctionSchema>,
}

/// Parses `#[uniffi::export(...)]` attribute arguments from tokens.
pub fn parse_export_attr_args(
    tokens: proc_macro2::TokenStream,
) -> Result<ExportAttrArgs, syn::Error> {
    let mut args = ExportAttrArgs::default();
    if tokens.is_empty() {
        return Ok(args);
    }
    let parser = syn::meta::parser(|meta| {
        if meta.path.is_ident("callback_interface") {
            args.callback_interface = true;
            Ok(())
        } else if meta.path.is_ident("streaming") {
            args.streaming = true;
            Ok(())
        } else if meta.path.is_ident("framed") {
            args.framed = true;
            Ok(())
        } else if meta.path.is_ident("duration_millis") {
            args.duration_millis = true;
            Ok(())
        } else if meta.path.is_ident("returns") {
            let value: syn::LitStr = meta.value()?.parse()?;
            args.returns = Some(value.value());
            Ok(())
        } else {
            Err(meta.error("unsupported #[uniffi::export(...)] argument"))
        }
    });
    syn::parse::Parser::parse2(parser, tokens)?;
    Ok(args)
}

/// Parses and validates a Rust `syn::Type` as a supported UniFFI value type.
///
/// Rejects unsupported types with a `syn::Error` anchored to the exact offending
/// type span.
pub fn parse_uniffi_type(ty: &syn::Type) -> Result<TypeRef, syn::Error> {
    parse_uniffi_type_inner(ty, false)
}

/// Parses a UniFFI return type, permitting `()`.
pub fn parse_uniffi_return_type(ty: &syn::Type) -> Result<TypeRef, syn::Error> {
    parse_uniffi_type_inner(ty, true)
}

fn parse_uniffi_type_inner(ty: &syn::Type, allow_void: bool) -> Result<TypeRef, syn::Error> {
    match ty {
        syn::Type::Tuple(t) if t.elems.is_empty() => {
            if allow_void {
                Ok(TypeRef::Void)
            } else {
                Err(syn::Error::new_spanned(
                    ty,
                    "unsupported UniFFI field/parameter type `()`: unit type is only allowed as a return type",
                ))
            }
        }
        syn::Type::Tuple(_) => Err(syn::Error::new_spanned(
            ty,
            "unsupported UniFFI type: tuples are not supported; define a #[derive(uniffi::Record)] struct instead",
        )),
        syn::Type::Reference(_) => Err(syn::Error::new_spanned(
            ty,
            "unsupported UniFFI type: references are not supported in UniFFI records or value positions; use owned types",
        )),
        syn::Type::Ptr(_) => Err(syn::Error::new_spanned(
            ty,
            "unsupported UniFFI type: raw pointers cannot cross the UniFFI boundary",
        )),
        syn::Type::Array(_) => Err(syn::Error::new_spanned(
            ty,
            "unsupported UniFFI type: fixed-size arrays are not supported; use Vec<T> instead",
        )),
        syn::Type::Slice(_) => Err(syn::Error::new_spanned(
            ty,
            "unsupported UniFFI type: slices are not supported; use Vec<T> instead",
        )),
        syn::Type::BareFn(_) => Err(syn::Error::new_spanned(
            ty,
            "unsupported UniFFI type: function pointers are not supported; use #[uniffi::export(callback_interface)] instead",
        )),
        syn::Type::ImplTrait(_) | syn::Type::TraitObject(_) => Err(syn::Error::new_spanned(
            ty,
            "unsupported UniFFI type: trait objects / impl Trait are only allowed for callback_interface function parameters",
        )),
        syn::Type::Group(g) => parse_uniffi_type_inner(&g.elem, allow_void),
        syn::Type::Paren(p) => parse_uniffi_type_inner(&p.elem, allow_void),
        syn::Type::Path(tp) => parse_path_type(ty, tp),
        _ => Err(syn::Error::new_spanned(
            ty,
            "unsupported UniFFI type; supported types are primitives (bool, i8..i64, u8..u64, f32, f64, String), Vec<T>, Option<T>, HashMap<K, V>, and #[derive(uniffi::Record|Enum)] types",
        )),
    }
}

fn parse_path_type(orig: &syn::Type, tp: &syn::TypePath) -> Result<TypeRef, syn::Error> {
    if tp.qself.is_some() {
        return Err(syn::Error::new_spanned(
            orig,
            "unsupported UniFFI type: qualified associated paths are not supported",
        ));
    }

    let segments: Vec<&syn::PathSegment> = tp.path.segments.iter().collect();
    let Some(last) = segments.last() else {
        return Err(syn::Error::new_spanned(orig, "empty type path"));
    };
    let last_name = last.ident.to_string();

    // Validate multi-segment paths: only allow well-known std/core/alloc paths for supported types.
    if segments.len() > 1 {
        let prefix: Vec<String> = segments[..segments.len() - 1]
            .iter()
            .map(|s| s.ident.to_string())
            .collect();
        let allowed_std = matches!(
            (prefix.as_slice(), last_name.as_str()),
            ([a, b], "HashMap") if (a == "std" || a == "hashbrown") && b == "collections"
        ) || matches!(
            (prefix.as_slice(), last_name.as_str()),
            ([a, b], "Vec") if (a == "std" || a == "alloc") && b == "vec"
        ) || matches!(
            (prefix.as_slice(), last_name.as_str()),
            ([a, b], "Option") if (a == "std" || a == "core") && b == "option"
        ) || matches!(
            (prefix.as_slice(), last_name.as_str()),
            ([a, b], "String") if (a == "std" || a == "alloc") && b == "string"
        );
        if !allowed_std {
            return Err(syn::Error::new_spanned(
                orig,
                format!(
                    "unsupported UniFFI type `{}`: external or module-qualified paths are not supported",
                    path_display(&tp.path)
                ),
            ));
        }
    }

    // Primitives
    let prim = match last_name.as_str() {
        "bool" => Some(TypeRef::Bool),
        "i8" => Some(TypeRef::I8),
        "u8" => Some(TypeRef::U8),
        "i16" => Some(TypeRef::I16),
        "u16" => Some(TypeRef::U16),
        "i32" => Some(TypeRef::I32),
        "u32" => Some(TypeRef::U32),
        "i64" => Some(TypeRef::I64),
        "u64" => Some(TypeRef::U64),
        "f32" => Some(TypeRef::F32),
        "f64" => Some(TypeRef::F64),
        "String" => Some(TypeRef::String),
        _ => None,
    };
    if let Some(p) = prim {
        if !matches!(last.arguments, syn::PathArguments::None) {
            return Err(syn::Error::new_spanned(
                orig,
                format!("primitive UniFFI type `{last_name}` does not accept generic arguments"),
            ));
        }
        return Ok(p);
    }

    // Explicitly rejected std/primitive types with actionable diagnostics.
    match last_name.as_str() {
        "usize" | "isize" => {
            return Err(syn::Error::new_spanned(
                orig,
                format!(
                    "unsupported UniFFI type `{last_name}`: pointer-sized integers are not FFI-portable; use u32/u64 or i32/i64"
                ),
            ));
        }
        "i128" | "u128" => {
            return Err(syn::Error::new_spanned(
                orig,
                format!(
                    "unsupported UniFFI type `{last_name}`: 128-bit integers are not supported in UniFFI"
                ),
            ));
        }
        "char" | "str" => {
            return Err(syn::Error::new_spanned(
                orig,
                format!("unsupported UniFFI type `{last_name}`: use `String` instead"),
            ));
        }
        "Box" | "Arc" | "Rc" | "RefCell" | "Cell" | "Mutex" | "RwLock" | "HashSet" | "BTreeSet"
        | "BTreeMap" | "VecDeque" | "LinkedList" | "Result" | "PathBuf" | "Path" | "OsString"
        | "File" | "Duration" | "Instant" | "SystemTime" | "Cow" | "Pin" | "PhantomData" => {
            return Err(syn::Error::new_spanned(
                orig,
                format!(
                    "unsupported UniFFI type `{last_name}`; supported types are primitives (bool, i8..i64, u8..u64, f32, f64, String), Vec<T>, Option<T>, HashMap<K, V>, and #[derive(uniffi::Record|Enum)] types"
                ),
            ));
        }
        _ => {}
    }

    // Compound types
    match last_name.as_str() {
        "Vec" => {
            let inner = extract_single_type_arg(orig, last, "Vec")?;
            let parsed = parse_uniffi_type_inner(inner, false)?;
            if parsed == TypeRef::U8 {
                return Ok(TypeRef::Bytes);
            }
            return Ok(TypeRef::Vec(Box::new(parsed)));
        }
        "Option" => {
            let inner = extract_single_type_arg(orig, last, "Option")?;
            let parsed = parse_uniffi_type_inner(inner, false)?;
            return Ok(TypeRef::Option(Box::new(parsed)));
        }
        "HashMap" => {
            let (k_ty, v_ty) = extract_two_type_args(orig, last, "HashMap")?;
            let key = parse_uniffi_type_inner(k_ty, false)?;
            if !key.is_valid_map_key() {
                return Err(syn::Error::new_spanned(
                    k_ty,
                    "unsupported HashMap key type in UniFFI: keys must be String, bool, integer primitives, or an enum",
                ));
            }
            let value = parse_uniffi_type_inner(v_ty, false)?;
            return Ok(TypeRef::Map {
                key: Box::new(key),
                value: Box::new(value),
            });
        }
        _ => {}
    }

    // Named user-defined Record or Enum (must not carry generic args).
    if !matches!(last.arguments, syn::PathArguments::None) {
        return Err(syn::Error::new_spanned(
            orig,
            format!(
                "unsupported generic UniFFI type `{last_name}`: only Vec<T>, Option<T>, and HashMap<K, V> are supported"
            ),
        ));
    }

    Ok(TypeRef::Named(last_name))
}

fn extract_single_type_arg<'a>(
    orig: &syn::Type,
    seg: &'a syn::PathSegment,
    name: &str,
) -> Result<&'a syn::Type, syn::Error> {
    let syn::PathArguments::AngleBracketed(ab) = &seg.arguments else {
        return Err(syn::Error::new_spanned(
            orig,
            format!("{name} requires one type argument"),
        ));
    };
    if ab.args.len() != 1 {
        return Err(syn::Error::new_spanned(
            orig,
            format!("{name} requires exactly one type argument"),
        ));
    }
    match ab.args.first() {
        Some(syn::GenericArgument::Type(t)) => Ok(t),
        _ => Err(syn::Error::new_spanned(
            orig,
            format!("{name} type argument must be a type"),
        )),
    }
}

fn extract_two_type_args<'a>(
    orig: &syn::Type,
    seg: &'a syn::PathSegment,
    name: &str,
) -> Result<(&'a syn::Type, &'a syn::Type), syn::Error> {
    let syn::PathArguments::AngleBracketed(ab) = &seg.arguments else {
        return Err(syn::Error::new_spanned(
            orig,
            format!("{name} requires two type arguments <K, V>"),
        ));
    };
    if ab.args.len() != 2 {
        return Err(syn::Error::new_spanned(
            orig,
            format!("{name} requires exactly two type arguments <K, V>"),
        ));
    }
    let mut iter = ab.args.iter();
    let k = match iter.next() {
        Some(syn::GenericArgument::Type(t)) => t,
        _ => {
            return Err(syn::Error::new_spanned(
                orig,
                format!("{name} key argument must be a type"),
            ));
        }
    };
    let v = match iter.next() {
        Some(syn::GenericArgument::Type(t)) => t,
        _ => {
            return Err(syn::Error::new_spanned(
                orig,
                format!("{name} value argument must be a type"),
            ));
        }
    };
    Ok((k, v))
}

fn path_display(path: &syn::Path) -> String {
    path.segments
        .iter()
        .map(|s| s.ident.to_string())
        .collect::<Vec<_>>()
        .join("::")
}

/// Validates and parses a `#[derive(uniffi::Record)]` struct.
pub fn parse_record(item: &syn::ItemStruct) -> Result<RecordSchema, syn::Error> {
    if !item.generics.params.is_empty() {
        return Err(syn::Error::new_spanned(
            &item.generics,
            "#[derive(uniffi::Record)] structs cannot have generic parameters",
        ));
    }
    let syn::Fields::Named(named) = &item.fields else {
        return Err(syn::Error::new_spanned(
            &item.fields,
            "#[derive(uniffi::Record)] requires a struct with named fields",
        ));
    };
    let mut fields = Vec::with_capacity(named.named.len());
    for f in &named.named {
        let Some(ident) = &f.ident else {
            return Err(syn::Error::new_spanned(f, "expected named field"));
        };
        let ty = parse_uniffi_type(&f.ty)?;
        fields.push(FieldSchema {
            name: ident.to_string(),
            ty,
        });
    }
    Ok(RecordSchema {
        name: item.ident.to_string(),
        fields,
    })
}

/// Validates and parses a `#[derive(uniffi::Enum)]` enum.
pub fn parse_enum(item: &syn::ItemEnum) -> Result<EnumSchema, syn::Error> {
    if !item.generics.params.is_empty() {
        return Err(syn::Error::new_spanned(
            &item.generics,
            "#[derive(uniffi::Enum)] enums cannot have generic parameters",
        ));
    }
    let mut variants = Vec::new();
    let mut catch_all_variant = None;
    for v in &item.variants {
        match &v.fields {
            syn::Fields::Unit => {
                variants.push(v.ident.to_string());
            }
            syn::Fields::Unnamed(u) if u.unnamed.len() == 1 => {
                let Some(field) = u.unnamed.first() else {
                    return Err(syn::Error::new_spanned(v, "missing tuple field"));
                };
                let parsed = parse_uniffi_type(&field.ty)?;
                if parsed != TypeRef::String {
                    return Err(syn::Error::new_spanned(
                        &field.ty,
                        "#[derive(uniffi::Enum)] only supports unit variants and a single String catch-all variant (e.g. Other(String))",
                    ));
                }
                if catch_all_variant.is_some() {
                    return Err(syn::Error::new_spanned(
                        v,
                        "#[derive(uniffi::Enum)] allows at most one String catch-all variant",
                    ));
                }
                catch_all_variant = Some(v.ident.to_string());
            }
            _ => {
                return Err(syn::Error::new_spanned(
                    v,
                    "#[derive(uniffi::Enum)] only supports unit variants and an optional Other(String) catch-all variant",
                ));
            }
        }
    }
    Ok(EnumSchema {
        name: item.ident.to_string(),
        variants,
        catch_all_variant,
    })
}

/// Validates and parses a `#[derive(uniffi::Error)]` enum.
pub fn parse_error(item: &syn::ItemEnum) -> Result<ErrorSchema, syn::Error> {
    if !item.generics.params.is_empty() {
        return Err(syn::Error::new_spanned(
            &item.generics,
            "#[derive(uniffi::Error)] enums cannot have generic parameters",
        ));
    }
    let mut variants = Vec::with_capacity(item.variants.len());
    let mut next_val: i32 = 1;
    for v in &item.variants {
        if !matches!(v.fields, syn::Fields::Unit) {
            return Err(syn::Error::new_spanned(
                v,
                "#[derive(uniffi::Error)] requires unit error-code variants",
            ));
        }
        let val = if let Some((_, expr)) = &v.discriminant {
            parse_i32_expr(expr)?
        } else {
            next_val
        };
        next_val = val.saturating_add(1);
        variants.push(ErrorVariantSchema {
            name: v.ident.to_string(),
            value: val,
        });
    }
    let name = item.ident.to_string();
    let code_prefix = name.strip_suffix("Code").unwrap_or(&name).to_string();
    Ok(ErrorSchema {
        name,
        code_prefix,
        variants,
    })
}

fn parse_i32_expr(expr: &syn::Expr) -> Result<i32, syn::Error> {
    match expr {
        syn::Expr::Lit(syn::ExprLit {
            lit: syn::Lit::Int(li),
            ..
        }) => li.base10_parse::<i32>(),
        syn::Expr::Unary(syn::ExprUnary {
            op: syn::UnOp::Neg(_),
            expr: inner,
            ..
        }) => {
            let v = parse_i32_expr(inner)?;
            Ok(-v)
        }
        _ => Err(syn::Error::new_spanned(
            expr,
            "#[derive(uniffi::Error)] discriminant must be an i32 integer literal",
        )),
    }
}

/// Validates and parses a `#[uniffi::export(callback_interface)]` trait.
pub fn parse_callback_interface(
    item: &syn::ItemTrait,
    namespace: &str,
) -> Result<CallbackInterfaceSchema, syn::Error> {
    if !item.generics.params.is_empty() {
        return Err(syn::Error::new_spanned(
            &item.generics,
            "#[uniffi::export(callback_interface)] traits cannot have generic parameters",
        ));
    }
    let name = item.ident.to_string();
    let mut methods = Vec::new();
    for (next_method_id, ti) in (1_u32..).zip(item.items.iter()) {
        let syn::TraitItem::Fn(m) = ti else {
            return Err(syn::Error::new_spanned(
                ti,
                "#[uniffi::export(callback_interface)] traits may only contain methods",
            ));
        };
        if !m.sig.generics.params.is_empty() {
            return Err(syn::Error::new_spanned(
                &m.sig.generics,
                "callback_interface methods cannot have generic parameters",
            ));
        }
        let mut params = Vec::new();
        for arg in &m.sig.inputs {
            match arg {
                syn::FnArg::Receiver(_) => {}
                syn::FnArg::Typed(pat_ty) => {
                    let p_name = extract_pat_ident(&pat_ty.pat)?;
                    let ty = parse_uniffi_type(&pat_ty.ty)?;
                    params.push(FieldSchema { name: p_name, ty });
                }
            }
        }
        let (return_type, fallible) = match &m.sig.output {
            syn::ReturnType::Default => (TypeRef::Void, false),
            syn::ReturnType::Type(_, ret_ty) => {
                if let Some((ok_ty, _err_ty)) = split_result_syn_type(ret_ty)? {
                    (parse_uniffi_return_type(ok_ty)?, true)
                } else {
                    (parse_uniffi_return_type(ret_ty)?, false)
                }
            }
        };
        methods.push(CallbackMethodSchema {
            name: m.sig.ident.to_string(),
            method_id: next_method_id,
            params,
            return_type,
            fallible,
        });
    }

    let iface_key = format!("{namespace}::{name}");
    Ok(CallbackInterfaceSchema {
        name,
        iface_id: component_opcode(&iface_key),
        methods,
    })
}

/// Validates and parses a `#[uniffi::export]` function.
pub fn parse_export_fn(
    item: &syn::ItemFn,
    attr_args: &ExportAttrArgs,
    fn_id: u8,
) -> Result<FunctionSchema, syn::Error> {
    if !item.sig.generics.params.is_empty() {
        return Err(syn::Error::new_spanned(
            &item.sig.generics,
            "#[uniffi::export] functions cannot have explicit generic parameters; use `impl CallbackTrait` for callbacks",
        ));
    }

    let mut has_ctx = false;
    let mut params = Vec::new();
    let mut callback_param: Option<String> = None;
    let mut callback_type: Option<String> = None;

    for arg in &item.sig.inputs {
        let syn::FnArg::Typed(pat_ty) = arg else {
            return Err(syn::Error::new_spanned(
                arg,
                "#[uniffi::export] free functions cannot take `self`",
            ));
        };
        let p_name = extract_pat_ident(&pat_ty.pat)?;

        if is_job_context_ref(&pat_ty.ty) {
            has_ctx = true;
            continue;
        }
        if let Some(cb_name) = extract_callback_param_type(&pat_ty.ty) {
            if callback_param.is_some() {
                return Err(syn::Error::new_spanned(
                    &pat_ty.ty,
                    "#[uniffi::export] supports at most one callback_interface parameter per function",
                ));
            }
            callback_param = Some(p_name);
            callback_type = Some(cb_name);
            continue;
        }

        let ty = parse_uniffi_type(&pat_ty.ty)?;
        params.push(FieldSchema { name: p_name, ty });
    }

    let is_async = item.sig.asyncness.is_some();
    let mut mode = if attr_args.streaming {
        FunctionMode::Streaming
    } else if attr_args.framed || is_async || callback_param.is_some() {
        FunctionMode::Framed
    } else {
        FunctionMode::Direct
    };

    let (mut return_type, error_type) = match &item.sig.output {
        syn::ReturnType::Default => (TypeRef::Void, None),
        syn::ReturnType::Type(_, ret_ty) => {
            if let Some((ok_ty, err_ty)) = split_result_syn_type(ret_ty)? {
                let ok_parsed = if is_turn_output_type(ok_ty) {
                    TypeRef::Bytes
                } else {
                    parse_uniffi_return_type(ok_ty)?
                };
                let err_name = extract_error_type_name(err_ty)?;
                (ok_parsed, Some(err_name))
            } else if is_turn_output_type(ret_ty) {
                (TypeRef::Bytes, None)
            } else {
                (parse_uniffi_return_type(ret_ty)?, None)
            }
        }
    };

    if let Some(ret_override) = &attr_args.returns {
        let parsed_syn: syn::Type = syn::parse_str(ret_override).map_err(|e| {
            syn::Error::new(
                item.sig.span(),
                format!("invalid `returns = \"{ret_override}\"` type: {e}"),
            )
        })?;
        return_type = parse_uniffi_return_type(&parsed_syn)?;
        if mode == FunctionMode::Direct {
            mode = FunctionMode::Framed;
        }
    }

    Ok(FunctionSchema {
        name: item.sig.ident.to_string(),
        fn_id,
        mode,
        is_async,
        has_ctx,
        duration_millis: attr_args.duration_millis,
        params,
        return_type,
        error_type,
        callback_param,
        callback_type,
    })
}

fn extract_pat_ident(pat: &syn::Pat) -> Result<String, syn::Error> {
    match pat {
        syn::Pat::Ident(pi) => Ok(pi.ident.to_string()),
        _ => Err(syn::Error::new_spanned(
            pat,
            "UniFFI parameter patterns must be simple identifiers",
        )),
    }
}

fn is_job_context_ref(ty: &syn::Type) -> bool {
    let syn::Type::Reference(r) = ty else {
        return false;
    };
    let syn::Type::Path(tp) = r.elem.as_ref() else {
        return false;
    };
    let Some(last) = tp.path.segments.last() else {
        return false;
    };
    last.ident == "JobContext"
}

fn is_turn_output_type(ty: &syn::Type) -> bool {
    let syn::Type::Path(tp) = ty else {
        return false;
    };
    let Some(last) = tp.path.segments.last() else {
        return false;
    };
    last.ident == "TurnOutput"
}

/// Detects callback parameters in `#[uniffi::export]` functions:
/// - `impl HostCallback` (with optional `+ Send + Sync + 'static`)
/// - `&dyn HostCallback`
/// - `Box<dyn HostCallback>`
/// - `Arc<dyn HostCallback>`
fn extract_callback_param_type(ty: &syn::Type) -> Option<String> {
    match ty {
        syn::Type::ImplTrait(it) => {
            for bound in &it.bounds {
                if let syn::TypeParamBound::Trait(tb) = bound
                    && let Some(last) = tb.path.segments.last()
                {
                    let name = last.ident.to_string();
                    if !matches!(name.as_str(), "Send" | "Sync" | "Unpin" | "Sized") {
                        return Some(name);
                    }
                }
            }
            None
        }
        syn::Type::Reference(r) => {
            if let syn::Type::TraitObject(to) = r.elem.as_ref() {
                return extract_trait_object_name(to);
            }
            None
        }
        syn::Type::Path(tp) => {
            let last = tp.path.segments.last()?;
            let name = last.ident.to_string();
            if (name == "Box" || name == "Arc")
                && let syn::PathArguments::AngleBracketed(ab) = &last.arguments
                && let Some(syn::GenericArgument::Type(syn::Type::TraitObject(to))) =
                    ab.args.first()
            {
                return extract_trait_object_name(to);
            }
            None
        }
        _ => None,
    }
}

fn extract_trait_object_name(to: &syn::TypeTraitObject) -> Option<String> {
    for bound in &to.bounds {
        if let syn::TypeParamBound::Trait(tb) = bound
            && let Some(last) = tb.path.segments.last()
        {
            let name = last.ident.to_string();
            if !matches!(name.as_str(), "Send" | "Sync" | "Unpin" | "Sized") {
                return Some(name);
            }
        }
    }
    None
}

/// Splits `Result<OkTy, ErrTy>` into `(OkTy, ErrTy)` if `ty` is a `Result`.
pub fn split_result_syn_type(
    ty: &syn::Type,
) -> Result<Option<(&syn::Type, &syn::Type)>, syn::Error> {
    let syn::Type::Path(tp) = ty else {
        return Ok(None);
    };
    let Some(last) = tp.path.segments.last() else {
        return Ok(None);
    };
    if last.ident != "Result" {
        return Ok(None);
    }
    let (ok_ty, err_ty) = extract_two_type_args(ty, last, "Result")?;
    Ok(Some((ok_ty, err_ty)))
}

fn extract_error_type_name(ty: &syn::Type) -> Result<String, syn::Error> {
    let syn::Type::Path(tp) = ty else {
        return Err(syn::Error::new_spanned(
            ty,
            "UniFFI Result error type must be `String` or a named error type",
        ));
    };
    let Some(last) = tp.path.segments.last() else {
        return Err(syn::Error::new_spanned(ty, "empty error type path"));
    };
    Ok(last.ident.to_string())
}

/// Extracts and validates a complete [`ComponentSchema`] from Rust source strings.
pub fn extract_component_schema_from_sources(
    sources: &[&str],
    namespace: &str,
    init_symbol: &str,
) -> Result<ComponentSchema, String> {
    let mut schema = ComponentSchema {
        namespace: namespace.to_string(),
        init_symbol: init_symbol.to_string(),
        opcode: component_opcode(namespace),
        enums: Vec::new(),
        errors: Vec::new(),
        records: Vec::new(),
        callback_interfaces: Vec::new(),
        functions: Vec::new(),
    };

    let mut next_fn_id: u8 = 1;

    for (idx, src) in sources.iter().enumerate() {
        let file = syn::parse_file(src)
            .map_err(|e| format!("source #{idx}: failed to parse Rust AST: {e}"))?;

        for item in &file.items {
            match item {
                syn::Item::Enum(e) => {
                    if has_derive(&e.attrs, "Enum") {
                        let parsed =
                            parse_enum(e).map_err(|err| format!("enum {}: {err}", e.ident))?;
                        schema.enums.push(parsed);
                    } else if has_derive(&e.attrs, "Error") {
                        let parsed =
                            parse_error(e).map_err(|err| format!("error {}: {err}", e.ident))?;
                        schema.errors.push(parsed);
                    }
                }
                syn::Item::Struct(s) => {
                    if has_derive(&s.attrs, "Record") {
                        let parsed =
                            parse_record(s).map_err(|err| format!("record {}: {err}", s.ident))?;
                        schema.records.push(parsed);
                    }
                }
                syn::Item::Trait(t) => {
                    if let Some(export_args) = find_export_attr(&t.attrs)
                        .map_err(|err| format!("trait {}: {err}", t.ident))?
                        && export_args.callback_interface
                    {
                        let parsed = parse_callback_interface(t, namespace)
                            .map_err(|err| format!("callback_interface {}: {err}", t.ident))?;
                        schema.callback_interfaces.push(parsed);
                    }
                }
                syn::Item::Fn(f) => {
                    if let Some(export_args) = find_export_attr(&f.attrs)
                        .map_err(|err| format!("fn {}: {err}", f.sig.ident))?
                    {
                        let parsed = parse_export_fn(f, &export_args, next_fn_id)
                            .map_err(|err| format!("fn {}: {err}", f.sig.ident))?;
                        next_fn_id = next_fn_id.checked_add(1).ok_or_else(|| {
                            "exceeded maximum of 255 exported UniFFI functions".to_string()
                        })?;
                        schema.functions.push(parsed);
                    }
                }
                _ => {}
            }
        }
    }

    // Cross-validate that all Named types refer to a declared Record or Enum,
    // and all callback_type references refer to a declared CallbackInterface.
    let record_names: HashSet<&str> = schema.records.iter().map(|r| r.name.as_str()).collect();
    let enum_names: HashSet<&str> = schema.enums.iter().map(|e| e.name.as_str()).collect();
    let cb_names: HashSet<&str> = schema
        .callback_interfaces
        .iter()
        .map(|c| c.name.as_str())
        .collect();

    for rec in &schema.records {
        for f in &rec.fields {
            validate_named_refs(
                &f.ty,
                &record_names,
                &enum_names,
                &format!("record {}.{}", rec.name, f.name),
            )?;
        }
    }
    for cb in &schema.callback_interfaces {
        for m in &cb.methods {
            for p in &m.params {
                validate_named_refs(
                    &p.ty,
                    &record_names,
                    &enum_names,
                    &format!("callback {}::{}.{}", cb.name, m.name, p.name),
                )?;
            }
            validate_named_refs(
                &m.return_type,
                &record_names,
                &enum_names,
                &format!("callback {}::{} return", cb.name, m.name),
            )?;
        }
    }
    for f in &schema.functions {
        if let Some(cb) = &f.callback_type
            && !cb_names.contains(cb.as_str())
        {
            return Err(format!(
                "fn {}: callback parameter references undeclared callback_interface `{cb}`",
                f.name
            ));
        }
        for p in &f.params {
            validate_named_refs(
                &p.ty,
                &record_names,
                &enum_names,
                &format!("fn {}.{}", f.name, p.name),
            )?;
        }
        validate_named_refs(
            &f.return_type,
            &record_names,
            &enum_names,
            &format!("fn {} return", f.name),
        )?;
    }

    Ok(schema)
}

/// Extracts and validates a [`ComponentSchema`] from Rust source file paths.
pub fn extract_component_schema_from_files(
    paths: &[&Path],
    namespace: &str,
    init_symbol: &str,
) -> Result<ComponentSchema, String> {
    let mut owned = Vec::with_capacity(paths.len());
    for p in paths {
        let content =
            std::fs::read_to_string(p).map_err(|e| format!("read {}: {e}", p.display()))?;
        owned.push(content);
    }
    let refs: Vec<&str> = owned.iter().map(|s| s.as_str()).collect();
    extract_component_schema_from_sources(&refs, namespace, init_symbol)
}

fn validate_named_refs(
    ty: &TypeRef,
    records: &HashSet<&str>,
    enums: &HashSet<&str>,
    ctx: &str,
) -> Result<(), String> {
    match ty {
        TypeRef::Named(name) => {
            if !records.contains(name.as_str()) && !enums.contains(name.as_str()) {
                return Err(format!(
                    "{ctx}: references unknown UniFFI type `{name}` (missing #[derive(uniffi::Record)] or #[derive(uniffi::Enum)]?)"
                ));
            }
            Ok(())
        }
        TypeRef::Vec(inner) | TypeRef::Option(inner) => {
            validate_named_refs(inner, records, enums, ctx)
        }
        TypeRef::Map { key, value } => {
            validate_named_refs(key, records, enums, ctx)?;
            validate_named_refs(value, records, enums, ctx)
        }
        _ => Ok(()),
    }
}

fn has_derive(attrs: &[syn::Attribute], derive_name: &str) -> bool {
    for attr in attrs {
        if !attr.path().is_ident("derive") {
            continue;
        }
        let mut found = false;
        let _ = attr.parse_nested_meta(|meta| {
            let segs: Vec<String> = meta
                .path
                .segments
                .iter()
                .map(|s| s.ident.to_string())
                .collect();
            if segs.len() == 2 && segs[0] == "uniffi" && segs[1] == derive_name {
                found = true;
            }
            Ok(())
        });
        if found {
            return true;
        }
    }
    false
}

fn find_export_attr(attrs: &[syn::Attribute]) -> Result<Option<ExportAttrArgs>, syn::Error> {
    for attr in attrs {
        let segs: Vec<String> = attr
            .path()
            .segments
            .iter()
            .map(|s| s.ident.to_string())
            .collect();
        if segs.len() == 2 && segs[0] == "uniffi" && segs[1] == "export" {
            match &attr.meta {
                syn::Meta::Path(_) => return Ok(Some(ExportAttrArgs::default())),
                syn::Meta::List(list) => {
                    let parsed = parse_export_attr_args(list.tokens.clone())?;
                    return Ok(Some(parsed));
                }
                _ => {
                    return Err(syn::Error::new_spanned(
                        attr,
                        "expected #[uniffi::export] or #[uniffi::export(...)]",
                    ));
                }
            }
        }
    }
    Ok(None)
}

impl ComponentSchema {
    /// Serializes the schema to deterministic, pretty-printed JSON.
    pub fn to_json(&self) -> String {
        let mut kind_map: HashMap<&str, &str> = HashMap::new();
        for r in &self.records {
            kind_map.insert(r.name.as_str(), "record");
        }
        for e in &self.enums {
            kind_map.insert(e.name.as_str(), "enum");
        }

        let mut out = String::with_capacity(4096);
        out.push_str("{\n");
        let _ = writeln!(out, "  \"schema_version\": 1,");
        let _ = writeln!(out, "  \"namespace\": {},", json_str(&self.namespace));
        let _ = writeln!(out, "  \"init_symbol\": {},", json_str(&self.init_symbol));
        let _ = writeln!(out, "  \"opcode\": {},", self.opcode);

        // enums
        out.push_str("  \"enums\": [");
        if !self.enums.is_empty() {
            out.push('\n');
            for (i, e) in self.enums.iter().enumerate() {
                out.push_str("    {\n");
                let _ = writeln!(out, "      \"name\": {},", json_str(&e.name));
                out.push_str("      \"variants\": [");
                for (j, v) in e.variants.iter().enumerate() {
                    if j > 0 {
                        out.push_str(", ");
                    }
                    out.push_str(&json_str(v));
                }
                out.push_str("],\n");
                match &e.catch_all_variant {
                    Some(c) => {
                        let _ = writeln!(out, "      \"catch_all_variant\": {}", json_str(c));
                    }
                    None => {
                        out.push_str("      \"catch_all_variant\": \"\"\n");
                    }
                }
                out.push_str("    }");
                if i + 1 < self.enums.len() {
                    out.push(',');
                }
                out.push('\n');
            }
            out.push_str("  ");
        }
        out.push_str("],\n");

        // errors
        out.push_str("  \"errors\": [");
        if !self.errors.is_empty() {
            out.push('\n');
            for (i, err) in self.errors.iter().enumerate() {
                out.push_str("    {\n");
                let _ = writeln!(out, "      \"name\": {},", json_str(&err.name));
                let _ = writeln!(
                    out,
                    "      \"code_prefix\": {},",
                    json_str(&err.code_prefix)
                );
                out.push_str("      \"variants\": [");
                if !err.variants.is_empty() {
                    out.push('\n');
                    for (j, v) in err.variants.iter().enumerate() {
                        let _ = write!(
                            out,
                            "        {{\"name\": {}, \"value\": {}}}",
                            json_str(&v.name),
                            v.value
                        );
                        if j + 1 < err.variants.len() {
                            out.push(',');
                        }
                        out.push('\n');
                    }
                    out.push_str("      ");
                }
                out.push_str("]\n");
                out.push_str("    }");
                if i + 1 < self.errors.len() {
                    out.push(',');
                }
                out.push('\n');
            }
            out.push_str("  ");
        }
        out.push_str("],\n");

        // records
        out.push_str("  \"records\": [");
        if !self.records.is_empty() {
            out.push('\n');
            for (i, r) in self.records.iter().enumerate() {
                out.push_str("    {\n");
                let _ = writeln!(out, "      \"name\": {},", json_str(&r.name));
                out.push_str("      \"fields\": [");
                if !r.fields.is_empty() {
                    out.push('\n');
                    for (j, f) in r.fields.iter().enumerate() {
                        let _ = write!(
                            out,
                            "        {{\"name\": {}, \"type\": {}}}",
                            json_str(&f.name),
                            type_ref_json(&f.ty, &kind_map)
                        );
                        if j + 1 < r.fields.len() {
                            out.push(',');
                        }
                        out.push('\n');
                    }
                    out.push_str("      ");
                }
                out.push_str("]\n");
                out.push_str("    }");
                if i + 1 < self.records.len() {
                    out.push(',');
                }
                out.push('\n');
            }
            out.push_str("  ");
        }
        out.push_str("],\n");

        // callback_interfaces
        out.push_str("  \"callback_interfaces\": [");
        if !self.callback_interfaces.is_empty() {
            out.push('\n');
            for (i, cb) in self.callback_interfaces.iter().enumerate() {
                out.push_str("    {\n");
                let _ = writeln!(out, "      \"name\": {},", json_str(&cb.name));
                let _ = writeln!(out, "      \"iface_id\": {},", cb.iface_id);
                out.push_str("      \"methods\": [");
                if !cb.methods.is_empty() {
                    out.push('\n');
                    for (j, m) in cb.methods.iter().enumerate() {
                        out.push_str("        {\n");
                        let _ = writeln!(out, "          \"name\": {},", json_str(&m.name));
                        let _ = writeln!(out, "          \"method_id\": {},", m.method_id);
                        out.push_str("          \"params\": [");
                        for (k, p) in m.params.iter().enumerate() {
                            if k > 0 {
                                out.push_str(", ");
                            }
                            let _ = write!(
                                out,
                                "{{\"name\": {}, \"type\": {}}}",
                                json_str(&p.name),
                                type_ref_json(&p.ty, &kind_map)
                            );
                        }
                        out.push_str("],\n");
                        let _ = writeln!(
                            out,
                            "          \"return_type\": {},",
                            type_ref_json(&m.return_type, &kind_map)
                        );
                        let _ = writeln!(out, "          \"fallible\": {}", m.fallible);
                        out.push_str("        }");
                        if j + 1 < cb.methods.len() {
                            out.push(',');
                        }
                        out.push('\n');
                    }
                    out.push_str("      ");
                }
                out.push_str("]\n");
                out.push_str("    }");
                if i + 1 < self.callback_interfaces.len() {
                    out.push(',');
                }
                out.push('\n');
            }
            out.push_str("  ");
        }
        out.push_str("],\n");

        // functions
        out.push_str("  \"functions\": [");
        if !self.functions.is_empty() {
            out.push('\n');
            for (i, f) in self.functions.iter().enumerate() {
                out.push_str("    {\n");
                let _ = writeln!(out, "      \"name\": {},", json_str(&f.name));
                let _ = writeln!(out, "      \"fn_id\": {},", f.fn_id);
                let _ = writeln!(out, "      \"mode\": {},", json_str(f.mode.as_str()));
                let _ = writeln!(out, "      \"is_async\": {},", f.is_async);
                let _ = writeln!(out, "      \"has_ctx\": {},", f.has_ctx);
                let _ = writeln!(out, "      \"duration_millis\": {},", f.duration_millis);
                out.push_str("      \"params\": [");
                for (k, p) in f.params.iter().enumerate() {
                    if k > 0 {
                        out.push_str(", ");
                    }
                    let _ = write!(
                        out,
                        "{{\"name\": {}, \"type\": {}}}",
                        json_str(&p.name),
                        type_ref_json(&p.ty, &kind_map)
                    );
                }
                out.push_str("],\n");
                let _ = writeln!(
                    out,
                    "      \"return_type\": {},",
                    type_ref_json(&f.return_type, &kind_map)
                );
                let _ = writeln!(
                    out,
                    "      \"error_type\": {},",
                    json_str(f.error_type.as_deref().unwrap_or(""))
                );
                let _ = writeln!(
                    out,
                    "      \"callback_param\": {},",
                    json_str(f.callback_param.as_deref().unwrap_or(""))
                );
                let _ = writeln!(
                    out,
                    "      \"callback_type\": {}",
                    json_str(f.callback_type.as_deref().unwrap_or(""))
                );
                out.push_str("    }");
                if i + 1 < self.functions.len() {
                    out.push(',');
                }
                out.push('\n');
            }
            out.push_str("  ");
        }
        out.push_str("]\n");
        out.push_str("}\n");
        out
    }
}

fn type_ref_json(ty: &TypeRef, kind_map: &HashMap<&str, &str>) -> String {
    match ty {
        TypeRef::Void => r#"{"kind": "void"}"#.to_string(),
        TypeRef::Bool => r#"{"kind": "bool"}"#.to_string(),
        TypeRef::I8 => r#"{"kind": "i8"}"#.to_string(),
        TypeRef::U8 => r#"{"kind": "u8"}"#.to_string(),
        TypeRef::I16 => r#"{"kind": "i16"}"#.to_string(),
        TypeRef::U16 => r#"{"kind": "u16"}"#.to_string(),
        TypeRef::I32 => r#"{"kind": "i32"}"#.to_string(),
        TypeRef::U32 => r#"{"kind": "u32"}"#.to_string(),
        TypeRef::I64 => r#"{"kind": "i64"}"#.to_string(),
        TypeRef::U64 => r#"{"kind": "u64"}"#.to_string(),
        TypeRef::F32 => r#"{"kind": "f32"}"#.to_string(),
        TypeRef::F64 => r#"{"kind": "f64"}"#.to_string(),
        TypeRef::String => r#"{"kind": "string"}"#.to_string(),
        TypeRef::Bytes => r#"{"kind": "bytes"}"#.to_string(),
        TypeRef::Vec(inner) => {
            format!(
                r#"{{"kind": "vec", "elem": {}}}"#,
                type_ref_json(inner, kind_map)
            )
        }
        TypeRef::Option(inner) => {
            format!(
                r#"{{"kind": "option", "elem": {}}}"#,
                type_ref_json(inner, kind_map)
            )
        }
        TypeRef::Map { key, value } => format!(
            r#"{{"kind": "map", "key": {}, "value": {}}}"#,
            type_ref_json(key, kind_map),
            type_ref_json(value, kind_map)
        ),
        TypeRef::Named(name) => {
            let kind = kind_map.get(name.as_str()).copied().unwrap_or("record");
            format!(
                r#"{{"kind": {}, "name": {}}}"#,
                json_str(kind),
                json_str(name)
            )
        }
    }
}

fn json_str(s: &str) -> String {
    let mut out = String::with_capacity(s.len() + 2);
    out.push('"');
    for ch in s.chars() {
        match ch {
            '"' => out.push_str("\\\""),
            '\\' => out.push_str("\\\\"),
            '\n' => out.push_str("\\n"),
            '\r' => out.push_str("\\r"),
            '\t' => out.push_str("\\t"),
            c if (c as u32) < 0x20 => {
                let _ = write!(out, "\\u{:04x}", c as u32);
            }
            c => out.push(c),
        }
    }
    out.push('"');
    out
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn validates_all_supported_primitives_and_compounds() {
        let src = r#"
            #[derive(uniffi::Enum)]
            pub enum Mode { Fast, Slow, Other(String) }

            #[derive(uniffi::Record)]
            pub struct Inner {
                pub a: bool,
                pub b: i8,
                pub c: u8,
                pub d: i16,
                pub e: u16,
                pub f: i32,
                pub g: u32,
                pub h: i64,
                pub i: u64,
                pub j: f32,
                pub k: f64,
                pub l: String,
                pub m: Vec<u8>,
                pub n: Vec<u32>,
                pub o: Option<String>,
                pub p: HashMap<String, Vec<i32>>,
                pub q: Mode,
            }

            #[derive(uniffi::Record)]
            pub struct Outer {
                pub inner: Inner,
                pub opt_inner: Option<Inner>,
            }
        "#;
        let schema = match extract_component_schema_from_sources(&[src], "demo", "init_demo") {
            Ok(s) => s,
            Err(e) => panic!("unexpected schema error: {e}"),
        };
        assert_eq!(schema.records.len(), 2);
        let json = schema.to_json();
        assert!(json.contains(r#""kind": "bytes""#));
        assert!(json.contains(r#""kind": "u32""#));
        assert!(json.contains(r#""kind": "option""#));
        assert!(json.contains(r#""kind": "map""#));
        assert!(json.contains(r#""kind": "record", "name": "Inner""#));
    }

    #[test]
    fn rejects_unsupported_types_with_clear_diagnostics() {
        for bad_ty in [
            "usize",
            "isize",
            "char",
            "u128",
            "(i32, i32)",
            "*const u8",
            "&str",
            "[u8; 4]",
            "std::fs::File",
            "HashSet<String>",
            "HashMap<f64, String>",
        ] {
            let src = format!("#[derive(uniffi::Record)] pub struct Bad {{ pub x: {bad_ty} }}");
            let res = extract_component_schema_from_sources(&[&src], "demo", "init_demo");
            assert!(res.is_err(), "expected error for unsupported type {bad_ty}");
        }
    }
}
