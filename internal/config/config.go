// Package config parses and validates services.yaml, the per-host description
// of every service shiftgate routes through the shared HAProxy.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

// Color is one of the two slots of a blue-green service.
type Color string

const (
	Blue  Color = "blue"
	Green Color = "green"
)

// Other returns the opposite colour.
func (c Color) Other() Color {
	if c == Blue {
		return Green
	}
	return Blue
}

// Valid reports whether c is blue or green.
func (c Color) Valid() bool { return c == Blue || c == Green }

// Duration is a time.Duration that unmarshals from "30s"-style strings.
type Duration time.Duration

func (d *Duration) UnmarshalYAML(n *yaml.Node) error {
	v, err := time.ParseDuration(n.Value)
	if err != nil {
		return fmt.Errorf("line %d: %w", n.Line, err)
	}
	*d = Duration(v)
	return nil
}

// D returns the value as a time.Duration.
func (d Duration) D() time.Duration { return time.Duration(d) }

// File is the whole services.yaml.
type File struct {
	StateDir      string     `yaml:"state_dir"`
	Record        *Record    `yaml:"record"`
	KeepDigests   int        `yaml:"keep_digests"`
	PullWarnShare float64    `yaml:"pull_warn_share"`
	Log           LogOptions `yaml:"log"`
	HAProxy       HAProxy    `yaml:"haproxy"`
	Services      []*Service `yaml:"services"`
	Binaries      []*Binary  `yaml:"binaries"`
}

// Record configures the optional post-operation command.
type Record struct {
	Command []string  `yaml:"command"`
	Target  string    `yaml:"target"`
	Timeout *Duration `yaml:"timeout"`
}

// RecordSetting is the per-service or per-binary record override. The only
// supported value is the literal string "off"; absence inherits the global
// record hook.
type RecordSetting bool

func (s *RecordSetting) UnmarshalYAML(n *yaml.Node) error {
	for n != nil && n.Kind == yaml.AliasNode {
		n = n.Alias
	}
	if n == nil || n.Kind != yaml.ScalarNode || n.Tag != "!!str" || n.Value != "off" {
		line := 0
		if n != nil {
			line = n.Line
		}
		return fmt.Errorf("line %d: record must be the literal value off", line)
	}
	*s = true
	return nil
}

func validateRecordSettingOverride(n *yaml.Node) error {
	if n == nil || n.IsZero() {
		return nil
	}
	var setting RecordSetting
	return setting.UnmarshalYAML(n)
}

// LogOptions bounds the json-file logs of every container shiftgate runs.
// A service's own log block overrides the top-level one field by field.
type LogOptions struct {
	// Driver is json-file (default: shiftgate pins the driver and its
	// limits) or daemon (shiftgate sets no log flags; the Docker daemon's
	// default applies and run_args may set --log-driver/--log-opt).
	Driver  string `yaml:"driver"`
	MaxSize string `yaml:"max_size"` // docker size: 10m, 512k, 1g
	MaxFile int    `yaml:"max_file"` // rotated files kept
}

// Log drivers.
const (
	LogJSONFile = "json-file"
	LogDaemon   = "daemon"
)

// Default log limits (documented in README).
const (
	DefaultLogMaxSize = "10m"
	DefaultLogMaxFile = 3
)

// PreDeploy is a one-shot command run with the new image before the new
// colour starts (for example database migrations).
type PreDeploy struct {
	// Args replace the image's CMD; its ENTRYPOINT is kept.
	Args     []string `yaml:"args"`
	Timeout  Duration `yaml:"timeout"`
	EnvFiles []string `yaml:"env_files"`
}

// HAProxy describes the one shared HAProxy instance on this host.
type HAProxy struct {
	// Config is the generated configuration file shiftgate owns.
	Config string `yaml:"config"`
	// Socket is the admin socket path shiftgate dials (host view).
	Socket string `yaml:"socket"`
	// SocketInConfig is the socket path written into the "stats socket" line,
	// when HAProxy sees a different path (for example inside a container).
	SocketInConfig string `yaml:"socket_in_config"`
	// Check validates a candidate file; "{config}" is replaced by its path.
	Check []string `yaml:"check"`
	// Reload makes HAProxy load the installed file.
	Reload []string `yaml:"reload"`
	// ReloadWait bounds how long render waits for every blue-green backend to
	// appear in HAProxy's runtime API after a successful reload.
	ReloadWait *Duration `yaml:"reload_wait"`
	// AllowedBinds lists every address a frontend may bind. Render refuses
	// any other address, and wildcard addresses unless AllowWildcardBind.
	AllowedBinds      []string `yaml:"allowed_binds"`
	AllowWildcardBind bool     `yaml:"allow_wildcard_bind"`
	Log               string   `yaml:"log"`
	Timeouts          Timeouts `yaml:"timeouts"`
}

// Timeouts are rendered into the defaults section.
type Timeouts struct {
	Connect     Duration `yaml:"connect"`
	Client      Duration `yaml:"client"`
	Server      Duration `yaml:"server"`
	Tunnel      Duration `yaml:"tunnel"`
	HTTPRequest Duration `yaml:"http_request"`
}

// Service is one routed service. A service with Upstream set is a static
// route (render only); every other service is blue-green.
type Service struct {
	Name     string        `yaml:"name"`
	Record   RecordSetting `yaml:"record"`
	Mode     string        `yaml:"mode"` // http (default) or tcp
	Binds    []string      `yaml:"binds"`
	Frontend string        `yaml:"frontend"`
	Backend  string        `yaml:"backend"`
	Health   Health        `yaml:"health"`
	Check    Check         `yaml:"check"`

	// Static route.
	Upstream string `yaml:"upstream"`

	// Blue-green.
	Image         string            `yaml:"image"`
	Ports         Ports             `yaml:"ports"`
	ContainerPort int               `yaml:"container_port"`
	Network       string            `yaml:"network"` // "" (published on loopback) or "host"
	EnvFiles      []string          `yaml:"env_files"`
	Env           map[string]string `yaml:"env"`
	RunArgs       []string          `yaml:"run_args"`
	Args          []string          `yaml:"args"`
	DrainTimeout  Duration          `yaml:"drain_timeout"`
	StopTimeout   Duration          `yaml:"stop_timeout"`
	Log           LogOptions        `yaml:"log"`
	PreDeploy     *PreDeploy        `yaml:"pre_deploy"`
	// RegistryAuthFile is an env-style file with REGISTRY_USERNAME and
	// REGISTRY_PASSWORD that `follow` reads to resolve tags of a private
	// image. Unset means anonymous access.
	RegistryAuthFile string  `yaml:"registry_auth_file"`
	Follow           *Follow `yaml:"follow"`
}

// Follow configures eligibility checks and a host command for a followed digest.
type Follow struct {
	GitHub        string        `yaml:"github"`
	RequireStatus []string      `yaml:"require_status"`
	Recheck       *Duration     `yaml:"recheck"`
	BeforeDeploy  *BeforeDeploy `yaml:"before_deploy"`

	statusKeysPresent bool
}

// ChecksStatus reports whether the follow configuration selects a status gate.
func (f *Follow) ChecksStatus() bool {
	return f != nil && (f.BeforeDeploy == nil || f.statusKeysPresent || f.GitHub != "" || f.RequireStatus != nil)
}

// BeforeDeploy configures a host command run before deploying a followed digest.
type BeforeDeploy struct {
	Command []string  `yaml:"command"`
	Timeout *Duration `yaml:"timeout"`
}

// Ports holds the host port of each colour.
type Ports struct {
	Blue  int `yaml:"blue"`
	Green int `yaml:"green"`
}

// Health is how shiftgate decides a freshly started colour may take traffic.
type Health struct {
	HTTP         string   `yaml:"http"` // path, e.g. /healthz
	TCP          bool     `yaml:"tcp"`
	ExpectStatus int      `yaml:"expect_status"`
	Timeout      Duration `yaml:"timeout"`
	Interval     Duration `yaml:"interval"`
}

// Check is HAProxy's own server health check.
type Check struct {
	Inter Duration `yaml:"inter"`
	Fall  int      `yaml:"fall"`
	Rise  int      `yaml:"rise"`
}

// Static reports whether s is a render-only route.
func (s *Service) Static() bool { return s.Upstream != "" }

// Port returns the host port of colour c.
func (s *Service) Port(c Color) int {
	if c == Blue {
		return s.Ports.Blue
	}
	return s.Ports.Green
}

// ContainerName is the Docker name of colour c.
func (s *Service) ContainerName(c Color) string { return "shiftgate-" + s.Name + "-" + string(c) }

// PreDeployName is the Docker name of the one-shot pre_deploy container.
func (s *Service) PreDeployName() string { return "shiftgate-" + s.Name + "-pre-deploy" }

// Service returns the named service.
func (f *File) Service(name string) (*Service, error) {
	for _, s := range f.Services {
		if s.Name == name {
			return s, nil
		}
	}
	return nil, fmt.Errorf("unknown service %q", name)
}

// Load reads, defaults and validates path.
func Load(path string) (*File, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return Parse(b)
}

// Parse decodes services.yaml strictly (unknown keys are errors).
func Parse(b []byte) (*File, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(b, &doc); err != nil {
		return nil, fmt.Errorf("services.yaml: %w", err)
	}
	if err := validateRecordSettingOverrides(&doc); err != nil {
		return nil, fmt.Errorf("services.yaml: %w", err)
	}
	var f File
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	if err := dec.Decode(&f); err != nil {
		return nil, fmt.Errorf("services.yaml: %w", err)
	}
	for i, s := range f.Services {
		if s == nil {
			return nil, fmt.Errorf("services.yaml: services[%d] is empty", i)
		}
	}
	for i, bin := range f.Binaries {
		if bin == nil {
			return nil, fmt.Errorf("services.yaml: binaries[%d] is empty", i)
		}
		bin.defaults()
	}
	f.readFollowStatusKeys(&doc)
	f.defaults()
	if err := f.validate(); err != nil {
		return nil, fmt.Errorf("services.yaml: %w", err)
	}
	return &f, nil
}

// readFollowStatusKeys distinguishes omitted keys from explicit blank or null
// values. The typed decode above still enforces the schema. Key presence comes
// from the parsed node tree, so reading it adds no decode that could trip the
// decoder's alias-ratio limit on a document the strict decode accepted.
func (f *File) readFollowStatusKeys(doc *yaml.Node) {
	services := sequenceItems(mapValue(doc, "services"))
	for i, service := range services {
		if i >= len(f.Services) {
			break
		}
		if follow := f.Services[i].Follow; follow != nil {
			node := mapValue(service, "follow")
			follow.statusKeysPresent = mapValue(node, "github") != nil || mapValue(node, "require_status") != nil || mapValue(node, "recheck") != nil
		}
	}
}

// validateRecordSettingOverrides checks every record override, found through
// aliases and merges without decoding the document again.
func validateRecordSettingOverrides(doc *yaml.Node) error {
	for _, section := range []string{"services", "binaries"} {
		for _, item := range sequenceItems(mapValue(doc, section)) {
			if err := validateRecordSettingOverride(mapValue(item, "record")); err != nil {
				return err
			}
		}
	}
	return nil
}

func resolveNode(n *yaml.Node) *yaml.Node {
	for n != nil && n.Kind == yaml.AliasNode {
		n = n.Alias
	}
	if n != nil && n.Kind == yaml.DocumentNode {
		if len(n.Content) == 0 {
			return nil
		}
		return resolveNode(n.Content[0])
	}
	return n
}

func sequenceItems(n *yaml.Node) []*yaml.Node {
	if n = resolveNode(n); n == nil || n.Kind != yaml.SequenceNode {
		return nil
	}
	return n.Content
}

// mapValue returns the node of key in the mapping n, resolving aliases and
// "<<" merges as the decoder does (an explicit key beats a merged one, and an
// earlier merge beats a later one). It returns nil when the key is absent.
func mapValue(n *yaml.Node, key string) *yaml.Node {
	return mapValueSeen(n, key, map[*yaml.Node]bool{})
}

func mapValueSeen(n *yaml.Node, key string, seen map[*yaml.Node]bool) *yaml.Node {
	n = resolveNode(n)
	if n == nil || n.Kind != yaml.MappingNode || seen[n] {
		return nil
	}
	seen[n] = true
	var merges []*yaml.Node
	for i := 0; i+1 < len(n.Content); i += 2 {
		k, v := n.Content[i], n.Content[i+1]
		switch {
		case k.Kind == yaml.ScalarNode && k.Tag == "!!merge":
			merges = append(merges, v)
		case k.Kind == yaml.ScalarNode && k.Value == key:
			return v
		}
	}
	for _, m := range merges {
		sources := []*yaml.Node{m}
		if r := resolveNode(m); r != nil && r.Kind == yaml.SequenceNode {
			sources = r.Content
		}
		for _, src := range sources {
			if v := mapValueSeen(src, key, seen); v != nil {
				return v
			}
		}
	}
	return nil
}

func (f *File) defaults() {
	if f.Record != nil && f.Record.Timeout == nil {
		timeout := Duration(30 * time.Second)
		f.Record.Timeout = &timeout
	}
	if f.StateDir == "" {
		f.StateDir = "/var/lib/shiftgate"
	}
	if f.KeepDigests == 0 {
		f.KeepDigests = 3
	}
	if f.PullWarnShare == 0 {
		f.PullWarnShare = DefaultPullWarnShare
	}
	if f.Log.Driver == "" {
		f.Log.Driver = LogJSONFile
	}
	if f.Log.MaxSize == "" {
		f.Log.MaxSize = DefaultLogMaxSize
	}
	if f.Log.MaxFile == 0 {
		f.Log.MaxFile = DefaultLogMaxFile
	}
	h := &f.HAProxy
	if h.Config == "" {
		h.Config = "/etc/haproxy/haproxy.cfg"
	}
	if h.Socket == "" {
		h.Socket = "/run/haproxy/admin.sock"
	}
	if h.SocketInConfig == "" {
		h.SocketInConfig = h.Socket
	}
	if len(h.Check) == 0 {
		h.Check = []string{"haproxy", "-c", "-f", "{config}"}
	}
	if len(h.Reload) == 0 {
		h.Reload = []string{"systemctl", "reload", "haproxy"}
	}
	if h.ReloadWait == nil {
		wait := Duration(10 * time.Second)
		h.ReloadWait = &wait
	}
	if h.Log == "" {
		h.Log = "stdout format raw local0"
	}
	def := func(d *Duration, v time.Duration) {
		if *d == 0 {
			*d = Duration(v)
		}
	}
	def(&h.Timeouts.Connect, 5*time.Second)
	def(&h.Timeouts.Client, time.Minute)
	def(&h.Timeouts.Server, time.Minute)
	def(&h.Timeouts.HTTPRequest, 10*time.Second)
	for _, s := range f.Services {
		if follow := s.Follow; follow != nil {
			if follow.Recheck == nil {
				recheck := Duration(5 * time.Minute)
				follow.Recheck = &recheck
			}
			if hook := follow.BeforeDeploy; hook != nil && hook.Timeout == nil {
				timeout := Duration(5 * time.Minute)
				hook.Timeout = &timeout
			}
		}
		if s.Mode == "" {
			s.Mode = "http"
		}
		if s.Frontend == "" {
			s.Frontend = "ft_" + identifier(s.Name)
		}
		if s.Backend == "" {
			s.Backend = "bk_" + identifier(s.Name)
		}
		if s.Health.HTTP != "" && s.Health.ExpectStatus == 0 {
			s.Health.ExpectStatus = 200
		}
		def(&s.Health.Timeout, 60*time.Second)
		def(&s.Health.Interval, time.Second)
		def(&s.Check.Inter, 2*time.Second)
		if s.Check.Fall == 0 {
			s.Check.Fall = 2
		}
		if s.Check.Rise == 0 {
			s.Check.Rise = 1
		}
		def(&s.DrainTimeout, 30*time.Second)
		def(&s.StopTimeout, 10*time.Second)
		if s.Static() {
			continue // no containers: log limits do not apply (validate rejects a log block)
		}
		if s.Log.Driver == "" {
			s.Log.Driver = f.Log.Driver
		}
		if s.Log.MaxSize == "" {
			s.Log.MaxSize = f.Log.MaxSize
		}
		if s.Log.MaxFile == 0 {
			s.Log.MaxFile = f.Log.MaxFile
		}
		if s.PreDeploy != nil {
			def(&s.PreDeploy.Timeout, 10*time.Minute)
		}
		if !s.Static() && s.ContainerPort == 0 && s.Network != "host" {
			s.ContainerPort = 8080
		}
	}
}

func identifier(name string) string { return strings.ReplaceAll(name, "-", "_") }

var (
	nameRE    = regexp.MustCompile(`^[a-z][a-z0-9-]{0,40}$`)
	proxyRE   = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_.-]{0,62}$`)
	envKeyRE  = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	imageRE   = regexp.MustCompile(`^[a-z0-9]+([._-][a-z0-9]+)*(:[0-9]+)?(/[a-z0-9]+([._-][a-z0-9]+)*)*$`)
	pathRE    = regexp.MustCompile(`^/[A-Za-z0-9._~!$&'()*+,;=:@%/-]*$`)
	logSizeRE = regexp.MustCompile(`^[1-9][0-9]{0,5}[kmg]?$`)
	errConfig = errors.New("invalid configuration")
)

// managedRunFlags are docker run flags shiftgate sets itself; run_args may
// not override them.
var managedRunFlags = []string{
	"--name", "--label", "-l", "--network", "--net", "-p", "--publish", "-P", "--publish-all",
	"--env-file", "-e", "--env", "--rm", "-d", "--detach", "--restart", "-i", "-t",
	"--interactive", "--tty", "--privileged", "--pid", "--ipc", "--userns", "--uts", "--cap-add",
	"--security-opt", "--device", "--entrypoint", "--log-driver", "--log-opt",
}

// MaxKeepDigests is the promotion history length kept in state.json.
const MaxKeepDigests = 50

// DefaultPullWarnShare warns when more than 80% of image layers are new.
const DefaultPullWarnShare = 0.8

var followGitHubRE = regexp.MustCompile(`^[A-Za-z0-9]+(?:-[A-Za-z0-9]+)*/[A-Za-z0-9._-]+$`)

var followContextRE = regexp.MustCompile(`^[A-Za-z0-9._/ -]{1,100}$`)

var recordTargetRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)

func (f *File) validate() error {
	var errs []error
	bad := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }
	if r := f.Record; r != nil {
		if len(r.Command) == 0 || !filepath.IsAbs(r.Command[0]) {
			bad("record.command must start with an absolute path")
		}
		if !recordTargetRE.MatchString(r.Target) {
			bad("record.target must match %s", recordTargetRE)
		}
		if r.Timeout.D() < time.Second || r.Timeout.D() > 5*time.Minute {
			bad("record.timeout must be between 1s and 5m")
		}
	}
	if !strings.HasPrefix(f.StateDir, "/") {
		bad("state_dir must be absolute")
	}
	if f.KeepDigests < 1 || f.KeepDigests > MaxKeepDigests {
		bad("keep_digests must be 1-%d (the promotion history holds %d entries)", MaxKeepDigests, MaxKeepDigests)
	}
	if math.IsNaN(f.PullWarnShare) || f.PullWarnShare <= 0 || f.PullWarnShare > 1 {
		bad("pull_warn_share must be greater than 0 and at most 1")
	}
	validLog := func(where string, l LogOptions) {
		if l.Driver != LogJSONFile && l.Driver != LogDaemon {
			bad("%slog.driver must be json-file or daemon (got %q)", where, l.Driver)
		}
		if !logSizeRE.MatchString(l.MaxSize) {
			bad("%slog.max_size must be a docker size such as 10m, 512k or 1g (got %q)", where, l.MaxSize)
		}
		if l.MaxFile < 1 || l.MaxFile > 100 {
			bad("%slog.max_file must be 1-100", where)
		}
	}
	validLog("", f.Log)
	t := f.HAProxy.Timeouts
	for name, d := range map[string]Duration{"connect": t.Connect, "client": t.Client, "server": t.Server,
		"tunnel": t.Tunnel, "http_request": t.HTTPRequest} {
		if d < 0 {
			bad("haproxy.timeouts.%s must not be negative", name)
		}
	}
	h := f.HAProxy
	if h.ReloadWait == nil || h.ReloadWait.D() < time.Second || h.ReloadWait.D() > 2*time.Minute {
		bad("haproxy.reload_wait는 1s~2m이어야 합니다")
	}
	for _, p := range []string{h.Config, h.Socket} {
		if !strings.HasPrefix(p, "/") {
			bad("haproxy paths must be absolute: %q", p)
		}
	}
	if !slices.ContainsFunc(h.Check, func(a string) bool { return strings.Contains(a, "{config}") }) {
		bad("haproxy.check must contain {config}")
	}
	if strings.ContainsAny(h.Log, "\n\r") || strings.ContainsAny(h.SocketInConfig, " \n\r\t") {
		bad("haproxy.log and haproxy.socket_in_config must be a single token/line")
	}
	if len(h.AllowedBinds) == 0 && (len(f.Services) != 0 || len(f.Binaries) == 0) {
		bad("haproxy.allowed_binds must list every address a frontend may bind")
	}
	allowed := map[netip.Addr]bool{}
	for _, a := range h.AllowedBinds {
		ip, err := netip.ParseAddr(a)
		if err != nil {
			bad("haproxy.allowed_binds: %q is not an IP address", a)
			continue
		}
		if ip.IsUnspecified() && !h.AllowWildcardBind {
			bad("haproxy.allowed_binds: wildcard %q needs haproxy.allow_wildcard_bind", a)
		}
		allowed[ip] = true
	}
	names := map[string]bool{}
	proxies := map[string]bool{}
	binds := map[string]string{}
	ports := map[int]string{}
	for _, s := range f.Services {
		where := "service " + s.Name
		if !nameRE.MatchString(s.Name) {
			bad("service name %q must match %s", s.Name, nameRE)
			continue
		}
		if names[s.Name] {
			bad("%s: duplicate name", where)
		}
		names[s.Name] = true
		for _, p := range []string{s.Frontend, s.Backend} {
			if !proxyRE.MatchString(p) {
				bad("%s: proxy name %q is not a safe identifier", where, p)
			}
			if proxies[p] {
				bad("%s: proxy name %q is used twice", where, p)
			}
			proxies[p] = true
		}
		if s.Mode != "http" && s.Mode != "tcp" {
			bad("%s: mode must be http or tcp", where)
		}
		if len(s.Binds) == 0 {
			bad("%s: binds must not be empty", where)
		}
		for _, b := range s.Binds {
			ip, err := BindAddr(b)
			if err != nil {
				bad("%s: bind %q: %v", where, b, err)
				continue
			}
			if prev, ok := binds[b]; ok {
				bad("%s: bind %s already used by %s", where, b, prev)
			}
			binds[b] = s.Name
			// Wildcard binds are decided at render time, where the explicit
			// --allow-wildcard-bind flag is available.
			if !ip.IsUnspecified() && !allowed[ip] {
				bad("%s: bind %s uses an address not in haproxy.allowed_binds", where, b)
			}
		}
		if (s.Health.HTTP == "") == !s.Health.TCP {
			bad("%s: health needs exactly one of http (path) or tcp: true", where)
		}
		if s.Health.HTTP != "" {
			if !pathRE.MatchString(s.Health.HTTP) {
				bad("%s: health.http must be an absolute path without spaces", where)
			}
			if s.Mode == "tcp" {
				bad("%s: an http health check needs mode http", where)
			}
		}
		if s.Health.ExpectStatus != 0 && (s.Health.ExpectStatus < 100 || s.Health.ExpectStatus > 599) {
			bad("%s: health.expect_status out of range", where)
		}
		if s.Health.Interval.D() <= 0 || s.Health.Timeout.D() < s.Health.Interval.D() {
			bad("%s: health.timeout must be at least health.interval", where)
		}
		if follow := s.Follow; follow != nil {
			if s.Static() {
				bad("%s: a static upstream cannot set follow", where)
			}
			if follow.ChecksStatus() {
				if !ValidGitHubRepo(follow.GitHub) {
					bad("%s: follow.github must be a valid GitHub owner/repo", where)
				}
				if slices.ContainsFunc(s.RunArgs, isPlatformFlag) {
					bad("%s: follow.require_status cannot be combined with --platform: the status check inspects the host's variant", where)
				}
				if len(follow.RequireStatus) == 0 {
					bad("%s: follow.require_status must not be empty", where)
				}
				for _, status := range follow.RequireStatus {
					if !followContextRE.MatchString(status) {
						bad("%s: follow.require_status context %q must match %s", where, status, followContextRE)
					}
				}
				if recheck := follow.Recheck.D(); recheck < time.Minute || recheck > time.Hour {
					bad("%s: follow.recheck must be between 1m and 1h", where)
				}
			}
			if hook := follow.BeforeDeploy; hook != nil {
				if len(hook.Command) == 0 || !filepath.IsAbs(hook.Command[0]) {
					bad("%s: follow.before_deploy.command must start with an absolute path", where)
				}
				if timeout := hook.Timeout.D(); timeout < 10*time.Second || timeout > 30*time.Minute {
					bad("%s: follow.before_deploy.timeout must be between 10s and 30m", where)
				}
			}
		}
		if s.Static() {
			if _, err := netip.ParseAddrPort(s.Upstream); err != nil {
				bad("%s: upstream must be ip:port: %v", where, err)
			}
			if s.Image != "" || s.Ports != (Ports{}) {
				bad("%s: a static upstream cannot also set image or ports", where)
			}
			if s.PreDeploy != nil || s.RegistryAuthFile != "" || s.Log != (LogOptions{}) {
				bad("%s: a static upstream cannot set pre_deploy, registry_auth_file or log (it runs no container)", where)
			}
			continue
		}
		validLog(where+": ", s.Log)
		if p := s.PreDeploy; p != nil {
			if len(p.Args) == 0 {
				bad("%s: pre_deploy.args must name the command to run", where)
			}
			if p.Timeout.D() <= 0 {
				bad("%s: pre_deploy.timeout must be positive", where)
			}
		}
		if s.RegistryAuthFile != "" && !strings.HasPrefix(s.RegistryAuthFile, "/") {
			bad("%s: registry_auth_file must be an absolute path", where)
		}
		if !imageRE.MatchString(s.Image) {
			bad("%s: image must be a repository without tag or digest (got %q)", where, s.Image)
		}
		for _, p := range []int{s.Ports.Blue, s.Ports.Green} {
			if p < 1 || p > 65535 {
				bad("%s: ports.blue and ports.green must be 1-65535", where)
				continue
			}
			if prev, ok := ports[p]; ok {
				bad("%s: port %d already used by %s", where, p, prev)
			}
			ports[p] = s.Name
		}
		if s.Ports.Blue == s.Ports.Green {
			bad("%s: ports.blue and ports.green must differ", where)
		}
		switch s.Network {
		case "":
			if s.ContainerPort < 1 || s.ContainerPort > 65535 {
				bad("%s: container_port out of range", where)
			}
		case "host":
			if s.ContainerPort != 0 {
				bad("%s: container_port is meaningless with network: host (the colour port is PORT)", where)
			}
		default:
			bad("%s: network must be empty or host", where)
		}
		for _, e := range s.EnvFiles {
			if !strings.HasPrefix(e, "/") {
				bad("%s: env_files must be absolute paths", where)
			}
		}
		if s.PreDeploy != nil {
			for _, e := range s.PreDeploy.EnvFiles {
				if !strings.HasPrefix(e, "/") {
					bad("%s: pre_deploy.env_files must be absolute paths", where)
				}
			}
		}
		for k := range s.Env {
			if !envKeyRE.MatchString(k) || k == "PORT" {
				bad("%s: env key %q is invalid or reserved", where, k)
			}
		}
		for _, a := range s.RunArgs {
			if flag := managedFlag(a); flag != "" && !(s.Log.Driver == LogDaemon && strings.HasPrefix(flag, "--log-")) {
				bad("%s: run_args may not set %s (shiftgate manages it)", where, flag)
			}
		}
		if s.DrainTimeout.D() < 0 || s.StopTimeout.D() < 0 || s.Check.Inter.D() < time.Millisecond {
			bad("%s: timeouts must not be negative and check.inter must be at least 1ms", where)
		}
	}
	for _, bin := range f.Binaries {
		if names[bin.Name] {
			bad("binary %s: duplicate name", bin.Name)
		}
		names[bin.Name] = true
		bin.validate(bad)
	}
	validateBinaryPaths(f.Binaries, os.Stat, bad)
	for b, svc := range binds {
		host, port, _ := net.SplitHostPort(b)
		ip, _ := BindAddr(b)
		if !ip.IsLoopback() && !ip.IsUnspecified() && host != "" {
			continue // colour ports are published on loopback only
		}
		if n, _ := strconv.Atoi(port); ports[n] != "" {
			bad("service %s: bind %s collides with a colour port of %s", svc, b, ports[n])
		}
	}
	if err := f.checkBinaryStateDir(); err != nil {
		if len(errs) == 0 {
			return errors.Join(errConfig, err)
		}
		errs = append(errs, errors.New(err.Error()))
	}
	if len(errs) > 0 {
		return errors.Join(append([]error{errConfig}, errs...)...)
	}
	return nil
}

// ValidGitHubRepo reports whether slug is a GitHub owner/repository name.
func ValidGitHubRepo(slug string) bool {
	_, repo, _ := strings.Cut(slug, "/")
	return repo != "." && repo != ".." && followGitHubRE.MatchString(slug)
}

func isPlatformFlag(arg string) bool {
	flag, _, _ := strings.Cut(arg, "=")
	return flag == "--platform"
}

// managedFlag returns the managed docker flag that arg sets, or "".
// Single-dash clusters such as "-dp" or "-p8080:80" are checked letter by
// letter so a short flag cannot hide inside them.
func managedFlag(arg string) string {
	flag, _, _ := strings.Cut(arg, "=")
	if slices.Contains(managedRunFlags, flag) {
		return flag
	}
	if strings.HasPrefix(arg, "-") && !strings.HasPrefix(arg, "--") && len(arg) > 2 {
		for _, r := range arg[1:] {
			if short := "-" + string(r); slices.Contains(managedRunFlags, short) {
				return short
			}
			if r < 'a' || r > 'z' {
				break
			}
		}
	}
	return ""
}

// BindAddr parses "addr:port" and returns the address. An empty host or "*"
// counts as the IPv4 wildcard.
func BindAddr(b string) (netip.Addr, error) {
	host, port, err := net.SplitHostPort(b)
	if err != nil {
		return netip.Addr{}, err
	}
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
		return netip.Addr{}, fmt.Errorf("port %q out of range", port)
	}
	if host == "" || host == "*" {
		return netip.IPv4Unspecified(), nil
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return netip.Addr{}, fmt.Errorf("host must be an IP address: %w", err)
	}
	return ip, nil
}
