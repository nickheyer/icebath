package fsx

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// TestLeadsClimbsFromWhereALinkLeads verifies Unix link resolution semantics: ".." after a link climbs from the link's
// target directory, dangling link chains are still followed by their stored target, and cycles return ok == false.
func TestLeadsClimbsFromWhereALinkLeads(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix symlink resolution semantics")
	}
	root := Resolved(t.TempDir())
	part := filepath.Join(root, "part")
	st := filepath.Join(part, "s", "t")
	if err := os.MkdirAll(st, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../..", filepath.Join(st, "b")); err != nil {
		t.Skipf("symlinks unsupported: %v", err)
	}
	got, ok := Leads(part, "s/t/b/../x")
	want := filepath.Join(root, "x")
	if !ok || got != want {
		t.Fatalf("Leads(part, %q) = (%q, %v), want (%q, true)", "s/t/b/../x", got, ok, want)
	}
	if Within(got, part) {
		t.Fatalf("expected %q to escape %q", got, part)
	}

	// Dangling symlink followed by ".." climbs out of the non-existent target segments.
	if err := os.Symlink("sub/ghost", filepath.Join(part, "d")); err != nil {
		t.Fatal(err)
	}
	got, ok = Leads(part, "d/../../y")
	want = filepath.Join(part, "y")
	if !ok || got != want {
		t.Fatalf("Leads(part, %q) = (%q, %v), want (%q, true)", "d/../../y", got, ok, want)
	}

	// Chained dangling symlinks and absolute symlink targets.
	if err := os.Symlink("d/deep", filepath.Join(part, "chain")); err != nil {
		t.Fatal(err)
	}
	got, ok = Leads(part, "chain/file.txt")
	want = filepath.Join(part, "sub", "ghost", "deep", "file.txt")
	if !ok || got != want {
		t.Fatalf("Leads(part, %q) = (%q, %v), want (%q, true)", "chain/file.txt", got, ok, want)
	}

	outside := filepath.Join(root, "outside")
	if err := os.Symlink(outside, filepath.Join(part, "abs")); err != nil {
		t.Fatal(err)
	}
	got, ok = Leads(part, "abs/secret")
	want = filepath.Join(outside, "secret")
	if !ok || got != want {
		t.Fatalf("Leads(part, %q) = (%q, %v), want (%q, true)", "abs/secret", got, ok, want)
	}
	if Within(got, part) {
		t.Fatalf("absolute link target %q should not be within %q", got, part)
	}

	// Direct absolute target text.
	got, ok = Leads(part, filepath.Join(outside, "direct"))
	want = filepath.Join(outside, "direct")
	if !ok || got != want {
		t.Fatalf("Leads(part, absolute) = (%q, %v), want (%q, true)", got, ok, want)
	}

	// Symlink cycle must fail with ok == false.
	if err := os.Symlink("b", filepath.Join(part, "a")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("a", filepath.Join(part, "b")); err != nil {
		t.Fatal(err)
	}
	if place, ok := Leads(part, "a"); ok || place != "" {
		t.Fatalf("Leads(part, cycle) = (%q, %v), want (\"\", false)", place, ok)
	}
	if place, ok := Leads(part, "a/child"); ok || place != "" {
		t.Fatalf("Leads(part, cycle/child) = (%q, %v), want (\"\", false)", place, ok)
	}
}

// TestLeadsJoinsBeforeItFollowsOnWindows verifies Windows lexical ".." normalization before following links,
// volume-root-relative paths, dangling symlinks and junctions, cycle detection, and drive-relative rejection.
func TestLeadsJoinsBeforeItFollowsOnWindows(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows-only path semantics")
	}
	root := Resolved(t.TempDir())
	part := filepath.Join(root, "part")
	if err := os.MkdirAll(filepath.Join(part, "s", "t"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(`s\t`, filepath.Join(part, "b")); err != nil {
		t.Skipf("symlinks unsupported: %v", err)
	}

	// Lexical ".." cancels "b" before following the link.
	got, ok := Leads(part, `b\..\x`)
	want := filepath.Join(part, "x")
	if !ok || !strings.EqualFold(got, want) {
		t.Fatalf("Leads(part, %q) = (%q, %v), want (%q, true)", `b\..\x`, got, ok, want)
	}

	// Volume-root-relative target resolves against part's volume root.
	got, ok = Leads(part, `\x`)
	want = filepath.VolumeName(part) + `\x`
	if !ok || !strings.EqualFold(got, want) {
		t.Fatalf("Leads(part, %q) = (%q, %v), want (%q, true)", `\x`, got, ok, want)
	}

	// Drive-relative target must not resolve against process cwd.
	vol := filepath.VolumeName(part)
	if vol != "" {
		if place, ok := Leads(part, vol+"relpath"); ok || place != "" {
			t.Fatalf("Leads(part, drive-relative %q) = (%q, %v), want (\"\", false)", vol+"relpath", place, ok)
		}
	}

	// Dangling symlink chain is followed by its stored targets.
	if err := os.Symlink(`sub\ghost`, filepath.Join(part, "d")); err != nil {
		t.Fatal(err)
	}
	got, ok = Leads(part, `d\leaf`)
	want = filepath.Join(part, "sub", "ghost", "leaf")
	if !ok || !strings.EqualFold(got, want) {
		t.Fatalf("Leads(part, dangling) = (%q, %v), want (%q, true)", got, ok, want)
	}

	// Dangling junction is followed by its stored target.
	ghostTarget := filepath.Join(root, "vanished")
	if err := os.MkdirAll(ghostTarget, 0o755); err != nil {
		t.Fatal(err)
	}
	junc := filepath.Join(part, "j")
	if err := LinkJunction(ghostTarget, "", junc); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(ghostTarget); err != nil {
		t.Fatal(err)
	}
	got, ok = Leads(part, `j\file.txt`)
	want = filepath.Join(ghostTarget, "file.txt")
	if !ok || !strings.EqualFold(got, want) {
		t.Fatalf("Leads(part, dangling junction) = (%q, %v), want (%q, true)", got, ok, want)
	}
	if Within(got, part) {
		t.Fatalf("dangling junction target %q should not be within %q", got, part)
	}

	// Symlink cycle returns ok == false.
	if err := os.Symlink("ring2", filepath.Join(part, "ring1")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("ring1", filepath.Join(part, "ring2")); err != nil {
		t.Fatal(err)
	}
	if place, ok := Leads(part, `ring1\sub`); ok || place != "" {
		t.Fatalf("Leads(part, cycle) = (%q, %v), want (\"\", false)", place, ok)
	}
}
