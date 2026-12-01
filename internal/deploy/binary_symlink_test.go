package deploy

import (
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
