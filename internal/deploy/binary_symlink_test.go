package deploy

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/mgh3326/shiftgate/internal/config"
	"github.com/mgh3326/shiftgate/internal/state"
)

const oldLinkTarget = "panewire-aaaa1111"

var newLinkTarget = "panewire-" + testCommit[:8]

func newSymlinkFixture(t *testing.T) *releaseFixture {
	f := newReleaseFixture(t)
	dir := filepath.Dir(f.path)
	f.path = filepath.Join(dir, "panewire-current")
	f.gate.Cfg.Binary("tool").Layout = config.BinaryLayout{
		Symlink: &config.BinarySymlink{Dir: dir, Name: "panewire-{sha8}", Link: filepath.Base(f.path)},
	}
	f.write(filepath.Join(dir, oldLinkTarget), f.assets["v1.0.0"], 0o700)
	if err := os.Symlink(oldLinkTarget, f.path); err != nil {
		t.Fatal(err)
	}
	return f
}

func assertLinkTarget(t *testing.T, path, want string) {
	t.Helper()
	target, err := os.Readlink(path)
	if err != nil || target != want {
		t.Fatalf("readlink(%s) = %q, %v, want %q", path, target, err, want)
	}
}

func TestBinarySymlinkAdoptsTargetVersion(t *testing.T) {
	f := newSymlinkFixture(t)
	f.latest = "v1.0.0"
	// Reject execution through the stable link to prove adoption invokes
	// version with the target obtained from readlink.
	version := filepath.Join(filepath.Dir(f.path), "version")
	f.write(version, fmt.Sprintf("#!/bin/sh\n[ \"${1##*/}\" = %q ] || exit 1\nexec \"$1\"\n", oldLinkTarget), 0o700)
	f.gate.Cfg.Binary("tool").Version = []string{version, "{candidate}"}
	f.follow(0, FollowUpToDate, "")
	s := f.state()
	if s.InstalledTag != f.latest || s.InstalledSHA256 != testSum(f.assets[f.latest]) || s.InstalledTarget != oldLinkTarget {
		t.Fatalf("adopted state = %+v", s)
	}
}

func TestBinarySymlinkDeployAndManualRollback(t *testing.T) {
	f := newSymlinkFixture(t)
	dir := filepath.Dir(f.path)
	f.follow(0, FollowDeployed, "")
	assertLinkTarget(t, f.path, newLinkTarget)
	for tag, target := range map[string]string{"v1.0.0": oldLinkTarget, f.latest: newLinkTarget} {
		if got := f.read(filepath.Join(dir, target)); got != f.assets[tag] {
			t.Fatalf("wrong bytes in %s", target)
		}
	}
	if paths, err := filepath.Glob(f.path + ".prev-*"); err != nil || len(paths) != 0 {
		t.Fatalf("unexpected copied backups %q: %v", paths, err)
	}
	if s := f.state(); s.InstalledTarget != newLinkTarget || s.Previous() == nil || filepath.Base(s.Previous().Path) != oldLinkTarget {
		t.Fatalf("deployed state = %+v", s)
	}
	if _, err := f.gate.RollbackBinary(t.Context(), "tool"); err != nil {
		t.Fatal(err)
	}
	assertLinkTarget(t, f.path, oldLinkTarget)
	if s := f.state(); s.InstalledTarget != oldLinkTarget || s.InstalledTag != "v1.0.0" || s.Hold == nil || s.Hold.Reason != "rolled_back" {
		t.Fatalf("rollback state = %+v", s)
	}
}

func TestBinarySymlinkRecoversBeforeSwitch(t *testing.T) {
	for _, reuse := range []bool{false, true} {
		t.Run(fmt.Sprintf("reuse=%t", reuse), func(t *testing.T) {
			f := newSymlinkFixture(t)
			staged := filepath.Join(filepath.Dir(f.path), newLinkTarget)
			var existing os.FileInfo
			if reuse {
				f.write(staged, f.assets[f.latest], 0o700)
				var err error
				if existing, err = os.Stat(staged); err != nil {
					t.Fatal(err)
				}
			}
			crashBinaryAt(t, f, checkpointStarting)
			p := f.state().Pending
			if p == nil || p.Phase != state.BinaryStarting || p.Target != newLinkTarget || !p.StagedComplete || p.CreatedTarget == reuse {
				t.Fatalf("staging journal = %+v", p)
			}
			if f.read(staged) != f.assets[f.latest] {
				t.Fatal("candidate was not staged before the switch")
			}
			assertLinkTarget(t, f.path, oldLinkTarget)
			if _, err := f.gate.RecoverBinary(t.Context(), "tool"); ExitCode(err) != CodeFailed {
				t.Fatalf("recover: %v", err)
			}
			assertLinkTarget(t, f.path, oldLinkTarget)
			actual, err := os.Stat(staged)
			if reuse {
				if err != nil || !os.SameFile(actual, existing) || f.read(staged) != f.assets[f.latest] {
					t.Fatalf("reused target changed: %v", err)
				}
			} else if !os.IsNotExist(err) {
				t.Fatalf("created target was not removed: %v", err)
			}
			if s := f.state(); s.Pending != nil || s.Hold == nil || s.Hold.Reason != "interrupted" {
				t.Fatalf("recovered state = %+v", s)
			}
		})
	}
}

func TestBinarySymlinkRefusesForeignTarget(t *testing.T) {
	f := newSymlinkFixture(t)
	staged := filepath.Join(filepath.Dir(f.path), newLinkTarget)
	f.write(staged, "foreign", 0o700)
	f.follow(CodeFailed, "", "")
	assertLinkTarget(t, f.path, oldLinkTarget)
	if s := f.state(); s.Hold != nil || s.Pending != nil || f.read(staged) != "foreign" {
		t.Fatalf("foreign target changed or caused a hold: %+v", s)
	}
}

type renameTrackingDirectory struct {
	installDirectory
	targets *[]string
}

func (d renameTrackingDirectory) Rename(from, to string) error {
	target, err := d.Readlink(from)
	if err != nil {
		return err
	}
	*d.targets = append(*d.targets, target)
	return d.installDirectory.Rename(from, to)
}

func TestBinarySymlinkReplaySkipsCompletedRenames(t *testing.T) {
	f := newSymlinkFixture(t)
	f.unit()
	var targets []string
	f.gate.binaryOpenDir = func(path string) (installDirectory, error) {
		dir, err := openInstallDirectory(path)
		if err != nil {
			return nil, err
		}
		return renameTrackingDirectory{installDirectory: dir, targets: &targets}, nil
	}
	crashBinaryAt(t, f, checkpointSwitched)
	assertLinkTarget(t, f.path, newLinkTarget)
	func() {
		f.gate.binaryCheckpoint = func(point binaryCheckpoint) {
			if point == checkpointRestoreRenamed {
				panic(point)
			}
		}
		defer func() {
			f.gate.binaryCheckpoint = nil
			if got := recover(); got != checkpointRestoreRenamed {
				t.Fatalf("did not stop after rollback rename: %v", got)
			}
		}()
		f.gate.RecoverBinary(t.Context(), "tool")
	}()
	assertLinkTarget(t, f.path, oldLinkTarget)
	if _, err := f.gate.RecoverBinary(t.Context(), "tool"); ExitCode(err) != CodeFailed {
		t.Fatalf("recover: %v", err)
	}
	if !slices.Equal(targets, []string{newLinkTarget, oldLinkTarget}) {
		t.Fatalf("link renames = %q, expected one forward and one restore", targets)
	}
	if s := f.state(); s.Pending != nil || s.Hold == nil || s.Hold.Reason != "start_failed" {
		t.Fatalf("recovered state = %+v", s)
	}
}

func TestBinarySymlinkUnitReadyFailureRestoresTarget(t *testing.T) {
	f := newSymlinkFixture(t)
	b := f.unit()
	ready := filepath.Join(filepath.Dir(f.path), "ready-hook")
	f.write(ready, "#!/bin/sh\n[ \"$1\" = rollback ] && [ \"$(\"$2\")\" = v1.0.0 ]\n", 0o700)
	b.Hooks.Ready = []string{ready, "{phase}", "{path}"}
	f.follow(CodeFailed, "", "")
	assertLinkTarget(t, f.path, oldLinkTarget)
	if s := f.state(); s.InstalledTag != "v1.0.0" || s.InstalledTarget != oldLinkTarget ||
		s.Hold == nil || s.Hold.Reason != "health_failed" || s.Pending != nil {
		t.Fatalf("rolled back state = %+v", s)
	}
	if records := f.recordLines(); len(records) != 1 {
		t.Fatalf("wanted one record after rollback, got %v", records)
	}
}

func TestBinarySymlinkPrunesOnlyOldVersionedFiles(t *testing.T) {
	f := newSymlinkFixture(t)
	dir := filepath.Dir(f.path)
	*f.gate.Cfg.Binary("tool").Keep = 2
	// Together with the original and candidate these make five builds.
	versioned := []string{"panewire-bbbb2222", "panewire-cccc3333", "panewire-dddd4444"}
	for i, name := range append([]string{oldLinkTarget}, versioned...) {
		path := filepath.Join(dir, name)
		if name != oldLinkTarget {
			f.write(path, "another build", 0o700)
		}
		stamp := time.Unix(int64(i+1), 0)
		if err := os.Chtimes(path, stamp, stamp); err != nil {
			t.Fatal(err)
		}
	}
	outside := filepath.Join(dir, "panewire-release-notes")
	f.write(outside, "notes", 0o600)
	f.follow(0, FollowDeployed, "")
	assertLinkTarget(t, f.path, newLinkTarget)
	if _, err := os.Stat(filepath.Join(dir, versioned[0])); !os.IsNotExist(err) {
		t.Fatalf("oldest unprotected build still exists: %v", err)
	}
	for _, name := range append(versioned[1:], oldLinkTarget, newLinkTarget, filepath.Base(outside)) {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Errorf("protected entry %s: %v", name, err)
		}
	}
}

func TestBinarySymlinkRollbackRechecksLinkAtSavedCursor(t *testing.T) {
	f := newSymlinkFixture(t)
	b := f.unit()
	ready := filepath.Join(filepath.Dir(f.path), "ready-hook")
	f.write(ready, "#!/bin/sh\n[ \"$1\" = rollback ]\n", 0o700)
	b.Hooks.Ready = []string{ready, "{phase}"}
	crashBinaryAt(t, f, binaryCheckpoint("rollback_ready"))
	assertLinkTarget(t, f.path, oldLinkTarget)

	// Emulate a saved rollback cursor whose restore is no longer visible.
	// The previous target's file still has the expected checksum.
	if err := os.Remove(f.path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(newLinkTarget, f.path); err != nil {
		t.Fatal(err)
	}
	if _, err := f.gate.RecoverBinary(t.Context(), "tool"); ExitCode(err) != CodeFailed {
		t.Fatalf("recover: %v", err)
	}
	assertLinkTarget(t, f.path, oldLinkTarget)
	if s := f.state(); s.Pending != nil || s.Hold == nil || s.Hold.Reason != "health_failed" {
		t.Fatalf("rolled back state = %+v", s)
	}
}

func TestBinarySymlinkManualRollbackDistinguishesIdenticalTargets(t *testing.T) {
	f := newSymlinkFixture(t)
	// An explicit deploy can move the link even when the tag and bytes match.
	const tag = "v1.0.0"
	if _, err := f.gate.DeployBinary(t.Context(), "tool", tag); err != nil {
		t.Fatal(err)
	}
	assertLinkTarget(t, f.path, newLinkTarget)
	if _, err := f.gate.RollbackBinary(t.Context(), "tool"); err != nil {
		t.Fatal(err)
	}
	assertLinkTarget(t, f.path, oldLinkTarget)
}

func TestBinarySymlinkPruneProtectsOtherBinaryTargets(t *testing.T) {
	f := newSymlinkFixture(t)
	dir := filepath.Dir(f.path)
	*f.gate.Cfg.Binary("tool").Keep = 0
	active, previous, extra := "panewire-bbbb2222", "panewire-cccc3333", "panewire-dddd4444"
	for _, name := range []string{active, previous, extra} {
		f.write(filepath.Join(dir, name), binaryScript("v1.0.0"), 0o700)
	}
	other := *f.gate.Cfg.Binary("tool")
	other.Name = "other"
	layout := *other.Layout.Symlink
	layout.Link = "panewire-other"
	other.Layout.Symlink = &layout
	f.gate.Cfg.Binaries = append(f.gate.Cfg.Binaries, &other)
	if err := os.Symlink(active, other.Layout.Path()); err != nil {
		t.Fatal(err)
	}
	if err := f.gate.Store.SaveBinary(other.Name, &state.BinaryState{
		InstalledTag: "v1.0.0", InstalledTarget: active,
		Kept: []state.BinaryRelease{{Path: filepath.Join(dir, previous)}},
	}); err != nil {
		t.Fatal(err)
	}
	f.follow(0, FollowDeployed, "")
	for _, name := range []string{active, previous} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Fatalf("prune lost other binary's target %s: %v", name, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, extra)); !os.IsNotExist(err) {
		t.Fatalf("unprotected build was not pruned: %v", err)
	}
}

func TestBinarySymlinkRedeployKeepsPreviousTarget(t *testing.T) {
	f := newSymlinkFixture(t)
	*f.gate.Cfg.Binary("tool").Keep = 0
	f.follow(0, FollowDeployed, "")
	if _, err := f.gate.DeployBinary(t.Context(), "tool", f.latest); err != nil {
		t.Fatal(err)
	}
	if _, err := f.gate.RollbackBinary(t.Context(), "tool"); err != nil {
		t.Fatal(err)
	}
	assertLinkTarget(t, f.path, oldLinkTarget)
}

func TestBinarySymlinkRefusesNonExecutableReuse(t *testing.T) {
	f := newSymlinkFixture(t)
	f.latest = "v1.0.0"
	f.follow(0, FollowUpToDate, "")
	f.latest = "v1.1.0"
	target := filepath.Join(filepath.Dir(f.path), newLinkTarget)
	f.write(target, f.assets[f.latest], 0o644)
	// A valid version wrapper can read version metadata without executing
	// the target, so successful version alone cannot verify its mode.
	f.gate.Cfg.Binary("tool").Version = []string{"/usr/bin/grep", "-o", "v1.1.0", "{candidate}"}
	f.follow(CodeFailed, "", "")
	assertLinkTarget(t, f.path, oldLinkTarget)
	if info, err := os.Stat(target); err != nil || info.Mode().Perm() != 0o644 {
		t.Fatalf("pre-existing target changed: %v, %v", info, err)
	}
}

func TestBinarySymlinkPreservesStableEntryChangedByGate(t *testing.T) {
	f := newSymlinkFixture(t)
	dir := filepath.Dir(f.path)
	hook, marker := filepath.Join(dir, "gate"), filepath.Join(dir, "gate-seen")
	f.write(hook, fmt.Sprintf(`#!/bin/sh
set -e
if [ ! -e %q ]; then
	touch %q
	exit 0
fi
rm "$1"
echo replacement > "$1"
`, marker, marker), 0o700)
	f.gate.Cfg.Binary("tool").Hooks.Gate = []string{hook, "{path}"}
	f.follow(CodeFailed, "", "")
	if f.read(f.path) != "replacement\n" {
		t.Fatal("switch replaced the gate's stable entry")
	}
	if _, err := os.Stat(filepath.Join(dir, newLinkTarget)); !os.IsNotExist(err) {
		t.Fatalf("owned stage was not removed: %v", err)
	}
	if f.state().Pending != nil {
		t.Fatal("completed refusal left an open intent")
	}
}

type linkCreateCheckpointDirectory struct {
	installDirectory
	checkpoint func()
}

func (d linkCreateCheckpointDirectory) Symlink(target, name string) error {
	if err := d.installDirectory.Symlink(target, name); err != nil {
		return err
	}
	d.checkpoint()
	return nil
}

func TestBinarySymlinkRecoversNewPrivateLinkBeforeInodeJournal(t *testing.T) {
	f := newSymlinkFixture(t)
	const created = binaryCheckpoint("private_link_created")
	f.gate.binaryOpenDir = func(path string) (installDirectory, error) {
		dir, err := openInstallDirectory(path)
		if err != nil {
			return nil, err
		}
		return linkCreateCheckpointDirectory{dir, func() {
			if f.gate.binaryCheckpoint != nil {
				f.gate.binaryCheckpoint(created)
			}
		}}, nil
	}
	crashBinaryAt(t, f, created)
	assertLinkTarget(t, f.path, oldLinkTarget)
	glob := filepath.Join(filepath.Dir(f.path), config.BinaryWorkPrefix(f.path)+"*.link")
	if links, err := filepath.Glob(glob); err != nil || len(links) != 1 {
		t.Fatalf("private operation links at the crash = %v, %v", links, err)
	}
	if _, err := f.gate.RecoverBinary(t.Context(), "tool"); ExitCode(err) != CodeFailed {
		t.Fatalf("recover: %v", err)
	}
	if links, err := filepath.Glob(glob); err != nil || len(links) != 0 {
		t.Fatalf("private operation links after recover = %v, %v", links, err)
	}
	assertLinkTarget(t, f.path, oldLinkTarget)
}

func TestBinarySymlinkPublishesInitialLink(t *testing.T) {
	f := newSymlinkFixture(t)
	if err := os.Remove(f.path); err != nil {
		t.Fatal(err)
	}
	f.follow(0, FollowDeployed, "")
	assertLinkTarget(t, f.path, newLinkTarget)
	if f.state().InstalledTarget != newLinkTarget {
		t.Fatal("initial target was not committed")
	}
}

func TestBinarySymlinkChecksPreviousLabelBeforeSwitch(t *testing.T) {
	f := newSymlinkFixture(t)
	dir := filepath.Dir(f.path)
	f.write(filepath.Join(dir, "stat"), "#!/bin/sh\nprintf '%s\\n' custom-label\n", 0o700)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	f.gate.binaryRecheckOpen = func(_ context.Context, path string, root installDirectory) (binaryFiles, error) {
		if filepath.Base(path) != oldLinkTarget {
			t.Fatalf("rollback policy queried for %q, want previous target", path)
		}
		return binaryFiles{path: path, dir: root, label: "default-label"}, nil
	}
	f.follow(CodeFailed, "", "")
	assertLinkTarget(t, f.path, oldLinkTarget)
	if _, err := os.Stat(filepath.Join(dir, newLinkTarget)); !os.IsNotExist(err) {
		t.Fatalf("candidate was published with an unrestorable previous target: %v", err)
	}
}

func TestBinarySymlinkRefusesNonExecutableRollback(t *testing.T) {
	f := newSymlinkFixture(t)
	f.follow(0, FollowDeployed, "")
	previous := filepath.Join(filepath.Dir(f.path), oldLinkTarget)
	if err := os.Chmod(previous, 0o644); err != nil {
		t.Fatal(err)
	}
	f.gate.Cfg.Binary("tool").Version = []string{"/usr/bin/grep", "-o", "v1.0.0", "{candidate}"}
	if _, err := f.gate.RollbackBinary(t.Context(), "tool"); ExitCode(err) != CodeFailed {
		t.Fatalf("rollback exit %d, want %d: %v", ExitCode(err), CodeFailed, err)
	}
	assertLinkTarget(t, f.path, newLinkTarget)
}

func (f *releaseFixture) finalSymlinkGate(body string, args ...string) {
	dir := filepath.Dir(f.path)
	hook := filepath.Join(dir, "final-gate")
	f.write(hook, "#!/bin/sh\nset -e\nif [ ! -e \"$1\" ]; then touch \"$1\"; exit 0; fi\nshift\n"+body+"\n", 0o700)
	f.gate.Cfg.Binary("tool").Hooks.Gate = append([]string{hook, filepath.Join(dir, "gate-seen")}, args...)
}

func TestBinarySymlinkRechecksPreviousAfterFinalGate(t *testing.T) {
	f := newSymlinkFixture(t)
	f.unit().Hooks.Ready = []string{"/usr/bin/false"}
	previous := filepath.Join(filepath.Dir(f.path), oldLinkTarget)
	f.finalSymlinkGate(`chmod 0644 "$1"`, previous)
	f.follow(CodeFailed, "", "")
	assertLinkTarget(t, f.path, oldLinkTarget)
	if info, err := os.Stat(previous); err != nil || info.Mode().Perm() != 0o644 {
		t.Fatalf("final gate did not remove the previous target's execute bits: %v, %v", info, err)
	}
	if f.state().Pending != nil {
		t.Fatal("refusal before switch left an open intent")
	}
}

func TestBinarySymlinkPreservesForeignLinkChangedByGate(t *testing.T) {
	f := newSymlinkFixture(t)
	outside := filepath.Join(t.TempDir(), "outside")
	f.write(outside, "foreign", 0o700)
	f.finalSymlinkGate("rm \"$1\"\nln -s \"$2\" \"$1\"", "{path}", outside)
	f.follow(CodeFailed, "", "")
	assertLinkTarget(t, f.path, outside)
	if _, err := os.Stat(filepath.Join(filepath.Dir(f.path), newLinkTarget)); !os.IsNotExist(err) {
		t.Fatalf("owned stage was not removed: %v", err)
	}
	if s := f.state(); s.Pending != nil || s.Hold != nil {
		t.Fatalf("foreign link left a pending intent or hold: %+v", s)
	}
}

func TestBinarySymlinkRecoveryKeepsStageReusedByPeer(t *testing.T) {
	f := newSymlinkFixture(t)
	other := *f.gate.Cfg.Binary("tool")
	other.Name = "other"
	layout := *other.Layout.Symlink
	layout.Link = "panewire-other"
	other.Layout.Symlink = &layout
	f.gate.Cfg.Binaries = append(f.gate.Cfg.Binaries, &other)
	if err := os.Symlink(oldLinkTarget, other.Layout.Path()); err != nil {
		t.Fatal(err)
	}
	crashBinaryAt(t, f, checkpointStarting)
	if result, err := f.gate.FollowBinary(t.Context(), other.Name); err != nil || result.Action != FollowDeployed {
		t.Fatalf("peer follow: %+v, %v", result, err)
	}
	if _, err := f.gate.RecoverBinary(t.Context(), "tool"); ExitCode(err) != CodeFailed {
		t.Fatalf("recover: %v", err)
	}
	assertLinkTarget(t, f.path, oldLinkTarget)
	assertLinkTarget(t, other.Layout.Path(), newLinkTarget)
	if f.read(other.Layout.Path()) != f.assets[f.latest] || f.state().Pending != nil {
		t.Fatal("recovery lost the peer target or left its own intent open")
	}
}

func TestBinarySymlinkAdoptsAndRetainsLegacyTarget(t *testing.T) {
	f := newSymlinkFixture(t)
	dir := filepath.Dir(f.path)
	const legacy = "panewire-e5b4a0c"
	if err := os.Rename(filepath.Join(dir, oldLinkTarget), filepath.Join(dir, legacy)); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(f.path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(legacy, f.path); err != nil {
		t.Fatal(err)
	}

	bin := f.gate.Cfg.Binary("tool")
	bin.Layout.Symlink.Name = "panewire-{tag}-{sha8}"
	*bin.Keep = 0
	const initial, first, second = "v1.0.0", "v1.1.0", "v1.2.0"
	f.latest = initial
	f.follow(0, FollowUpToDate, "")
	if s := f.state(); s.InstalledTarget != legacy || s.InstalledTag != initial {
		t.Fatalf("legacy adoption: %+v", s)
	}
	f.latest = first
	f.follow(0, FollowDeployed, "")
	if _, err := f.gate.RollbackBinary(t.Context(), "tool"); err != nil {
		t.Fatal(err)
	}
	assertLinkTarget(t, f.path, legacy)
	if _, err := f.gate.DeployBinary(t.Context(), "tool", first); err != nil {
		t.Fatal(err)
	}

	f.release(second, binaryScript(second))
	f.latest = second
	obsolete := filepath.Join(dir, "panewire-v0.9.0-cccc1234")
	f.write(obsolete, "obsolete", 0o700)
	f.write(filepath.Join(dir, "start.sh"), "unmanaged", 0o700)
	f.follow(0, FollowDeployed, "")
	assertLinkTarget(t, f.path, bin.Layout.Symlink.Render(second, testCommit))
	if previous := f.state().Previous(); previous == nil || previous.Tag != first {
		t.Fatalf("expected %s as previous, got %+v", first, previous)
	}
	if _, err := os.Stat(obsolete); !os.IsNotExist(err) {
		t.Fatalf("matching obsolete target was not pruned: %v", err)
	}
	if f.read(filepath.Join(dir, legacy)) != f.assets[initial] || f.read(filepath.Join(dir, "start.sh")) != "unmanaged" {
		t.Fatal("prune changed an out-of-pattern file")
	}
}
