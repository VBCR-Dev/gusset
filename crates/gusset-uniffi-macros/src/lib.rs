//! AST-validating UniFFI attribute and derive macros for Gusset.
//!
//! Validates all supported UniFFI primitives, `Vec<T>`, `Option<T>`,
//! `HashMap<K, V>`, nested records, enums, errors, and callback interfaces at
//! compile time with exact span diagnostics, generates symmetric big-endian
//! `uniffi_lower`/`uniffi_lift` wire codecs, and generates async Rust proxy
//! structs over `gusset_core::continuation::HostCallChannel` for
//! `#[uniffi::export(callback_interface)]` traits.

extern crate proc_macro;

use gusset_uniffi_schema::{
    TypeRef, parse_callback_interface, parse_enum, parse_error, parse_export_attr_args,
    parse_export_fn, parse_record,
};
use proc_macro::TokenStream;
use proc_macro2::TokenStream as TokenStream2;
use quote::{format_ident, quote};

/// Marks a Rust function, streaming function, or callback interface trait for
/// UniFFI Gusset binding generation and validates its signature at compile time.
#[proc_macro_attribute]
pub fn export(attr: TokenStream, item: TokenStream) -> TokenStream {
    let args = match parse_export_attr_args(attr.into()) {
        Ok(a) => a,
        Err(e) => return e.to_compile_error().into(),
    };

    if args.callback_interface {
        let trait_item = match syn::parse::<syn::ItemTrait>(item) {
            Ok(t) => t,
            Err(e) => return e.to_compile_error().into(),
        };
        return expand_callback_interface(trait_item).into();
    }

    let fn_item = match syn::parse::<syn::ItemFn>(item) {
        Ok(f) => f,
        Err(e) => return e.to_compile_error().into(),
    };
    if let Err(e) = parse_export_fn(&fn_item, &args, 1) {
        return e.to_compile_error().into();
    }
    quote!(#fn_item).into()
}

/// Validates a UniFFI record struct at compile time and generates symmetric
/// `uniffi_lower` and `uniffi_lift` wire codec methods.
#[proc_macro_derive(Record)]
pub fn derive_record(item: TokenStream) -> TokenStream {
    let struct_item = match syn::parse::<syn::ItemStruct>(item) {
        Ok(s) => s,
        Err(e) => return e.to_compile_error().into(),
    };
    let schema = match parse_record(&struct_item) {
        Ok(s) => s,
        Err(e) => return e.to_compile_error().into(),
    };

    let name = &struct_item.ident;
    let mut lower_stmts = Vec::with_capacity(schema.fields.len());
    let mut lift_stmts = Vec::with_capacity(schema.fields.len());
    let mut field_idents = Vec::with_capacity(schema.fields.len());

    for f in &schema.fields {
        let f_ident = format_ident!("{}", f.name);
        let lower_expr = emit_lower(&f.ty, quote!(&self.#f_ident));
        let lift_expr = emit_lift(&f.ty);
        lower_stmts.push(lower_expr);
        lift_stmts.push(quote! {
            let #f_ident = #lift_expr;
        });
        field_idents.push(f_ident);
    }

    quote! {
        impl #name {
            #[allow(dead_code, clippy::all)]
            pub fn uniffi_lower(&self, out: &mut ::std::vec::Vec<u8>) {
                #(#lower_stmts)*
            }

            #[allow(dead_code, clippy::all)]
            pub fn uniffi_lift(input: &mut &[u8]) -> ::core::result::Result<Self, ::std::string::String> {
                #(#lift_stmts)*
                ::core::result::Result::Ok(Self {
                    #(#field_idents,)*
                })
            }
        }
    }
    .into()
}

/// Validates a UniFFI error enum at compile time and generates `uniffi_code`.
#[proc_macro_derive(Error)]
pub fn derive_error(item: TokenStream) -> TokenStream {
    let enum_item = match syn::parse::<syn::ItemEnum>(item) {
        Ok(e) => e,
        Err(e) => return e.to_compile_error().into(),
    };
    let schema = match parse_error(&enum_item) {
        Ok(s) => s,
        Err(e) => return e.to_compile_error().into(),
    };

    let name = &enum_item.ident;
    let arms: Vec<TokenStream2> = schema
        .variants
        .iter()
        .map(|v| {
            let v_ident = format_ident!("{}", v.name);
            let val = v.value as u32;
            quote!(Self::#v_ident => #val)
        })
        .collect();

    quote! {
        impl #name {
            #[allow(dead_code)]
            pub const fn uniffi_code(self) -> u32 {
                match self {
                    #(#arms,)*
                }
            }
        }
    }
    .into()
}

/// Validates a UniFFI enum at compile time and generates `from_wire`,
/// `uniffi_lower`, and `uniffi_lift`.
#[proc_macro_derive(Enum)]
pub fn derive_enum(item: TokenStream) -> TokenStream {
    let enum_item = match syn::parse::<syn::ItemEnum>(item) {
        Ok(e) => e,
        Err(e) => return e.to_compile_error().into(),
    };
    let schema = match parse_enum(&enum_item) {
        Ok(s) => s,
        Err(e) => return e.to_compile_error().into(),
    };

    let name = &enum_item.ident;
    let name_str = &schema.name;
    let var_idents: Vec<_> = schema
        .variants
        .iter()
        .map(|v| format_ident!("{}", v))
        .collect();
    let var_strs: Vec<&str> = schema.variants.iter().map(|v| v.as_str()).collect();

    let lift_str_tokens = emit_lift(&TypeRef::String);

    let (lower_catch_arm, from_wire_fn, lift_fn_body) = if let Some(catch) =
        &schema.catch_all_variant
    {
        let catch_ident = format_ident!("{}", catch);
        (
            quote!(Self::#catch_ident(s) => s.as_str(),),
            quote! {
                #[allow(dead_code)]
                pub fn from_wire(s: ::std::string::String) -> Self {
                    match s.as_str() {
                        #(#var_strs => Self::#var_idents,)*
                        _ => Self::#catch_ident(s),
                    }
                }
            },
            quote! {
                let s = #lift_str_tokens;
                ::core::result::Result::Ok(Self::from_wire(s))
            },
        )
    } else {
        (
            quote!(),
            quote! {
                #[allow(dead_code)]
                pub fn from_wire(s: ::std::string::String) -> ::core::result::Result<Self, ::std::string::String> {
                    match s.as_str() {
                        #(#var_strs => ::core::result::Result::Ok(Self::#var_idents),)*
                        other => ::core::result::Result::Err(::std::format!("unknown {} variant: {}", #name_str, other)),
                    }
                }
            },
            quote! {
                let s = #lift_str_tokens;
                Self::from_wire(s)
            },
        )
    };

    quote! {
        impl #name {
            #from_wire_fn

            #[allow(dead_code)]
            pub fn uniffi_lower(&self, out: &mut ::std::vec::Vec<u8>) {
                let s: &str = match self {
                    #(Self::#var_idents => #var_strs,)*
                    #lower_catch_arm
                };
                let bytes = s.as_bytes();
                out.extend_from_slice(&(bytes.len() as i32).to_be_bytes());
                out.extend_from_slice(bytes);
            }

            #[allow(dead_code)]
            pub fn uniffi_lift(input: &mut &[u8]) -> ::core::result::Result<Self, ::std::string::String> {
                #lift_fn_body
            }
        }
    }
    .into()
}

fn expand_callback_interface(trait_item: syn::ItemTrait) -> TokenStream2 {
    let schema = match parse_callback_interface(&trait_item, "") {
        Ok(s) => s,
        Err(e) => return e.to_compile_error(),
    };

    let vis = &trait_item.vis;
    let trait_ident = &trait_item.ident;
    let proxy_ident = format_ident!("{}Proxy", trait_ident);

    let mut trait_methods = Vec::with_capacity(schema.methods.len());
    let mut proxy_methods = Vec::with_capacity(schema.methods.len());

    for m in &schema.methods {
        let m_ident = format_ident!("{}", m.name);
        let method_id = m.method_id;

        let mut param_sigs = Vec::with_capacity(m.params.len());
        let mut lower_args = Vec::with_capacity(m.params.len());

        for p in &m.params {
            let p_ident = format_ident!("{}", p.name);
            let p_ty = type_ref_to_rust_tokens(&p.ty);
            param_sigs.push(quote!(#p_ident: #p_ty));
            lower_args.push(emit_lower(&p.ty, quote!(&#p_ident)));
        }

        let ret_ok_ty = type_ref_to_rust_tokens(&m.return_type);
        let lift_ret = if m.return_type == TypeRef::Void {
            quote!(::core::result::Result::Ok(()))
        } else {
            let lift_expr = emit_lift(&m.return_type);
            quote! {
                let mut cursor = reply.as_slice();
                let input = &mut cursor;
                let val = #lift_expr;
                ::core::result::Result::Ok(val)
            }
        };

        trait_methods.push(quote! {
            fn #m_ident(
                &self,
                #(#param_sigs),*
            ) -> impl ::core::future::Future<Output = ::core::result::Result<#ret_ok_ty, ::std::string::String>> + ::core::marker::Send;
        });

        proxy_methods.push(quote! {
            fn #m_ident(
                &self,
                #(#param_sigs),*
            ) -> impl ::core::future::Future<Output = ::core::result::Result<#ret_ok_ty, ::std::string::String>> + ::core::marker::Send {
                let channel = self.channel.clone();
                let iface_id = self.iface_id;
                async move {
                    let mut out = ::std::vec::Vec::new();
                    {
                        let out = &mut out;
                        #(#lower_args)*
                    }
                    let reply = channel.call(iface_id, #method_id, out).await?;
                    #lift_ret
                }
            }
        });
    }

    quote! {
        #vis trait #trait_ident: ::core::marker::Send + ::core::marker::Sync {
            #(#trait_methods)*
        }

        /// Generated Gusset yield-resume proxy implementing the callback interface
        /// over `gusset_core::continuation::HostCallChannel` without blocking
        /// Rust worker threads.
        #[derive(::core::clone::Clone)]
        #vis struct #proxy_ident {
            channel: ::gusset_core::continuation::HostCallChannel,
            iface_id: u32,
        }

        impl #proxy_ident {
            /// Creates a new proxy bound to a continuation's `HostCallChannel`
            /// and deterministic interface ID.
            #[allow(dead_code)]
            pub fn new(channel: ::gusset_core::continuation::HostCallChannel, iface_id: u32) -> Self {
                Self { channel, iface_id }
            }
        }

        impl #trait_ident for #proxy_ident {
            #(#proxy_methods)*
        }
    }
}

fn type_ref_to_rust_tokens(ty: &TypeRef) -> TokenStream2 {
    match ty {
        TypeRef::Void => quote!(()),
        TypeRef::Bool => quote!(bool),
        TypeRef::I8 => quote!(i8),
        TypeRef::U8 => quote!(u8),
        TypeRef::I16 => quote!(i16),
        TypeRef::U16 => quote!(u16),
        TypeRef::I32 => quote!(i32),
        TypeRef::U32 => quote!(u32),
        TypeRef::I64 => quote!(i64),
        TypeRef::U64 => quote!(u64),
        TypeRef::F32 => quote!(f32),
        TypeRef::F64 => quote!(f64),
        TypeRef::String => quote!(::std::string::String),
        TypeRef::Bytes => quote!(::std::vec::Vec<u8>),
        TypeRef::Vec(inner) => {
            let inner_ty = type_ref_to_rust_tokens(inner);
            quote!(::std::vec::Vec<#inner_ty>)
        }
        TypeRef::Option(inner) => {
            let inner_ty = type_ref_to_rust_tokens(inner);
            quote!(::core::option::Option<#inner_ty>)
        }
        TypeRef::Map { key, value } => {
            let k_ty = type_ref_to_rust_tokens(key);
            let v_ty = type_ref_to_rust_tokens(value);
            quote!(::std::collections::HashMap<#k_ty, #v_ty>)
        }
        TypeRef::Named(name) => {
            let ident = format_ident!("{}", name);
            quote!(#ident)
        }
    }
}

/// Emits pure-std statements that serialize `val_ref` (a reference `&T`) into `out: &mut Vec<u8>`.
fn emit_lower(ty: &TypeRef, val_ref: TokenStream2) -> TokenStream2 {
    match ty {
        TypeRef::Void => quote!(),
        TypeRef::Bool => quote! {
            out.push(if *(#val_ref) { 1u8 } else { 0u8 });
        },
        TypeRef::I8 => quote! {
            out.push((*(#val_ref)) as u8);
        },
        TypeRef::U8 => quote! {
            out.push(*(#val_ref));
        },
        TypeRef::I16 => quote! {
            out.extend_from_slice(&(*(#val_ref)).to_be_bytes());
        },
        TypeRef::U16 => quote! {
            out.extend_from_slice(&(*(#val_ref)).to_be_bytes());
        },
        TypeRef::I32 => quote! {
            out.extend_from_slice(&(*(#val_ref)).to_be_bytes());
        },
        TypeRef::U32 => quote! {
            out.extend_from_slice(&(*(#val_ref)).to_be_bytes());
        },
        TypeRef::I64 => quote! {
            out.extend_from_slice(&(*(#val_ref)).to_be_bytes());
        },
        TypeRef::U64 => quote! {
            out.extend_from_slice(&(*(#val_ref)).to_be_bytes());
        },
        TypeRef::F32 => quote! {
            out.extend_from_slice(&(*(#val_ref)).to_be_bytes());
        },
        TypeRef::F64 => quote! {
            out.extend_from_slice(&(*(#val_ref)).to_be_bytes());
        },
        TypeRef::String => quote! {
            {
                let __s: &str = (#val_ref).as_str();
                let __bytes = __s.as_bytes();
                out.extend_from_slice(&(__bytes.len() as i32).to_be_bytes());
                out.extend_from_slice(__bytes);
            }
        },
        TypeRef::Bytes => quote! {
            {
                let __bytes: &[u8] = (#val_ref).as_slice();
                out.extend_from_slice(&(__bytes.len() as i32).to_be_bytes());
                out.extend_from_slice(__bytes);
            }
        },
        TypeRef::Vec(inner) => {
            let elem_lower = emit_lower(inner, quote!(__elem));
            quote! {
                {
                    let __slice = (#val_ref).as_slice();
                    out.extend_from_slice(&(__slice.len() as i32).to_be_bytes());
                    for __elem in __slice {
                        #elem_lower
                    }
                }
            }
        }
        TypeRef::Option(inner) => {
            let inner_lower = emit_lower(inner, quote!(__inner));
            quote! {
                match #val_ref {
                    ::core::option::Option::None => out.push(0u8),
                    ::core::option::Option::Some(__inner) => {
                        out.push(1u8);
                        #inner_lower
                    }
                }
            }
        }
        TypeRef::Map { key, value } => {
            let k_lower = emit_lower(key, quote!(__k));
            let v_lower = emit_lower(value, quote!(__v));
            quote! {
                {
                    let __map = #val_ref;
                    out.extend_from_slice(&(__map.len() as i32).to_be_bytes());
                    for (__k, __v) in __map {
                        #k_lower
                        #v_lower
                    }
                }
            }
        }
        TypeRef::Named(_) => quote! {
            (#val_ref).uniffi_lower(out);
        },
    }
}

/// Emits a pure-std expression that deserializes `T` from `input: &mut &[u8]` (using `?`).
fn emit_lift(ty: &TypeRef) -> TokenStream2 {
    match ty {
        TypeRef::Void => quote!(()),
        TypeRef::Bool => quote! {
            {
                if input.is_empty() {
                    return ::core::result::Result::Err("underflow reading bool".to_string());
                }
                let __b = (*input)[0];
                *input = &(*input)[1..];
                __b != 0
            }
        },
        TypeRef::I8 => quote! {
            {
                if input.is_empty() {
                    return ::core::result::Result::Err("underflow reading i8".to_string());
                }
                let __b = (*input)[0] as i8;
                *input = &(*input)[1..];
                __b
            }
        },
        TypeRef::U8 => quote! {
            {
                if input.is_empty() {
                    return ::core::result::Result::Err("underflow reading u8".to_string());
                }
                let __b = (*input)[0];
                *input = &(*input)[1..];
                __b
            }
        },
        TypeRef::I16 => quote! {
            {
                if input.len() < 2 {
                    return ::core::result::Result::Err("underflow reading i16".to_string());
                }
                let __b = [(*input)[0], (*input)[1]];
                *input = &(*input)[2..];
                i16::from_be_bytes(__b)
            }
        },
        TypeRef::U16 => quote! {
            {
                if input.len() < 2 {
                    return ::core::result::Result::Err("underflow reading u16".to_string());
                }
                let __b = [(*input)[0], (*input)[1]];
                *input = &(*input)[2..];
                u16::from_be_bytes(__b)
            }
        },
        TypeRef::I32 => quote! {
            {
                if input.len() < 4 {
                    return ::core::result::Result::Err("underflow reading i32".to_string());
                }
                let __b = [(*input)[0], (*input)[1], (*input)[2], (*input)[3]];
                *input = &(*input)[4..];
                i32::from_be_bytes(__b)
            }
        },
        TypeRef::U32 => quote! {
            {
                if input.len() < 4 {
                    return ::core::result::Result::Err("underflow reading u32".to_string());
                }
                let __b = [(*input)[0], (*input)[1], (*input)[2], (*input)[3]];
                *input = &(*input)[4..];
                u32::from_be_bytes(__b)
            }
        },
        TypeRef::I64 => quote! {
            {
                if input.len() < 8 {
                    return ::core::result::Result::Err("underflow reading i64".to_string());
                }
                let mut __b = [0u8; 8];
                __b.copy_from_slice(&(*input)[..8]);
                *input = &(*input)[8..];
                i64::from_be_bytes(__b)
            }
        },
        TypeRef::U64 => quote! {
            {
                if input.len() < 8 {
                    return ::core::result::Result::Err("underflow reading u64".to_string());
                }
                let mut __b = [0u8; 8];
                __b.copy_from_slice(&(*input)[..8]);
                *input = &(*input)[8..];
                u64::from_be_bytes(__b)
            }
        },
        TypeRef::F32 => quote! {
            {
                if input.len() < 4 {
                    return ::core::result::Result::Err("underflow reading f32".to_string());
                }
                let __b = [(*input)[0], (*input)[1], (*input)[2], (*input)[3]];
                *input = &(*input)[4..];
                f32::from_be_bytes(__b)
            }
        },
        TypeRef::F64 => quote! {
            {
                if input.len() < 8 {
                    return ::core::result::Result::Err("underflow reading f64".to_string());
                }
                let mut __b = [0u8; 8];
                __b.copy_from_slice(&(*input)[..8]);
                *input = &(*input)[8..];
                f64::from_be_bytes(__b)
            }
        },
        TypeRef::String => quote! {
            {
                if input.len() < 4 {
                    return ::core::result::Result::Err("underflow reading string length".to_string());
                }
                let __lb = [(*input)[0], (*input)[1], (*input)[2], (*input)[3]];
                *input = &(*input)[4..];
                let __raw_len = i32::from_be_bytes(__lb);
                if __raw_len < 0 {
                    return ::core::result::Result::Err("underflow reading string bytes".to_string());
                }
                let __len = __raw_len as usize;
                if input.len() < __len {
                    return ::core::result::Result::Err("underflow reading string bytes".to_string());
                }
                let __s = ::std::str::from_utf8(&(*input)[..__len])
                    .map_err(|e| ::std::format!("invalid UTF-8 in string: {}", e))?
                    .to_string();
                *input = &(*input)[__len..];
                __s
            }
        },
        TypeRef::Bytes => quote! {
            {
                if input.len() < 4 {
                    return ::core::result::Result::Err("underflow reading bytes length".to_string());
                }
                let __lb = [(*input)[0], (*input)[1], (*input)[2], (*input)[3]];
                *input = &(*input)[4..];
                let __raw_len = i32::from_be_bytes(__lb);
                if __raw_len < 0 {
                    return ::core::result::Result::Err("underflow reading bytes".to_string());
                }
                let __len = __raw_len as usize;
                if input.len() < __len {
                    return ::core::result::Result::Err("underflow reading bytes".to_string());
                }
                let __v = (*input)[..__len].to_vec();
                *input = &(*input)[__len..];
                __v
            }
        },
        TypeRef::Vec(inner) => {
            let elem_lift = emit_lift(inner);
            quote! {
                {
                    if input.len() < 4 {
                        return ::core::result::Result::Err("underflow reading vec length".to_string());
                    }
                    let __lb = [(*input)[0], (*input)[1], (*input)[2], (*input)[3]];
                    *input = &(*input)[4..];
                    let __raw_len = i32::from_be_bytes(__lb);
                    if __raw_len < 0 {
                        return ::core::result::Result::Err("underflow reading vec elements".to_string());
                    }
                    let __len = __raw_len as usize;
                    let mut __vec = ::std::vec::Vec::with_capacity(__len.min(input.len()));
                    for _ in 0..__len {
                        let __item = #elem_lift;
                        __vec.push(__item);
                    }
                    __vec
                }
            }
        }
        TypeRef::Option(inner) => {
            let inner_lift = emit_lift(inner);
            quote! {
                {
                    if input.is_empty() {
                        return ::core::result::Result::Err("underflow reading option tag".to_string());
                    }
                    let __tag = (*input)[0];
                    *input = &(*input)[1..];
                    match __tag {
                        0u8 => ::core::option::Option::None,
                        1u8 => ::core::option::Option::Some(#inner_lift),
                        __other => {
                            return ::core::result::Result::Err(::std::format!(
                                "invalid option tag {}",
                                __other
                            ));
                        }
                    }
                }
            }
        }
        TypeRef::Map { key, value } => {
            let k_lift = emit_lift(key);
            let v_lift = emit_lift(value);
            quote! {
                {
                    if input.len() < 4 {
                        return ::core::result::Result::Err("underflow reading map length".to_string());
                    }
                    let __lb = [(*input)[0], (*input)[1], (*input)[2], (*input)[3]];
                    *input = &(*input)[4..];
                    let __raw_len = i32::from_be_bytes(__lb);
                    if __raw_len < 0 {
                        return ::core::result::Result::Err("underflow reading map entries".to_string());
                    }
                    let __len = __raw_len as usize;
                    let mut __map = ::std::collections::HashMap::with_capacity(__len.min(input.len()));
                    for _ in 0..__len {
                        let __k = #k_lift;
                        let __v = #v_lift;
                        __map.insert(__k, __v);
                    }
                    __map
                }
            }
        }
        TypeRef::Named(name) => {
            let ident = format_ident!("{}", name);
            quote!(#ident::uniffi_lift(input)?)
        }
    }
}
