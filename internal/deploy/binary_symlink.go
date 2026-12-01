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
)

func (r *binaryRun) targetPath(name string) string {
	return filepath.Join(filepath.Dir(r.path), name)
}

// linkTarget normalizes a relative or absolute same-directory link to a leaf.
func (r *binaryRun) linkTarget() (string, error) {
	target, err := r.root.Readlink(filepath.Base(r.path))
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if filepath.IsAbs(target) && filepath.Clean(target) == target && filepath.Dir(target) == filepath.Dir(r.path) {
		target = filepath.Base(target)
	}
	target = strings.TrimPrefix(target, "./")
	if !config.ValidBinaryBasename(target) || target == filepath.Base(r.path) {
		return "", fmt.Errorf("link %s must point to a file in its install directory", r.path)
	}
	return target, nil
}

func (r *binaryRun) verifyInstalled() error {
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
	file, err := files.open(r.targetPath(name))
	if err != nil {
		return err
	}
	defer file.Close()
	sum, err := binaryFileDigest(file)
	if err != nil {
		return err
	}
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if sum != r.cur.InstalledSHA256 || info.Mode().Perm()&0o111 == 0 {
		return fmt.Errorf("checksum or executable mode changed for %s", file.Name())
	}
	return nil
}

func (r *binaryRun) stageSymlink(ctx context.Context, f binaryFiles, p *state.BinaryIntent) error {
	target, err := r.linkTarget()
	if err != nil {
		return err
	}
	if p.Previous != nil && r.targetPath(target) == p.Previous.Path {
		sum, err := f.digest(p.Previous.Path)
		if err != nil {
			return err
		}
		inode, regular, err := r.root.Inode(target)
		if err != nil {
			return err
		}
		if !regular || sum != p.Previous.SHA256 {
			return errors.New("installed link target does not match state")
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
	current, err := r.linkTarget()
	if err != nil {
		return false, err
	}
	ok, err := f.matches(ctx, f.path, sum)
	if err != nil {
		return false, err
	}
	if !ok {
		return false, fmt.Errorf("target %s failed checksum or context verification", f.path)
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
	if current == want {
		return false, r.syncInstallDir()
	}
	if err := r.cleanLinkWork(p); err != nil {
		return false, err
	}
	work := r.targetPath(config.BinaryWorkPrefix(r.path) + state.NewOpID()[:8] + ".link")
	if err := r.root.Symlink(want, filepath.Base(work)); err != nil {
		if errors.Is(err, os.ErrExist) {
			err = fmt.Errorf("%w: %s", errForeignBinaryFile, work)
		}
		return false, err
	}
	inode, _, err := r.root.Inode(filepath.Base(work))
	if err != nil {
		return false, err
	}
	p.LinkWork = &state.BinaryWork{Path: work, Inode: inode}
	if err := r.saveIntent(p); err != nil {
		return false, err
	}
	if err := r.checkInstallDir(); err != nil {
		return false, err
	}
	if err := r.root.Rename(filepath.Base(work), filepath.Base(r.path)); err != nil {
		return false, err
	}
	if p.Phase == state.BinaryRollingBack {
		r.checkpoint(checkpointRestoreRenamed)
	}
	if err := r.syncInstallDir(); err != nil {
		return true, err
	}
	ok, err = f.matches(ctx, f.path, sum)
	if err == nil && !ok {
		err = fmt.Errorf("installed target %s failed checksum or context verification", f.path)
	}
	return true, err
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
	if inode == p.LinkWork.Inode {
		return r.root.Remove(name)
	}
	return nil
}

func (r *binaryRun) cleanSymlinkTarget(p *state.BinaryIntent) error {
	if !p.CreatedTarget || p.Staged == nil || !r.ownedInstallFile(r.targetPath(p.Target), &p.Staged.Inode) {
		return nil
	}
	current, err := r.linkTarget()
	if err != nil {
		return err
	}
	if current == p.Target {
		return nil
	}
	return r.removeOwnedWork(&state.BinaryWork{Path: r.targetPath(p.Target), Inode: p.Staged.Inode})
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
	f, err := openBinaryFiles(ctx, p.Previous.Path, r.root)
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
	// The committed previous release is first, including on finalization replay.
	var previous string
	if len(r.cur.Kept) != 0 {
		previous = filepath.Base(r.cur.Kept[0].Path)
	}
	type build struct {
		name string
		time time.Time
	}
	var builds []build
	files := binaryFiles{path: r.path, dir: r.root}
	for _, entry := range entries {
		name := entry.Name()
		if name == current || name == previous || !entry.Type().IsRegular() || !matchesName(name) {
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
