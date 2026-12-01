package deploy

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/mgh3326/shiftgate/internal/config"
	"github.com/mgh3326/shiftgate/internal/state"
	"golang.org/x/sys/unix"
)

func (r *binaryRun) targetPath(name string) string {
	return filepath.Join(filepath.Dir(r.path), name)
}

func (r *binaryRun) linkTarget() (string, error) {
	return readBinaryLink(r.root, r.path)
}

// readBinaryLink normalizes a relative or absolute same-directory link to a leaf.
func readBinaryLink(dir installDirectory, path string) (string, error) {
	target, err := dir.Readlink(filepath.Base(path))
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if errors.Is(err, unix.EINVAL) {
		return "", fmt.Errorf("%w: %s is not a symbolic link", errForeignBinaryFile, path)
	}
	if err != nil {
		return "", err
	}
	if filepath.IsAbs(target) && filepath.Clean(target) == target && filepath.Dir(target) == filepath.Dir(path) {
		target = filepath.Base(target)
	}
	target = strings.TrimPrefix(target, "./")
	if !config.ValidBinaryBasename(target) || target == filepath.Base(path) {
		return "", fmt.Errorf("%w: link %s must point to a file in its install directory", errForeignBinaryFile, path)
	}
	return target, nil
}

func (r *binaryRun) verifyInstalled(ctx context.Context) error {
	if r.bin.Layout.Symlink == nil {
		return verifyInstalledBinary(r.path, r.cur.InstalledSHA256)
	}
	if err := r.openInstallDir(); err != nil {
		return err
	}
	defer r.root.Close()
	defer func() { r.root = nil }()
	name, err := r.linkTarget()
	if err != nil {
		return err
	}
	if name == "" || name != r.cur.InstalledTarget {
		return fmt.Errorf("%s is missing or its target changed", r.path)
	}
	files := binaryFiles{path: r.path, dir: r.root}
	ok, err := files.matchesExecutable(ctx, r.targetPath(name), r.cur.InstalledSHA256)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("checksum or executable mode changed for %s", name)
	}
	return nil
}

func (f binaryFiles) matchesExecutable(ctx context.Context, path, sum string) (bool, error) {
	file, err := f.open(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || info.Mode().Perm()&0o111 == 0 {
		return false, err
	}
	actual, err := binaryFileDigest(file)
	if err != nil || actual != sum {
		return false, err
	}
	return contextMatches(ctx, file, f.label)
}

func (r *binaryRun) verifyRollbackTarget(ctx context.Context, previous *state.BinaryRelease) error {
	files, err := r.openRollbackFiles(ctx, previous.Path)
	if err != nil {
		return err
	}
	ok, err := files.matchesExecutable(ctx, files.path, previous.SHA256)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("previous target %s failed checksum, executable mode or context verification", files.path)
	}
	return nil
}

func (r *binaryRun) stageSymlink(ctx context.Context, f binaryFiles, p *state.BinaryIntent) error {
	if r.reservedByFileLayout(f.path) {
		return fmt.Errorf("%w: %s is reserved for a file layout", errForeignBinaryFile, f.path)
	}
	target, err := r.linkTarget()
	if err != nil {
		return err
	}
	if p.Previous != nil && r.targetPath(target) == p.Previous.Path {
		// Check the same label and bytes rollback will require before
		// replacing the currently working link.
		if err := r.verifyRollbackTarget(ctx, p.Previous); err != nil {
			return err
		}
		inode, regular, err := r.root.Inode(target)
		if err != nil {
			return err
		}
		if !regular {
			return errors.New("installed link target is not a regular file")
		}
		p.Previous.Inode = &inode
	} else if p.Previous != nil || target != "" {
		return errors.New("installed link does not match state")
	}

	_, regular, err := r.root.Inode(p.Target)
	switch {
	case err == nil:
		var sum string
		if regular {
			sum, err = f.digest(f.path)
			if err != nil {
				return err
			}
		}
		if sum != p.Candidate.SHA256 {
			return fmt.Errorf("%w: %s", errForeignBinaryFile, f.path)
		}
		p.CreatedTarget, p.StagedComplete = false, true
		return r.saveIntent(p)
	case !errors.Is(err, os.ErrNotExist):
		return err
	case p.Op == "rollback":
		return fmt.Errorf("kept target is missing: %s", f.path)
	}

	f.download = r.downloadPath(p.Tag)
	dst, err := r.createBinaryWork(p, binaryWorkPath(p, "stage"), true)
	if err != nil {
		return err
	}
	defer dst.Close()
	if err := f.copy(ctx, p.Candidate.Path, dst, p.Candidate.SHA256); err != nil {
		return err
	}
	if err := dst.Close(); err != nil {
		return err
	}
	// The inode is already journaled at the private name. Cleanup checks
	// that inode at both names even if publication stops before this save.
	if err := r.publishWork(p.Staged, f.path); err != nil {
		return err
	}
	p.StagedComplete = true
	return r.saveIntent(p)
}

func (r *binaryRun) switchLink(ctx context.Context, f binaryFiles, p *state.BinaryIntent, sum string) (bool, error) {
	want := filepath.Base(f.path)
	if p.Phase == state.BinaryStarting && (!p.StagedComplete ||
		(p.CreatedTarget && (p.Staged == nil || !r.ownedInstallFile(f.path, &p.Staged.Inode)))) {
		return false, errors.New("staged target is incomplete or does not belong to this operation")
	}
	if err := r.authorizeSwitch(ctx, p); err != nil {
		return false, err
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if err := r.checkInstallDir(); err != nil {
		return false, err
	}
	ok, err := f.matchesExecutable(ctx, f.path, sum)
	if err != nil {
		return false, err
	}
	if !ok {
		return false, fmt.Errorf("target %s failed checksum, executable mode or context verification", f.path)
	}
	var expected string
	if p.Phase == state.BinaryRollingBack {
		expected = p.Target
	} else if p.Previous != nil {
		expected = filepath.Base(p.Previous.Path)
	}
	current, err := r.checkSwitchLink(expected, want)
	if err != nil {
		return false, err
	}
	if p.Phase == state.BinaryStarting && p.Previous != nil {
		if err := r.verifyRollbackTarget(ctx, p.Previous); err != nil {
			return false, err
		}
	}
	if current == want {
		return false, r.syncInstallDir()
	}
	if err := r.reserveLinkWork(p, want); err != nil {
		return false, err
	}
	if err := r.checkInstallDir(); err != nil {
		return false, err
	}
	current, err = r.checkSwitchLink(expected, want)
	if err != nil {
		return false, err
	}
	if current == want {
		return false, r.syncInstallDir()
	}
	from, to := filepath.Base(p.LinkWork.Path), filepath.Base(r.path)
	if current == "" {
		err = r.root.Publish(from, to)
	} else {
		err = r.root.Rename(from, to)
	}
	if err != nil {
		// The link/unlink implementation of Publish may report an unlink
		// error after making the stable entry visible.
		inode, _, inspectErr := r.root.Inode(to)
		return inspectErr == nil && inode == p.LinkWork.Inode, err
	}
	if p.Phase == state.BinaryRollingBack {
		r.checkpoint(checkpointRestoreRenamed)
	}
	if err := r.syncInstallDir(); err != nil {
		return true, err
	}
	ok, err = f.matchesExecutable(ctx, f.path, sum)
	if err == nil && !ok {
		err = fmt.Errorf("installed target %s failed checksum, executable mode or context verification", f.path)
	}
	return true, err
}

func (r *binaryRun) checkSwitchLink(expected, want string) (string, error) {
	current, err := r.linkTarget()
	if err == nil && current != expected && current != want {
		return "", fmt.Errorf("%w: stable entry changed: %s", errForeignBinaryFile, r.path)
	}
	return current, err
}

func (r *binaryRun) reserveLinkWork(p *state.BinaryIntent, target string) error {
	if err := r.cleanLinkWork(p); err != nil {
		return err
	}
	name := config.BinaryWorkPrefix(r.path) + state.NewOpID()[:8] + ".link"
	path := r.targetPath(name)
	if _, _, err := r.root.Inode(name); err == nil {
		return fmt.Errorf("%w: %s", errForeignBinaryFile, path)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	// Reserve a previously absent name before the exclusive create. In
	// the pre-inode crash window, recovery can check its exact link text.
	p.LinkWork, p.LinkWorkTarget = &state.BinaryWork{Path: path}, target
	if err := r.saveIntent(p); err != nil {
		return err
	}
	if err := r.root.Symlink(target, name); err != nil {
		p.LinkWork, p.LinkWorkTarget = nil, ""
		if errors.Is(err, os.ErrExist) {
			return fmt.Errorf("%w: %s", errForeignBinaryFile, path)
		}
		return err
	}
	inode, _, err := r.root.Inode(name)
	if err != nil {
		return err
	}
	p.LinkWork.Inode = inode
	return r.saveIntent(p)
}

func (r *binaryRun) cleanLinkWork(p *state.BinaryIntent) error {
	if p.LinkWork == nil {
		return nil
	}
	name := filepath.Base(p.LinkWork.Path)
	inode, _, err := r.root.Inode(name)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	owned := inode == p.LinkWork.Inode
	if p.LinkWork.Inode == (state.BinaryInode{}) && p.LinkWorkTarget != "" {
		target, err := r.root.Readlink(name)
		if err != nil && !errors.Is(err, unix.EINVAL) && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		owned = err == nil && target == p.LinkWorkTarget
	}
	if !owned {
		return nil
	}
	if err := r.root.Remove(name); err != nil {
		return err
	}
	return r.syncInstallDir()
}

func (r *binaryRun) cleanSymlinkTarget(p *state.BinaryIntent) error {
	if !p.CreatedTarget || p.Staged == nil || !r.ownedInstallFile(r.targetPath(p.Target), &p.Staged.Inode) {
		return nil
	}
	// A foreign link can still resolve to the staged inode through an
	// alias. Compare inode identity without opening the referenced file.
	current, err := r.root.ReferencedInode(filepath.Base(r.path))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		r.logf("%s: keep %s: cannot identify stable entry: %v", r.bin.Name, p.Target, err)
		return nil
	}
	if current == p.Staged.Inode {
		return nil
	}
	protected, err := r.protectedSymlinkTargets()
	if err != nil {
		r.logf("%s: keep %s: %v", r.bin.Name, p.Target, err)
		return nil
	}
	path := r.targetPath(p.Target)
	if protected[p.Target] || r.reservedByFileLayout(path) {
		return nil
	}
	return r.removeOwnedWork(&state.BinaryWork{Path: path, Inode: p.Staged.Inode})
}

func (r *binaryRun) restoreLink(ctx context.Context, p *state.BinaryIntent) error {
	current, err := r.linkTarget()
	if err != nil {
		return err
	}
	if p.Previous == nil {
		if current == "" {
			return r.syncInstallDir()
		}
		if current != p.Target {
			return errors.New("installed link changed before restore")
		}
		if err := r.root.Remove(filepath.Base(r.path)); err != nil {
			return err
		}
		return r.syncInstallDir()
	}
	f, err := r.openRollbackFiles(ctx, p.Previous.Path)
	if err != nil {
		return err
	}
	if current != p.Target && current != filepath.Base(f.path) {
		return errors.New("installed link changed before restore")
	}
	_, err = r.switchLink(ctx, f, p, p.Previous.SHA256)
	return err
}

func (r *binaryRun) pruneSymlink() {
	layout := r.bin.Layout.Symlink
	matchesName, err := layout.NameMatcher()
	if err != nil {
		r.logf("%s: prune versioned binaries: %v", r.bin.Name, err)
		return
	}
	current, err := r.linkTarget()
	if err != nil || current == "" || current != r.cur.InstalledTarget {
		r.logf("%s: skip prune: installed link does not match state: %v", r.bin.Name, err)
		return
	}
	entries, err := r.root.ReadDir(-1)
	if err != nil {
		r.logf("%s: list versioned binaries: %v", r.bin.Name, err)
		return
	}
	protected, err := r.protectedSymlinkTargets()
	if err != nil {
		r.logf("%s: skip prune: %v", r.bin.Name, err)
		return
	}
	type build struct {
		name string
		time time.Time
	}
	var builds []build
	files := binaryFiles{path: r.path, dir: r.root}
	for _, entry := range entries {
		name := entry.Name()
		if name == current || protected[name] || !entry.Type().IsRegular() || !matchesName(name) ||
			r.reservedByFileLayout(r.targetPath(name)) {
			continue
		}
		file, err := files.open(r.targetPath(name))
		if err != nil {
			r.logf("%s: inspect %s for prune: %v", r.bin.Name, name, err)
			continue
		}
		info, err := file.Stat()
		file.Close()
		if err != nil {
			r.logf("%s: stat %s for prune: %v", r.bin.Name, name, err)
			continue
		}
		builds = append(builds, build{name, info.ModTime()})
	}
	sort.Slice(builds, func(i, j int) bool {
		a, b := builds[i], builds[j]
		if a.time.Equal(b.time) {
			return a.name > b.name
		}
		return a.time.After(b.time)
	})
	for _, old := range builds[min(len(builds), *r.bin.Keep):] {
		if err := r.root.Remove(old.name); err != nil {
			r.logf("%s: prune %s: %v", r.bin.Name, old.name, err)
		}
	}
	if err := r.syncInstallDir(); err != nil {
		r.logf("%s: sync pruned binaries: %v", r.bin.Name, err)
		return
	}
	remaining := r.cur.Kept[:0]
	for _, kept := range r.cur.Kept {
		_, _, err := r.root.Inode(filepath.Base(kept.Path))
		if !errors.Is(err, os.ErrNotExist) {
			remaining = append(remaining, kept)
		}
	}
	if len(remaining) != len(r.cur.Kept) {
		r.cur.Kept = remaining
		if err := r.save(); err != nil {
			r.logf("%s: persist pruned binaries: %v", r.bin.Name, err)
		}
	}
}

func (r *binaryRun) reservedByFileLayout(path string) bool {
	for _, other := range r.Cfg.Binaries {
		if other.Layout.ReservesFilePath(path) {
			return true
		}
	}
	return false
}

// Cleanup and prune run under the host lock shared by these binaries.
func (r *binaryRun) protectedSymlinkTargets() (map[string]bool, error) {
	protected := make(map[string]bool)
	dir := filepath.Dir(r.path)
	add := func(release *state.BinaryRelease) {
		if release != nil && filepath.Dir(release.Path) == dir {
			protected[filepath.Base(release.Path)] = true
		}
	}
	add(r.cur.Previous())
	for _, other := range r.Cfg.Binaries {
		if other.Name == r.bin.Name || other.Layout.Symlink == nil || other.Layout.Symlink.Dir != dir {
			continue
		}
		target, err := readBinaryLink(r.root, other.Layout.Path())
		if err != nil {
			return nil, fmt.Errorf("read %s's active link: %w", other.Name, err)
		}
		protected[target] = true
		s, err := r.Store.LoadBinary(other.Name)
		if errors.Is(err, state.ErrNoState) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("read %s's rollback state: %w", other.Name, err)
		}
		protected[s.InstalledTarget] = true
		add(s.Previous())
		if p := s.Pending; p != nil {
			protected[p.Target] = true
			add(p.Previous)
		}
	}
	return protected, nil
}
