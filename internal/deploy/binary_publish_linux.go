package deploy

import "golang.org/x/sys/unix"

func publishBinaryBackup(work, kept string) error {
	return unix.Renameat2(unix.AT_FDCWD, work, unix.AT_FDCWD, kept, unix.RENAME_NOREPLACE)
}
