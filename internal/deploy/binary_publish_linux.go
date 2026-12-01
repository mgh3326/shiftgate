package deploy

import "golang.org/x/sys/unix"

func publishBinaryFile(fd int, work, dest string) error {
	return unix.Renameat2(fd, work, fd, dest, unix.RENAME_NOREPLACE)
}
