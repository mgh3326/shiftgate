package main

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/mgh3326/shiftgate/internal/config"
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
	tests := []struct{ name, cfg, message string }{
		{"missing placeholder", strings.Replace(binaryEntry, `"{candidate}"`, "/usr/bin/true", 1), "version must contain {candidate}"},
		{"relative argv", strings.Replace(binaryEntry, `"{candidate}", "--version"`, `"sh", "{candidate}"`, 1), "version must start with an absolute path"},
		{"duplicate name", strings.Replace(followCLIConfig, "name: web", "name: tool", 1) + binaryEntry, "duplicate name"},
		{"symlink", strings.Replace(binaryEntry, "file: /unused/tool", "symlink: null", 1), "not supported yet"},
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

func TestCLIBinaryVersionLiteralBraces(t *testing.T) {
	entry := strings.Replace(binaryEntry, `"{candidate}", "--version"`,
		`'/bin/sh', '-c', 'exec "$1" "${VERSION_FLAG}"', 'version', '{candidate}'`, 1)
	if code, out := binaryCLI(t, entry).run("status", "--json"); code != 0 {
		t.Fatalf("literal brace argument refused: exit %d, %s", code, out)
	}
	for _, token := range []string{"{pid}", "{unit}"} {
		reserved := strings.Replace(entry, "${VERSION_FLAG}", token, 1)
		if code, out := binaryCLI(t, reserved).run("status", "--json"); code != 78 || !strings.Contains(out, "placeholder "+token) {
			t.Fatalf("version with %s: exit %d, %s", token, code, out)
		}
	}
}

func TestCLIBinaryVersionShellExpansion(t *testing.T) {
	entry := strings.Replace(binaryEntry, `"{candidate}", "--version"`,
		`'/bin/sh', '-c', 'exec "$1" "$2"', 'version', '{candidate}', '${VERSION_FLAG}'`, 1)
	for _, token := range []string{"pid", "unit"} {
		accepted := strings.Replace(entry, "${VERSION_FLAG}", "${"+token+"}", 1)
		if code, out := binaryCLI(t, accepted).run("status", "--json"); code != 0 {
			t.Fatalf("version with ${%s} refused: exit %d, %s", token, code, out)
		}
		refused := strings.Replace(entry, "${VERSION_FLAG}", "x${"+token+"}{"+token+"}", 1)
		if code, out := binaryCLI(t, refused).run("status", "--json"); code != 78 || !strings.Contains(out, "placeholder {"+token+"}") {
			t.Fatalf("version with a bare {%s}: exit %d, %s", token, code, out)
		}
	}
}

func TestCLIBinaryUnitConfigRefusals(t *testing.T) {
	const unit = "    unit: {name: tool.service, scope: user}\n"
	const restart = "    restart: [/usr/bin/true]\n"
	for _, tc := range []struct{ name, extra, message string }{
		{"before_start", "    hooks: {before_start: null}\n", "hooks.before_start is not supported yet"},
		{"pid outside health", "    hooks: {gate: [/usr/bin/true, '{pid}']}\n", "placeholder {pid}"},
		{"unit outside ready", unit + restart + "    hooks: {after_ready: [/usr/bin/true, '{unit}']}\n", "placeholder {unit}"},
		{"missing restart", unit, "unit requires restart"},
		{"missing window", unit + restart + "    hooks: {health: [/usr/bin/true, '{pid}']}\n", "health requires health_window"},
		{"relative restart", unit + "    restart: [systemctl]\n", "restart must start with an absolute path"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if code, out := binaryCLI(t, binaryEntry+tc.extra).run("follow", "tool"); code != 78 || !strings.Contains(out, tc.message) {
				t.Fatalf("code=%d output=%q, want 78 and %q", code, out, tc.message)
			}
		})
	}
}

func TestCLIBinaryStopStartConfig(t *testing.T) {
	const unit = "    unit: {name: tool.service, scope: user}\n"
	const stop = "    stop: [/usr/bin/true]\n"
	const start = "    start: [/usr/bin/true]\n"
	const restart = "    restart: [/usr/bin/true]\n"
	for _, tc := range []struct{ name, extra, message string }{
		{"stop without start", unit + stop, "stop and start come together"},
		{"start without stop", unit + start, "stop and start come together"},
		{"stop together with restart", unit + stop + start + restart, "stop and start exclude restart"},
		{"before_start without stop", unit + restart + "    hooks: {before_start: [[/usr/bin/true]]}\n", "hooks.before_start requires stop and start"},
		{"stop without unit", stop + start, "require unit"},
		{"relative stop", unit + "    stop: [systemctl]\n" + start, "stop must start with an absolute path"},
		{"relative before_start", unit + stop + start + "    hooks: {before_start: [[hook.sh]]}\n", "hooks.before_start[0] must start with an absolute path"},
		{"pid in before_start", unit + stop + start + "    hooks: {before_start: [[/usr/bin/true, '{pid}']]}\n", "placeholder {pid}"},
		{"unit in start", unit + stop + "    start: [/usr/bin/true, '{unit}']\n", "placeholder {unit}"},
		{"gate_phase outside gate", unit + stop + start + "    hooks: {before_start: [[/usr/bin/true, '{gate_phase}']]}\n", "placeholder {gate_phase}"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if code, out := binaryCLI(t, binaryEntry+tc.extra).run("follow", "tool"); code != 78 || !strings.Contains(out, tc.message) {
				t.Fatalf("code=%d output=%q, want 78 and %q", code, out, tc.message)
			}
		})
	}
	t.Run("accepted", func(t *testing.T) {
		hooks := "    hooks: {before_start: [[/usr/bin/true, '{tag}', '{op_id}', '{phase}']], gate: [/usr/bin/true, --phase, '{gate_phase}']}\n"
		if code, out := binaryCLI(t, binaryEntry+unit+stop+start+hooks).run("status", "--json"); code != 0 {
			t.Fatalf("stop, start and before_start refused: exit %d, %s", code, out)
		}
	})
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

func TestCLIBinaryUnitWithoutPreviousBuild(t *testing.T) {
	c := binaryCLI(t, binaryEntry+"    unit: {name: tool.service, scope: user}\n    restart: [/usr/bin/true]\n")
	if code, out := c.run("deploy", "tool", "--release", "v1.0.0"); code != 1 || !strings.Contains(out, "requires an installed previous build") {
		t.Fatalf("deploy = %d %q, want exit 1 for a missing previous build", code, out)
	}
	if err := os.RemoveAll(filepath.Join(filepath.Dir(c.config), "state")); err != nil {
		t.Fatal(err)
	}
	if code, out := c.run("recover", "tool"); code != 3 || !strings.Contains(out, "state_dir must be provisioned") {
		t.Fatalf("recover = %d %q, want exit 3 for a missing state_dir", code, out)
	}
}

func TestCLIBinaryUnitRollbackFailureRestoresInstalledBuild(t *testing.T) {
	c := binaryCLI(t, binaryEntry+`
    unit: {name: tool.service, scope: user}
    restart: [/usr/bin/true]
    hooks:
      ready: [/bin/sh, -c, 'test "$1" = rollback', ready, '{phase}']
`)
	dir := filepath.Dir(c.config)
	path := filepath.Join(dir, "tool")
	installed := []byte("#!/bin/sh\necho v1.1.0\n")
	kept := []byte("#!/bin/sh\necho v1.0.0\n")
	sum := fmt.Sprintf("%x", sha256.Sum256(kept))
	backup := path + ".prev-v1.0.0-" + sum[:8]
	for name, data := range map[string][]byte{
		path: installed, backup: kept,
		filepath.Join(dir, "systemctl"): []byte("#!/bin/sh\nprintf 'ActiveState=active\nMainPID=42\n'\n"),
	} {
		if err := os.WriteFile(name, data, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	info, err := os.Stat(backup)
	if err != nil {
		t.Fatal(err)
	}
	stat := info.Sys().(*syscall.Stat_t)
	st := state.Store{Dir: filepath.Join(dir, "state")}
	err = st.SaveBinary("tool", &state.BinaryState{
		InstalledTag: "v1.1.0", InstalledSHA256: fmt.Sprintf("%x", sha256.Sum256(installed)),
		Kept: []state.BinaryRelease{{
			Tag: "v1.0.0", SHA256: sum, Path: backup,
			Inode: &state.BinaryInode{Dev: uint64(stat.Dev), Ino: uint64(stat.Ino)},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if code, output := c.run("rollback", "tool"); code != 1 || !strings.Contains(output, "previous binary restored") {
		t.Fatalf("rollback = %d, %q", code, output)
	}
	got, err := os.ReadFile(path)
	if err != nil || string(got) != string(installed) {
		t.Fatalf("restored bytes = %q, %v", got, err)
	}
	cur, err := st.LoadBinary("tool")
	if err != nil || cur.Pending != nil || cur.InstalledTag != "v1.1.0" ||
		cur.Hold == nil || cur.Hold.Tag != "v1.0.0" || cur.Hold.Reason != "health_failed" {
		t.Fatalf("restored state = %+v, %v", cur, err)
	}
	if code, output := c.run("recover", "tool"); code != 0 || !strings.Contains(output, "idle") {
		t.Fatalf("recover = %d, %q", code, output)
	}
}

func TestCLIBinaryStatusShowsRollbackFailureAndCursor(t *testing.T) {
	c := binaryCLI(t, binaryEntry)
	st := state.Store{Dir: filepath.Join(filepath.Dir(c.config), "state")}
	err := st.SaveBinary("tool", &state.BinaryState{Pending: &state.BinaryIntent{
		Op: "follow", Phase: state.BinaryRollingBack, RollbackStep: "main_pid", RollbackFailedStep: "health",
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Run("text", func(t *testing.T) {
		if code, output := c.run("status", "tool"); code != 0 ||
			!strings.Contains(output, "rolling_back/main_pid (failed: health)") {
			t.Fatalf("status = %d, %q", code, output)
		}
	})
	t.Run("json", func(t *testing.T) {
		code, output := c.run("status", "--json")
		var statuses []struct {
			Pending struct {
				Step   string `json:"rollback_step"`
				Failed string `json:"rollback_failed_step"`
			} `json:"pending"`
		}
		if code != 0 || json.Unmarshal([]byte(output), &statuses) != nil || len(statuses) != 1 ||
			statuses[0].Pending.Step != "main_pid" || statuses[0].Pending.Failed != "health" {
			t.Fatalf("status --json = %d, %q", code, output)
		}
	})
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

func TestCLIBinarySymlinkLayout(t *testing.T) {
	const valid = `symlink: {dir: /unused, name: "panewire-{sha8}", link: panewire-current}`
	for _, tc := range []struct {
		name, layout string
		code         int
	}{
		{"valid", valid, 0},
		{"tag template", strings.Replace(valid, "{sha8}", "{tag}", 1), 0},
		{"both", "file: /unused/tool, " + valid, 78},
		{"no placeholder", strings.Replace(valid, "-{sha8}", "", 1), 78},
		{"name with slash", strings.Replace(valid, "panewire-", "bin/panewire-", 1), 78},
		{"relative dir", strings.Replace(valid, "/unused", "bin", 1), 78},
		{"unclean dir", strings.Replace(valid, "/unused", "/unused/../unused", 1), 78},
		{"link with slash", strings.Replace(valid, "panewire-current", "bin/current", 1), 78},
		{"neither", "", 78},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entry := strings.Replace(binaryEntry, "file: /unused/tool", tc.layout, 1)
			if code, out := binaryCLI(t, entry).run("status", "--json"); code != tc.code {
				t.Fatalf("exit %d, want %d: %s", code, tc.code, out)
			}
		})
	}
}

func TestCLIBinarySymlinkRejectsSymlinkDirectory(t *testing.T) {
	c := binaryCLI(t, strings.Replace(binaryEntry, "file: /unused/tool",
		`symlink: {dir: /unused/alias, name: "panewire-{sha8}", link: panewire-current}`, 1))
	dir := filepath.Dir(c.config)
	if err := os.Symlink(dir, filepath.Join(dir, "alias")); err != nil {
		t.Fatal(err)
	}
	if code, out := c.run("status", "--json"); code != 78 || !strings.Contains(out, "dir contains a symlink") {
		t.Fatalf("exit %d, want 78 for a symlink directory: %s", code, out)
	}
}

func TestCLIBinarySymlinkREADMEExample(t *testing.T) {
	readme, err := os.ReadFile("../../README.md")
	if err != nil {
		t.Fatal(err)
	}
	_, example, ok := strings.Cut(string(readme), "\n  - name: panewire-hub\n")
	if !ok {
		t.Fatal("missing panewire-hub YAML example")
	}
	example, _, ok = strings.Cut(example, "```")
	if !ok {
		t.Fatal("unterminated panewire-hub example")
	}
	entry := "\nbinaries:\n  - name: panewire-hub\n" + strings.ReplaceAll(example, "/home/opc/panewire-hub/bin", "/unused")
	if code, out := binaryCLI(t, entry).run("status", "--json"); code != 0 || !strings.Contains(out, "panewire-hub") {
		t.Fatalf("README example: exit %d, %s", code, out)
	}
}

func TestCLIBinarySymlinkRequiresDedicatedDirectory(t *testing.T) {
	const symlink = `symlink: {dir: /unused, name: "panewire-{sha8}", link: panewire-current}`
	otherLink := strings.Replace(symlink, "panewire-current", "panewire-other", 1)
	const file = "file: /unused/tool"
	const otherFile = "file: /unused/other"
	for _, tc := range []struct {
		name, first, second string
		code                int
	}{
		{"symlink_with_file", symlink, otherFile, 78},
		{"file_with_symlink", file, otherLink, 78},
		{"two_symlinks", symlink, otherLink, 78},
		{"two_files", file, otherFile, 0},
		{"separate_dirs", symlink, strings.Replace(otherLink, "/unused", "/unused/separate", 1), 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, binaryFields, _ := strings.Cut(binaryEntry, "  - name: tool\n")
			entry := strings.Replace(binaryEntry, file, tc.first, 1) +
				"  - name: other\n" + strings.Replace(binaryFields, file, tc.second, 1)
			c := binaryCLI(t, entry)
			if err := os.Mkdir(filepath.Join(filepath.Dir(c.config), "separate"), 0o700); err != nil {
				t.Fatal(err)
			}
			code, out := c.run("status", "--json")
			if code != tc.code || (tc.code == 78 && !strings.Contains(out, "a symlink-layout dir belongs to one binary")) {
				t.Fatalf("exit %d, want %d: %s", code, tc.code, out)
			}
		})
	}
}

func TestCLIBinarySymlinkRefusesDotBasenames(t *testing.T) {
	for _, link := range []string{".", ".."} {
		t.Run(link, func(t *testing.T) {
			layout := fmt.Sprintf(`symlink: {dir: /unused, name: "panewire-{sha8}", link: %q}`, link)
			entry := strings.Replace(binaryEntry, "file: /unused/tool", layout, 1)
			if code, out := binaryCLI(t, entry).run("status", "--json"); code != 78 || !strings.Contains(out, "layout.symlink.link must be a basename") {
				t.Fatalf("exit %d, want 78 for link %q: %s", code, link, out)
			}
		})
	}
}

func TestCLIBinarySymlinkRejectsAliasedInstallDirectory(t *testing.T) {
	const file = "file: /unused/tool"
	const symlink = `symlink: {dir: /unused/Owned, name: "panewire-{sha8}", link: panewire-current}`
	for _, tc := range []struct{ name, layout string }{
		{"file", "file: /unused/owned/other"},
		{"symlink", `symlink: {dir: /unused/owned, name: "other-{sha8}", link: other-current}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, binaryFields, _ := strings.Cut(binaryEntry, "  - name: tool\n")
			entry := strings.Replace(binaryEntry, file, symlink, 1) +
				"  - name: other\n" + strings.Replace(binaryFields, file, tc.layout, 1)
			c := binaryCLI(t, entry)
			dir := filepath.Dir(c.config)
			owned := filepath.Join(dir, "Owned")
			if err := os.Mkdir(owned, 0o700); err != nil {
				t.Fatal(err)
			}
			info, err := os.Stat(owned)
			if err != nil {
				t.Fatal(err)
			}
			alias, err := os.Stat(filepath.Join(dir, "owned"))
			if os.IsNotExist(err) {
				t.Skip("test requires case-insensitive directory aliases")
			}
			if err != nil || !os.SameFile(info, alias) {
				t.Fatalf("expected two spellings of the same directory: %v", err)
			}
			code, out := c.run("status", "--json")
			if code != 78 || !strings.Contains(out, "a symlink-layout dir belongs to one binary") {
				t.Fatalf("exit %d, want 78: %s", code, out)
			}
		})
	}
}
