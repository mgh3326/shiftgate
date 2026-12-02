package config_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mgh3326/shiftgate/internal/config"
)

const base = `
haproxy:
  allowed_binds: ["127.0.0.1", "192.0.2.10"]
services:
  - name: web
    image: ghcr.io/example/web
    binds: ["127.0.0.1:8080"]
    ports: {blue: 18080, green: 18081}
    health: {http: /healthz}
`

func TestDefaults(t *testing.T) {
	f, err := config.Parse([]byte(base))
	if err != nil {
		t.Fatal(err)
	}
	s := f.Services[0]
	if s.Frontend != "ft_web" || s.Backend != "bk_web" || s.ContainerPort != 8080 || s.Health.ExpectStatus != 200 || s.Mode != "http" {
		t.Fatalf("defaults not applied: %+v", s)
	}
	if f.HAProxy.Check[len(f.HAProxy.Check)-1] != "{config}" || f.StateDir != "/var/lib/shiftgate" || f.PullWarnShare != config.DefaultPullWarnShare {
		t.Fatalf("haproxy defaults: %+v", f.HAProxy)
	}
	if f.HAProxy.ReloadWait == nil || f.HAProxy.ReloadWait.D().Seconds() != 10 {
		t.Fatalf("haproxy.reload_wait default: %v", f.HAProxy.ReloadWait)
	}
}

func TestReloadWaitBounds(t *testing.T) {
	for value, want := range map[string]string{"1s": "1s", "2m": "2m0s"} {
		cfg, err := config.Parse([]byte(strings.Replace(base, "allowed_binds:", "reload_wait: "+value+"\n  allowed_binds:", 1)))
		if err != nil || cfg.HAProxy.ReloadWait.D().String() != want {
			t.Fatalf("reload_wait %s: cfg=%+v err=%v", value, cfg, err)
		}
	}
	for _, value := range []string{"0s", "3m"} {
		_, err := config.Parse([]byte(strings.Replace(base, "allowed_binds:", "reload_wait: "+value+"\n  allowed_binds:", 1)))
		if err == nil || !strings.Contains(err.Error(), "haproxy.reload_wait") {
			t.Fatalf("reload_wait %s: want bounds error, got %v", value, err)
		}
	}
}

func TestRejects(t *testing.T) {
	cases := map[string]struct{ from, to, want string }{
		"bind outside allowlist":       {`binds: ["127.0.0.1:8080"]`, `binds: ["10.1.2.3:8080"]`, "not in haproxy.allowed_binds"},
		"wildcard in allowlist":        {`allowed_binds: ["127.0.0.1", "192.0.2.10"]`, `allowed_binds: ["0.0.0.0"]`, "allow_wildcard_bind"},
		"hostname bind":                {`binds: ["127.0.0.1:8080"]`, `binds: ["localhost:8080"]`, "must be an IP"},
		"tag in image":                 {`image: ghcr.io/example/web`, `image: ghcr.io/example/web:latest`, "without tag"},
		"same colour ports":            {`{blue: 18080, green: 18081}`, `{blue: 18080, green: 18080}`, "must differ"},
		"both health kinds":            {`health: {http: /healthz}`, `health: {http: /healthz, tcp: true}`, "exactly one"},
		"no health":                    {`health: {http: /healthz}`, `health: {}`, "exactly one"},
		"bad name":                     {`name: web`, `name: Web_1`, "must match"},
		"unknown key":                  {`image: ghcr.io/example/web`, "image: ghcr.io/example/web\n    imagee: x", "imagee"},
		"publish in run_args":          {`health: {http: /healthz}`, "health: {http: /healthz}\n    run_args: [\"-p\", \"80:80\"]", "may not set -p"},
		"clustered short flag":         {`health: {http: /healthz}`, "health: {http: /healthz}\n    run_args: [\"-dp8080:80\"]", "may not set -d"},
		"network in run_args":          {`health: {http: /healthz}`, "health: {http: /healthz}\n    run_args: [\"--network=host\"]", "may not set --network"},
		"relative env file":            {`health: {http: /healthz}`, "health: {http: /healthz}\n    env_files: [web.env]", "absolute"},
		"PORT env reserved":            {`health: {http: /healthz}`, "health: {http: /healthz}\n    env: {PORT: \"1\"}", "reserved"},
		"bind on colour port":          {`binds: ["127.0.0.1:8080"]`, `binds: ["127.0.0.1:18080"]`, "collides"},
		"keep_digests over cap":        {`haproxy:`, "keep_digests: 51\nhaproxy:", "keep_digests must be 1-50"},
		"pull warn share over one":     {`haproxy:`, "pull_warn_share: 1.1\nhaproxy:", "pull_warn_share must be greater"},
		"pull warn share nan":          {`haproxy:`, "pull_warn_share: .nan\nhaproxy:", "pull_warn_share must be greater"},
		"negative timeout":             {`haproxy:`, "haproxy:\n  timeouts: {client: -1s}", "must not be negative"},
		"sub-ms check interval":        {`health: {http: /healthz}`, "health: {http: /healthz}\n    check: {inter: 500us}", "at least 1ms"},
		"empty service entry":          {`services:`, "services:\n  - ~", "services[0] is empty"},
		"health path injection":        {`health: {http: /healthz}`, `health: {http: "/x\nbind 0.0.0.0:1"}`, "absolute path"},
		"log size":                     {`haproxy:`, "log: {max_size: 10MB}\nhaproxy:", "log.max_size"},
		"log files":                    {`health: {http: /healthz}`, "health: {http: /healthz}\n    log: {max_file: -1}", "log.max_file"},
		"log on static upstream":       {`health: {http: /healthz}`, "health: {http: /healthz}\n  - name: legacy\n    binds: [\"127.0.0.1:9000\"]\n    upstream: 127.0.0.1:9001\n    health: {tcp: true}\n    log: {max_file: -1}", "cannot set pre_deploy, registry_auth_file or log"},
		"bad log driver":               {`haproxy:`, "log: {driver: journald}\nhaproxy:", "log.driver"},
		"log-opt in run_args":          {`health: {http: /healthz}`, "health: {http: /healthz}\n    run_args: [\"--log-opt=max-size=1g\"]", "may not set --log-opt"},
		"empty pre_deploy":             {`health: {http: /healthz}`, "health: {http: /healthz}\n    pre_deploy: {timeout: 1m}", "pre_deploy.args"},
		"relative pre_deploy env file": {`health: {http: /healthz}`, "health: {http: /healthz}\n    pre_deploy: {args: [migrate], env_files: [rel.env]}", "pre_deploy.env_files must be absolute paths"},
		"relative registry auth":       {`health: {http: /healthz}`, "health: {http: /healthz}\n    registry_auth_file: reg.env", "registry_auth_file"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			if !strings.Contains(base, c.from) {
				t.Fatalf("fixture lacks %q", c.from)
			}
			_, err := config.Parse([]byte(strings.Replace(base, c.from, c.to, 1)))
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("want error containing %q, got %v", c.want, err)
			}
		})
	}
}

func TestWildcardBindParsesButIsDecidedAtRender(t *testing.T) {
	f, err := config.Parse([]byte(strings.Replace(base, `binds: ["127.0.0.1:8080"]`, `binds: ["0.0.0.0:8080"]`, 1)))
	if err != nil {
		t.Fatalf("wildcard bind should parse (render refuses it): %v", err)
	}
	ip, _ := config.BindAddr(f.Services[0].Binds[0])
	if !ip.IsUnspecified() {
		t.Fatal("0.0.0.0 must be recognised as wildcard")
	}
	for _, b := range []string{":8080", "*:8080", "[::]:8080"} {
		if ip, err := config.BindAddr(b); err != nil || !ip.IsUnspecified() {
			t.Fatalf("%s should be a wildcard, got %v %v", b, ip, err)
		}
	}
}

func TestExamplesParse(t *testing.T) {
	for _, p := range []string{"../../examples/services.yaml", "../../examples/adopter-ncp.services.yaml"} {
		if _, err := config.Load(p); err != nil {
			t.Fatalf("%s: %v", p, err)
		}
	}
}

func TestLogAndPreDeployDefaults(t *testing.T) {
	f, err := config.Parse([]byte(strings.Replace(base, "health: {http: /healthz}",
		"health: {http: /healthz}\n    log: {max_size: 50m}\n    pre_deploy: {args: [migrate]}", 1)))
	if err != nil {
		t.Fatal(err)
	}
	if f.Log != (config.LogOptions{Driver: "json-file", MaxSize: "10m", MaxFile: 3}) {
		t.Fatalf("top-level log default: %+v", f.Log)
	}
	s := f.Services[0]
	if s.Log != (config.LogOptions{Driver: "json-file", MaxSize: "50m", MaxFile: 3}) {
		t.Fatalf("service log override: %+v", s.Log)
	}
	if s.PreDeploy == nil || s.PreDeploy.Timeout.D().Minutes() != 10 {
		t.Fatalf("pre_deploy default timeout: %+v", s.PreDeploy)
	}
}

// log.driver: daemon leaves logging to the Docker daemon, so run_args may
// set the log flags again (configs from before log limits keep loading).
func TestLogDriverDaemonAllowsRunArgs(t *testing.T) {
	f, err := config.Parse([]byte(strings.Replace(base, "health: {http: /healthz}",
		"health: {http: /healthz}\n    log: {driver: daemon}\n    run_args: [\"--log-driver=journald\"]", 1)))
	if err != nil || f.Services[0].Log.Driver != config.LogDaemon || f.Log.Driver != config.LogJSONFile {
		t.Fatalf("%v %+v", err, f)
	}
}

func TestPreDeployEnvFilesValidation(t *testing.T) {
	// (a) config with relative pre_deploy.env_files path -> validation error
	_, err := config.Parse([]byte(strings.Replace(base, "health: {http: /healthz}",
		"health: {http: /healthz}\n    pre_deploy: {args: [migrate], env_files: [migration.env]}", 1)))
	if err == nil || !strings.Contains(err.Error(), "pre_deploy.env_files must be absolute paths") {
		t.Fatalf("want relative pre_deploy.env_files error, got: %v", err)
	}

	// Valid absolute path parses successfully
	cfg, err := config.Parse([]byte(strings.Replace(base, "health: {http: /healthz}",
		"health: {http: /healthz}\n    pre_deploy: {args: [migrate], env_files: [/etc/shiftgate/migration.env]}", 1)))
	if err != nil {
		t.Fatalf("unexpected error parsing valid pre_deploy.env_files: %v", err)
	}
	s := cfg.Services[0]
	if s.PreDeploy == nil || len(s.PreDeploy.EnvFiles) != 1 || s.PreDeploy.EnvFiles[0] != "/etc/shiftgate/migration.env" {
		t.Fatalf("parsed pre_deploy.env_files mismatch: %+v", s.PreDeploy)
	}
}

func TestRecordConfig(t *testing.T) {
	for _, tc := range []struct {
		name, block, wantError string
		timeout                time.Duration
	}{
		{"default", "{command: [/bin/true], target: oci}", "", 30 * time.Second},
		{"valid", "{command: [/bin/true, arg], target: oci-2, timeout: 5m}", "", 5 * time.Minute},
		{"relative", "{command: [bin/true], target: oci}", "record.command", 0},
		{"empty", "{command: [], target: oci}", "record.command", 0},
		{"bad target", "{command: [/bin/true], target: OCI}", "record.target", 0},
		{"zero timeout", "{command: [/bin/true], target: oci, timeout: 0}", "record.timeout", 0},
		{"short timeout", "{command: [/bin/true], target: oci, timeout: 999ms}", "record.timeout", 0},
		{"long timeout", "{command: [/bin/true], target: oci, timeout: 301s}", "record.timeout", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, err := config.Parse([]byte(base + "\nrecord: " + tc.block + "\n"))
			if tc.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantError) {
					t.Fatalf("parse error = %v, want %s", err, tc.wantError)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if r := f.Record; r == nil || r.Timeout.D() != tc.timeout || r.Command[0] != "/bin/true" {
				t.Fatalf("record = %+v, want command /bin/true and timeout %s", r, tc.timeout)
			}
		})
	}
}

func TestRecordOptOutConfig(t *testing.T) {
	binaryConfig := func(t *testing.T, value string) []byte {
		t.Helper()
		dir, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		stateDir := filepath.Join(dir, "state")
		if err := os.Mkdir(stateDir, 0o700); err != nil {
			t.Fatal(err)
		}
		return []byte(fmt.Sprintf("state_dir: %q\n", stateDir) + base + fmt.Sprintf("binaries:\n  - name: tool\n    record: %s\n    github: owner/repo\n    asset: tool\n    require_status: [deploy-ok]\n    version: ['{candidate}']\n    layout: {file: %q}\n", value, filepath.Join(dir, "tool")))
	}
	off, err := config.Parse([]byte(strings.Replace(base, "    image:", "    record: off\n    image:", 1)))
	if err != nil || !bool(off.Services[0].Record) {
		t.Fatalf("service record: off = %+v, %v", off, err)
	}

	for _, value := range []struct{ name, yaml string }{{"on", "on"}, {"false", "false"}, {"yes", "yes"}, {"null", "null"}, {"empty", ""}} {
		t.Run("service/"+value.name, func(t *testing.T) {
			_, err := config.Parse([]byte(strings.Replace(base, "    image:", "    record: "+value.yaml+"\n    image:", 1)))
			if err == nil || !strings.Contains(err.Error(), "record must be the literal value off") {
				t.Fatalf("record: %s error = %v", value.name, err)
			}
		})
		t.Run("binary/"+value.name, func(t *testing.T) {
			_, err := config.Parse(binaryConfig(t, value.yaml))
			if err == nil || !strings.Contains(err.Error(), "record must be the literal value off") {
				t.Fatalf("record: %s error = %v", value.name, err)
			}
		})
	}

	f, err := config.Parse(binaryConfig(t, "off"))
	if err != nil || len(f.Binaries) != 1 || !bool(f.Binaries[0].Record) {
		t.Fatalf("binary record: off = %+v, %v", f, err)
	}
	mergedBinary := strings.Replace(string(binaryConfig(t, "off")), "    record: off", "    <<: {record: off}", 1)
	f, err = config.Parse([]byte(mergedBinary))
	if err != nil || len(f.Binaries) != 1 || !bool(f.Binaries[0].Record) {
		t.Fatalf("merged binary record: off = %+v, %v", f, err)
	}
	mergedNullBinary := strings.Replace(string(binaryConfig(t, "~")), "    record: ~", "    <<: {record: ~}", 1)
	if _, err := config.Parse([]byte(mergedNullBinary)); err == nil || !strings.Contains(err.Error(), "record must be the literal value off") {
		t.Fatalf("merged binary record: null error = %v", err)
	}
}

func TestRecordOptOutAliasesAndMerges(t *testing.T) {
	alias := strings.Replace(base, "    image:", "    record: &record-setting off\n    image:", 1)
	alias = strings.TrimSuffix(alias, "\n") + `
  - name: api
    record: *record-setting
    image: ghcr.io/example/api
    binds: ["127.0.0.1:8081"]
    ports: {blue: 18082, green: 18083}
    health: {http: /healthz}
`
	f, err := config.Parse([]byte(alias))
	if err != nil || len(f.Services) != 2 || !bool(f.Services[0].Record) || !bool(f.Services[1].Record) {
		t.Fatalf("record alias = %+v, %v", f, err)
	}

	for _, tc := range []struct {
		name, setting string
		wantErr       bool
	}{
		{"off", "off", false},
		{"null", "~", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			yaml := strings.Replace(base, "  - name: web", "  - <<: &record-settings {record: "+tc.setting+"}\n    name: web", 1)
			yaml += `  - <<: *record-settings
    name: api
    image: ghcr.io/example/api
    binds: ["127.0.0.1:8081"]
    ports: {blue: 18082, green: 18083}
    health: {http: /healthz}
`
			got, err := config.Parse([]byte(yaml))
			if tc.wantErr {
				if err == nil || !strings.Contains(err.Error(), "record must be the literal value off") {
					t.Fatalf("merged record %s error = %v", tc.setting, err)
				}
				return
			}
			if err != nil || len(got.Services) != 2 || !bool(got.Services[0].Record) || !bool(got.Services[1].Record) {
				t.Fatalf("merged record %s = %+v, %v", tc.setting, got, err)
			}
		})
	}

	for _, tc := range []struct {
		name, record string
		wantErr      bool
	}{
		{"off", "off", false},
		{"null", "~", true},
	} {
		t.Run("root merge/"+tc.name, func(t *testing.T) {
			yaml := `<<: &root-settings
  services:
    - name: web
      record: ` + tc.record + `
      image: ghcr.io/example/web
      binds: ["127.0.0.1:8080"]
      ports: {blue: 18080, green: 18081}
      health: {http: /healthz}
haproxy: {allowed_binds: ["127.0.0.1", "192.0.2.10"]}
`
			got, err := config.Parse([]byte(yaml))
			if tc.wantErr {
				if err == nil || !strings.Contains(err.Error(), "record must be the literal value off") {
					t.Fatalf("root-merged record %s error = %v", tc.record, err)
				}
				return
			}
			if err != nil || len(got.Services) != 1 || !bool(got.Services[0].Record) {
				t.Fatalf("root-merged record %s = %+v, %v", tc.record, got, err)
			}
		})
	}
}

func TestFollowConfig(t *testing.T) {
	for _, tc := range []struct {
		name, block, invalid string
		recheck              time.Duration
	}{
		{"default", "{github: example/web, require_status: [deploy-ok, 'CI / test_1.0']}", "", 5 * time.Minute},
		{"minimum", "{github: example/web, require_status: [deploy-ok], recheck: 1m}", "", time.Minute},
		{"maximum", "{github: example/web, require_status: [deploy-ok], recheck: 1h}", "", time.Hour},
		{"empty list", "{github: example/web, require_status: []}", "follow.require_status", 0},
		{"newline", `{github: example/web, require_status: ["deploy\nok"]}`, "follow.require_status", 0},
		{"too short", "{github: example/web, require_status: [deploy-ok], recheck: 30s}", "follow.recheck", 0},
		{"zero", "{github: example/web, require_status: [deploy-ok], recheck: 0s}", "follow.recheck", 0},
		{"too long", "{github: example/web, require_status: [deploy-ok], recheck: 61m}", "follow.recheck", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := config.Parse([]byte(base + "    follow: " + tc.block + "\n"))
			if tc.invalid != "" {
				if err == nil || !strings.Contains(err.Error(), tc.invalid) {
					t.Fatalf("want %s validation error, got %v", tc.invalid, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			got := cfg.Services[0].Follow
			if got.GitHub != "example/web" || got.Recheck.D() != tc.recheck || got.RequireStatus[0] != "deploy-ok" {
				t.Fatalf("unexpected follow config: %+v", got)
			}
		})
	}
}

func TestFollowAllowsPreDeployPlatformApplicationArgs(t *testing.T) {
	for _, args := range []string{"[migrate, --platform=x]", "[migrate, --platform, x]"} {
		t.Run(args, func(t *testing.T) {
			_, err := config.Parse([]byte(base + "    follow: {github: example/web, require_status: [deploy-ok]}\n    pre_deploy: {args: " + args + "}\n"))
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestFollowBeforeDeployConfig(t *testing.T) {
	for _, tc := range []struct {
		name, timeout string
		want          time.Duration
	}{
		{"default", "", 5 * time.Minute},
		{"minimum", ", timeout: 10s", 10 * time.Second},
		{"maximum", ", timeout: 30m", 30 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := config.Parse([]byte(base + "    follow: {before_deploy: {command: [/bin/true]" + tc.timeout + "}}\n"))
			if err != nil {
				t.Fatal(err)
			}
			follow := cfg.Services[0].Follow
			if follow.ChecksStatus() || follow.BeforeDeploy.Timeout.D() != tc.want {
				t.Fatalf("hook-only follow: %+v, timeout %s", follow, follow.BeforeDeploy.Timeout.D())
			}
		})
	}
}

// A document the strict decode accepts must not fail a later pass over the
// same keys: many literal args dilute the strict decode's alias ratio, while a
// long chain of merged services is nearly all alias expansion.
func TestParseAliasHeavyConfig(t *testing.T) {
	const chain, args = 380, 100000
	var b strings.Builder
	b.WriteString("haproxy: {allowed_binds: [\"127.0.0.1\"]}\nservices:\n")
	b.WriteString("  - &a0 {name: s0, image: ghcr.io/example/s, binds: [\"127.0.0.1:20000\"], ports: {blue: 30000, green: 30001}, health: {http: /healthz}}\n")
	for i := 1; i < chain; i++ {
		fmt.Fprintf(&b, "  - &a%d {<<: *a%d, name: s%d, binds: [\"127.0.0.1:%d\"], ports: {blue: %d, green: %d}}\n", i, i-1, i, 20000+i, 30000+2*i, 30001+2*i)
	}
	b.WriteString("  - name: last\n    image: ghcr.io/example/last\n    binds: [\"127.0.0.1:29999\"]\n    ports: {blue: 39000, green: 39001}\n    health: {http: /healthz}\n    follow:\n      <<: {github: example/last, require_status: [ci], recheck: 1m}\n      before_deploy:\n        command: [/bin/true")
	for i := 0; i < args; i++ {
		fmt.Fprintf(&b, ", a%d", i)
	}
	b.WriteString("]\n")
	f, err := config.Parse([]byte(b.String()))
	if err != nil {
		t.Fatalf("alias-heavy config: %v", err)
	}
	if len(f.Services) != chain+1 {
		t.Fatalf("alias-heavy config: %d services", len(f.Services))
	}
	if last := f.Services[chain].Follow; !last.ChecksStatus() {
		t.Fatalf("merged follow keys must still select the status gate: %+v", last)
	}
}
