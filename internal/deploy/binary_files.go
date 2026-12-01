package deploy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/mgh3326/shiftgate/internal/config"
	"github.com/mgh3326/shiftgate/internal/state"
)

type binaryFiles struct {
	path     string
	label    string
	dir      installDirectory
	download string
}

var (
	errInstallDirChanged = errors.New("install directory changed during the run")
	errForeignBinaryFile = errors.New("file is not owned by this operation")
)

func openBinaryFiles(ctx context.Context, path string, dir installDirectory) (binaryFiles, error) {
	files := binaryFiles{path: path, dir: dir}
	_, err := os.Stat("/sys/fs/selinux/enforce")
	if errors.Is(err, os.ErrNotExist) {
		return files, nil
	}
	if err != nil {
		return files, err
	}
	out, err := exec.CommandContext(ctx, "matchpathcon", "-n", path).Output()
	if err != nil {
		return files, fmt.Errorf("matchpathcon -n: %w", err)
	}
	files.label = strings.TrimSpace(string(out))
	if files.label == "" {
		return files, errors.New("matchpathcon returned an empty context")
	}
	return files, nil
}

func binaryDigest(path string) (string, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("%s is not a regular file", path)
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	return binaryFileDigest(f)
}

func binaryFileDigest(file io.Reader) (string, error) {
	sum := sha256.New()
	if _, err := io.Copy(sum, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(sum.Sum(nil)), nil
}

func verifyInstalledBinary(path, want string) error {
	sum, err := binaryDigest(path)
	if err != nil {
		return err
	}
	if sum != want || sum == "" {
		return fmt.Errorf("%s is missing or its checksum changed", path)
	}
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if info.Mode().Perm()&0o111 == 0 {
		return fmt.Errorf("%s is not executable", path)
	}
	return nil
}

func (f binaryFiles) open(path string) (*os.File, error) {
	var file *os.File
	var err error
	if filepath.Dir(path) == filepath.Dir(f.path) {
		file, err = f.dir.OpenFile(filepath.Base(path), os.O_RDONLY, 0)
	} else if path == f.download {
		file, err = os.Open(path)
	} else {
		return nil, fmt.Errorf("file %s is outside the install directory", path)
	}
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		file.Close()
		if err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	return file, nil
}

func (f binaryFiles) digest(path string) (string, error) {
	file, err := f.open(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	defer file.Close()
	return binaryFileDigest(file)
}

func contextMatches(ctx context.Context, file *os.File, label string) (bool, error) {
	if label == "" {
		return true, nil
	}
	cmd := exec.CommandContext(ctx, "stat", "-Lc", "%C", "/proc/self/fd/3")
	cmd.ExtraFiles = []*os.File{file}
	out, err := cmd.Output()
	if err != nil {
		return false, fmt.Errorf("read SELinux context: %w", err)
	}
	return strings.TrimSpace(string(out)) == label, nil
}

func (f binaryFiles) matches(ctx context.Context, path, sum string) (bool, error) {
	file, err := f.open(path)
	if errors.Is(err, os.ErrNotExist) {
		return sum == "", nil
	}
	if err != nil {
		return false, err
	}
	defer file.Close()
	actual, err := binaryFileDigest(file)
	if err != nil || actual != sum {
		return false, err
	}
	return contextMatches(ctx, file, f.label)
}

func (f binaryFiles) copy(ctx context.Context, src string, dst *os.File, sum string) error {
	in, err := f.open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return err
	}
	if _, err := io.Copy(dst, in); err != nil {
		return err
	}
	owner := info.Sys().(*syscall.Stat_t)
	dest, err := dst.Stat()
	if err != nil {
		return err
	}
	destOwner := dest.Sys().(*syscall.Stat_t)
	if owner.Uid != destOwner.Uid || owner.Gid != destOwner.Gid {
		if err := dst.Chown(int(owner.Uid), int(owner.Gid)); err != nil {
			return err
		}
	}
	if err := dst.Chmod(info.Mode().Perm() | info.Mode()&(os.ModeSetuid|os.ModeSetgid|os.ModeSticky)); err != nil {
		return err
	}
	if f.label != "" {
		// Address the open inode, so a renamed parent cannot redirect chcon.
		const fdPath = "/proc/self/fd/3"
		cmd := exec.CommandContext(ctx, "chcon", "--dereference", f.label, fdPath)
		cmd.ExtraFiles = []*os.File{dst}
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("chcon: %w", err)
		}
		if ok, err := contextMatches(ctx, dst, f.label); err != nil {
			return err
		} else if !ok {
			return fmt.Errorf("staged file %s failed context verification", dst.Name())
		}
	}
	if _, err := dst.Seek(0, io.SeekStart); err != nil {
		return err
	}
	got, err := binaryFileDigest(dst)
	if err != nil {
		return err
	}
	if got != sum {
		return fmt.Errorf("staged file %s failed checksum verification", dst.Name())
	}
	return dst.Sync()
}

// matchesCopy checks content, context, mode, and ownership before reuse.
// Sync the matched inode in case the original attempt stopped before fsync.
func (f binaryFiles) matchesCopy(ctx context.Context, src, dst, sum string) (bool, error) {
	ok, err := f.matches(ctx, dst, sum)
	if err != nil || !ok {
		return false, err
	}
	source, err := f.open(src)
	if err != nil {
		return false, err
	}
	defer source.Close()
	srcInfo, err := source.Stat()
	if err != nil {
		return false, err
	}
	file, err := f.open(dst)
	if err != nil {
		return false, err
	}
	defer file.Close()
	dstInfo, err := file.Stat()
	if err != nil {
		return false, err
	}
	a, b := srcInfo.Sys().(*syscall.Stat_t), dstInfo.Sys().(*syscall.Stat_t)
	if os.SameFile(srcInfo, dstInfo) || srcInfo.Mode() != dstInfo.Mode() || a.Uid != b.Uid || a.Gid != b.Gid {
		return false, nil
	}
	return true, file.Sync()
}

func binaryInode(info os.FileInfo) state.BinaryInode {
	stat := info.Sys().(*syscall.Stat_t)
	return state.BinaryInode{Dev: uint64(stat.Dev), Ino: uint64(stat.Ino)}
}

func keptBinaryPath(path, tag, sum string) string {
	return path + ".prev-" + tag + "-" + sum[:min(8, len(sum))]
}

func binaryWorkPath(p *state.BinaryIntent, kind string) string {
	name := config.BinaryWorkPrefix(p.InstallPath) + p.OpID[:8] + "." + kind
	return filepath.Join(filepath.Dir(p.InstallPath), name)
}

func (r *binaryRun) openInstallDir() error {
	if err := config.ValidateBinaryFile(r.path); err != nil {
		return fmt.Errorf("%w: %v", errInstallDirChanged, err)
	}
	opener := r.binaryOpenDir
	if opener == nil {
		opener = openInstallDirectory
	}
	root, err := opener(filepath.Dir(r.path))
	if err != nil {
		return err
	}
	r.root = root
	return nil
}

func (r *binaryRun) checkInstallDir() error {
	if err := config.ValidateBinaryFile(r.path); err != nil {
		return fmt.Errorf("%w: %v", errInstallDirChanged, err)
	}
	before, err := r.root.Stat()
	if err != nil {
		return err
	}
	after, err := os.Stat(filepath.Dir(r.path))
	if err != nil || !os.SameFile(before, after) {
		return errInstallDirChanged
	}
	return nil
}

func (r *binaryRun) createBinaryWork(p *state.BinaryIntent, path string, staged bool) (*os.File, error) {
	if _, _, err := r.root.Inode(filepath.Base(path)); err == nil {
		return nil, fmt.Errorf("%w: %s", errForeignBinaryFile, path)
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	work := &state.BinaryWork{Path: path}
	if staged {
		p.Staged, p.CreatedTarget, p.StagedComplete = work, false, false
	} else {
		p.BackupWork = work
	}
	if err := r.saveIntent(p); err != nil {
		return nil, err
	}
	file, err := r.root.OpenFile(filepath.Base(path), os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, os.ErrExist) {
		return nil, fmt.Errorf("%w: %s", errForeignBinaryFile, path)
	}
	if err != nil {
		return nil, err
	}
	transferred := false
	defer func() {
		if !transferred {
			file.Close()
		}
	}()
	if staged {
		r.checkpoint(checkpointStageCreated)
	}
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	work.Inode = binaryInode(info)
	p.CreatedTarget = p.CreatedTarget || staged
	if err := r.saveIntent(p); err != nil {
		return nil, err
	}
	transferred = true
	return file, nil
}

func (r *binaryRun) keepBinary(ctx context.Context, f binaryFiles, p *state.BinaryIntent) error {
	prev := p.Previous
	if _, _, err := r.root.Inode(filepath.Base(prev.Path)); err == nil {
		for _, known := range r.cur.Kept {
			if known.Path == prev.Path && known.SHA256 == prev.SHA256 && r.ownedInstallFile(prev.Path, known.Inode) {
				ok, err := f.matchesCopy(ctx, f.path, prev.Path, prev.SHA256)
				if err != nil {
					return err
				}
				if ok {
					prev.Inode = known.Inode
					return r.saveIntent(p)
				}
			}
		}
		return fmt.Errorf("%w: %s", errForeignBinaryFile, prev.Path)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	dst, err := r.createBinaryWork(p, binaryWorkPath(p, "backup"), false)
	if err != nil {
		return err
	}
	defer dst.Close()
	if err := f.copy(ctx, f.path, dst, prev.SHA256); err != nil {
		return err
	}
	if err := dst.Close(); err != nil {
		return err
	}
	prev.Inode = &p.BackupWork.Inode
	if err := r.saveIntent(p); err != nil {
		return err
	}
	return r.publishWork(p.BackupWork, prev.Path)
}

func (r *binaryRun) ownedInstallFile(path string, want *state.BinaryInode) bool {
	got, regular, err := r.root.Inode(filepath.Base(path))
	return err == nil && regular && want != nil && got == *want
}

func (r *binaryRun) publishWork(work *state.BinaryWork, path string) error {
	if !r.ownedInstallFile(work.Path, &work.Inode) {
		return fmt.Errorf("%w: %s", errForeignBinaryFile, work.Path)
	}
	if err := r.root.Publish(filepath.Base(work.Path), filepath.Base(path)); err != nil {
		if errors.Is(err, os.ErrExist) {
			return fmt.Errorf("%w: %s", errForeignBinaryFile, path)
		}
		return err
	}
	return r.syncInstallDir()
}

func (r *binaryRun) removeOwnedWork(work *state.BinaryWork) error {
	if work == nil {
		return nil
	}
	name := filepath.Base(work.Path)
	inode, regular, err := r.root.Inode(name)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !regular || inode != work.Inode {
		r.logf("%s: leaving work file without a matching journaled inode: %s", r.bin.Name, work.Path)
		return nil
	}
	if err := r.root.Remove(name); err != nil {
		return err
	}
	return r.syncInstallDir()
}

func (r *binaryRun) syncInstallDir() error {
	return r.root.Sync()
}

// activate rechecks both the installed and staged files immediately before
// rename. The bool says whether this call reached the rename.
func (r *binaryRun) activate(ctx context.Context, f binaryFiles, sum string, p *state.BinaryIntent) (bool, error) {
	ok, err := f.matches(ctx, f.path, sum)
	if err != nil {
		return false, err
	}
	if ok {
		if p.Phase == state.BinaryStarting {
			if refusal := r.runGate(ctx, p); refusal != nil {
				return false, refusal
			}
		}
		return false, nil
	}
	if !p.StagedComplete || p.Staged == nil || !r.ownedInstallFile(p.Staged.Path, &p.Staged.Inode) {
		return false, errors.New("staged file is incomplete or does not belong to this operation")
	}
	ok, err = f.matches(ctx, p.Staged.Path, sum)
	if err != nil {
		return false, err
	}
	if !ok {
		return false, errors.New("staged file failed checksum or context verification")
	}
	if p.Phase == state.BinaryStarting {
		if refusal := r.runGate(ctx, p); refusal != nil {
			return false, refusal
		}
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if err := r.checkInstallDir(); err != nil {
		return false, err
	}
	if err := r.root.Rename(filepath.Base(p.Staged.Path), filepath.Base(f.path)); err != nil {
		return false, err
	}
	if p.Phase == state.BinaryRollingBack {
		r.checkpoint(checkpointRestoreRenamed)
	}
	if err := r.syncInstallDir(); err != nil {
		return true, err
	}
	ok, err = f.matches(ctx, f.path, sum)
	if err != nil {
		return true, err
	}
	if !ok {
		return true, errors.New("installed file failed checksum or context verification")
	}
	return true, nil
}

func syncBinaryDir(path string) error {
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

func removeSyncedFile(path string) error {
	err := os.Remove(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return syncBinaryDir(path)
}
