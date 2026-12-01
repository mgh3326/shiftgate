//go:build !linux

package deploy

import "golang.org/x/sys/unix"

func publishBinaryFile(fd int, work, dest string) error {
	if err := unix.Linkat(fd, work, fd, dest, 0); err != nil {
		return err
	}
	return unix.Unlinkat(fd, work, 0)
}
