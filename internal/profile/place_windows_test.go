//go:build windows

package profile

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

func buildProfileTarGz(t *testing.T, entries []tar.Header, bodies map[string][]byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(zw)
	for _, h := range entries {
		hdr := h
		data := bodies[h.Name]
		if hdr.Typeflag == tar.TypeReg {
			hdr.Size = int64(len(data))
			if hdr.Mode == 0 {
				hdr.Mode = 0o600
			}
		} else if hdr.Mode == 0 {
			hdr.Mode = 0o755
		}
		if err := tw.WriteHeader(&hdr); err != nil {
			t.Fatal(err)
		}
		if len(data) > 0 {
			if _, err := tw.Write(data); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestJointsMoveWindows(t *testing.T) {
	_, cfg, _ := profilesIn(t)
	oldDir := cfg.ProfileDir("work")
	newDir := cfg.ProfileDir("job")
	inner := filepath.Join(oldDir, "inner")
	if err := os.MkdirAll(inner, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := fsx.LinkJunction(inner, "inner", filepath.Join(oldDir, "j")); err != nil {
		t.Skipf("junctions unavailable: %v", err)
	}
	if err := os.Rename(oldDir, newDir); err != nil {
		t.Fatal(err)
	}
	lines, err := (joints{cfg}).Move("work", "job")
	if err != nil || len(lines) != 1 {
		t.Fatalf("joints.Move = (%v, %v), want 1 line and nil error", lines, err)
	}
	want := fsx.Resolved(filepath.Join(newDir, "inner"))
	if folder, _, ok := fsx.Joint(filepath.Join(newDir, "j")); !ok || !strings.EqualFold(fsx.Resolved(folder), want) {
		t.Fatalf("Joint after Move = (%q, %v), want %q", folder, ok, want)
	}
}

func TestRejoinOnMovedHomeWindows(t *testing.T) {
	p, cfg, _ := profilesIn(t)
	root := fsx.Resolved(cfg.Dir())
	inner := filepath.Join(root, "profiles", "work", "inner")
	if err := os.MkdirAll(inner, 0o755); err != nil {
		t.Fatal(err)
	}
	// Make a junction whose stored target points to a stale old root, while keeping its relative text.
	stale := filepath.Join(t.TempDir(), "old-home")
	staleInner := filepath.Join(stale, "profiles", "work", "inner")
	if err := os.MkdirAll(staleInner, 0o755); err != nil {
		t.Fatal(err)
	}
	j := filepath.Join(root, "profiles", "work", "j")
	if err := fsx.LinkJunction(staleInner, "inner", j); err != nil {
		t.Skipf("junctions unavailable: %v", err)
	}
	record := filepath.Join(root, locationRecord)
	if err := os.WriteFile(record, []byte(stale+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	p.rejoin(t.Context())

	if folder, _, ok := fsx.Joint(j); !ok || !strings.EqualFold(folder, inner) {
		t.Fatalf("Joint after rejoin = (%q, %v), want %q", folder, ok, inner)
	}
	loc, err := os.ReadFile(record)
	if err != nil || !strings.EqualFold(strings.TrimSpace(string(loc)), root) {
		t.Fatalf("location record = (%q, %v), want %q", strings.TrimSpace(string(loc)), err, root)
	}

	// With a matching location file, rejoin does not walk the home so an intentionally stale junction stays stale.
	j2 := filepath.Join(root, "profiles", "work", "j2")
	if err := fsx.LinkJunction(staleInner, "inner", j2); err != nil {
		t.Fatal(err)
	}
	p.rejoin(t.Context())
	if folder, _, ok := fsx.Joint(j2); !ok || !strings.EqualFold(folder, staleInner) {
		t.Fatalf("matching location file walked junctions: Joint(j2) = (%q, %v), want %q", folder, ok, staleInner)
	}
}

func TestCopyTreeWithJunctionWindows(t *testing.T) {
	src := fsx.Resolved(t.TempDir())
	dst := filepath.Join(fsx.Resolved(t.TempDir()), "copy")
	sub := filepath.Join(src, "folder")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "in.txt"), []byte("inside"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := fsx.LinkJunction(sub, "folder", filepath.Join(src, "j")); err != nil {
		t.Skipf("junctions unavailable: %v", err)
	}
	if err := copyTree(src, dst, func(string, fs.DirEntry) bool { return false }); err != nil {
		t.Fatal(err)
	}
	copiedJ := filepath.Join(dst, "j")
	info, err := os.Lstat(copiedJ)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&fs.ModeSymlink == 0 {
		if folder, text, ok := fsx.Joint(copiedJ); !ok || !strings.EqualFold(folder, filepath.Join(dst, "folder")) || text != "folder" {
			t.Fatalf("copied junction = (%q, %q, %v), want folder under dst", folder, text, ok)
		}
	}
	if got, err := os.ReadFile(filepath.Join(copiedJ, "in.txt")); err != nil || string(got) != "inside" {
		t.Fatalf("reading through copied junction = (%q, %v), want \"inside\"", got, err)
	}
}

func TestExportImportAndUnpackJunctionsWindows(t *testing.T) {
	p, cfg, _ := profilesIn(t)
	workDir := cfg.ProfileDir("work")
	target := filepath.Join(workDir, "sub", "data")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, "a.txt"), []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := fsx.LinkJunction(target, `sub\data`, filepath.Join(workDir, "link")); err != nil {
		t.Skipf("junctions unavailable: %v", err)
	}
	archive, _, err := p.Export("work")
	if err != nil {
		t.Fatal(err)
	}
	zr, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(zr)
	foundLink := false
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if hdr.Name == "work/link" {
			if hdr.Typeflag != tar.TypeSymlink || hdr.Linkname != "sub/data" {
				t.Fatalf("exported junction header = (type=%v link=%q), want TypeSymlink \"sub/data\"", hdr.Typeflag, hdr.Linkname)
			}
			foundLink = true
		}
	}
	if !foundLink {
		t.Fatal("exported archive missing work/link")
	}

	importedDir, err := p.Import(t.Context(), archive, "imported", nil)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(importedDir, "link", "a.txt")); err != nil || string(got) != "hello" {
		t.Fatalf("reading imported link = (%q, %v), want \"hello\"", got, err)
	}

	// unpack refuses links that point outside the top-level profile directory.
	escaping := buildProfileTarGz(t, []tar.Header{
		{Name: "evil/", Typeflag: tar.TypeDir},
		{Name: "evil/out", Typeflag: tar.TypeSymlink, Linkname: "../../outside"},
	}, nil)
	if _, err := unpack(escaping, t.TempDir()); err == nil || !strings.Contains(err.Error(), "points outside the archive") {
		t.Fatalf("unpack(escaping link) = %v, want points outside the archive", err)
	}

	// When os.Symlink is refused, unpack stands junctions for folders, copies for files, and omits dangling links.
	probe := filepath.Join(t.TempDir(), "probe")
	if err := os.Symlink("x", probe); err == nil {
		_ = os.Remove(probe)
		return
	} else if !fsx.LinkRefused(err) {
		t.Skipf("unexpected symlink error: %v", err)
	}
	packed := buildProfileTarGz(t, []tar.Header{
		{Name: "prof/", Typeflag: tar.TypeDir},
		{Name: "prof/sub/", Typeflag: tar.TypeDir},
		{Name: "prof/sub/inner.txt", Typeflag: tar.TypeReg},
		{Name: "prof/file.txt", Typeflag: tar.TypeReg},
		{Name: "prof/dir-link", Typeflag: tar.TypeSymlink, Linkname: "sub"},
		{Name: "prof/file-link", Typeflag: tar.TypeSymlink, Linkname: "file.txt"},
		{Name: "prof/dangling", Typeflag: tar.TypeSymlink, Linkname: "nowhere"},
	}, map[string][]byte{
		"prof/sub/inner.txt": []byte("inner"),
		"prof/file.txt":      []byte("file"),
	})
	dest := t.TempDir()
	if _, err := unpack(packed, dest); err != nil {
		t.Fatalf("unpack fallback failed: %v", err)
	}
	if _, text, ok := fsx.Joint(filepath.Join(dest, "prof", "dir-link")); !ok || text != "sub" {
		t.Fatalf("dir-link was not stood as junction with kept text \"sub\" (ok=%v text=%q)", ok, text)
	}
	if got, err := os.ReadFile(filepath.Join(dest, "prof", "file-link")); err != nil || string(got) != "file" {
		t.Fatalf("file-link copy = (%q, %v), want \"file\"", got, err)
	}
	if fsx.Lexists(filepath.Join(dest, "prof", "dangling")) {
		t.Fatal("dangling link should have been omitted when symlinks are refused")
	}
}

func TestRefuseLinksRejectsJunctionWindows(t *testing.T) {
	staged := fsx.Resolved(t.TempDir())
	target := filepath.Join(staged, "target")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	j := filepath.Join(staged, "j")
	if err := fsx.LinkJunction(target, "", j); err != nil {
		t.Skipf("junctions unavailable: %v", err)
	}
	if err := refuseLinks(staged); err == nil || !strings.Contains(err.Error(), "junctions") {
		t.Fatalf("refuseLinks = %v, want error naming junctions", err)
	}
	if err := refuseLink(j); err == nil || !strings.Contains(err.Error(), "is a junction") {
		t.Fatalf("refuseLink = %v, want error naming is a junction", err)
	}
}
