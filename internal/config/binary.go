package config

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

type Binary struct {
	Name          string              `yaml:"name"`
	Record        RecordSetting       `yaml:"record"`
	GitHub        string              `yaml:"github"`
	Asset         string              `yaml:"asset"`
	RequireStatus []string            `yaml:"require_status"`
	Recheck       *Duration           `yaml:"recheck"`
	Version       []string            `yaml:"version"`
	Layout        BinaryLayout        `yaml:"layout"`
	Keep          *int                `yaml:"keep"`
	Timeout       *Duration           `yaml:"timeout"`
	Unit          *BinaryUnit         `yaml:"unit"`
	Restart       []string            `yaml:"restart"`
	Stop          []string            `yaml:"stop"`
	Start         []string            `yaml:"start"`
	Hooks         BinaryHooks         `yaml:"hooks"`
	HealthWindow  *BinaryHealthWindow `yaml:"health_window"`
}

type BinaryLayout struct {
	File    string         `yaml:"file"`
	Symlink *BinarySymlink `yaml:"symlink"`
}

type BinarySymlink struct {
	Dir  string `yaml:"dir"`
	Name string `yaml:"name"`
	Link string `yaml:"link"`
}

func (l BinaryLayout) Path() string {
	if l.Symlink != nil {
		return filepath.Join(l.Symlink.Dir, l.Symlink.Link)
	}
	return l.File
}

func (l BinaryLayout) Validate() error {
	if l.Symlink == nil {
		return ValidateBinaryFile(l.File)
	}
	s := l.Symlink
	if !filepath.IsAbs(s.Dir) || filepath.Clean(s.Dir) != s.Dir {
		return fmt.Errorf("layout.symlink.dir must be absolute and clean")
	}
	if !ValidBinaryBasename(s.Link) {
		return fmt.Errorf("layout.symlink.link must be a basename")
	}
	matchesName, err := s.NameMatcher()
	if err != nil {
		return err
	}
	if matchesName(s.Link) {
		return fmt.Errorf("layout.symlink.link overlaps its versioned names")
	}
	resolved, err := filepath.EvalSymlinks(s.Dir)
	if err != nil {
		return fmt.Errorf("layout.symlink.dir: %w", err)
	}
	if resolved != s.Dir {
		return fmt.Errorf("layout.symlink.dir contains a symlink: %q", s.Dir)
	}
	if info, err := os.Stat(s.Dir); err != nil || !info.IsDir() {
		return fmt.Errorf("layout.symlink.dir must be an existing directory: %q", s.Dir)
	}
	return nil
}

func ValidBinaryBasename(name string) bool {
	return name != "." && name != ".." && filepath.IsLocal(name) &&
		filepath.Base(name) == name && !strings.ContainsRune(name, 0)
}

func (s BinarySymlink) Render(tag, commit string) string {
	return strings.NewReplacer("{tag}", tag, "{sha8}", commit[:min(8, len(commit))]).Replace(s.Name)
}

func (s BinarySymlink) NameMatcher() (func(string) bool, error) {
	tokens := binaryPlaceholderRE.FindAllStringIndex(s.Name, -1)
	if !ValidBinaryBasename(s.Name) || len(tokens) == 0 {
		return nil, fmt.Errorf("layout.symlink.name must be a basename containing {sha8} or {tag}")
	}
	var pattern strings.Builder
	var placeholders []string
	pattern.WriteString("^")
	start := 0
	for _, token := range tokens {
		pattern.WriteString(regexp.QuoteMeta(s.Name[start:token[0]]))
		placeholder := s.Name[token[0]:token[1]]
		switch placeholder {
		case "{sha8}":
			pattern.WriteString("([0-9a-fA-F]{8})")
		case "{tag}":
			pattern.WriteString(`(v[0-9]+\.[0-9]+\.[0-9]+)`)
		default:
			return nil, fmt.Errorf("invalid layout.symlink.name placeholder %s", placeholder)
		}
		placeholders = append(placeholders, placeholder)
		start = token[1]
	}
	pattern.WriteString(regexp.QuoteMeta(s.Name[start:]))
	pattern.WriteString("$")
	matcher, err := regexp.Compile(pattern.String())
	if err != nil {
		return nil, err
	}
	return func(name string) bool {
		match := matcher.FindStringSubmatch(name)
		if match == nil {
			return false
		}
		values := make(map[string]string, 2)
		for i, token := range placeholders {
			if prior, ok := values[token]; ok && prior != match[i+1] {
				return false
			}
			values[token] = match[i+1]
		}
		return true
	}, nil
}

type BinaryUnit struct {
	Name  string `yaml:"name"`
	Scope string `yaml:"scope"`
}

type BinaryHooks struct {
	Preflight   [][]string `yaml:"preflight"`
	Gate        []string   `yaml:"gate"`
	BeforeStart [][]string `yaml:"before_start"`
	Ready       []string   `yaml:"ready"`
	Health      []string   `yaml:"health"`
	AfterReady  []string   `yaml:"after_ready"`
}

// SplitLifecycle reports whether the unit is stopped and started by two
// commands (with hooks.before_start between them) instead of one restart.
// Validation makes stop and start come together.
func (b *Binary) SplitLifecycle() bool { return b.Stop != nil }

type BinaryHealthWindow struct {
	Duration Duration `yaml:"duration"`
	Interval Duration `yaml:"interval"`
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

// BinaryStateDirError identifies an otherwise valid binary configuration
// whose state directory is unavailable.
type BinaryStateDirError struct {
	binaries []*Binary
	err      error
}

func (e *BinaryStateDirError) Error() string { return e.err.Error() }

func (e *BinaryStateDirError) AppliesTo(name string) bool {
	return slices.ContainsFunc(e.binaries, func(b *Binary) bool { return b.Name == name })
}

func (f *File) checkBinaryStateDir() error {
	if len(f.Binaries) == 0 || !filepath.IsAbs(f.StateDir) {
		return nil
	}
	info, err := os.Stat(f.StateDir)
	if err != nil {
		return &BinaryStateDirError{f.Binaries, fmt.Errorf("state_dir must be provisioned for binaries: %w", err)}
	}
	if !info.IsDir() {
		return &BinaryStateDirError{f.Binaries, fmt.Errorf("state_dir must be a directory for binaries: %s", f.StateDir)}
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
	case "name", "record", "github", "asset", "require_status", "recheck", "version", "keep", "timeout", "restart":
		return nil
	case "stop", "start":
		if isNullNode(value) {
			return fmt.Errorf("line %d: %s is not supported yet as null; give an argv", value.Line, name)
		}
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
		var file, symlink bool
		for i := 0; i < len(layout.Content); i += 2 {
			key := layout.Content[i]
			switch key.Value {
			case "file":
				file = true
			case "symlink":
				symlink = true
				if err := binaryMapping(layout.Content[i+1], "layout.symlink", "", "dir", "name", "link"); err != nil {
					return err
				}
			default:
				return fmt.Errorf("line %d: unknown binary layout key %q", key.Line, key.Value)
			}
		}
		if file == symlink {
			return fmt.Errorf("layout must specify exactly one of file or symlink")
		}
		if symlink {
			var layout BinaryLayout
			if err := value.Decode(&layout); err != nil {
				return err
			}
			if layout.Symlink == nil {
				return fmt.Errorf("layout.symlink: null is not supported yet; specify dir, name and link")
			}
		}
		return nil
	case "unit":
		return binaryMapping(value, "unit", "", "name", "scope")
	case "hooks":
		return binaryMapping(value, "hooks", "before_start", "preflight", "gate", "before_start", "ready", "health", "after_ready")
	case "health_window":
		return binaryMapping(value, "health_window", "", "duration", "interval")
	default:
		return fmt.Errorf("line %d: unknown binary key %q", value.Line, name)
	}
}

func isNullNode(n *yaml.Node) bool {
	for n.Kind == yaml.AliasNode {
		n = n.Alias
	}
	return n.Kind == yaml.ScalarNode && n.Tag == "!!null"
}

// binaryMapping checks the keys of a mapping. A key named by noNull is
// allowed, but an explicit null for it is not supported yet.
func binaryMapping(n *yaml.Node, section, noNull string, allowed ...string) error {
	for n.Kind == yaml.AliasNode {
		n = n.Alias
	}
	if n.Kind != yaml.MappingNode {
		return nil // The typed decoder checks the value shape.
	}
	for i := 0; i < len(n.Content); i += 2 {
		key := n.Content[i]
		if noNull != "" && key.Value == noNull && isNullNode(n.Content[i+1]) {
			return fmt.Errorf("line %d: %s.%s is not supported yet as null; give a list of argv", key.Line, section, key.Value)
		}
		if !slices.Contains(allowed, key.Value) {
			return fmt.Errorf("line %d: unknown binary %s key %q", key.Line, section, key.Value)
		}
	}
	return nil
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
	if err := b.Layout.Validate(); err != nil {
		bad("%s: %v", where, err)
	}
	if len(b.Version) == 0 || !filepath.IsAbs(strings.ReplaceAll(b.Version[0], "{candidate}", "/candidate")) {
		bad("%s: version must start with an absolute path or {candidate}", where)
	}
	if !slices.ContainsFunc(b.Version, func(a string) bool { return strings.Contains(a, "{candidate}") }) {
		bad("%s: version must contain {candidate}", where)
	}
	for _, token := range []string{"{pid}", "{unit}"} {
		if slices.ContainsFunc(b.Version, func(arg string) bool { return hasBarePlaceholder(arg, token) }) {
			bad("%s: placeholder %s is not valid for version", where, token)
		}
	}
	b.validateLifecycle(where, bad)
	if b.Recheck.D() < time.Minute || b.Recheck.D() > time.Hour {
		bad("%s: recheck must be between 1m and 1h", where)
	}
	if b.Timeout.D() <= 0 || *b.Keep < 0 {
		bad("%s: timeout must be positive and keep must not be negative", where)
	}
}

// hasBarePlaceholder reports whether arg holds token not written as a shell
// expansion: a "$" directly before the brace passes through literally.
func hasBarePlaceholder(arg, token string) bool {
	for i := 0; ; {
		at := strings.Index(arg[i:], token)
		if at < 0 {
			return false
		}
		at += i
		if at == 0 || arg[at-1] != '$' {
			return true
		}
		i = at + len(token)
	}
}

var binaryPlaceholderRE = regexp.MustCompile(`\{[a-zA-Z_][a-zA-Z_0-9]*\}`)

func (b *Binary) validateLifecycle(where string, bad func(string, ...any)) {
	if (b.Stop == nil) != (b.Start == nil) {
		bad("%s: stop and start come together", where)
	}
	if b.Restart != nil && (b.Stop != nil || b.Start != nil) {
		bad("%s: stop and start exclude restart", where)
	}
	if b.Hooks.BeforeStart != nil && b.Stop == nil {
		bad("%s: hooks.before_start requires stop and start", where)
	}
	if u := b.Unit; u != nil {
		if u.Name == "" || strings.HasPrefix(u.Name, "-") || strings.ContainsAny(u.Name, " \t\r\n/\x00") {
			bad("%s: unit.name must name a systemd unit", where)
		}
		if b.Restart == nil && b.Stop == nil && b.Start == nil {
			bad("%s: unit requires restart, or stop and start", where)
		}
		if u.Scope != "user" && u.Scope != "system" {
			bad("%s: unit.scope must be user or system", where)
		}
	} else if b.Restart != nil || b.Stop != nil || b.Start != nil || b.Hooks.Ready != nil || b.Hooks.Health != nil || b.Hooks.AfterReady != nil {
		bad("%s: restart, stop, start, hooks.ready, hooks.health and hooks.after_ready require unit", where)
	}
	if b.Hooks.Health != nil && b.HealthWindow == nil {
		bad("%s: health requires health_window", where)
	}
	if w := b.HealthWindow; w != nil {
		if w.Duration.D() <= 0 || w.Interval.D() <= 0 {
			bad("%s: health_window.duration and interval must be positive", where)
		}
	}
	check := func(name string, argv []string, extra string) {
		absolute := strings.NewReplacer("{candidate}", "/candidate", "{path}", "/installed")
		if len(argv) == 0 || !filepath.IsAbs(absolute.Replace(argv[0])) {
			bad("%s: %s must start with an absolute path", where, name)
		}
		for _, arg := range argv {
			for _, token := range binaryPlaceholderRE.FindAllString(arg, -1) {
				switch token {
				case "{candidate}", "{path}", "{tag}", "{previous_tag}", "{sha8}", "{sha12}", "{op_id}", "{phase}":
				default:
					if token != extra {
						bad("%s: placeholder %s is not valid for %s", where, token, name)
					}
				}
			}
		}
	}
	for i, argv := range b.Hooks.Preflight {
		check(fmt.Sprintf("hooks.preflight[%d]", i), argv, "")
	}
	for i, argv := range b.Hooks.BeforeStart {
		check(fmt.Sprintf("hooks.before_start[%d]", i), argv, "")
	}
	for _, cmd := range []struct {
		name, extra string
		argv        []string
	}{
		{"restart", "", b.Restart},
		{"stop", "", b.Stop},
		{"start", "", b.Start},
		{"hooks.gate", "{gate_phase}", b.Hooks.Gate},
		{"hooks.ready", "{unit}", b.Hooks.Ready},
		{"hooks.after_ready", "", b.Hooks.AfterReady},
		{"hooks.health", "{pid}", b.Hooks.Health},
	} {
		if cmd.argv != nil {
			check(cmd.name, cmd.argv, cmd.extra)
		}
	}
}

// Reserve install directories for symlink layouts and sidecar names for file layouts.
func validateBinaryPaths(binaries []*Binary, stat func(string) (os.FileInfo, error), bad func(string, ...any)) {
	checkIdentity := slices.ContainsFunc(binaries, func(b *Binary) bool { return b.Layout.Symlink != nil })
	directories := make(map[string]os.FileInfo)
	for i, a := range binaries {
		x := filepath.Clean(a.Layout.Path())
		dir := filepath.Dir(x)
		if _, checked := directories[dir]; checkIdentity && !checked {
			info, err := stat(dir)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				bad("binary %s: stat install directory %s: %v", a.Name, dir, err)
			}
			directories[dir] = info
		}
		for _, b := range binaries[:i] {
			y := filepath.Clean(b.Layout.Path())
			other := filepath.Dir(y)
			if (a.Layout.Symlink != nil || b.Layout.Symlink != nil) &&
				(dir == other || os.SameFile(directories[dir], directories[other])) {
				bad("%s and %s share %s; a symlink-layout dir belongs to one binary", a.Name, b.Name, dir)
				continue
			}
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
