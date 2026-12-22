//go:build windows

package fsx

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

// TestRejoinLeadsAChainWhateverTheOrder verifies Rejoin updates a chain of LinkJunctions after moving the tree
// regardless of walk order, and is idempotent on a second pass.
func TestRejoinLeadsAChainWhateverTheOrder(t *testing.T) {
	base := Resolved(t.TempDir())
	w := filepath.Join(base, "W")
	r := filepath.Join(base, "R")
	c := filepath.Join(w, "c")
	b := filepath.Join(w, "b")
	a := filepath.Join(w, "a")
	if err := os.MkdirAll(c, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := LinkJunction(c, "c", b); err != nil {
		t.Skipf("junctions unavailable: %v", err)
	}
	if err := LinkJunction(b, "b", a); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(w, r); err != nil {
		t.Fatal(err)
	}
	changed, err := Rejoin(r, w)
	if err != nil || changed != 2 {
		t.Fatalf("Rejoin(R, W) = (%d, %v), want (2, nil)", changed, err)
	}
	ra, rb, rc := filepath.Join(r, "a"), filepath.Join(r, "b"), filepath.Join(r, "c")
	if folder, _, ok := Joint(ra); !ok || !strings.EqualFold(folder, rb) {
		t.Fatalf("Joint(R\\a) = (%q, %v), want %q", folder, ok, rb)
	}
	if folder, _, ok := Joint(rb); !ok || !strings.EqualFold(folder, rc) {
		t.Fatalf("Joint(R\\b) = (%q, %v), want %q", folder, ok, rc)
	}
	if again, err := Rejoin(r, w); err != nil || again != 0 {
		t.Fatalf("second Rejoin(R, W) = (%d, %v), want (0, nil)", again, err)
	}
}

// TestRejoinFindsTheOldPlaceThroughALink verifies Rejoin updates a textless junction whose target was stored using
// the resolved path when root and was are accessed through an outer junction.
func TestRejoinFindsTheOldPlaceThroughALink(t *testing.T) {
	base := Resolved(t.TempDir())
	ice := filepath.Join(base, "D", "ice")
	oldDir := filepath.Join(ice, "old")
	newDir := filepath.Join(ice, "new")
	target := filepath.Join(oldDir, "x")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	outer := filepath.Join(base, "J")
	if err := LinkJunction(ice, "", outer); err != nil {
		t.Skipf("junctions unavailable: %v", err)
	}
	inner := filepath.Join(oldDir, "link")
	if err := LinkJunction(target, "", inner); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(oldDir, newDir); err != nil {
		t.Fatal(err)
	}
	changed, err := Rejoin(filepath.Join(outer, "new"), filepath.Join(outer, "old"))
	if err != nil || changed != 1 {
		t.Fatalf("Rejoin(J\\new, J\\old) = (%d, %v), want (1, nil)", changed, err)
	}
	want := filepath.Join(newDir, "x")
	if folder, _, ok := Joint(filepath.Join(newDir, "link")); !ok || !strings.EqualFold(folder, want) {
		t.Fatalf("Joint(new\\link) = (%q, %v), want %q", folder, ok, want)
	}
}

// TestLinkTextKeepsTheWayThroughAJunction verifies LinkText preserves intermediate junctions in the relative path
// when a textless junction's stored target lies inside root as written.
func TestLinkTextKeepsTheWayThroughAJunction(t *testing.T) {
	r := Resolved(t.TempDir())
	dirA := filepath.Join(r, "a")
	dirB := filepath.Join(r, "b")
	dirCX := filepath.Join(r, "c", "x")
	for _, d := range []string{dirA, dirB, dirCX} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	k := filepath.Join(dirB, "k")
	if err := LinkJunction(filepath.Join(r, "c"), "", k); err != nil {
		t.Skipf("junctions unavailable: %v", err)
	}
	j := filepath.Join(dirA, "j")
	if err := LinkJunction(filepath.Join(k, "x"), "", j); err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(j)
	if err != nil {
		t.Fatal(err)
	}
	got, ok := LinkText(r, j, info.Mode())
	if !ok || got != "../b/k/x" {
		t.Fatalf("LinkText(R, R\\a\\j) = (%q, %v), want (\"../b/k/x\", true)", got, ok)
	}
}

func TestJunctionContract(t *testing.T) {
	base := Resolved(t.TempDir())
	target := filepath.Join(base, "target")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, "one.txt"), []byte("hi"), 0o600); err != nil {
		t.Fatal(err)
	}
	j := filepath.Join(base, "j")
	if err := LinkJunction(target, "", j); err != nil {
		t.Skipf("junctions unavailable: %v", err)
	}
	entries, err := os.ReadDir(j)
	if err != nil || len(entries) != 1 || entries[0].Name() != "one.txt" {
		t.Fatalf("ReadDir(junction) = (%v, %v), want [one.txt]", entries, err)
	}
	if tag := reparseTag(j); tag != windows.IO_REPARSE_TAG_MOUNT_POINT {
		t.Fatalf("reparseTag(junction) = %#x, want IO_REPARSE_TAG_MOUNT_POINT", tag)
	}

	// File target fails and leaves nothing behind.
	fileTarget := filepath.Join(base, "plain.txt")
	if err := os.WriteFile(fileTarget, []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
	badFile := filepath.Join(base, "bad-file")
	if err := LinkJunction(fileTarget, "", badFile); err == nil {
		t.Fatal("Junction to a regular file succeeded")
	}
	if _, err := os.Lstat(badFile); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("leftover entry at %s after file-target failure: %v", badFile, err)
	}

	// Missing target fails and leaves nothing behind.
	badMissing := filepath.Join(base, "bad-missing")
	if err := LinkJunction(filepath.Join(base, "missing"), "", badMissing); err == nil {
		t.Fatal("Junction to a missing target succeeded")
	}
	if _, err := os.Lstat(badMissing); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("leftover entry at %s after missing-target failure: %v", badMissing, err)
	}

	// Existing destination fails without removing the existing entry.
	existing := filepath.Join(base, "existing")
	if err := os.WriteFile(existing, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := LinkJunction(target, "", existing); err == nil {
		t.Fatal("Junction over an existing path succeeded")
	}
	if got, err := os.ReadFile(existing); err != nil || !bytes.Equal(got, []byte("keep")) {
		t.Fatalf("existing file altered after failed Junction: %q, %v", got, err)
	}

	// UNC target fails with ErrUnsupported and leaves nothing behind.
	badUNC := filepath.Join(base, "bad-unc")
	if err := LinkJunction(`\\server\share\dir`, "", badUNC); !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("LinkJunction(UNC) = %v, want ErrUnsupported", err)
	}
	if _, err := os.Lstat(badUNC); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("leftover entry at %s after UNC failure: %v", badUNC, err)
	}
}

func TestLinkJunctionAndJoint(t *testing.T) {
	root := Resolved(t.TempDir())
	inner := filepath.Join(root, "inner")
	if err := os.MkdirAll(inner, 0o755); err != nil {
		t.Fatal(err)
	}
	lj := filepath.Join(root, "lj")
	if err := LinkJunction(inner, "inner", lj); err != nil {
		t.Skipf("junctions unavailable: %v", err)
	}
	folder, text, ok := Joint(lj)
	if !ok || !strings.EqualFold(folder, inner) || text != "inner" {
		t.Fatalf("Joint(LinkJunction) = (%q, %q, %v), want (%q, \"inner\", true)", folder, text, ok, inner)
	}

	plain := filepath.Join(root, "plain")
	if err := LinkJunction(inner, "", plain); err != nil {
		t.Fatal(err)
	}
	folder, text, ok = Joint(plain)
	if !ok || !strings.EqualFold(folder, inner) || text != "" {
		t.Fatalf("Joint(Junction) = (%q, %q, %v), want (%q, \"\", true)", folder, text, ok, inner)
	}

	for i, rooted := range []string{`C:\x`, `\x`, `/x`} {
		at := filepath.Join(root, "rooted-"+string(rune('a'+i)))
		if err := LinkJunction(inner, rooted, at); err != nil {
			t.Fatal(err)
		}
		_, kept, ok := Joint(at)
		if !ok || kept != "" {
			t.Fatalf("LinkJunction with rooted text %q kept %q (ok=%v), want empty", rooted, kept, ok)
		}
	}
}

func TestRejoinByText(t *testing.T) {
	base := Resolved(t.TempDir())
	root := filepath.Join(base, "root")
	moved := filepath.Join(base, "moved")
	inner := filepath.Join(root, "inner")
	if err := os.MkdirAll(inner, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(inner, "data.txt"), []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := LinkJunction(inner, "inner", filepath.Join(root, "j")); err != nil {
		t.Skipf("junctions unavailable: %v", err)
	}
	if err := os.Rename(root, moved); err != nil {
		t.Fatal(err)
	}
	if _, err := os.ReadFile(filepath.Join(moved, "j", "data.txt")); err == nil {
		t.Fatal("reading through stale moved junction succeeded before Rejoin")
	}
	changed, err := Rejoin(moved, "")
	if err != nil || changed != 1 {
		t.Fatalf("Rejoin(moved, \"\") = (%d, %v), want (1, nil)", changed, err)
	}
	got, err := os.ReadFile(filepath.Join(moved, "j", "data.txt"))
	if err != nil || string(got) != "hello" {
		t.Fatalf("ReadFile after Rejoin = (%q, %v), want \"hello\"", got, err)
	}
	if again, err := Rejoin(moved, ""); err != nil || again != 0 {
		t.Fatalf("second Rejoin(moved, \"\") = (%d, %v), want (0, nil)", again, err)
	}
}

func TestRejoinByPrefix(t *testing.T) {
	base := Resolved(t.TempDir())
	root := filepath.Join(base, "root")
	moved := filepath.Join(base, "moved")
	inner := filepath.Join(root, "inner")
	outside := filepath.Join(base, "outside")
	for _, dir := range []string{inner, outside} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := LinkJunction(inner, "", filepath.Join(root, "j")); err != nil {
		t.Skipf("junctions unavailable: %v", err)
	}
	if err := LinkJunction(outside, "", filepath.Join(root, "out")); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(root, moved); err != nil {
		t.Fatal(err)
	}
	if changed, err := Rejoin(moved, ""); err != nil || changed != 0 {
		t.Fatalf("Rejoin(moved, \"\") on textless junction = (%d, %v), want (0, nil)", changed, err)
	}
	if folder, _, ok := Joint(filepath.Join(moved, "out")); !ok || !strings.EqualFold(folder, outside) {
		t.Fatalf("outside junction changed after empty-prefix Rejoin: %q, %v", folder, ok)
	}
	changed, err := Rejoin(moved, root)
	if err != nil || changed != 1 {
		t.Fatalf("Rejoin(moved, root) = (%d, %v), want (1, nil)", changed, err)
	}
	wantInner := filepath.Join(moved, "inner")
	if folder, _, ok := Joint(filepath.Join(moved, "j")); !ok || !strings.EqualFold(folder, wantInner) {
		t.Fatalf("Joint(moved\\j) = (%q, %v), want %q", folder, ok, wantInner)
	}
	if folder, _, ok := Joint(filepath.Join(moved, "out")); !ok || !strings.EqualFold(folder, outside) {
		t.Fatalf("outside junction changed after Rejoin(moved, root): %q, %v", folder, ok)
	}
}

func TestLinkTextWindows(t *testing.T) {
	base := Resolved(t.TempDir())
	root := filepath.Join(base, "root")
	moved := filepath.Join(base, "moved")
	inner := filepath.Join(root, "sub", "inner")
	outside := filepath.Join(base, "outside")
	for _, dir := range []string{inner, outside} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// Regular file returns ok=false.
	reg := filepath.Join(root, "plain.txt")
	if err := os.WriteFile(reg, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Lstat(reg); err != nil {
		t.Fatal(err)
	} else if _, ok := LinkText(root, reg, info.Mode()); ok {
		t.Fatal("LinkText returned ok=true for regular file")
	}

	// Symlink text returns forward slashes when symlinks are permitted.
	sym := filepath.Join(root, "sym")
	if err := os.Symlink(`sub\inner`, sym); err == nil {
		info, err := os.Lstat(sym)
		if err != nil {
			t.Fatal(err)
		}
		if got, ok := LinkText(root, sym, info.Mode()); !ok || got != "sub/inner" {
			t.Fatalf("LinkText(symlink) = (%q, %v), want (\"sub/inner\", true)", got, ok)
		}
	}

	// Junction without text inside root returns relative path; outside root returns full path.
	insideJ := filepath.Join(root, "inside")
	if err := LinkJunction(inner, "", insideJ); err != nil {
		t.Skipf("junctions unavailable: %v", err)
	}
	if info, err := os.Lstat(insideJ); err != nil {
		t.Fatal(err)
	} else if got, ok := LinkText(root, insideJ, info.Mode()); !ok || got != "sub/inner" {
		t.Fatalf("LinkText(inside junction) = (%q, %v), want (\"sub/inner\", true)", got, ok)
	}

	outsideJ := filepath.Join(root, "outside")
	if err := LinkJunction(outside, "", outsideJ); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Lstat(outsideJ); err != nil {
		t.Fatal(err)
	} else if got, ok := LinkText(root, outsideJ, info.Mode()); !ok || !strings.EqualFold(got, filepath.ToSlash(outside)) {
		t.Fatalf("LinkText(outside junction) = (%q, %v), want (%q, true)", got, ok, filepath.ToSlash(outside))
	}

	// Junction with kept text returns its text even after the tree moves and it becomes stale.
	keptJ := filepath.Join(root, "kept")
	if err := LinkJunction(inner, "sub/inner", keptJ); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(root, moved); err != nil {
		t.Fatal(err)
	}
	staleJ := filepath.Join(moved, "kept")
	info, err := os.Lstat(staleJ)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := LinkText(moved, staleJ, info.Mode()); !ok || got != "sub/inner" {
		t.Fatalf("LinkText(stale LinkJunction) = (%q, %v), want (\"sub/inner\", true)", got, ok)
	}
}
