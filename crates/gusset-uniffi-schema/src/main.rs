//! CLI tool to extract deterministic JSON component schema metadata from
//! Rust source files annotated with `#[uniffi::export]` and `#[derive(uniffi::*)]`.

use gusset_uniffi_schema::extract_component_schema_from_files;
use std::path::PathBuf;
use std::process::ExitCode;

fn main() -> ExitCode {
    match run(std::env::args().skip(1).collect()) {
        Ok(()) => ExitCode::SUCCESS,
        Err(msg) => {
            eprintln!("gusset-uniffi-schema: {msg}");
            ExitCode::FAILURE
        }
    }
}

fn run(args: Vec<String>) -> Result<(), String> {
    let mut namespace = String::new();
    let mut init_symbol = String::new();
    let mut out_path: Option<PathBuf> = None;
    let mut sources: Vec<PathBuf> = Vec::new();

    let mut i = 0;
    while i < args.len() {
        match args[i].as_str() {
            "--namespace" => {
                i += 1;
                namespace = args
                    .get(i)
                    .ok_or_else(|| "--namespace requires a value".to_string())?
                    .clone();
            }
            "--init-symbol" => {
                i += 1;
                init_symbol = args
                    .get(i)
                    .ok_or_else(|| "--init-symbol requires a value".to_string())?
                    .clone();
            }
            "--out" => {
                i += 1;
                let p = args
                    .get(i)
                    .ok_or_else(|| "--out requires a path".to_string())?;
                out_path = Some(PathBuf::from(p));
            }
            other if other.starts_with('-') => {
                return Err(format!("unknown flag {other}"));
            }
            path => {
                sources.push(PathBuf::from(path));
            }
        }
        i += 1;
    }

    if namespace.is_empty() {
        return Err("--namespace is required".to_string());
    }
    if init_symbol.is_empty() {
        init_symbol = format!("init_{namespace}_engine");
    }
    if sources.is_empty() {
        return Err("at least one Rust source file is required".to_string());
    }

    let path_refs: Vec<&std::path::Path> = sources.iter().map(|p| p.as_path()).collect();
    let schema = extract_component_schema_from_files(&path_refs, &namespace, &init_symbol)?;
    let json = schema.to_json();

    if let Some(out) = out_path {
        if let Some(parent) = out.parent()
            && !parent.as_os_str().is_empty()
        {
            std::fs::create_dir_all(parent)
                .map_err(|e| format!("mkdir {}: {e}", parent.display()))?;
        }
        std::fs::write(&out, json).map_err(|e| format!("write {}: {e}", out.display()))?;
    } else {
        print!("{json}");
    }

    Ok(())
}
