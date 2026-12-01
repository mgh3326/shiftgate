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
)

type binaryFiles struct {
	path  string
	label string
}

func openBinaryFiles(ctx context.Context, path string) (binaryFiles, error) {
	files := binaryFiles{path: path}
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
	sum := sha256.New()
	if _, err := io.Copy(sum, f); err != nil {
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

func (f binaryFiles) matches(ctx context.Context, path, sum string) (bool, error) {
	actual, err := binaryDigest(path)
	if err != nil || actual != sum {
		return false, err
	}
	if f.label == "" || sum == "" {
		return true, nil
	}
	if path == f.path {
		err := f.verifyFinalContext(ctx)
		return err == nil, nil
	}
	out, err := exec.CommandContext(ctx, "stat", "-c", "%C", "--", path).Output()
	if err != nil {
		return false, fmt.Errorf("read SELinux context: %w", err)
	}
	return strings.TrimSpace(string(out)) == f.label, nil
}

func (f binaryFiles) verifyFinalContext(ctx context.Context) error {
	if f.label != "" {
		if err := exec.CommandContext(ctx, "matchpathcon", "-V", f.path).Run(); err != nil {
			return fmt.Errorf("matchpathcon -V: %w", err)
		}
	}
	return nil
}

func (f binaryFiles) copy(ctx context.Context, src string, dst *os.File, sum string) error {
	info, err := os.Lstat(src)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", src)
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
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
		if err := exec.CommandContext(ctx, "chcon", f.label, dst.Name()).Run(); err != nil {
			return fmt.Errorf("chcon: %w", err)
		}
	}
	if ok, err := f.matches(ctx, dst.Name(), sum); err != nil {
		return err
	} else if !ok {
		return fmt.Errorf("staged file %s failed checksum or context verification", dst.Name())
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
	srcInfo, err := os.Stat(src)
	if err != nil {
		return false, err
	}
	file, err := os.Open(dst)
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

func (f binaryFiles) keep(ctx context.Context, path, sum string) error {
	if _, err := os.Lstat(path); err == nil {
		if ok, err := f.matchesCopy(ctx, f.path, path, sum); err != nil {
			return err
		} else if ok {
			return syncBinaryDir(path)
		}
		return fmt.Errorf("kept path %s already exists with different content or metadata", path)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	dst, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	defer os.Remove(dst.Name())
	defer dst.Close()
	if err := f.copy(ctx, f.path, dst, sum); err != nil {
		return err
	}
	if err := dst.Close(); err != nil {
		return err
	}
	// Link publishes the complete copy without replacing a destination
	// that another writer may have created after the preflight check.
	if err := os.Link(dst.Name(), path); err != nil {
		return err
	}
	return syncBinaryDir(path)
}

func (f binaryFiles) stage(ctx context.Context, src, sum string) error {
	dst, err := os.OpenFile(f.path+".new", os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer dst.Close()
	if err := f.copy(ctx, src, dst, sum); err != nil {
		return err
	}
	return dst.Close()
}

// activate rechecks both the installed and staged files immediately before
// rename. The bool says whether this call reached the rename.
func (f binaryFiles) activate(ctx context.Context, sum string) (bool, error) {
	ok, err := f.matches(ctx, f.path, sum)
	if err != nil || ok {
		return false, err
	}
	ok, err = f.matches(ctx, f.path+".new", sum)
	if err != nil {
		return false, err
	}
	if !ok {
		return false, errors.New("staged file failed checksum or context verification")
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if err := os.Rename(f.path+".new", f.path); err != nil {
		return false, err
	}
	if err := syncBinaryDir(f.path); err != nil {
		return true, err
	}
	if err := f.verifyFinalContext(ctx); err != nil {
		return true, err
	}
	actual, err := binaryDigest(f.path)
	if err != nil {
		return true, err
	}
	if actual != sum {
		return true, errors.New("installed file failed checksum verification")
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
