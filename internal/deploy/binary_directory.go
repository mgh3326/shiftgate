package deploy

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/mgh3326/shiftgate/internal/state"
	"golang.org/x/sys/unix"
)

// installDirectory makes the handle used by step 7 the authority for all
// subsequent filesystem operations. Its methods accept leaf names.
type installDirectory interface {
	Close() error
	Stat() (os.FileInfo, error)
	OpenFile(name string, flags int, mode uint32) (*os.File, error)
	Inode(name string) (state.BinaryInode, bool, error)
	ReferencedInode(name string) (state.BinaryInode, error)
	ReadDir(n int) ([]os.DirEntry, error)
	Readlink(name string) (string, error)
	Symlink(target, name string) error
	Rename(from, to string) error
	Publish(from, to string) error
	Remove(name string) error
	Sync() error
}

type unixInstallDirectory struct{ *os.File }

func openInstallDirectory(path string) (installDirectory, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open directory", Path: path, Err: err}
	}
	return unixInstallDirectory{os.NewFile(uintptr(fd), path)}, nil
}

func (d unixInstallDirectory) OpenFile(name string, flags int, mode uint32) (*os.File, error) {
	if !filepath.IsLocal(name) || filepath.Base(name) != name {
		return nil, fmt.Errorf("invalid install directory entry %q", name)
	}
	fd, err := unix.Openat(int(d.Fd()), name, flags|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, mode)
	if err != nil {
		return nil, &os.PathError{Op: "openat", Path: name, Err: err}
	}
	return os.NewFile(uintptr(fd), name), nil
}

func (d unixInstallDirectory) Inode(name string) (state.BinaryInode, bool, error) {
	return d.inode(name, unix.AT_SYMLINK_NOFOLLOW)
}

func (d unixInstallDirectory) ReferencedInode(name string) (state.BinaryInode, error) {
	inode, _, err := d.inode(name, 0)
	return inode, err
}

func (d unixInstallDirectory) inode(name string, flags int) (state.BinaryInode, bool, error) {
	var stat unix.Stat_t
	if err := unix.Fstatat(int(d.Fd()), name, &stat, flags); err != nil {
		return state.BinaryInode{}, false, &os.PathError{Op: "fstatat", Path: name, Err: err}
	}
	return state.BinaryInode{Dev: uint64(stat.Dev), Ino: uint64(stat.Ino)}, stat.Mode&unix.S_IFMT == unix.S_IFREG, nil
}

func (d unixInstallDirectory) Readlink(name string) (string, error) {
	// A supported target fits in a single path. A full result is truncated.
	buf := make([]byte, 4096)
	n, err := unix.Readlinkat(int(d.Fd()), name, buf)
	if err != nil {
		return "", &os.PathError{Op: "readlinkat", Path: name, Err: err}
	}
	if n == len(buf) {
		return "", fmt.Errorf("link target for %q is too long", name)
	}
	return string(buf[:n]), nil
}

func (d unixInstallDirectory) Symlink(target, name string) error {
	return unix.Symlinkat(target, int(d.Fd()), name)
}

func (d unixInstallDirectory) Rename(from, to string) error {
	fd := int(d.Fd())
	return unix.Renameat(fd, from, fd, to)
}

func (d unixInstallDirectory) Publish(from, to string) error {
	return publishBinaryFile(int(d.Fd()), from, to)
}

func (d unixInstallDirectory) Remove(name string) error {
	return unix.Unlinkat(int(d.Fd()), name, 0)
}
