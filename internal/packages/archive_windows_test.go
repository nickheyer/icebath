//go:build windows

package packages

import (
	"archive/tar"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

func TestExtractRefusesWindowsRootedLinkTargets(t *testing.T) {
	for _, target := range []string{"/x", "C:x"} {
		for _, tc := range []struct {
			name  string
			build func(t *testing.T) string
		}{
			{
				name: "tar symlink " + target,
				build: func(t *testing.T) string {
					return writeTarArchive(t, []archiveEntry{{name: "badlink", kind: tar.TypeSymlink, link: target}})
				},
			},
			{
				name: "tar hard link " + target,
				build: func(t *testing.T) string {
					return writeTarArchive(t, []archiveEntry{{name: "badlink", kind: tar.TypeLink, link: target}})
				},
			},
			{
				name: "zip symlink " + target,
				build: func(t *testing.T) string {
					return writeZipArchive(t, []archiveEntry{{name: "badlink", kind: tar.TypeSymlink, link: target}})
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				dest := filepath.Join(t.TempDir(), "out")
				err := Extract(tc.build(t), dest)
				unsafe, ok := errors.AsType[*UnsafeMember](err)
				if !ok || unsafe.Reason != "is a link to an absolute path" {
					t.Fatalf("Extract(%s) = %v, want *UnsafeMember with absolute path reason", tc.name, err)
				}
				if _, statErr := os.Lstat(filepath.Join(dest, "badlink")); !errors.Is(statErr, fs.ErrNotExist) {
					t.Fatalf("member path badlink was left behind (%v)", statErr)
				}
			})
		}
	}
}

func TestExtractWindowsChainedDirectorySymlink(t *testing.T) {
	requireHostSymlinks(t)

	for _, fmtCase := range []struct {
		name  string
		build func(t *testing.T, entries []archiveEntry) string
	}{
		{"tar", writeTarArchive},
		{"zip", writeZipArchive},
	} {
		t.Run(fmtCase.name, func(t *testing.T) {
			dest := filepath.Join(t.TempDir(), "out")
			// outer -> mid comes before mid -> real, so outer must wait until mid is created to know it targets a directory.
			entries := []archiveEntry{
				{name: "real/inside.txt", kind: tar.TypeReg, body: "through-dir-link"},
				{name: "outer", kind: tar.TypeSymlink, link: "mid"},
				{name: "mid", kind: tar.TypeSymlink, link: "real"},
			}
			if err := Extract(fmtCase.build(t, entries), dest); err != nil {
				t.Fatalf("Extract: %v", err)
			}
			dirEntries, err := os.ReadDir(filepath.Join(dest, "outer"))
			if err != nil || len(dirEntries) != 1 || dirEntries[0].Name() != "inside.txt" {
				t.Fatalf("ReadDir(outer) = (%v, %v), want [inside.txt]", dirEntries, err)
			}
			got, err := os.ReadFile(filepath.Join(dest, "outer", "inside.txt"))
			if err != nil || string(got) != "through-dir-link" {
				t.Fatalf("ReadFile(outer/inside.txt) = (%q, %v), want through-dir-link", got, err)
			}
		})
	}
}
