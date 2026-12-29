// Command uniffi-bindgen-go generates Go bindings and Rust Gusset scaffolding
// from validated UniFFI JSON schema metadata emitted by gusset-uniffi-schema /
// gusset-uniffi-macros.
//
// Usage:
//
//	go run ./tools/uniffi-bindgen-go --transport gusset \
//	  --schema examples/uniffi_bindgen_go/schema.json \
//	  --go-out examples/uniffi_bindgen_go \
//	  --go-package uniffi_bindgen_go \
//	  --rust-out examples/uniffi_bindgen_go/rust/src/scaffolding_gen.rs \
//	  --namespace uniffi_bindgen_go \
//	  --init-symbol init_uniffi_engine \
//	  --build-tag gusset_uniffi_engine
package main

import (
	"bytes"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "uniffi-bindgen-go: %v\n", err)
		os.Exit(1)
	}
}

type config struct {
	transport  string
	schema     string
	source     string
	goOut      string
	goPackage  string
	rustOut    string
	namespace  string
	initSymbol string
	clientName string
	buildTag   string
	check      bool
}

func run(args []string) error {
	fs := flag.NewFlagSet("uniffi-bindgen-go", flag.ContinueOnError)
	var cfg config
	fs.StringVar(&cfg.transport, "transport", "", "transport backend to generate (supported: gusset)")
	fs.StringVar(&cfg.schema, "schema", "", "path to validated JSON component schema metadata file")
	fs.StringVar(&cfg.source, "source", "", "comma-separated Rust source files (extracted via gusset-uniffi-schema when --schema is omitted)")
	fs.StringVar(&cfg.goOut, "go-out", "", "output directory for generated Go bindings")
	fs.StringVar(&cfg.goPackage, "go-package", "", "Go package name (defaults to --go-out base name)")
	fs.StringVar(&cfg.rustOut, "rust-out", "", "output file path for generated Rust scaffolding")
	fs.StringVar(&cfg.namespace, "namespace", "", "UniFFI component namespace (used for deterministic opcode)")
	fs.StringVar(&cfg.initSymbol, "init-symbol", "", "C init symbol name (defaults to init_<namespace>_engine)")
	fs.StringVar(&cfg.clientName, "client-name", "", "Go client interface name (defaults to <NamespacePascal>Client)")
	fs.StringVar(&cfg.buildTag, "build-tag", "", "optional Go build tag for engine_link.go")
	fs.BoolVar(&cfg.check, "check", false, "verify generated files match disk without writing")

	if err := fs.Parse(args); err != nil {
		return err
	}
	if cfg.transport != "gusset" {
		return fmt.Errorf("unsupported --transport %q (expected \"gusset\")", cfg.transport)
	}
	if cfg.schema == "" && cfg.source == "" {
		return fmt.Errorf("either --schema or --source is required")
	}
	if cfg.goOut == "" && cfg.rustOut == "" {
		return fmt.Errorf("at least one of --go-out or --rust-out is required")
	}
	if cfg.goPackage == "" && cfg.goOut != "" {
		cfg.goPackage = filepath.Base(filepath.Clean(cfg.goOut))
	}

	var (
		meta *ComponentMetadata
		err  error
	)
	if cfg.schema != "" {
		raw, readErr := os.ReadFile(cfg.schema)
		if readErr != nil {
			return fmt.Errorf("read schema %s: %w", cfg.schema, readErr)
		}
		meta, err = loadSchemaJSON(raw, cfg.namespace, cfg.initSymbol, cfg.clientName)
		if err != nil {
			return fmt.Errorf("load schema %s: %w", cfg.schema, err)
		}
	} else {
		ns := cfg.namespace
		if ns == "" {
			if cfg.goPackage != "" {
				ns = cfg.goPackage
			} else {
				ns = "uniffi_component"
			}
		}
		initSym := cfg.initSymbol
		if initSym == "" {
			initSym = "init_" + ns + "_engine"
		}
		var sources []string
		for _, p := range strings.Split(cfg.source, ",") {
			p = strings.TrimSpace(p)
			if p != "" {
				sources = append(sources, p)
			}
		}
		if len(sources) == 0 {
			return fmt.Errorf("--source contains no file paths")
		}
		meta, err = extractSchemaFromSources(sources, ns, initSym, cfg.clientName)
		if err != nil {
			return fmt.Errorf("extract schema from %s: %w", cfg.source, err)
		}
	}

	files := map[string][]byte{}
	if cfg.goOut != "" {
		goFiles, err := generateGoFiles(meta, cfg.goPackage, cfg.buildTag)
		if err != nil {
			return fmt.Errorf("generate Go bindings: %w", err)
		}
		for name, content := range goFiles {
			files[filepath.Join(cfg.goOut, name)] = content
		}
	}
	if cfg.rustOut != "" {
		rustCode, err := generateRustScaffolding(meta)
		if err != nil {
			return fmt.Errorf("generate Rust scaffolding: %w", err)
		}
		files[cfg.rustOut] = rustCode
	}

	if cfg.check {
		for path, want := range files {
			got, err := os.ReadFile(path)
			if err != nil {
				return fmt.Errorf("check %s: %w", path, err)
			}
			if !bytes.Equal(got, want) {
				return fmt.Errorf("check %s: generated output differs from file on disk", path)
			}
		}
		return nil
	}

	for path, content := range files {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return fmt.Errorf("mkdir %s: %w", filepath.Dir(path), err)
		}
		if err := os.WriteFile(path, content, 0o644); err != nil {
			return fmt.Errorf("write %s: %w", path, err)
		}
	}
	return nil
}

// componentOpcode computes the deterministic nonzero 32-bit FNV-1a opcode
// matching crates/gusset/src/continuation.rs::component_opcode.
func componentOpcode(namespace string) uint32 {
	const (
		offset32 uint32 = 0x811c9dc5
		prime32  uint32 = 0x01000193
	)
	h := offset32
	for i := 0; i < len(namespace); i++ {
		h ^= uint32(namespace[i])
		h *= prime32
	}
	if h == 0 {
		return 1
	}
	return h
}
