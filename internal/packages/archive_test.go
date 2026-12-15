package packages

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type archiveEntry struct {
	name string
	kind byte // tar.TypeReg, tar.TypeDir, tar.TypeSymlink, tar.TypeLink
	body string
	link string
	mode int64
}

func writeTarArchive(t *testing.T, entries []archiveEntry) string {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, e := range entries {
		mode := e.mode
		if mode == 0 {
			switch e.kind {
			case tar.TypeDir:
				mode = 0o755
			case tar.TypeSymlink:
				mode = 0o777
			default:
				mode = 0o644
			}
		}
		h := &tar.Header{
			Name:     e.name,
			Typeflag: e.kind,
			Mode:     mode,
			Linkname: e.link,
		}
		if e.kind == tar.TypeReg {
			h.Size = int64(len(e.body))
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if e.kind == tar.TypeReg {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "test.tar")
	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func writeZipArchive(t *testing.T, entries []archiveEntry) string {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, e := range entries {
		h := &zip.FileHeader{
			Name:   e.name,
			Method: zip.Deflate,
		}
		switch e.kind {
		case tar.TypeDir:
			if !strings.HasSuffix(h.Name, "/") {
				h.Name += "/"
			}
			h.SetMode(fs.ModeDir | 0o755)
		case tar.TypeSymlink:
			h.SetMode(fs.ModeSymlink | 0o777)
		default:
			mode := fs.FileMode(0o644)
			if e.mode != 0 {
				mode = fs.FileMode(e.mode)
			}
			h.SetMode(mode)
		}
		w, err := zw.CreateHeader(h)
		if err != nil {
			t.Fatal(err)
		}
		switch e.kind {
		case tar.TypeReg:
			if _, err := w.Write([]byte(e.body)); err != nil {
				t.Fatal(err)
			}
		case tar.TypeSymlink:
			if _, err := w.Write([]byte(e.link)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "test.zip")
	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func refuseSymlinks(t *testing.T) {
	t.Helper()
	prev := makeSymlink
	makeSymlink = func(oldname, newname string) error {
		return &os.LinkError{Op: "symlink", Old: oldname, New: newname, Err: fs.ErrPermission}
	}
	t.Cleanup(func() { makeSymlink = prev })
}

func requireHostSymlinks(t *testing.T) {
	t.Helper()
	probe := t.TempDir()
	if err := os.Symlink("target", filepath.Join(probe, "link")); err != nil {
		t.Skipf("host cannot create symlinks: %v", err)
	}
}

func TestExtractRefusesRootedLinkTargets(t *testing.T) {
	cases := []struct {
		name    string
		build   func(t *testing.T) string
		member  string
		destRel string
	}{
		{
			name: "tar symlink backslash rooted",
			build: func(t *testing.T) string {
				return writeTarArchive(t, []archiveEntry{{name: "badlink", kind: tar.TypeSymlink, link: `\x`}})
			},
			member:  "badlink",
			destRel: "badlink",
		},
		{
			name: "tar symlink slash rooted",
			build: func(t *testing.T) string {
				return writeTarArchive(t, []archiveEntry{{name: "badslash", kind: tar.TypeSymlink, link: "/x"}})
			},
			member:  "badslash",
			destRel: "badslash",
		},
		{
			name: "tar hard link backslash rooted",
			build: func(t *testing.T) string {
				return writeTarArchive(t, []archiveEntry{{name: "badhard", kind: tar.TypeLink, link: `\x`}})
			},
			member:  "badhard",
			destRel: "badhard",
		},
		{
			name: "zip symlink backslash rooted",
			build: func(t *testing.T) string {
				return writeZipArchive(t, []archiveEntry{{name: "badzip", kind: tar.TypeSymlink, link: `\x`}})
			},
			member:  "badzip",
			destRel: "badzip",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dest := filepath.Join(t.TempDir(), "out")
			err := Extract(tc.build(t), dest)
			unsafe, ok := errors.AsType[*UnsafeMember](err)
			if !ok || unsafe.Reason != "is a link to an absolute path" {
				t.Fatalf("Extract(%s) = %v, want *UnsafeMember with absolute path reason", tc.name, err)
			}
			if _, statErr := os.Lstat(filepath.Join(dest, tc.destRel)); !errors.Is(statErr, fs.ErrNotExist) {
				t.Fatalf("member path %s was left behind (%v)", tc.destRel, statErr)
			}
		})
	}
}

func TestExtractFallbackWhenSymlinksAreRefused(t *testing.T) {
	builders := []struct {
		name  string
		build func(t *testing.T, entries []archiveEntry) string
	}{
		{"tar", writeTarArchive},
		{"zip", writeZipArchive},
	}

	for _, fmtCase := range builders {
		t.Run(fmtCase.name, func(t *testing.T) {
			refuseSymlinks(t)

			// Chained file symlinks in both archive orders end as three files with matching bytes (and same inode where hard links exist).
			for _, order := range []struct {
				name    string
				entries []archiveEntry
			}{
				{
					name: "chain links before target",
					entries: []archiveEntry{
						{name: "lib/libfoo.so", kind: tar.TypeSymlink, link: "libfoo.so.1"},
						{name: "lib/libfoo.so.1", kind: tar.TypeSymlink, link: "libfoo.so.1.2.3"},
						{name: "lib/libfoo.so.1.2.3", kind: tar.TypeReg, body: "shared-library-bytes"},
					},
				},
				{
					name: "chain target before links",
					entries: []archiveEntry{
						{name: "lib/libfoo.so.1.2.3", kind: tar.TypeReg, body: "shared-library-bytes"},
						{name: "lib/libfoo.so.1", kind: tar.TypeSymlink, link: "libfoo.so.1.2.3"},
						{name: "lib/libfoo.so", kind: tar.TypeSymlink, link: "libfoo.so.1"},
					},
				},
			} {
				t.Run(order.name, func(t *testing.T) {
					dest := filepath.Join(t.TempDir(), "out")
					if err := Extract(fmtCase.build(t, order.entries), dest); err != nil {
						t.Fatalf("Extract: %v", err)
					}
					basePath := filepath.Join(dest, "lib", "libfoo.so.1.2.3")
					baseInfo, err := os.Lstat(basePath)
					if err != nil {
						t.Fatal(err)
					}
					// Check whether hard links work in this temp directory.
					probeHard := filepath.Join(t.TempDir(), "hardcheck")
					hardWorks := os.Link(basePath, probeHard) == nil

					for _, rel := range []string{"lib/libfoo.so", "lib/libfoo.so.1", "lib/libfoo.so.1.2.3"} {
						p := filepath.Join(dest, filepath.FromSlash(rel))
						got, err := os.ReadFile(p)
						if err != nil || string(got) != "shared-library-bytes" {
							t.Fatalf("read %s = (%q, %v), want shared-library-bytes", rel, got, err)
						}
						info, err := os.Lstat(p)
						if err != nil || !info.Mode().IsRegular() {
							t.Fatalf("Lstat(%s) = (%v, %v), want regular file", rel, info, err)
						}
						if hardWorks && !os.SameFile(baseInfo, info) {
							t.Errorf("%s is not hard-linked to %s", rel, basePath)
						}
					}
				})
			}

			// Directory symlink lib64 -> lib copies all files, waiting for any pending link inside lib.
			t.Run("folder link mirrors contents after pending inner link", func(t *testing.T) {
				dest := filepath.Join(t.TempDir(), "out")
				entries := []archiveEntry{
					{name: "lib64", kind: tar.TypeSymlink, link: "lib"},
					{name: "lib/alias.txt", kind: tar.TypeSymlink, link: "real.txt"},
					{name: "lib/real.txt", kind: tar.TypeReg, body: "library-data"},
					{name: "lib/sub/nested.txt", kind: tar.TypeReg, body: "nested-data"},
				}
				if err := Extract(fmtCase.build(t, entries), dest); err != nil {
					t.Fatalf("Extract: %v", err)
				}
				for rel, want := range map[string]string{
					"lib64/real.txt":       "library-data",
					"lib64/alias.txt":      "library-data",
					"lib64/sub/nested.txt": "nested-data",
				} {
					got, err := os.ReadFile(filepath.Join(dest, filepath.FromSlash(rel)))
					if err != nil || string(got) != want {
						t.Fatalf("read %s = (%q, %v), want %q", rel, got, err, want)
					}
				}
			})

			// Ancestor self-link, dangling link, and link cycle are all dropped cleanly without error.
			t.Run("ancestor dangling and cycle links are left out", func(t *testing.T) {
				dest := filepath.Join(t.TempDir(), "out")
				entries := []archiveEntry{
					{name: "a/keep.txt", kind: tar.TypeReg, body: "ok"},
					{name: "a/self", kind: tar.TypeSymlink, link: ".."},
					{name: "dangling", kind: tar.TypeSymlink, link: "nowhere"},
					{name: "ring-a", kind: tar.TypeSymlink, link: "ring-b"},
					{name: "ring-b", kind: tar.TypeSymlink, link: "ring-a"},
				}
				if err := Extract(fmtCase.build(t, entries), dest); err != nil {
					t.Fatalf("Extract: %v", err)
				}
				for _, omitted := range []string{"a/self", "dangling", "ring-a", "ring-b"} {
					if _, err := os.Lstat(filepath.Join(dest, filepath.FromSlash(omitted))); !errors.Is(err, fs.ErrNotExist) {
						t.Errorf("expected %s to be omitted, Lstat returned %v", omitted, err)
					}
				}
				if got, err := os.ReadFile(filepath.Join(dest, "a", "keep.txt")); err != nil || string(got) != "ok" {
					t.Fatalf("a/keep.txt = (%q, %v), want ok", got, err)
				}
			})

			// Fallback copies/links count against the extraction budget and fail with the free-space message when exceeded.
			t.Run("fallback copies count against disk budget", func(t *testing.T) {
				prevDisk := diskSpace
				diskSpace = func(string) (int64, int64, bool) { return 400, 400, true }
				t.Cleanup(func() { diskSpace = prevDisk })

				dest := filepath.Join(t.TempDir(), "out")
				entries := []archiveEntry{
					{name: "payload.bin", kind: tar.TypeReg, body: strings.Repeat("x", 300)},
					{name: "alias.bin", kind: tar.TypeSymlink, link: "payload.bin"},
				}
				err := Extract(fmtCase.build(t, entries), dest)
				if err == nil || !strings.Contains(err.Error(), "free on the disk holding") {
					t.Fatalf("Extract with tiny budget = %v, want free-space error", err)
				}
			})
		})
	}
}

func TestExtractConfinementWithWorkingSymlinks(t *testing.T) {
	requireHostSymlinks(t)

	builders := []struct {
		name  string
		build func(t *testing.T, entries []archiveEntry) string
	}{
		{"tar", writeTarArchive},
		{"zip", writeZipArchive},
	}

	for _, fmtCase := range builders {
		t.Run(fmtCase.name, func(t *testing.T) {
			// m -> . followed by x -> m/../y escapes through m; in reverse order with y present, x is placed first and caught by the final pass.
			for _, tc := range []struct {
				name    string
				entries []archiveEntry
			}{
				{
					name: "m before x",
					entries: []archiveEntry{
						{name: "y", kind: tar.TypeReg, body: "decoy"},
						{name: "m", kind: tar.TypeSymlink, link: "."},
						{name: "x", kind: tar.TypeSymlink, link: "m/../y"},
					},
				},
				{
					name: "x before m caught by final pass",
					entries: []archiveEntry{
						{name: "y", kind: tar.TypeReg, body: "decoy"},
						{name: "x", kind: tar.TypeSymlink, link: "m/../y"},
						{name: "m", kind: tar.TypeSymlink, link: "."},
					},
				},
			} {
				t.Run(tc.name, func(t *testing.T) {
					dest := filepath.Join(t.TempDir(), "out")
					err := Extract(fmtCase.build(t, tc.entries), dest)
					unsafe, ok := errors.AsType[*UnsafeMember](err)
					if !ok || unsafe.Reason != "would link outside the destination" {
						t.Fatalf("Extract(%s) = %v, want *UnsafeMember escape refusal", tc.name, err)
					}
					if _, statErr := os.Lstat(filepath.Join(dest, "x")); !errors.Is(statErr, fs.ErrNotExist) {
						t.Fatalf("escaping link x was left behind (%v)", statErr)
					}
				})
			}

			// Dangling symbolic links are still created when symlinks work.
			t.Run("dangling symlink is created", func(t *testing.T) {
				dest := filepath.Join(t.TempDir(), "out")
				entries := []archiveEntry{
					{name: "dangling", kind: tar.TypeSymlink, link: "not-here"},
				}
				if err := Extract(fmtCase.build(t, entries), dest); err != nil {
					t.Fatalf("Extract: %v", err)
				}
				got, err := os.Readlink(filepath.Join(dest, "dangling"))
				if err != nil || got != "not-here" {
					t.Fatalf("Readlink(dangling) = (%q, %v), want not-here", got, err)
				}
			})
		})
	}

	// Tar hard link to a symlink produces a regular file with the resolved target's bytes, never a symlink.
	t.Run("tar hard link to symlink copies target file bytes", func(t *testing.T) {
		dest := filepath.Join(t.TempDir(), "out")
		entries := []archiveEntry{
			{name: "x", kind: tar.TypeReg, body: "secret-content"},
			{name: "d1/d2/s", kind: tar.TypeSymlink, link: "../../x"},
			{name: "c", kind: tar.TypeLink, link: "d1/d2/s"},
		}
		if err := Extract(writeTarArchive(t, entries), dest); err != nil {
			t.Fatalf("Extract: %v", err)
		}
		cPath := filepath.Join(dest, "c")
		info, err := os.Lstat(cPath)
		if err != nil || !info.Mode().IsRegular() || info.Mode()&fs.ModeSymlink != 0 {
			t.Fatalf("Lstat(c) = (%v, %v), want regular file", info, err)
		}
		got, err := os.ReadFile(cPath)
		if err != nil || string(got) != "secret-content" {
			t.Fatalf("ReadFile(c) = (%q, %v), want secret-content", got, err)
		}
	})

	// Tar hard link targeting a directory is refused.
	t.Run("tar hard link to directory is refused", func(t *testing.T) {
		dest := filepath.Join(t.TempDir(), "out")
		entries := []archiveEntry{
			{name: "folder/", kind: tar.TypeDir},
			{name: "harddir", kind: tar.TypeLink, link: "folder"},
		}
		err := Extract(writeTarArchive(t, entries), dest)
		unsafe, ok := errors.AsType[*UnsafeMember](err)
		if !ok || unsafe.Reason != "is a hard link to something that is not a file" {
			t.Fatalf("Extract hard link to dir = %v, want *UnsafeMember non-file hard link refusal", err)
		}
	})
}
