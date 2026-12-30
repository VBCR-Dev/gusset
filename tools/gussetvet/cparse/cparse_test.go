package cparse

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParsePreamble_AllocViolations(t *testing.T) {
	src := `
#cgo LDFLAGS: -lgusset
#include <stdlib.h>

#define MY_FREE free
#define DROP(x) free(x)
#define GROW(p, n) realloc(p, n)
#define CAT(a, b) a##b

static void direct_free(void *p) { free(p); }
static void paren_free(void *p) { (free)(p); }
static void macro_obj_free(void *p) { MY_FREE(p); }
static void macro_fn_free(void *p) { DROP(p); }
static void token_paste_free(void *p) { CAT(fr, ee)(p); }
static void* direct_realloc(void *p, size_t n) { return realloc(p, n); }
static void* paren_realloc(void *p, size_t n) { return (realloc)(p, n); }
static void* macro_realloc(void *p, size_t n) { return GROW(p, n); }
static void fnptr_free(void *p) {
	void (*fn)(void*) = free;
	fn(p);
}
static void fnptr_addr_realloc(void) {
	void *(*fn)(void*, size_t) = &realloc;
	(void)fn;
}
static void (*global_free)(void*) = free;
`
	u := ParsePreamble("test.go", src, ParseOptions{LineOffset: 10})
	if u.UsedFallback {
		t.Fatalf("expected modernc.org/cc/v4 parse, got fallback: %v", u.ParseErr)
	}

	wantCallers := map[string]string{
		"direct_free":        "free",
		"paren_free":         "free",
		"macro_obj_free":     "free",
		"macro_fn_free":      "free",
		"token_paste_free":   "free",
		"direct_realloc":     "realloc",
		"paren_realloc":      "realloc",
		"macro_realloc":      "realloc",
		"fnptr_free":         "free",
		"fnptr_addr_realloc": "realloc",
		"global_free":        "free",
		"MY_FREE":            "free",
		"DROP":               "free",
		"GROW":               "realloc",
	}

	found := map[string]string{}
	for _, r := range u.AllocRefs {
		found[r.Caller] = r.Symbol
		if r.Line <= 10 {
			t.Errorf("ref %+v did not apply LineOffset=10", r)
		}
	}
	for caller, wantSym := range wantCallers {
		gotSym, ok := found[caller]
		if !ok {
			t.Errorf("missing alloc violation for caller %q (want %q); got refs: %+v", caller, wantSym, u.AllocRefs)
		} else if gotSym != wantSym {
			t.Errorf("caller %q: got symbol %q, want %q", caller, gotSym, wantSym)
		}
	}
}

func TestParsePreamble_NoFalsePositives(t *testing.T) {
	src := `
#include <stdlib.h>
#include <stdint.h>

typedef struct {
	int free;
	int realloc;
} MyStruct;

extern void gusset_buf_free(void *h, uint64_t id, void *st);
extern void gusset_status_free(void *st);

static int clean_fn(MyStruct *s, void *h, uint64_t id, void *st) {
	// free(p) in a comment
	const char *msg = "free(p) and realloc(p, 1) in a string";
	(void)msg;
	gusset_buf_free(h, id, st);
	gusset_status_free(st);
	return s->free + s->realloc;
}

static int shadowed_local(int free) {
	int realloc = free + 1;
	return realloc;
}
`
	u := ParsePreamble("clean.go", src, ParseOptions{})
	if u.UsedFallback {
		t.Fatalf("expected modernc.org/cc/v4 parse, got fallback")
	}
	if len(u.AllocRefs) != 0 {
		t.Fatalf("expected 0 alloc violations, got: %+v", u.AllocRefs)
	}
}

func TestGraph_DirectAndTransitiveTrampolines(t *testing.T) {
	preamble := `
#include <stdint.h>
extern int32_t gusset_submit(void *h);
extern int32_t helper_c(void *h);

#define SUBMIT_ALIAS gusset_submit

static int32_t direct_wrap(void *h) {
	return gusset_submit(h);
}

static int32_t macro_wrap(void *h) {
	return SUBMIT_ALIAS(h);
}

static int32_t hop1(void *h) {
	return helper_c(h);
}

static int32_t fnptr_wrap(void *h) {
	int32_t (*fn)(void*) = gusset_submit;
	return fn(h);
}

static int32_t innocent(int32_t x) {
	return x + 1;
}
`
	dir := t.TempDir()
	cPath := filepath.Join(dir, "helper.c")
	cSrc := `
#include <stdint.h>
extern int32_t gusset_submit(void *h);

static int32_t hop2(void *h) {
	return (gusset_submit)(h);
}

int32_t helper_c(void *h) {
	return hop2(h);
}
`
	if err := os.WriteFile(cPath, []byte(cSrc), 0o644); err != nil {
		t.Fatal(err)
	}

	u1 := ParsePreamble("shim.go", preamble, ParseOptions{IncludeDirs: []string{dir}})
	if u1.UsedFallback {
		t.Fatalf("preamble used fallback")
	}
	u2, err := ParseFile(cPath, ParseOptions{IncludeDirs: []string{dir}})
	if err != nil {
		t.Fatal(err)
	}
	if u2.UsedFallback {
		t.Fatalf("helper.c used fallback")
	}

	g := Merge(u1, u2)
	exports := map[string]bool{"gusset_submit": true}
	trampolines := g.FindTrampolines(exports)

	byName := map[string]Trampoline{}
	for _, tr := range trampolines {
		byName[tr.Name] = tr
	}

	for _, want := range []string{"direct_wrap", "macro_wrap", "hop1", "helper_c", "hop2", "fnptr_wrap", "SUBMIT_ALIAS"} {
		tr, ok := byName[want]
		if !ok {
			t.Errorf("missing trampoline %q; found: %+v", want, trampolines)
			continue
		}
		if tr.Export != "gusset_submit" {
			t.Errorf("trampoline %q: export = %q, want gusset_submit", want, tr.Export)
		}
	}
	if _, ok := byName["innocent"]; ok {
		t.Errorf("innocent should not be flagged as a trampoline")
	}
	if chain := FormatChain(byName["hop1"].Chain); !strings.Contains(chain, "hop1 -> helper_c -> hop2 -> gusset_submit") {
		t.Errorf("unexpected multi-hop chain for hop1: %q", chain)
	}
}

// The token fallback reads C++ as people lay it out, not only one-line
// `extern "C"` definitions: each source hides go_t behind a scope or a brace on
// its own line, or puts a literal before the call that a naive scan runs past.
func TestFallback_FindsCallsInOrdinaryCxx(t *testing.T) {
	for name, src := range map[string]string{
		"extern C block":     "extern \"C\" {\nvoid go_t(void *p) {\n  gusset_submit(); free(p);\n}\n}\n",
		"namespace":          "namespace n {\ninline void go_t(void *p) { gusset_submit(); free(p); }\n}\n",
		"nested namespaces":  "namespace a::b { namespace {\nvoid go_t(void *p) { gusset_submit(); free(p); }\n} }\n",
		"class member":       "class C : public B {\npublic:\n  void go_t(void *p) const { gusset_submit(); free(p); }\n};\n",
		"brace on next line": "extern \"C\" void\ngo_t(void *p)\n{\n  gusset_submit(); free(p);\n}\n",
		"attribute":          "extern \"C\" __attribute__((used)) void go_t(void *p) { gusset_submit(); free(p); }\n",
		"braced default":     "using X = int;\nvoid go_t(void *p, S s = {}) { gusset_submit(); free(p); }\n",
		"after a function":   "namespace n {\nvoid a() { if (x) { y(); } }\nvoid go_t(void *p) { gusset_submit(); free(p); }\n}\n",
		"digit separator":    "constexpr int k = 1'000;\nconstexpr int h = 0xff'ff;\nauto c = u8'a';\nvoid go_t(void *p) { gusset_submit(); std::free(p); }\n",
		"raw string":         "auto s = R\"(a \" b)\"; auto d = R\"x(\n)\" ')x\";\nvoid go_t(void *p) { gusset_submit(); free(p); }\n",
		"stray quote":        "using X = int;\n#error don't\nvoid go_t(void *p) { gusset_submit(); free(p); }\n",
		"move assignment":    "Buf &Buf::operator=(Buf &&o) { gusset_submit(); free(p); return *this; }\n",
		"braced member init": "Buf::Buf() : a_{1}, n_{0} { gusset_submit(); free(p); }\n",
		"lambda variable":    "static auto go_t = [](void *p) { gusset_submit(); free(p); };\n",
		"lambda argument":    "static std::unique_ptr<char, D> g(make(), [](char *p) noexcept { gusset_submit(); free(p); });\n",
		"specialisation":     "template <> void go_t<Foo>(Foo *p) { gusset_submit(); free(p); }\n",
		"template default":   "template <class T, int N = 16> void go_t(T *p) { gusset_submit(); free(p); }\n",
		"macro above":        "using X = int;\nFFI_ATTR(nonnull)\nstatic void go_t(void *p) { gusset_submit(); free(p); }\n",
		"K&R":                "vendor_t x;\nint go_t(p, n) char *p; int n; { gusset_submit(); free(p); }\n",
		"struct in params":   "using X = int;\nvoid go_t(struct T { int a; } *p) { gusset_submit(); free(p); }\n",
		"macro after params": "using X = int;\nvoid go_t(void *p) NOTHROW { gusset_submit(); free(p); }\n",
		"multi-line macro":   "using X = int;\n#define OPEN(x) \\\n  if (x) {\nvoid go_t(void *p) { gusset_submit(); free(p); }\n",
	} {
		t.Run(name, func(t *testing.T) {
			u := ParsePreamble("x.cc", src, ParseOptions{})
			if !u.UsedFallback {
				t.Fatal("cc/v4 parsed this, so the fallback is not under test")
			}
			tr := Merge(u).FindTrampolines(map[string]bool{"gusset_submit": true})
			want := map[string]string{"move assignment": "operator", "braced member init": "Buf", "lambda argument": "g"}[name]
			if want == "" {
				want = "go_t"
			}
			if len(tr) != 1 || tr[0].Name != want {
				t.Errorf("trampolines = %+v, want %s alone", tr, want)
			}
			if len(u.AllocRefs) != 1 || !strings.Contains(strings.Split(src, "\n")[u.AllocRefs[0].Line-1], "free(p)") {
				t.Errorf("free references = %+v, want the one call", u.AllocRefs)
			}
		})
	}
}

// Declaring something called free is not calling it, but every use is reported.
func TestFallback_DeclarationsAreNotUses(t *testing.T) {
	const decls = `class Pool {
  size_t free() const;
  bool free;
  T* realloc(T* p);
  Status free(T* p);
  std::vector<int> free(int);
  void (*free)(void *);
  auto free() { return 0; }
};
template <typename T, int N = 16> class Slab {
 public:
  void free(T *p);
  template <class U = int> U *realloc(U *p, int n);
};
extern void
free (void *p);
extern void __attribute__((nothrow)) free(void *p);
`
	if u := ParsePreamble("x.cc", decls, ParseOptions{}); !u.UsedFallback || len(u.AllocRefs) != 0 {
		t.Errorf("fallback=%v, declarations reported: %+v", u.UsedFallback, u.AllocRefs)
	}
	for _, use := range []string{
		"void (*fp)(void *) = free;",
		"ops o = { (*free), 0 };",
		"ops o = {\n.f = free };",
		"static T x = pick(free);",
		"using std::free;",
		"REGISTER_CLEANUP(&free);",
		"REGISTER_CLEANUP(*free);",
		"Buf::Buf(void *p) : p_(p), del_(&free) {}",
		"Buf::Buf(void *p) : p_(p), del_(*free) {}",
		"std::unique_ptr<char, decltype(&free)> p;",
		"static G g(make(), [](char *p) mutable { free(p); });",
		"#ifdef A\n#  define DROP(p) \\\n  free(p)\n#endif",
		"#\tdefine\tDROP free",
		"void f(T *p) { return free(p); }",
		"void f(T *p) { if (p) free(p); else free(p); }",
		"C::C(T *p) { UNUSED free(p); }",
		"C::C(T *p) : a{1}, b(2) { free(p); }",
	} {
		if u := ParsePreamble("x.cc", "using X = int;\n"+use, ParseOptions{}); !u.UsedFallback || len(u.AllocRefs) == 0 {
			t.Errorf("fallback=%v, use not reported: %s", u.UsedFallback, use)
		}
	}
}

func TestParsePreamble_LexicalScopesAndOrder(t *testing.T) {
	t.Run("free_before_later_local", func(t *testing.T) {
		src := `
#include <stdlib.h>
static void f(void *p) {
	free(p);
	int free = 0;
	(void)free;
}
`
		u := ParsePreamble("scope.go", src, ParseOptions{})
		if u.UsedFallback {
			t.Fatalf("expected cc/v4 parse, got fallback: %v", u.ParseErr)
		}
		if len(u.AllocRefs) != 1 || u.AllocRefs[0].Symbol != "free" {
			t.Fatalf("expected 1 free violation before later local, got: %+v", u.AllocRefs)
		}
	})

	t.Run("free_outside_inner_block_shadow", func(t *testing.T) {
		src := `
#include <stdlib.h>
static void f(void *p) {
	{
		int free = 0;
		(void)free;
	}
	free(p);
}
`
		u := ParsePreamble("scope.go", src, ParseOptions{})
		if u.UsedFallback {
			t.Fatalf("expected cc/v4 parse, got fallback: %v", u.ParseErr)
		}
		if len(u.AllocRefs) != 1 || u.AllocRefs[0].Symbol != "free" {
			t.Fatalf("expected 1 free violation after inner block, got: %+v", u.AllocRefs)
		}
	})

	// The scope of a declared name starts after its declarator, before its
	// initializer (C11 6.2.1p7), so each initializer below names the local.
	t.Run("own_initializer_names_the_local", func(t *testing.T) {
		src := `
#include <stdlib.h>
struct n { int v; };
extern void gusset_submit(void);
static void f(void *p) {
	void (*free)(void *) = free;
	free(p);
}
static void g(void) {
	struct n *realloc = calloc(1, sizeof(*realloc));
	int *gusset_submit = malloc(sizeof *gusset_submit);
	(void)realloc;
	(void)gusset_submit;
}
`
		u := ParsePreamble("scope.go", src, ParseOptions{})
		if u.UsedFallback {
			t.Fatalf("expected cc/v4 parse, got fallback: %v", u.ParseErr)
		}
		if len(u.AllocRefs) != 0 {
			t.Fatalf("expected 0 alloc violations, got: %+v", u.AllocRefs)
		}
		if tr := Merge(u).FindTrampolines(map[string]bool{"gusset_submit": true}); len(tr) != 0 {
			t.Fatalf("expected 0 trampolines, got: %+v", tr)
		}
	})

	t.Run("earlier_declarator_initializer_names_libc_free", func(t *testing.T) {
		src := `
#include <stdlib.h>
static void f(void *p) {
	void (*release)(void *) = free, (*free)(void *) = release;
	free(p);
}
`
		u := ParsePreamble("scope.go", src, ParseOptions{})
		if u.UsedFallback {
			t.Fatalf("expected cc/v4 parse, got fallback: %v", u.ParseErr)
		}
		if len(u.AllocRefs) != 1 || u.AllocRefs[0].Symbol != "free" {
			t.Fatalf("expected 1 free violation, got: %+v", u.AllocRefs)
		}
	})

	// GNU C does not put an __auto_type name in scope until its initializer ends.
	t.Run("auto_type_initializer_names_libc_free", func(t *testing.T) {
		src := `
#include <stdlib.h>
static void f(void *p) {
	__auto_type free = free;
	free(p);
}
`
		u := ParsePreamble("scope.go", src, ParseOptions{})
		if len(u.AllocRefs) == 0 {
			t.Fatalf("expected a free violation (fallback=%v), got none", u.UsedFallback)
		}
	})

	t.Run("params_of_function_returning_array_pointer", func(t *testing.T) {
		src := `
#include <stdlib.h>
static int (*f(int free))[3] {
	(void)free;
	return 0;
}
`
		u := ParsePreamble("scope.go", src, ParseOptions{})
		if u.UsedFallback {
			t.Fatalf("expected cc/v4 parse, got fallback: %v", u.ParseErr)
		}
		if len(u.AllocRefs) != 0 {
			t.Fatalf("expected 0 alloc violations, got: %+v", u.AllocRefs)
		}
	})

	t.Run("for_loop_scope", func(t *testing.T) {
		src := `
#include <stdlib.h>
static void f(void *p) {
	for (int free = 0; free < 1; free++) {
		(void)free;
	}
	free(p);
}
`
		u := ParsePreamble("scope.go", src, ParseOptions{})
		if u.UsedFallback {
			t.Fatalf("expected cc/v4 parse, got fallback: %v", u.ParseErr)
		}
		if len(u.AllocRefs) != 1 || u.AllocRefs[0].Symbol != "free" {
			t.Fatalf("expected 1 free violation after for-loop scope, got: %+v", u.AllocRefs)
		}
	})

	t.Run("extern_and_prototype_do_not_shadow", func(t *testing.T) {
		src := `
#include <stdlib.h>
static void f(void *p) {
	extern void free(void *);
	free(p);
}
static void g(void *p) {
	void realloc_unused(void);
	void *realloc(void *, size_t);
	(void)realloc(p, 16);
}
`
		u := ParsePreamble("scope.go", src, ParseOptions{})
		if u.UsedFallback {
			t.Fatalf("expected cc/v4 parse, got fallback: %v", u.ParseErr)
		}
		found := map[string]string{}
		for _, r := range u.AllocRefs {
			found[r.Caller] = r.Symbol
		}
		if found["f"] != "free" || found["g"] != "realloc" {
			t.Fatalf("expected extern/prototype not to shadow; got: %+v", u.AllocRefs)
		}
	})

	t.Run("trampoline_before_later_or_inner_local", func(t *testing.T) {
		src := `
extern void gusset_submit(void);
static void wrap_later(void) {
	gusset_submit();
	int gusset_submit = 1;
	(void)gusset_submit;
}
static void wrap_inner(void) {
	{
		int gusset_submit = 1;
		(void)gusset_submit;
	}
	gusset_submit();
}
`
		u := ParsePreamble("tramp.go", src, ParseOptions{})
		if u.UsedFallback {
			t.Fatalf("expected cc/v4 parse, got fallback: %v", u.ParseErr)
		}
		tr := Merge(u).FindTrampolines(map[string]bool{"gusset_submit": true})
		got := map[string]bool{}
		for _, item := range tr {
			got[item.Name] = true
		}
		if !got["wrap_later"] || !got["wrap_inner"] {
			t.Fatalf("expected both wrap_later and wrap_inner trampolines, got: %+v", tr)
		}
	})

	t.Run("valid_shadowing_stays_clean", func(t *testing.T) {
		src := `
#include <stdlib.h>
extern void gusset_submit(void);
static int clean_scopes(int free) {
	int total = free;
	{
		int realloc = 2;
		total += realloc;
	}
	for (int gusset_submit = 0; gusset_submit < 2; gusset_submit++) {
		total += gusset_submit;
	}
	return total;
}
`
		u := ParsePreamble("clean_scopes.go", src, ParseOptions{})
		if u.UsedFallback {
			t.Fatalf("expected cc/v4 parse, got fallback: %v", u.ParseErr)
		}
		if len(u.AllocRefs) != 0 {
			t.Fatalf("expected 0 alloc violations for valid shadowing, got: %+v", u.AllocRefs)
		}
		if tr := Merge(u).FindTrampolines(map[string]bool{"gusset_submit": true}); len(tr) != 0 {
			t.Fatalf("expected 0 trampolines for valid shadowing, got: %+v", tr)
		}
	})
}
