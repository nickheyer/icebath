package fsx

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// TestTheRepairPlansGrantsOfTheTreeAlone verifies breadth-first grant ordering and skip rules for reparse points, hard links, and external targets.
func TestTheRepairPlansGrantsOfTheTreeAlone(t *testing.T) {
	sep := string(filepath.Separator)
	at := func(parts ...string) string { return sep + filepath.Join(parts...) }
	root, real := at("h"), at("real", "h")
	seen := []Seen{
		{Path: at("h", "b", "f"), Names: 1, Final: at("real", "h", "b", "f")},
		{Path: at("h"), Dir: true, Final: real},
		{Path: at("h", "a"), Dir: true, Final: at("real", "h", "a")},
		{Path: at("h", "a", "link"), Dir: true, Reparse: true},
		{Path: at("h", "a", "link", "x"), Names: 1},
		{Path: at("h", "b"), Dir: true, Granted: true, Final: at("real", "h", "b")},
		{Path: at("h", "c"), Names: 2, Final: at("real", "h", "c")},
		{Path: at("h", "d"), Dir: true, Final: at("other", "d")},
		{Path: at("h", "e"), Names: 1, Problem: "access is denied"},
		{Path: at("elsewhere", "z"), Names: 1},
		{Path: at("h", "B", "F2"), Names: 1, Final: at("REAL", "H", "b", "f2")},
	}
	plan := Plan(root, real, seen)
	want := []Grant{{Path: at("h"), Dir: true, Bounded: true}, {Path: at("h", "a"), Dir: true, Bounded: true}, {Path: at("h", "e")},
		{Path: at("h", "b", "f")}, {Path: at("h", "B", "F2")}}
	if !slices.Equal(plan.Grants, want) {
		t.Fatalf("Plan() grants = %+v, want %+v", plan.Grants, want)
	}
	if plan.Kept != 1 {
		t.Fatalf("Plan() Kept = %d, want 1", plan.Kept)
	}
	whys := map[string]string{
		at("h", "a", "link"):      "reparse point",
		at("h", "a", "link", "x"): "descendant of reparse point " + at("h", "a", "link"),
		at("h", "c"):              "file has 2 hard links",
		at("h", "d"):              "resolves to " + at("other", "d"),
		at("elsewhere", "z"):      "outside " + root,
	}
	if len(plan.Skips) != len(whys) {
		t.Fatalf("Plan() Skips = %+v, want %d entries", plan.Skips, len(whys))
	}
	for _, s := range plan.Skips {
		if want, ok := whys[s.Path]; !ok || !strings.Contains(s.Why, want) {
			t.Fatalf("skip reason for %s = %q, want substring %q", s.Path, s.Why, want)
		}
	}
	// A tree with no reparse points below a directory grants the directory unbounded so inheritance propagates.
	plain := Plan(root, real, []Seen{{Path: at("h"), Dir: true, Final: real}, {Path: at("h", "f"), Names: 1}})
	if len(plain.Grants) != 2 || plain.Grants[0].Bounded {
		t.Fatalf("Plan() grants for plain tree = %+v, want unbounded root grant", plain.Grants)
	}
	if Remedy(root) == "" || !strings.Contains(Remedy(root), root) {
		t.Fatalf("Remedy(%q) = %q, missing path", root, Remedy(root))
	}
}

// TestTightenFileRefusesDirectoryAndSymlink verifies TightenFile restricts regular files and rejects directories and symlinks with UnsafeFileError.
func TestTightenFileRefusesDirectoryAndSymlink(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "secret.txt")
	if err := os.WriteFile(file, []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := TightenFile(file); err != nil {
		t.Fatalf("TightenFile(file) = %v, want nil", err)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(file)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("mode after TightenFile = %o, want 0600", info.Mode().Perm())
		}
	}

	sub := filepath.Join(dir, "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	var unsafe *UnsafeFileError
	if err := TightenFile(sub); !errors.As(err, &unsafe) || !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("TightenFile(dir) = %v, want *UnsafeFileError wrapping fs.ErrPermission", err)
	}

	link := filepath.Join(dir, "link")
	if err := os.Symlink(file, link); err == nil {
		unsafe = nil
		if err := TightenFile(link); !errors.As(err, &unsafe) || !errors.Is(err, fs.ErrPermission) {
			t.Fatalf("TightenFile(symlink) = %v, want *UnsafeFileError wrapping fs.ErrPermission", err)
		}
	}
}
