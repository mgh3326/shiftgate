package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBinaryDirectoryIdentity(t *testing.T) {
	aDir, bDir := t.TempDir(), t.TempDir()
	aInfo, err := os.Stat(aDir)
	if err != nil {
		t.Fatal(err)
	}
	bInfo, err := os.Stat(bDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		dir   string
		alias os.FileInfo
		share bool
	}{
		{"same inode", bDir, aInfo, true},
		{"different inodes", bDir, bInfo, false},
		{"missing different path", bDir, nil, false},
		{"missing same path", aDir, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			binaries := []*Binary{
				{Name: "link", Layout: BinaryLayout{Symlink: &BinarySymlink{Dir: aDir, Link: "current"}}},
				{Name: "file", Layout: BinaryLayout{File: filepath.Join(tc.dir, "executable")}},
			}
			stat := func(path string) (os.FileInfo, error) {
				if path == tc.dir {
					if tc.alias == nil {
						return nil, os.ErrNotExist
					}
					return tc.alias, nil
				}
				if path == aDir {
					return aInfo, nil
				}
				t.Fatalf("unexpected path checked: %s", path)
				return nil, nil
			}
			var messages []string
			validateBinaryPaths(binaries, stat, func(format string, args ...any) {
				messages = append(messages, fmt.Sprintf(format, args...))
			})
			if tc.share {
				if len(messages) != 1 || !strings.Contains(messages[0], "a symlink-layout dir belongs to one binary") {
					t.Fatalf("shared directory errors = %q", messages)
				}
			} else if len(messages) != 0 {
				t.Fatalf("independent directory errors = %q", messages)
			}
		})
	}
}
