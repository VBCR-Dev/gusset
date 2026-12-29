package versionsenv

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestParseToolchainPins_Valid(t *testing.T) {
	raw := `
# comment
GO_VERSION=1.27.5
GO_TOOLCHAIN=go1.27.5
RUST_RELEASE="1.101.0"
RUST_FLOOR='1.100.0'
RUST_SKEW=1.97 # trailing comment
GOLANG_ALPINE_IMAGE=golang:1.27-alpine@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa
GOLANG_ALPINE_DATE=2026-12-19
`
	pins, err := ParseToolchainPins(raw)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if pins.GoVersion != "1.27.5" || pins.GoToolchain != "go1.27.5" {
		t.Errorf("unexpected Go pins: %+v", pins)
	}
	if pins.RustRelease != "1.101.0" || pins.RustFloor != "1.100.0" || pins.RustSkew != "1.97" {
		t.Errorf("unexpected Rust pins: %+v", pins)
	}
	if !IsDigestPinned(pins.GolangAlpineImage) {
		t.Errorf("expected digest-pinned image, got %q", pins.GolangAlpineImage)
	}
	prefix, err := pins.GolangAlpinePrefix()
	if err != nil || prefix != "golang:1.27-alpine@" {
		t.Errorf("GolangAlpinePrefix() = (%q, %v), want (%q, nil)", prefix, err, "golang:1.27-alpine@")
	}
	floorMinor, err := pins.RustFloorMajorMinor()
	if err != nil || floorMinor != "1.100" {
		t.Errorf("RustFloorMajorMinor() = (%q, %v), want (%q, nil)", floorMinor, err, "1.100")
	}
}

func TestParseToolchainPins_MissingKeys(t *testing.T) {
	_, err := ParseToolchainPins("GO_VERSION=1.27.5\n")
	if err == nil {
		t.Fatal("expected error for missing keys")
	}
	for _, want := range []string{"GO_TOOLCHAIN", "RUST_RELEASE", "RUST_FLOOR", "RUST_SKEW", "GOLANG_ALPINE_IMAGE", "GOLANG_ALPINE_DATE"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q missing %q", err.Error(), want)
		}
	}
}

func TestLoadFromRoot_RepoVersionsEnv(t *testing.T) {
	root, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	pins, err := LoadFromRoot(root)
	if err != nil {
		t.Fatalf("LoadFromRoot failed: %v", err)
	}
	if !IsDigestPinned(pins.GolangAlpineImage) {
		t.Errorf("GOLANG_ALPINE_IMAGE is not digest-pinned: %q", pins.GolangAlpineImage)
	}
}
