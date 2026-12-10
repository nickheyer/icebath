package fsx

import (
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"
)

// shown returns the effective FileMode reported by the OS (on Windows, only writable vs read-only).
func shown(mode os.FileMode) os.FileMode {
	if runtime.GOOS != "windows" {
		return mode
	}
	if mode&0o200 != 0 {
		return 0o666
	}
	return 0o444
}

// modeOf returns the permission and special mode bits (setuid, setgid, sticky) of path.
func modeOf(t *testing.T, path string) os.FileMode {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Mode() & (fs.ModePerm | fs.ModeSetuid | fs.ModeSetgid | fs.ModeSticky)
}

// ownGroup sets the group of path to the process's effective GID so setgid bits persist on BSD systems.
func ownGroup(t *testing.T, path string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		return
	}
	if err := os.Chown(path, -1, os.Getegid()); err != nil {
		t.Fatal(err)
	}
}

// moded creates path with the given mode and verifies the OS persisted it.
func moded(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte("old\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ownGroup(t, path)
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
	if got := modeOf(t, path); got != shown(mode) {
		t.Fatalf("modeOf(%q) = %v, want %v", path, got, shown(mode))
	}
}

// TestKeepDropsTheBitsForOthersAlone verifies Keep preserves owner/group/setgid bits while optionally clearing world bits, and Replace preserves all bits.
func TestKeepDropsTheBitsForOthersAlone(t *testing.T) {
	dir := t.TempDir()
	ownGroup(t, dir)
	for i, c := range []struct {
		before, after os.FileMode
		others        bool
	}{
		{before: 0o666, after: 0o660},
		{before: 0o675, after: 0o670},
		{before: 0o676 | fs.ModeSetgid, after: 0o670 | fs.ModeSetgid},
		{before: 0o640, after: 0o640},
		{before: 0o666, after: 0o666, others: true},
		{before: 0o675, after: 0o675, others: true},
		{before: 0o676 | fs.ModeSetgid, after: 0o676 | fs.ModeSetgid, others: true},
	} {
		path := filepath.Join(dir, "config-"+strconv.Itoa(i)+".yaml")
		moded(t, path, c.before)
		if err := Keep(path, []byte("new\n"), 0o600, c.others); err != nil {
			t.Fatalf("Keep() on mode %v failed: %v", c.before, err)
		}
		if got := modeOf(t, path); got != shown(c.after) {
			t.Errorf("mode after Keep(before=%v, others=%v) = %v, want %v", c.before, c.others, got, shown(c.after))
		}
		if data, err := os.ReadFile(path); err != nil || string(data) != "new\n" {
			t.Errorf("file content for mode %v = %q (%v), want %q", c.before, data, err, "new\n")
		}
	}
	for _, others := range []bool{false, true} {
		path := filepath.Join(dir, "new-"+strconv.FormatBool(others), "config.yaml")
		if err := Keep(path, []byte("new\n"), 0o600, others); err != nil {
			t.Fatalf("Keep() for new file failed: %v", err)
		}
		if got := modeOf(t, path); got != shown(0o600) {
			t.Errorf("new file mode (others=%v) = %v, want %v", others, got, shown(0o600))
		}
	}
	path := filepath.Join(dir, "state.json")
	moded(t, path, 0o676|fs.ModeSetgid)
	if err := Replace(path, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := modeOf(t, path); got != shown(0o676|fs.ModeSetgid) {
		t.Errorf("Replace() mode = %v, want %v", got, shown(0o676|fs.ModeSetgid))
	}
}

// TestUpdateKeepKeepsTheModeUnderTheLock verifies UpdateKeep runs under the file lock, preserves modes, skips no-op writes, and creates missing files.
func TestUpdateKeepKeepsTheModeUnderTheLock(t *testing.T) {
	dir := t.TempDir()
	ownGroup(t, dir)
	path := filepath.Join(dir, ".env")
	moded(t, path, 0o666)
	err := UpdateKeep(path, 0o600, false, func(old []byte) ([]byte, error) {
		if held, err := Locked(LockPath(path)); err != nil || !held {
			t.Errorf("Locked() inside callback = %v (%v), want true", held, err)
		}
		if string(old) != "old\n" {
			t.Errorf("callback input = %q, want %q", old, "old\n")
		}
		return append(old, "NAME=value\n"...), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "old\nNAME=value\n" {
		t.Errorf("file content after UpdateKeep = %q (%v)", data, err)
	}
	if got := modeOf(t, path); got != shown(0o660) {
		t.Errorf("mode after UpdateKeep = %v, want %v", got, shown(0o660))
	}

	shared := filepath.Join(dir, "shared.env")
	moded(t, shared, 0o664)
	if err := UpdateKeep(shared, 0o600, true, func(old []byte) ([]byte, error) { return []byte("NAME=other\n"), nil }); err != nil {
		t.Fatal(err)
	}
	if got := modeOf(t, shared); got != shown(0o664) {
		t.Errorf("mode after UpdateKeep(others=true) = %v, want %v", got, shown(0o664))
	}

	// Unchanged contents skip the write and preserve existing permissions.
	same := filepath.Join(dir, "same.env")
	moded(t, same, 0o666)
	if err := UpdateKeep(same, 0o600, false, func(old []byte) ([]byte, error) { return old, nil }); err != nil {
		t.Fatal(err)
	}
	if got := modeOf(t, same); got != shown(0o666) {
		t.Errorf("mode after no-op UpdateKeep = %v, want %v", got, shown(0o666))
	}

	made := filepath.Join(dir, "made", ".env")
	err = UpdateKeep(made, 0o600, false, func(old []byte) ([]byte, error) {
		if old != nil {
			t.Errorf("callback input for missing file = %q, want nil", old)
		}
		return []byte("NAME=value\n"), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := modeOf(t, made); got != shown(0o600) {
		t.Errorf("mode for newly created file = %v, want %v", got, shown(0o600))
	}
}

// link creates a symlink at path targeting target, skipping the test if symlinks are unsupported.
func link(t *testing.T, target, path string) {
	t.Helper()
	if err := os.Symlink(target, path); err != nil {
		t.Skipf("symlinks unsupported: %v", err)
	}
}

// TestLoopsFollowsEachLink verifies Loops detects symlink cycles and chains exceeding mostLinks, while resolving ".." across symlinks on Unix.
func TestLoopsFollowsEachLink(t *testing.T) {
	// Resolve symlinks on TempDir (e.g. /var on macOS) so base path hops do not affect chain length.
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	at := func(names ...string) string { return filepath.Join(append([]string{dir}, names...)...) }
	sep := string(filepath.Separator)
	if err := os.WriteFile(at("file"), []byte("text\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(at("sub", "inner"), 0o700); err != nil {
		t.Fatal(err)
	}
	link(t, "self", at("self"))
	link(t, "two-b", at("two-a"))
	link(t, "two-a", at("two-b"))
	link(t, "folder-loop", at("folder-loop"))
	link(t, filepath.Join("folder-loop", "x"), at("through"))
	link(t, "file", at("to-file"))
	link(t, "missing", at("dangling"))
	link(t, filepath.Join("sub", "inner"), at("deep"))
	link(t, "sub", at("to-folder"))
	// chain-1 traverses 255 symlinks to reach file; chain-0 exceeds the limit by one.
	for i := 1; i <= mostLinks; i++ {
		target := "chain-" + strconv.Itoa(i+1)
		if i == mostLinks {
			target = "file"
		}
		link(t, target, at("chain-"+strconv.Itoa(i)))
	}
	link(t, "chain-1", at("chain-0"))

	windows := runtime.GOOS == "windows"
	for _, c := range []struct {
		path  string
		loops bool
	}{
		{at("self"), true},
		{at("two-a"), true},
		{at("folder-loop") + sep + "x", true},
		{at("through"), true},
		{at("chain-0"), true},
		{at("chain-1"), false},
		{at("to-file"), false},
		{at("dangling"), false},
		{at("to-folder") + sep + "inner", false},
		{at("file"), false},
		{at("missing"), false},
		{dir, false},
		// deep -> sub/inner, so deep/.. resolves to sub (no self) and deep/../.. resolves to dir (contains self).
		{at("deep") + sep + ".." + sep + "self", windows},
		{at("deep") + sep + ".." + sep + ".." + sep + "self", !windows},
	} {
		if got := Loops(c.path); got != c.loops {
			t.Errorf("Loops(%s) = %v, want %v", c.path, got, c.loops)
		}
	}
}
