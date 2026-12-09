package fsx

import (
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"
)

// shown is what the system keeps of a mode set on a file: the mode itself, on Windows only whether the file may be written
func shown(mode os.FileMode) os.FileMode {
	if runtime.GOOS != "windows" {
		return mode
	}
	if mode&0o200 != 0 {
		return 0o666
	}
	return 0o444
}

// modeOf returns the mode of the file at path: its permission bits and its setuid, setgid and sticky bits
func modeOf(t *testing.T, path string) os.FileMode {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Mode() & (fs.ModePerm | fs.ModeSetuid | fs.ModeSetgid | fs.ModeSticky)
}

// ownGroup gives the folder or file at path the group this process makes files in, so a setgid bit set on a file in it holds. A BSD gives
// a new file the group of its folder
func ownGroup(t *testing.T, path string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		return
	}
	if err := os.Chown(path, -1, os.Getegid()); err != nil {
		t.Fatal(err)
	}
}

// moded writes a file at path holding old and sets the mode given on it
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
		t.Fatalf("the file was made with mode %v; want %v", got, shown(mode))
	}
}

// A write that keeps the mode of the file it replaces drops the bits for others alone, keeping the group bits and setgid of a home a group
// shares, keeps the mode whole while others decides it, and gives a new file the mode asked. Replace keeps the mode whole, setgid included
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
			t.Fatalf("writing over mode %v failed: %v", c.before, err)
		}
		if got := modeOf(t, path); got != shown(c.after) {
			t.Errorf("a file of mode %v written with others %v has mode %v; want %v", c.before, c.others, got, shown(c.after))
		}
		if data, err := os.ReadFile(path); err != nil || string(data) != "new\n" {
			t.Errorf("a file of mode %v holds %q after the write (%v)", c.before, data, err)
		}
	}
	for _, others := range []bool{false, true} {
		path := filepath.Join(dir, "new-"+strconv.FormatBool(others), "config.yaml")
		if err := Keep(path, []byte("new\n"), 0o600, others); err != nil {
			t.Fatalf("writing a new file failed: %v", err)
		}
		if got := modeOf(t, path); got != shown(0o600) {
			t.Errorf("a new file written with others %v has mode %v; want %v", others, got, shown(0o600))
		}
	}
	path := filepath.Join(dir, "state.json")
	moded(t, path, 0o676|fs.ModeSetgid)
	if err := Replace(path, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := modeOf(t, path); got != shown(0o676|fs.ModeSetgid) {
		t.Errorf("a file replaced has mode %v; want %v", got, shown(0o676|fs.ModeSetgid))
	}
}

// An update that keeps the mode changes the file under its lock and writes it as Keep does, writes nothing when the bytes stay, and makes
// a missing file with the mode asked
func TestUpdateKeepKeepsTheModeUnderTheLock(t *testing.T) {
	dir := t.TempDir()
	ownGroup(t, dir)
	path := filepath.Join(dir, ".env")
	moded(t, path, 0o666)
	err := UpdateKeep(path, 0o600, false, func(old []byte) ([]byte, error) {
		if held, err := Locked(LockPath(path)); err != nil || !held {
			t.Errorf("the change runs with the lock held %v (%v)", held, err)
		}
		if string(old) != "old\n" {
			t.Errorf("the change was handed %q", old)
		}
		return append(old, "NAME=value\n"...), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "old\nNAME=value\n" {
		t.Errorf("the file holds %q after the update (%v)", data, err)
	}
	if got := modeOf(t, path); got != shown(0o660) {
		t.Errorf("the updated file has mode %v; want %v", got, shown(0o660))
	}

	shared := filepath.Join(dir, "shared.env")
	moded(t, shared, 0o664)
	if err := UpdateKeep(shared, 0o600, true, func(old []byte) ([]byte, error) { return []byte("NAME=other\n"), nil }); err != nil {
		t.Fatal(err)
	}
	if got := modeOf(t, shared); got != shown(0o664) {
		t.Errorf("a file whose mode others decide has mode %v after the update; want %v", got, shown(0o664))
	}

	// Bytes that stay are not written, so the mode stays as it is too
	same := filepath.Join(dir, "same.env")
	moded(t, same, 0o666)
	if err := UpdateKeep(same, 0o600, false, func(old []byte) ([]byte, error) { return old, nil }); err != nil {
		t.Fatal(err)
	}
	if got := modeOf(t, same); got != shown(0o666) {
		t.Errorf("a file the update left as it was has mode %v; want %v", got, shown(0o666))
	}

	made := filepath.Join(dir, "made", ".env")
	err = UpdateKeep(made, 0o600, false, func(old []byte) ([]byte, error) {
		if old != nil {
			t.Errorf("the change for a missing file was handed %q", old)
		}
		return []byte("NAME=value\n"), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := modeOf(t, made); got != shown(0o600) {
		t.Errorf("a file the update made has mode %v; want %v", got, shown(0o600))
	}
}

// link makes a link at path to the target, and skips the test where the system refuses to make one
func link(t *testing.T, target, path string) {
	t.Helper()
	if err := os.Symlink(target, path); err != nil {
		t.Skipf("the system refuses to make a link: %v", err)
	}
}

// A link that comes back to itself, at once, through another link or through a folder on its way, loops, and so does a chain past 255
// links. A link to a file, a link to nothing, a link to a folder, a chain of 255 links and a path that is no link do not. A .. after a link
// leads out of the folder the link led to, where Windows reads the .. of a path given by its text
func TestLoopsFollowsEachLink(t *testing.T) {
	// The folder is named with its links followed, so a link on the way to it (/var on macOS) adds none to a chain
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
	// chain-1 leads through 255 links to the file, and chain-0 adds one more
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
		// deep leads to sub/inner, so its .. is sub, where no self is, and its ../.. is the folder with the self link
		{at("deep") + sep + ".." + sep + "self", windows},
		{at("deep") + sep + ".." + sep + ".." + sep + "self", !windows},
	} {
		if got := Loops(c.path); got != c.loops {
			t.Errorf("Loops(%s) is %v; want %v", c.path, got, c.loops)
		}
	}
}
