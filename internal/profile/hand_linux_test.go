//go:build linux

package profile

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

// Gid of a group of the test's user other than its own, which a file of the user may be given without root. Skips without one
func otherGroup(t *testing.T) int {
	t.Helper()
	groups, err := os.Getgroups()
	if err != nil {
		t.Fatal(err)
	}
	probe := filepath.Join(t.TempDir(), "probe")
	if err := os.WriteFile(probe, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, gid := range groups {
		if gid != os.Getgid() && os.Chown(probe, -1, gid) == nil {
			return gid
		}
	}
	t.Skip("The test's user is in no group besides its own, so no change of group can be driven without root.")
	return 0
}

// trustedTempDir returns a temp dir whose user-owned ancestors down from TMPDIR/GOTMPDIR are not writable by others.
func trustedTempDir(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	uid := uint32(os.Geteuid())
	for dir := root; dir != "" && dir != "/" && dir != "."; dir = filepath.Dir(dir) {
		info, err := os.Lstat(dir)
		if err != nil {
			break
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok || stat.Uid != uid {
			break
		}
		if perm := info.Mode().Perm(); perm&0o022 != 0 && info.Mode()&os.ModeSticky == 0 {
			_ = os.Chmod(dir, perm&^0o022)
		}
	}
	return root
}

// Gid of the file at the path, its link not followed
func gidOf(t *testing.T, path string) int {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	return int(info.Sys().(*syscall.Stat_t).Gid)
}

// Makes the files under the root, folders where the name ends in a slash
func lay(t *testing.T, root string, names ...string) {
	t.Helper()
	for _, name := range names {
		path := filepath.Join(root, name)
		if strings.HasSuffix(name, "/") {
			if err := os.MkdirAll(path, 0o700); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(name), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// A path with a link among its components is refused in the words of a link, the volume itself a link too, though Linux answers such an
// open as it answers a file. A file in the path is refused as no folder, a missing part as not there, and a path below a folder others can
// change is refused. Under the sticky bit others can't, and it opens
func TestOpenPathRefusesLinksAndFoldersOthersChange(t *testing.T) {
	root := trustedTempDir(t)
	lay(t, root, "real/vol/", "open/vol/", "sticky/vol/", "file")
	if err := os.Symlink(filepath.Join(root, "real"), filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "real", "vol"), filepath.Join(root, "vol")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(root, "open"), 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(root, "sticky"), 0o777|os.ModeSticky); err != nil {
		t.Fatal(err)
	}
	for path, refusal := range map[string]string{
		filepath.Join(root, "link", "vol"): "goes through the link",
		filepath.Join(root, "vol"):         "goes through the link",
		filepath.Join(root, "file", "vol"): "is not a folder",
		filepath.Join(root, "none", "vol"): "is not there",
		filepath.Join(root, "open", "vol"): "takes writes from others",
	} {
		if fd, err := openPath(path, 0, false); err == nil || !strings.Contains(err.Error(), refusal) {
			if err == nil {
				unix.Close(fd)
			}
			t.Errorf("openPath(%s) = %v; want a refusal naming %q", path, err, refusal)
		}
	}
	for _, path := range []string{filepath.Join(root, "real", "vol"), filepath.Join(root, "sticky", "vol")} {
		fd, err := openPath(path, 0, false)
		if err != nil {
			t.Fatalf("openPath(%s) = %v; want it opened", path, err)
		}
		unix.Close(fd)
	}
	if fd, err := openPath(filepath.Join(root, "open"), 0, true); err == nil {
		unix.Close(fd)
		t.Errorf("openPath of a folder others change, whole, was not refused")
	}
	fd, err := openPath(filepath.Join(root, "made", "deep"), 0o700, false)
	if err != nil {
		t.Fatalf("openPath making a missing path = %v", err)
	}
	unix.Close(fd)
	if info, err := os.Stat(filepath.Join(root, "made", "deep")); err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("the folder made is %v, %v; want 0700", info, err)
	}
}

// A hand-over gives the account's new gid to every file and folder that had its old one, through links never and into a mount point never,
// changing the link's own group rather than its target's
func TestHandGivesTheNewGroupAndStaysOutOfMounts(t *testing.T) {
	to := otherGroup(t)
	root := trustedTempDir(t)
	outside := trustedTempDir(t)
	lay(t, root, "a.txt", "sub/b.txt", "sub/deeper/c.txt", "mounted/d.txt")
	lay(t, outside, "target.txt")
	if err := os.Symlink(filepath.Join(outside, "target.txt"), filepath.Join(root, "sub", "link")); err != nil {
		t.Fatal(err)
	}
	fd, err := openPath(root, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(fd)
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		t.Fatal(err)
	}
	h := &handing{uid: os.Getuid(), gid: to, beforeUID: os.Getuid(), beforeGID: os.Getgid(), dev: st.Dev,
		mounts: map[string]bool{filepath.Join(root, "mounted"): true}}
	h.change(fd, &st, root)
	h.folder(fd, root)
	if len(h.left) > 0 {
		t.Fatalf("left %v", h.left)
	}
	for _, name := range []string{".", "a.txt", "sub", "sub/b.txt", "sub/deeper", "sub/deeper/c.txt", "sub/link"} {
		if got := gidOf(t, filepath.Join(root, name)); got != to {
			t.Errorf("%s has the gid %d; want %d", name, got, to)
		}
	}
	for _, name := range []string{"mounted", "mounted/d.txt"} {
		if got := gidOf(t, filepath.Join(root, name)); got != os.Getgid() {
			t.Errorf("%s, a mount point or below one, was changed to the gid %d", name, got)
		}
	}
	if got := gidOf(t, filepath.Join(outside, "target.txt")); got != os.Getgid() {
		t.Errorf("the target of a link was changed to the gid %d", got)
	}
}

// The inode judged is the inode changed: a name swapped for another file between the look and the change leaves the new file as it was and
// changes the one looked at, wherever it went
func TestChangeActsOnTheInodeLookedAt(t *testing.T) {
	to := otherGroup(t)
	root := t.TempDir()
	lay(t, root, "x")
	dir, err := unix.Open(root, unix.O_RDONLY|unix.O_DIRECTORY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(dir)
	entry, st, err := look(dir, "x")
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(entry)
	if err := os.Rename(filepath.Join(root, "x"), filepath.Join(root, "moved")); err != nil {
		t.Fatal(err)
	}
	lay(t, root, "x")
	h := &handing{uid: os.Getuid(), gid: to, beforeUID: os.Getuid(), beforeGID: os.Getgid()}
	h.change(entry, &st, filepath.Join(root, "x"))
	if got := gidOf(t, filepath.Join(root, "moved")); got != to {
		t.Errorf("the file looked at has the gid %d; want %d", got, to)
	}
	if got := gidOf(t, filepath.Join(root, "x")); got != os.Getgid() {
		t.Errorf("the file swapped in under its name was changed to the gid %d", got)
	}
}

// A folder swapped between the look and the walk below it is not entered: for another folder by its identity, for a link as a link, for a
// file as no folder, and one gone meanwhile is found gone
func TestDescendRefusesASwappedFolder(t *testing.T) {
	root := t.TempDir()
	lay(t, root, "d/", "elsewhere/")
	dir, err := unix.Open(root, unix.O_RDONLY|unix.O_DIRECTORY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(dir)
	entry, st, err := look(dir, "d")
	if err != nil {
		t.Fatal(err)
	}
	unix.Close(entry)
	if err := os.Rename(filepath.Join(root, "d"), filepath.Join(root, "was")); err != nil {
		t.Fatal(err)
	}
	lay(t, root, "d/")
	if fd, err := descend(dir, "d", &st); err == nil {
		unix.Close(fd)
		t.Error("a folder swapped for another was entered")
	}
	if err := os.Remove(filepath.Join(root, "d")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "was"), filepath.Join(root, "d")); err != nil {
		t.Fatal(err)
	}
	if fd, err := descend(dir, "d", &st); !errors.Is(err, errLink) {
		if err == nil {
			unix.Close(fd)
		}
		t.Errorf("descend of a folder swapped for a link to it = %v; want it refused as a link", err)
	}
	if err := os.Remove(filepath.Join(root, "d")); err != nil {
		t.Fatal(err)
	}
	lay(t, root, "d")
	if fd, err := descend(dir, "d", &st); !errors.Is(err, errNoFolder) {
		if err == nil {
			unix.Close(fd)
		}
		t.Errorf("descend of a folder swapped for a file = %v; want it refused as no folder", err)
	}
	if err := os.Remove(filepath.Join(root, "d")); err != nil {
		t.Fatal(err)
	}
	if fd, err := descend(dir, "d", &st); !errors.Is(err, errGone) {
		if err == nil {
			unix.Close(fd)
		}
		t.Errorf("descend of a folder gone meanwhile = %v; want it found gone", err)
	}
}

// A file of more names than one is left when it belongs to root or another user than the account, before or now, and changes hands when it
// was the account's before its ids changed. A folder, which always has several names, changes hands whoever it belonged to
func TestJudgeLeavesHardLinkedFilesOfOthers(t *testing.T) {
	h := &handing{uid: 1000, gid: 1000, beforeUID: 10000, beforeGID: 10000}
	for _, c := range []struct {
		st     unix.Stat_t
		uid    int
		gid    int
		leaves bool
	}{
		{unix.Stat_t{Uid: 0, Gid: 0, Nlink: 2, Mode: unix.S_IFREG}, -1, -1, true},
		{unix.Stat_t{Uid: 33, Gid: 33, Nlink: 3, Mode: unix.S_IFREG}, -1, -1, true},
		{unix.Stat_t{Uid: 10000, Gid: 10000, Nlink: 2, Mode: unix.S_IFREG}, 1000, 1000, false},
		{unix.Stat_t{Uid: 0, Gid: 0, Nlink: 1, Mode: unix.S_IFREG}, 1000, 1000, false},
		{unix.Stat_t{Uid: 0, Gid: 0, Nlink: 5, Mode: unix.S_IFDIR}, 1000, 1000, false},
		{unix.Stat_t{Uid: 1000, Gid: 10000, Nlink: 1, Mode: unix.S_IFREG}, -1, 1000, false},
		{unix.Stat_t{Uid: 1000, Gid: 50, Nlink: 1, Mode: unix.S_IFREG}, -1, -1, false},
	} {
		uid, gid, why := h.judge(&c.st)
		if uid != c.uid || gid != c.gid || (why != "") != c.leaves {
			t.Errorf("judge(uid %d, gid %d, %d names, mode %o) = %d, %d, %q; want %d, %d, left %v", c.st.Uid, c.st.Gid, c.st.Nlink, c.st.Mode,
				uid, gid, why, c.uid, c.gid, c.leaves)
		}
	}
}

// A runtime folder of another user than root and the account is refused, one of root by the account itself too, and one the account made
// is made its own alone. A link or a file in its place is refused
func TestRuntimeFolderRefusals(t *testing.T) {
	for _, c := range []struct {
		uid  uint32
		root bool
		ok   bool
	}{{1000, false, true}, {0, true, true}, {0, false, false}, {33, true, false}, {33, false, false}} {
		if err := runtimeOwner(&unix.Stat_t{Uid: c.uid}, 1000, c.root); (err == nil) != c.ok {
			t.Errorf("runtimeOwner(user %d, root %v) = %v; want taken %v", c.uid, c.root, err, c.ok)
		}
	}
	root := trustedTempDir(t)
	uid, gid := os.Getuid(), os.Getgid()
	mine := filepath.Join(root, "runtime")
	if err := makeRuntime(mine, uid, gid, uid, gid, false); err != nil {
		t.Fatalf("makeRuntime = %v", err)
	}
	if err := os.Chmod(mine, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := makeRuntime(mine, uid, gid, uid, gid, false); err != nil {
		t.Fatalf("makeRuntime of a folder there = %v", err)
	}
	if info, err := os.Stat(mine); err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("the runtime folder is %v, %v; want 0700", info, err)
	}
	if err := os.Symlink(mine, filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	lay(t, root, "file")
	for name, refusal := range map[string]error{"link": errLink, "file": errNoFolder} {
		if err := makeRuntime(filepath.Join(root, name), uid, gid, uid, gid, false); !errors.Is(err, refusal) {
			t.Errorf("makeRuntime of a %s in its place = %v; want %v", name, err, refusal)
		}
	}
}
