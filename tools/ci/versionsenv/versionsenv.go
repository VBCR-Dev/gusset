// Package versionsenv parses tools/ci/versions.env so tools/pinparity and
// tests/ci read every Go, Rust, and Alpine container toolchain pin from one
// shared source of truth.
package versionsenv

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// RelPath is the repository-relative path to the central toolchain pin file.
const RelPath = "tools/ci/versions.env"

var (
	reVarLine = regexp.MustCompile(`^([A-Z][A-Z0-9_]*)=(.*)$`)
	reMajMin  = regexp.MustCompile(`^(\d+\.\d+)(?:\.\d+)?$`)
	reDigest  = regexp.MustCompile(`^[^\s@]+@sha256:[0-9a-f]{64}$`)
)

// ToolchainPins holds the Go, Rust, and Alpine Go container pins declared in
// tools/ci/versions.env.
type ToolchainPins struct {
	GoVersion         string
	GoToolchain       string
	RustRelease       string
	RustFloor         string
	RustSkew          string
	GolangAlpineImage string
	GolangAlpineDate  string
}

// Parse reads KEY=VALUE assignments from a versions.env body, ignoring blank
// lines and comments. Matching single or double quotes around a value and
// trailing unquoted `# ...` comments are stripped.
func Parse(raw string) map[string]string {
	vars := make(map[string]string)
	for _, line := range strings.Split(raw, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		m := reVarLine.FindStringSubmatch(trimmed)
		if m == nil {
			continue
		}
		val := strings.TrimSpace(m[2])
		if len(val) >= 2 && (val[0] == '"' || val[0] == '\'') && val[len(val)-1] == val[0] {
			val = val[1 : len(val)-1]
		} else if before, _, ok := strings.Cut(val, " #"); ok {
			val = strings.TrimSpace(before)
		}
		vars[m[1]] = val
	}
	return vars
}

// LoadFile reads and parses a versions.env file from path.
func LoadFile(path string) (map[string]string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return Parse(string(raw)), nil
}

// ParseToolchainPins parses raw versions.env content and validates that all
// required toolchain pins are present and non-empty.
func ParseToolchainPins(raw string) (ToolchainPins, error) {
	vars := Parse(raw)
	required := []string{
		"GO_VERSION",
		"GO_TOOLCHAIN",
		"RUST_RELEASE",
		"RUST_FLOOR",
		"RUST_SKEW",
		"GOLANG_ALPINE_IMAGE",
		"GOLANG_ALPINE_DATE",
	}
	var missing []string
	for _, k := range required {
		if vars[k] == "" {
			missing = append(missing, k)
		}
	}
	if len(missing) > 0 {
		return ToolchainPins{}, fmt.Errorf("%s missing required toolchain pins: %s", RelPath, strings.Join(missing, ", "))
	}
	return ToolchainPins{
		GoVersion:         vars["GO_VERSION"],
		GoToolchain:       vars["GO_TOOLCHAIN"],
		RustRelease:       vars["RUST_RELEASE"],
		RustFloor:         vars["RUST_FLOOR"],
		RustSkew:          vars["RUST_SKEW"],
		GolangAlpineImage: vars["GOLANG_ALPINE_IMAGE"],
		GolangAlpineDate:  vars["GOLANG_ALPINE_DATE"],
	}, nil
}

// LoadFromRoot loads and validates ToolchainPins from <root>/tools/ci/versions.env.
func LoadFromRoot(root string) (ToolchainPins, error) {
	path := filepath.Join(root, filepath.FromSlash(RelPath))
	raw, err := os.ReadFile(path)
	if err != nil {
		return ToolchainPins{}, fmt.Errorf("cannot read %s: %w", RelPath, err)
	}
	return ParseToolchainPins(string(raw))
}

// MajorMinor returns the X.Y major.minor prefix of a two- or three-part version.
func MajorMinor(version string) (string, error) {
	m := reMajMin.FindStringSubmatch(version)
	if m == nil {
		return "", fmt.Errorf("invalid version %q (want X.Y or X.Y.Z)", version)
	}
	return m[1], nil
}

// GoMajorMinor returns the X.Y major.minor Go version derived from GoVersion.
func (p ToolchainPins) GoMajorMinor() (string, error) {
	return MajorMinor(p.GoVersion)
}

// RustFloorMajorMinor returns the X.Y major.minor Rust MSRV derived from RustFloor.
func (p ToolchainPins) RustFloorMajorMinor() (string, error) {
	return MajorMinor(p.RustFloor)
}

// GolangAlpinePrefix returns the expected "golang:<goMinor>-alpine@" prefix
// derived from GoVersion.
func (p ToolchainPins) GolangAlpinePrefix() (string, error) {
	minor, err := p.GoMajorMinor()
	if err != nil {
		return "", fmt.Errorf("GO_VERSION: %w", err)
	}
	return "golang:" + minor + "-alpine@", nil
}

// IsDigestPinned reports whether imageRef has a full sha256 digest suffix.
func IsDigestPinned(imageRef string) bool {
	return reDigest.MatchString(imageRef)
}
