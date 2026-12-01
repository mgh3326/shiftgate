//go:build !linux

package deploy

import "os"

func publishBinaryBackup(work, kept string) error {
	if err := os.Link(work, kept); err != nil {
		return err
	}
	return os.Remove(work)
}
