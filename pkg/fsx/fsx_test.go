package fsx

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// Verify Covers finds a path at or inside a folder in every form that reaches it: a change of case, a link, a "..", a record that does
// not exist yet and a hard link to a file, while a sibling, a parent, a new neighbour of a missing record and a longer name stay out.
func TestCoversEveryFormOfAFolder(t *testing.T) {
	dir := t.TempDir()
	skills := filepath.Join(dir, "skills")
	root := filepath.Join(skills, "ops", "locked-skill")
	if err := os.MkdirAll(filepath.Join(root, "scripts"), 0o755); err != nil {
		t.Fatal(err)
	}
	skillMD := filepath.Join(root, "SKILL.md")
	if err := os.WriteFile(skillMD, []byte("body\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	record := filepath.Join(skills, ".usage.json")
	top := filepath.VolumeName(dir) + string(filepath.Separator)
	// Joined by hand, so the ".." after a folder that does not exist reaches Covers uncleaned.
	sep := string(filepath.Separator)
	climbed := skills + sep + "ops" + sep + "missing" + sep + ".." + sep + "locked-skill" + sep + "x.md"
	escaped := root + sep + ".." + sep + "free-skill" + sep + "x.md"
	for _, c := range []struct {
		path, root string
		want       bool
	}{
		{root, root, true},
		{skillMD, root, true},
		{filepath.Join(root, "scripts", "new", "file.sh"), root, true},
		{filepath.Join(skills, "ops", "LOCKED-SKILL", "notes.md"), root, true},
		{filepath.Join(skills, "OPS", "Locked-Skill"), root, true},
		{climbed, root, true},
		{escaped, root, false},
		{filepath.Join(skills, ".USAGE.json"), record, true},
		{record, record, true},
		{dir, top, true},
		{top, top, true},
		{filepath.Join(skills, "ops", "locked-skill-2", "x.md"), root, false},
		{filepath.Join(skills, "ops"), root, false},
		{skills, record, false},
		{filepath.Join(skills, "notes.md"), record, false},
		{filepath.Join(skills, ".usage.json.bak"), record, false},
		{top, dir, false},
		{"", root, false},
		{root, "", false},
	} {
		if got := Covers(c.path, c.root); got != c.want {
			t.Errorf("Covers(%s, %s) = %v, want %v", c.path, c.root, got, c.want)
		}
	}
	if err := os.WriteFile(record, []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	other := t.TempDir()
	if err := os.Link(record, filepath.Join(other, "shared.json")); err == nil {
		if !Covers(filepath.Join(other, "shared.json"), record) {
			t.Error("a hard link to the record is not covered by it")
		}
		if Covers(filepath.Join(other, "shared.json.new"), record) {
			t.Error("a new file beside a hard link to the record is covered by it")
		}
	}
	link := filepath.Join(other, "via")
	if err := os.Symlink(filepath.Join(skills, "ops"), link); err != nil {
		t.Skipf("symlinks unsupported: %v", err)
	}
	if !Covers(filepath.Join(link, "locked-skill", "SKILL.md"), root) {
		t.Error("a path through a link into the folder is not covered")
	}
	if !Covers(filepath.Join(link, "Locked-Skill", "new.md"), root) {
		t.Error("a new file through a link and a change of case is not covered")
	}
	if Covers(filepath.Join(link, "free-skill", "SKILL.md"), root) {
		t.Error("a sibling reached through a link is covered")
	}
	inside := filepath.Join(root, "out")
	if err := os.Symlink(other, inside); err != nil {
		t.Fatal(err)
	}
	if !Covers(inside, root) {
		t.Error("a link inside the folder that leads out of it is not covered as the entry it is")
	}
}

func TestRooted(t *testing.T) {
	for _, c := range []struct {
		target string
		want   bool
	}{
		{"/x", true},
		{`\x`, true},
		{"/", true},
		{`\`, true},
		{"//server/share/x", true},
		{`\\server\share`, true},
		{"x", false},
		{"x/y", false},
		{"../x", false},
		{`..\x`, false},
		{`a\b`, false},
		{"", false},
		{"./x", false},
		{"x/../y", false},
	} {
		if got := Rooted(c.target); got != c.want {
			t.Errorf("Rooted(%q) = %v, want %v", c.target, got, c.want)
		}
	}
}

func TestLinkRefused(t *testing.T) {
	for _, c := range []struct {
		name string
		err  error
		want bool
	}{
		{"permission", &os.LinkError{Op: "symlink", Old: "a", New: "b", Err: fs.ErrPermission}, true},
		{"unsupported", fmt.Errorf("symlink failed: %w", errors.ErrUnsupported), true},
		{"exists", &os.LinkError{Op: "symlink", Old: "a", New: "b", Err: fs.ErrExist}, false},
		{"nil", nil, false},
	} {
		if got := LinkRefused(c.err); got != c.want {
			t.Errorf("LinkRefused(%s) = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestStamped(t *testing.T) {
	dir := t.TempDir()

	empty := filepath.Join(dir, "empty.lock")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if !Stamped(empty) {
		t.Error("Stamped(empty file) = false, want true")
	}

	held := filepath.Join(dir, "held.lock")
	f, err := os.OpenFile(held, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	release := hold(f)
	if !Stamped(held) {
		release()
		t.Fatal("Stamped(held lock) = false, want true")
	}
	release()

	uvLock := filepath.Join(dir, "uv.lock")
	if err := os.WriteFile(uvLock, []byte("version = 1\nrequires-python = \">=3.12\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if Stamped(uvLock) {
		t.Error("Stamped(uv.lock) = true, want false")
	}
	if Stamped(dir) {
		t.Error("Stamped(directory) = true, want false")
	}
	if Stamped(filepath.Join(dir, "missing.lock")) {
		t.Error("Stamped(missing) = true, want false")
	}

	large := filepath.Join(dir, "large.lock")
	if err := os.WriteFile(large, []byte(strings.Repeat("x", recordMax+16)), 0o600); err != nil {
		t.Fatal(err)
	}
	if Stamped(large) {
		t.Error("Stamped(oversized file) = true, want false")
	}

	link := filepath.Join(dir, "link.lock")
	if err := os.Symlink(empty, link); err == nil {
		if Stamped(link) {
			t.Error("Stamped(symlink) = true, want false")
		}
	}
}

func TestWriteStillWritesEverywhere(t *testing.T) {
	dir := t.TempDir()
	for _, perm := range []os.FileMode{0o600, 0o644} {
		data := []byte(fmt.Sprintf("payload-%o", perm))

		writePath := filepath.Join(dir, fmt.Sprintf("write-%o", perm))
		if err := Write(writePath, data, perm); err != nil {
			t.Fatalf("Write(%o): %v", perm, err)
		}
		checkWritten(t, writePath, data, perm)

		keepPath := filepath.Join(dir, fmt.Sprintf("keep-%o", perm))
		if err := Keep(keepPath, data, perm, false); err != nil {
			t.Fatalf("Keep(%o): %v", perm, err)
		}
		checkWritten(t, keepPath, data, perm)

		// Replace uses perm for a new file and preserves the existing mode when overwriting.
		replaceNew := filepath.Join(dir, fmt.Sprintf("replace-new-%o", perm))
		if err := Replace(replaceNew, data, perm); err != nil {
			t.Fatalf("Replace(new, %o): %v", perm, err)
		}
		checkWritten(t, replaceNew, data, perm)

		replaceExisting := filepath.Join(dir, fmt.Sprintf("replace-existing-%o", perm))
		if err := os.WriteFile(replaceExisting, []byte("old"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := Replace(replaceExisting, data, perm); err != nil {
			t.Fatalf("Replace(existing, %o): %v", perm, err)
		}
		checkWritten(t, replaceExisting, data, 0o600)
	}
}

func checkWritten(t *testing.T, path string, want []byte, perm os.FileMode) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", path, err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("content of %s = %q, want %q", path, got, want)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("Stat(%s): %v", path, err)
		}
		if info.Mode().Perm() != perm {
			t.Fatalf("mode of %s = %o, want %o", path, info.Mode().Perm(), perm)
		}
	}
}
