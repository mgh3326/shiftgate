package config

import (
	"crypto/sha256"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

type Binary struct {
	Name          string        `yaml:"name"`
	Record        RecordSetting `yaml:"record"`
	GitHub        string        `yaml:"github"`
	Asset         string        `yaml:"asset"`
	RequireStatus []string      `yaml:"require_status"`
	Recheck       *Duration     `yaml:"recheck"`
	Version       []string      `yaml:"version"`
	Layout        BinaryLayout  `yaml:"layout"`
	Keep          *int          `yaml:"keep"`
	Timeout       *Duration     `yaml:"timeout"`
}

type BinaryLayout struct {
	File string `yaml:"file"`
}

var (
	releaseTagRE = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+$`)
	binaryNameRE = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)
	assetNameRE  = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._+-]*$`)
)

func ValidReleaseTag(tag string) bool { return releaseTagRE.MatchString(tag) }

func (b *Binary) AssetFor(tag string) string { return strings.ReplaceAll(b.Asset, "{tag}", tag) }

func (f *File) Binary(name string) *Binary {
	for _, bin := range f.Binaries {
		if bin.Name == name {
			return bin
		}
	}
	return nil
}

// UnmarshalYAML checks keys before decoding so unsupported settings are
// refused even when their values are empty or have a different type.
func (b *Binary) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.MappingNode {
		for i := 0; i < len(n.Content); i += 2 {
			key := n.Content[i]
			if err := validateBinaryKey(key.Value, n.Content[i+1]); err != nil {
				return err
			}
		}
	}
	type decoded Binary
	return n.Decode((*decoded)(b))
}

func validateBinaryKey(name string, value *yaml.Node) error {
	switch name {
	case "name", "record", "github", "asset", "require_status", "recheck", "version", "keep", "timeout":
		return nil
	case "<<":
		var fields map[string]yaml.Node
		if err := value.Decode(&fields); err != nil {
			return err
		}
		for key, field := range fields {
			if err := validateBinaryKey(key, &field); err != nil {
				return err
			}
		}
		return nil
	case "layout":
		layout := value
		for layout.Kind == yaml.AliasNode {
			layout = layout.Alias
		}
		if layout.Kind != yaml.MappingNode {
			return nil
		}
		for i := 0; i < len(layout.Content); i += 2 {
			key := layout.Content[i]
			switch key.Value {
			case "file":
			case "symlink":
				return fmt.Errorf("line %d: layout.symlink is not supported yet", key.Line)
			default:
				return fmt.Errorf("line %d: unknown binary layout key %q", key.Line, key.Value)
			}
		}
		return nil
	case "unit", "restart", "stop", "start", "hooks", "health_window":
		return fmt.Errorf("line %d: %s is not supported yet", value.Line, name)
	default:
		return fmt.Errorf("line %d: unknown binary key %q", value.Line, name)
	}
}

func (b *Binary) defaults() {
	if b.Recheck == nil {
		recheck := Duration(5 * time.Minute)
		b.Recheck = &recheck
	}
	if b.Timeout == nil {
		timeout := Duration(15 * time.Minute)
		b.Timeout = &timeout
	}
	if b.Keep == nil {
		keep := 3
		b.Keep = &keep
	}
}

func (b *Binary) validate(bad func(string, ...any)) {
	where := "binary " + b.Name
	if !binaryNameRE.MatchString(b.Name) {
		bad("binary name %q must match %s", b.Name, binaryNameRE)
	}
	if !ValidGitHubRepo(b.GitHub) {
		bad("%s: github must be a valid GitHub owner/repo", where)
	}
	if asset := b.AssetFor("v1.2.3"); !assetNameRE.MatchString(asset) || asset == "SHA256SUMS" {
		bad("%s: asset must name a release asset", where)
	}
	if len(b.RequireStatus) == 0 {
		bad("%s: require_status must not be empty", where)
	}
	for _, name := range b.RequireStatus {
		if !followContextRE.MatchString(name) {
			bad("%s: require_status context %q must match %s", where, name, followContextRE)
		}
	}
	if err := ValidateBinaryFile(b.Layout.File); err != nil {
		bad("%s: %v", where, err)
	}
	if len(b.Version) == 0 || !filepath.IsAbs(strings.ReplaceAll(b.Version[0], "{candidate}", "/candidate")) {
		bad("%s: version must start with an absolute path or {candidate}", where)
	}
	if !slices.ContainsFunc(b.Version, func(a string) bool { return strings.Contains(a, "{candidate}") }) {
		bad("%s: version must contain {candidate}", where)
	}
	if b.Recheck.D() < time.Minute || b.Recheck.D() > time.Hour {
		bad("%s: recheck must be between 1m and 1h", where)
	}
	if b.Timeout.D() <= 0 || *b.Keep < 0 {
		bad("%s: timeout must be positive and keep must not be negative", where)
	}
}

// Reserve each binary's install, staging, and versioned backup names.
func validateBinaryPaths(binaries []*Binary, bad func(string, ...any)) {
	for i, a := range binaries {
		x := filepath.Clean(a.Layout.File)
		for _, b := range binaries[:i] {
			y := filepath.Clean(b.Layout.File)
			if x == y || binarySidecarOf(x, y) || binarySidecarOf(y, x) {
				bad("overlapping binary paths: %s (%s) and %s (%s)", a.Name, x, b.Name, y)
			}
		}
	}
}

// ValidateBinaryFile checks the canonical file layout and its parent chain.
func ValidateBinaryFile(path string) error {
	if !filepath.IsAbs(path) || path == string(filepath.Separator) {
		return fmt.Errorf("layout.file must be an absolute file path")
	}
	if slices.Contains(strings.Split(path, string(filepath.Separator)), "..") {
		return fmt.Errorf("layout.file must not contain ..")
	}
	if filepath.Clean(path) != path {
		return fmt.Errorf("layout.file must be clean: %q", path)
	}
	if len(filepath.Base(path)) > 200 {
		return fmt.Errorf("layout.file basename exceeds 200 bytes")
	}
	dir := filepath.Dir(path)
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return fmt.Errorf("layout.file parent: %w", err)
	}
	if resolved != dir {
		return fmt.Errorf("layout.file parent contains a symlink: %q", dir)
	}
	return nil
}

func BinaryWorkPrefix(path string) string {
	sum := sha256.Sum256([]byte(filepath.Base(path)))
	return fmt.Sprintf(".%x.", sum[:4])
}

var keptSuffixRE = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+-[0-9a-f]{8}$`)
var workSuffixRE = regexp.MustCompile(`^[0-9a-f]{8}\.(backup|stage|restore)$`)

func binarySidecarOf(path, installed string) bool {
	if suffix, ok := strings.CutPrefix(path, installed+".prev-"); ok && keptSuffixRE.MatchString(suffix) {
		return true
	}
	prefix := filepath.Join(filepath.Dir(installed), BinaryWorkPrefix(installed))
	suffix, ok := strings.CutPrefix(path, prefix)
	return ok && workSuffixRE.MatchString(suffix)
}
