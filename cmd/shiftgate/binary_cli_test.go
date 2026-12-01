package main

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/mgh3326/shiftgate/internal/config"
	"github.com/mgh3326/shiftgate/internal/deploy"
	"github.com/mgh3326/shiftgate/internal/state"
)

func binaryCLI(t *testing.T, entry string) cli {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "services.yaml")
	stateDir := filepath.Join(dir, "state")
	if err := os.Mkdir(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	entry = strings.ReplaceAll(entry, "/unused", dir)
	content := fmt.Sprintf("state_dir: %q\n%s", stateDir, entry)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return cli{t: t, config: path}
}

const binaryEntry = `
binaries:
  - name: tool
    github: example/tool
    asset: tool_{tag}
    require_status: [deploy-ok]
    version: ["{candidate}", "--version"]
    layout: {file: /unused/tool}
`

func TestCLIBinaryConfigRefusals(t *testing.T) {
	const unit = "    unit: {name: tool.service, scope: user}\n"
	const restart = "    restart: [/usr/bin/true]\n"
	const health = "    hooks: {health: [/usr/bin/true, '{pid}']}\n"
	tests := []struct{ name, cfg, message string }{
		{"missing placeholder", strings.Replace(binaryEntry, `"{candidate}"`, "/usr/bin/true", 1), "version must contain {candidate}"},
		{"relative argv", strings.Replace(binaryEntry, `"{candidate}", "--version"`, `"sh", "{candidate}"`, 1), "version must start with an absolute path"},
		{"duplicate name", strings.Replace(followCLIConfig, "name: web", "name: tool", 1) + binaryEntry, "duplicate name"},
		{"symlink", strings.Replace(binaryEntry, "file: /unused/tool", "symlink: null", 1), "not supported yet"},
		{"before_start", binaryEntry + "    hooks: {before_start: null}\n", "not supported yet"},
		{"pid in ready", binaryEntry + unit + restart + "    hooks: {ready: [/usr/bin/true, '{pid}']}\n", "placeholder {pid} is not valid for hooks.ready"},
		{"health without unit", binaryEntry + health + "    health_window: {duration: 10s, interval: 1s}\n", "require unit"},
		{"relative hook argv", binaryEntry + "    hooks: {gate: [relative]}\n", "hooks.gate must start with an absolute path"},
		{"unit without restart", binaryEntry + unit, "unit requires restart"},
		{"health without window", binaryEntry + unit + restart + health, "health requires health_window"},
		{"restart without unit", binaryEntry + restart, "require unit"},
		{"short window", binaryEntry + unit + restart + health + "    health_window: {duration: 9s, interval: 1s}\n", "health_window.duration must be between"},
		{"long window", binaryEntry + unit + restart + health + "    health_window: {duration: 31m, interval: 1s}\n", "health_window.duration must be between"},
		{"short interval", binaryEntry + unit + restart + health + "    health_window: {duration: 10s, interval: 900ms}\n", "health_window.interval must be at least"},
		{"unknown hook key", binaryEntry + "    hooks: {token: null}\n", "unknown binary hooks key"},
	}
	for _, key := range []string{"stop", "start"} {
		tests = append(tests, struct{ name, cfg, message string }{key, binaryEntry + "    " + key + ": null\n", "not supported yet"})
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if code, out := binaryCLI(t, tc.cfg).run("follow", "tool"); code != 78 || !strings.Contains(out, tc.message) {
				t.Fatalf("code=%d output=%q, want 78 and %q", code, out, tc.message)
			}
		})
	}
}

func TestCLIBinaryWindowCannotConsumeTimeout(t *testing.T) {
	c := binaryCLI(t, binaryEntry+`
    unit: {name: tool.service, scope: user}
    restart: [/usr/bin/true]
    hooks: {health: [/usr/bin/true, '{pid}']}
    health_window: {duration: 10s, interval: 1s}
    timeout: 10s
`)
	if code, out := c.run("status", "--json"); code != 78 || !strings.Contains(out, "health_window.duration must be shorter than timeout") {
		t.Fatalf("status = %d, %q, want an impossible-window config error", code, out)
	}
}

func TestCLIBinaryCommands(t *testing.T) {
	c := binaryCLI(t, binaryEntry)
	for _, tc := range []struct {
		args []string
		code int
		out  string
	}{
		{[]string{"hold", "tool", "--reason", "maintenance"}, 0, ""},
		{[]string{"follow", "tool"}, 0, "follow tool: held (manual: maintenance)\n"},
		{[]string{"status", "tool"}, 0, "held (manual: maintenance)"},
		{[]string{"unhold", "tool"}, 0, ""},
		{[]string{"recover", "tool"}, 0, "recover tool: idle\n"},
		{[]string{"rollback", "tool"}, 1, "no kept binary to roll back to"},
		{[]string{"deploy", "tool", "--release", "latest"}, 2, "must be vX.Y.Z"},
	} {
		if code, output := c.run(tc.args...); code != tc.code || !strings.Contains(output, tc.out) {
			t.Fatalf("%v = %d, %q; want %d and %q", tc.args, code, output, tc.code, tc.out)
		}
	}
	code, output := c.run("status", "--json")
	var statuses []map[string]any
	if code != 0 || json.Unmarshal([]byte(output), &statuses) != nil || len(statuses) != 1 ||
		statuses[0]["name"] != "tool" || statuses[0]["kind"] != "binary" {
		t.Fatalf("status --json = %d, %q", code, output)
	}
	for _, key := range []string{"installed_tag", "sha256", "previous", "hold", "manual_hold", "gate", "last_op"} {
		if _, ok := statuses[0][key]; !ok {
			t.Fatalf("status --json missing %q: %q", key, output)
		}
	}
}

func TestCLIBinaryRecoverSuppressesHookOutput(t *testing.T) {
	c := binaryCLI(t, binaryEntry+`
    unit: {name: tool.service, scope: user}
    restart: [/usr/bin/true]
    hooks:
      ready: [/unused/ready, "{unit}", "{op_id}", "{phase}"]
`)
	dir := filepath.Dir(c.config)
	t.Setenv("PATH", dir+":/usr/bin:/bin")
	for name, script := range map[string]string{
		"systemctl": `#!/bin/sh
[ "$*" = "--user show tool.service -p ActiveState -p MainPID" ] || exit 11
printf 'MainPID=45\nActiveState=active\n'
`,
		"ready": `#!/bin/sh
[ "$*" = "tool.service 0123456789abcdef rollback" ] || exit 12
echo private-hook-stdout
echo private-hook-stderr >&2
`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	store := state.Store{Dir: filepath.Join(dir, "state")}
	path := filepath.Join(dir, "tool")
	if err := os.WriteFile(path, []byte("#!/bin/sh\necho v1.0.0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveBinary("tool", &state.BinaryState{
		InstalledTag: "v1.0.0",
		Pending: &state.BinaryIntent{
			OpID: "0123456789abcdef", Op: "follow", Tag: "v1.1.0", Phase: state.BinaryRollingBack,
			InstallPath: path, RollbackStep: "health",
			Failure: &state.BinaryFailure{Reason: "health_failed", Step: "9", Name: "ready", Detail: "ready rc 7"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	code, output := c.run("recover", "tool")
	if code != 1 || !strings.Contains(output, "hook ready: rc 0") || !strings.Contains(output, "health_failed") ||
		strings.Contains(output, "private-hook-") {
		t.Fatalf("recover = %d, %q", code, output)
	}
	if code, output := c.run("recover", "tool"); code != 0 || output != "recover tool: v1.0.0 idle\n" {
		t.Fatalf("second recover = %d, %q", code, output)
	}
}

func binaryCLIWithPendingRestart(t *testing.T, restart string) (cli, state.Store) {
	t.Helper()
	c := binaryCLI(t, binaryEntry+`
    unit: {name: tool.service, scope: user}
    restart: [/unused/restart, /unused, "{op_id}"]
`)
	dir := filepath.Dir(c.config)
	t.Setenv("PATH", dir+":/usr/bin:/bin")
	for name, script := range map[string]string{
		"systemctl": `#!/bin/sh
printf 'ActiveState=active\nMainPID=45\n'
`,
		"restart": restart,
		"tool":    "#!/bin/sh\necho v1.0.0\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	store := state.Store{Dir: filepath.Join(dir, "state")}
	if err := store.SaveBinary("tool", &state.BinaryState{
		InstalledTag: "v1.0.0",
		Pending: &state.BinaryIntent{
			OpID: "0123456789abcdef", Op: "follow", Tag: "v1.1.0", Phase: state.BinaryRollingBack,
			InstallPath: filepath.Join(dir, "tool"), RollbackStep: "restart",
			Failure: &state.BinaryFailure{Reason: "health_failed", Step: "9", Name: "ready", Detail: "ready rc 7"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	return c, store
}

func probeBinaryLock(store state.Store) error {
	lock, err := os.Open(filepath.Join(store.Dir, "tool", "lock"))
	if err != nil {
		return err
	}
	defer lock.Close()
	return syscall.Flock(int(lock.Fd()), syscall.LOCK_SH|syscall.LOCK_NB)
}

func TestCLIBinaryOrphanRestartRetainsLock(t *testing.T) {
	c, store := binaryCLIWithPendingRestart(t, `#!/bin/sh
set -eu
[ "$2" = 0123456789abcdef ]
if mkdir "$1/first-restart" 2>/dev/null; then
    inherited=no
    if ( : <&3 && : <&4 ) 2>/dev/null; then inherited=yes; fi
    printf '%s %s\n' "$$" "$inherited" > "$1/orphan-ready.tmp"
    mv "$1/orphan-ready.tmp" "$1/orphan-ready"
    i=0
    while [ ! -e "$1/orphan-release" ] && [ "$i" -lt 300 ]; do
        /bin/sleep 0.05
        i=$((i+1))
    done
    : > "$1/orphan-done"
fi
`)
	dir := filepath.Dir(c.config)
	marker := filepath.Join(dir, "orphan-ready")
	release := filepath.Join(dir, "orphan-release")
	parent := exec.Command(binary, "--config", c.config, "recover", "tool")
	t.Cleanup(func() { _ = os.WriteFile(release, nil, 0o600) })
	if err := parent.Start(); err != nil {
		t.Fatal(err)
	}
	waited := false
	t.Cleanup(func() {
		if !waited {
			_ = parent.Process.Kill()
			_ = parent.Wait()
		}
	})
	var hookPID int
	var inherited string
	released := false
	deadline := time.Now().Add(5 * time.Second)
	for {
		data, err := os.ReadFile(marker)
		if err == nil {
			if _, err := fmt.Sscanf(string(data), "%d %s", &hookPID, &inherited); err != nil || hookPID <= 0 {
				t.Fatalf("malformed restart marker: %q (%v)", data, err)
			}
			t.Cleanup(func() {
				if !released {
					_ = syscall.Kill(hookPID, syscall.SIGKILL)
				}
			})
			break
		}
		if !os.IsNotExist(err) || time.Now().After(deadline) {
			t.Fatalf("wait for restart child: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := parent.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	err := parent.Wait()
	waited = true
	if exit, ok := err.(*exec.ExitError); !ok || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
		t.Fatalf("parent was not SIGKILLed: %v", err)
	}

	if inherited != "yes" {
		t.Errorf("restart child did not inherit both lock descriptors: %q", inherited)
	}
	if err := probeBinaryLock(store); !errors.Is(err, syscall.EWOULDBLOCK) {
		t.Errorf("independent flock while orphan is alive = %v, want EWOULDBLOCK", err)
	}
	if code, out := c.run("status", "--json"); code != 0 || !strings.Contains(out, `"locked": true`) {
		t.Errorf("status while orphan is alive = %d, %q", code, out)
	}
	for _, op := range []string{"follow", "recover"} {
		if code, out := c.run(op, "tool"); code != 75 {
			t.Errorf("%s while orphan is alive = %d, %q, want exit 75", op, code, out)
		}
	}
	assertOtherBinaryDeploymentLocked(t, store, dir)
	if err := os.WriteFile(release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(5 * time.Second)
	for {
		_, err := os.Stat(filepath.Join(dir, "orphan-done"))
		if err == nil {
			err = probeBinaryLock(store)
			if err == nil {
				released = true
				break
			}
			if !errors.Is(err, syscall.EWOULDBLOCK) {
				t.Fatalf("probe lock after release: %v", err)
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		if time.Now().After(deadline) {
			t.Fatalf("orphan did not exit and release the lock: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if code, out := c.run("recover", "tool"); code != 1 || !strings.Contains(out, "health_failed") {
		t.Errorf("recover after orphan exits = %d, %q, want rollback completion", code, out)
	}
}

func assertOtherBinaryDeploymentLocked(t *testing.T, store state.Store, dir string) {
	t.Helper()
	path := filepath.Join(dir, "other")
	old := "#!/bin/sh\necho v1.0.0\n"
	next := "#!/bin/sh\necho v1.1.0\n"
	if err := os.WriteFile(path, []byte(old), 0o700); err != nil {
		t.Fatal(err)
	}
	entry := strings.NewReplacer("name: tool", "name: other", "/unused/tool", path).Replace(binaryEntry)
	cfg, err := config.Parse([]byte(fmt.Sprintf("state_dir: %q\n%s", store.Dir, entry)))
	if err != nil {
		t.Fatal(err)
	}
	github := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/example/tool/releases/download/v1.1.0/SHA256SUMS":
			fmt.Fprintf(w, "%x  tool_v1.1.0\n", sha256.Sum256([]byte(next)))
		case "/example/tool/releases/download/v1.1.0/tool_v1.1.0":
			fmt.Fprint(w, next)
		case "/repos/example/tool/commits/v1.1.0/status":
			fmt.Fprint(w, `{"sha":"2345678901234567890123456789012345678901","statuses":[{"context":"deploy-ok","state":"success"}]}`)
		default:
			t.Errorf("unexpected fake GitHub request: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(github.Close)
	gate := &deploy.Gate{Cfg: cfg, Store: store, GitHubWebBaseURL: github.URL, GitHubBaseURL: github.URL, HostLockWait: time.Millisecond}
	if _, err := gate.DeployBinary(t.Context(), "other", "v1.1.0"); deploy.ExitCode(err) != 75 {
		t.Errorf("deploy of other binary while orphan is alive = %v, want exit 75", err)
	}
	if installed, err := os.ReadFile(path); err != nil || string(installed) != old {
		t.Errorf("other binary changed despite held host lock: %q (%v)", installed, err)
	}
}

func TestCLIBinarySelfRollbackRunsRecordDirectly(t *testing.T) {
	c := binaryCLI(t, `
record:
  command: [/unused/record, /unused/sent]
  target: sandbox
`+binaryEntry)
	dir := filepath.Dir(c.config)
	path := filepath.Join(dir, "tool")
	exe, err := os.ReadFile(binary)
	if err != nil {
		t.Fatal(err)
	}
	old := []byte("#!/bin/sh\n[ \"$1\" = --version ] || exit 44\necho v1.0.0\n")
	sum := fmt.Sprintf("%x", sha256.Sum256(old))
	previous := path + ".prev-v1.0.0-" + sum[:8]
	for name, data := range map[string][]byte{
		path: exe, previous: old, filepath.Join(dir, "record"): []byte("#!/bin/sh\ncat > \"$1\"\n"),
	} {
		if err := os.WriteFile(name, data, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	info, err := os.Stat(previous)
	if err != nil {
		t.Fatal(err)
	}
	inode := info.Sys().(*syscall.Stat_t)
	store := state.Store{Dir: filepath.Join(dir, "state")}
	if err := store.SaveBinary("tool", &state.BinaryState{
		InstalledTag: "v1.1.0", InstalledSHA256: fmt.Sprintf("%x", sha256.Sum256(exe)),
		Kept: []state.BinaryRelease{{Tag: "v1.0.0", SHA256: sum, Path: previous,
			Inode: &state.BinaryInode{Dev: uint64(inode.Dev), Ino: uint64(inode.Ino)}}},
	}); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), path, "--config", c.config, "rollback", "tool")
	if out, err := cmd.CombinedOutput(); err != nil || !strings.Contains(string(out), "deployed") {
		t.Fatalf("self rollback = %v, %q", err, out)
	}
	if installed, err := os.ReadFile(path); err != nil || string(installed) != string(old) {
		t.Fatalf("restored executable = %q, %v", installed, err)
	}
	payload, err := os.ReadFile(filepath.Join(dir, "sent"))
	var record map[string]any
	if err != nil || json.Unmarshal(payload, &record) != nil || len(record) != 15 ||
		record["result"] != "success" || record["release"] != "v1.0.0" {
		t.Fatalf("self rollback did not deliver its record: %q (%v)", payload, err)
	}
}

func TestCLIContainerManualHoldOutput(t *testing.T) {
	c := binaryCLI(t, followCLIConfig)
	cfg, err := config.Load(c.config)
	if err != nil {
		t.Fatal(err)
	}
	if err := (state.Store{Dir: cfg.StateDir}).Save(&state.State{Service: "web"}); err != nil {
		t.Fatal(err)
	}
	if code, output := c.run("hold", "web", "--reason", "maintenance"); code != 0 {
		t.Fatalf("hold = %d, %q", code, output)
	}
	if code, output := c.run("follow", "web", "--tag", "main"); code != 0 || output != "follow web: held (manual: maintenance)\n" {
		t.Fatalf("follow = %d, %q", code, output)
	}
	if code, output := c.run("unhold", "web"); code != 0 {
		t.Fatalf("unhold = %d, %q", code, output)
	}
}

func TestCLIBinaryRejectsOverlappingFiles(t *testing.T) {
	second := binaryEntry[strings.Index(binaryEntry, "  - name:"):]
	second = strings.Replace(second, "name: tool", "name: other", 1)
	for _, suffix := range []string{"tool", "tool.prev-v1.0.0-01234567", config.BinaryWorkPrefix("tool") + "01234567.backup", config.BinaryWorkPrefix("tool") + "01234567.stage"} {
		t.Run(suffix, func(t *testing.T) {
			entry := binaryEntry + strings.Replace(second, "/unused/tool", "/unused/"+suffix, 1)
			code, out := binaryCLI(t, entry).run("status", "--json")
			if code != 78 || !strings.Contains(out, "overlapping binary paths") {
				t.Fatalf("overlapping config = %d, %q, want exit 78", code, out)
			}
		})
	}
}

func TestCLIBinaryRejectsParentTraversalInLayout(t *testing.T) {
	dir := t.TempDir()
	release := filepath.Join(dir, "releases", "bin")
	if err := os.MkdirAll(release, 0o700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(dir, "alias")
	if err := os.Symlink(release, alias); err != nil {
		t.Fatal(err)
	}
	// Keep the .. component in the raw input to exercise kernel path semantics.
	path := alias + "/../tool"
	cfg := strings.Replace(binaryEntry, "/unused/tool", fmt.Sprintf("%q", path), 1)
	code, out := binaryCLI(t, cfg).run("status", "--json")
	if code != 78 || !strings.Contains(out, "layout.file must not contain ..") {
		t.Fatalf("ambiguous config = %d, %q, want exit 78", code, out)
	}
}

func TestCLIBinaryRequiresProvisionedStateDirectory(t *testing.T) {
	c := binaryCLI(t, binaryEntry)
	missing := filepath.Join(filepath.Dir(c.config), "state")
	if err := os.Remove(missing); err != nil {
		t.Fatal(err)
	}
	code, out := c.run("status", "--json")
	if code != 78 || !strings.Contains(out, "state_dir must be provisioned") {
		t.Fatalf("missing state_dir = %d, %q, want exit 78", code, out)
	}
	if _, err := os.Lstat(missing); !os.IsNotExist(err) {
		t.Fatalf("CLI created missing state_dir: %v", err)
	}
}

func TestCLIBinaryRequiresCanonicalInstallPath(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(dir, "alias")
	if err := os.Symlink(dir, alias); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ path, reason string }{
		{"tool", "absolute file path"},
		{dir + "/./tool", "must be clean"},
		{alias + "/tool", "parent contains a symlink"},
		{filepath.Join(dir, strings.Repeat("x", 226)), "basename exceeds 200 bytes"},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			entry := strings.Replace(binaryEntry, "/unused/tool", fmt.Sprintf("%q", tc.path), 1)
			if code, out := binaryCLI(t, entry).run("status", "--json"); code != 78 || !strings.Contains(out, tc.reason) {
				t.Fatalf("layout %q = %d, %q, want exit 78 and %q", tc.path, code, out, tc.reason)
			}
		})
	}
}
