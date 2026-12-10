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

// otherGroup returns a secondary GID belonging to the current user that chown allows without root, or skips the test.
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
	t.Skip("Current user has no secondary group, so unprivileged group changes cannot be tested.")
	return 0
}

// trustedTempDir returns a temp dir with user-owned ancestors from TMPDIR/GOTMPDIR not writable by others.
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

// gidOf returns the GID of path without following symlinks.
func gidOf(t *testing.T, path string) int {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	return int(info.Sys().(*syscall.Stat_t).Gid)
}

// lay creates files and directories (for names ending in '/') under root.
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

// Verify openPath rejects symlinks, non-directories, missing segments, and world-writable ancestors without the sticky bit.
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
		filepath.Join(root, "link", "vol"): "traverses symlink",
		filepath.Join(root, "vol"):         "traverses symlink",
		filepath.Join(root, "file", "vol"): "is not a directory",
		filepath.Join(root, "none", "vol"): "does not exist",
		filepath.Join(root, "open", "vol"): "is writable by group or others",
	} {
		if fd, err := openPath(path, 0, false); err == nil || !strings.Contains(err.Error(), refusal) {
			if err == nil {
				unix.Close(fd)
			}
			t.Errorf("openPath(%s) = %v; want error containing %q", path, err, refusal)
		}
	}
	for _, path := range []string{filepath.Join(root, "real", "vol"), filepath.Join(root, "sticky", "vol")} {
		fd, err := openPath(path, 0, false)
		if err != nil {
			t.Fatalf("openPath(%s) = %v; want success", path, err)
		}
		unix.Close(fd)
	}
	if fd, err := openPath(filepath.Join(root, "open"), 0, true); err == nil {
		unix.Close(fd)
		t.Errorf("openPath allowed world-writable target directory with whole=true")
	}
	fd, err := openPath(filepath.Join(root, "made", "deep"), 0o700, false)
	if err != nil {
		t.Fatalf("openPath creating missing path = %v", err)
	}
	unix.Close(fd)
	if info, err := os.Stat(filepath.Join(root, "made", "deep")); err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("created directory mode = %v, err = %v; want 0700", info, err)
	}
}

// Verify ownership transfer updates matching GIDs (including symlinks themselves) while skipping mount points and symlink targets.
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
			t.Errorf("%s gid = %d; want %d", name, got, to)
		}
	}
	for _, name := range []string{"mounted", "mounted/d.txt"} {
		if got := gidOf(t, filepath.Join(root, name)); got != os.Getgid() {
			t.Errorf("%s under mount point changed gid to %d", name, got)
		}
	}
	if got := gidOf(t, filepath.Join(outside, "target.txt")); got != os.Getgid() {
		t.Errorf("symlink target changed gid to %d", got)
	}
}

// Verify change operates on the opened inode rather than a file swapped into the same path.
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
		t.Errorf("moved original file gid = %d; want %d", got, to)
	}
	if got := gidOf(t, filepath.Join(root, "x")); got != os.Getgid() {
		t.Errorf("replacement file changed gid to %d", got)
	}
}

// Verify descend rejects directories swapped for another directory, symlink, regular file, or deleted entry.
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
		t.Error("descend allowed directory swapped for another directory")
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
		t.Errorf("descend on swapped symlink = %v; want errLink", err)
	}
	if err := os.Remove(filepath.Join(root, "d")); err != nil {
		t.Fatal(err)
	}
	lay(t, root, "d")
	if fd, err := descend(dir, "d", &st); !errors.Is(err, errNoFolder) {
		if err == nil {
			unix.Close(fd)
		}
		t.Errorf("descend on swapped file = %v; want errNoFolder", err)
	}
	if err := os.Remove(filepath.Join(root, "d")); err != nil {
		t.Fatal(err)
	}
	if fd, err := descend(dir, "d", &st); !errors.Is(err, errGone) {
		if err == nil {
			unix.Close(fd)
		}
		t.Errorf("descend on removed directory = %v; want errGone", err)
	}
}

// Verify judge skips foreign multi-hardlink regular files while updating directories and previously owned files.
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
			t.Errorf("judge(uid=%d, gid=%d, nlink=%d, mode=%o) = (%d, %d, %q); want (%d, %d, skipped=%v)", c.st.Uid, c.st.Gid, c.st.Nlink, c.st.Mode,
				uid, gid, why, c.uid, c.gid, c.leaves)
		}
	}
}

// Verify runtimeOwner and makeRuntime enforce ownership, 0700 permissions, and reject symlinks or regular files.
func TestRuntimeFolderRefusals(t *testing.T) {
	for _, c := range []struct {
		uid  uint32
		root bool
		ok   bool
	}{{1000, false, true}, {0, true, true}, {0, false, false}, {33, true, false}, {33, false, false}} {
		if err := runtimeOwner(&unix.Stat_t{Uid: c.uid}, 1000, c.root); (err == nil) != c.ok {
			t.Errorf("runtimeOwner(uid=%d, root=%v) = %v; want ok=%v", c.uid, c.root, err, c.ok)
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
		t.Fatalf("makeRuntime on existing directory = %v", err)
	}
	if info, err := os.Stat(mine); err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("runtime directory mode = %v, err = %v; want 0700", info, err)
	}
	if err := os.Symlink(mine, filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	lay(t, root, "file")
	for name, refusal := range map[string]error{"link": errLink, "file": errNoFolder} {
		if err := makeRuntime(filepath.Join(root, name), uid, gid, uid, gid, false); !errors.Is(err, refusal) {
			t.Errorf("makeRuntime(%s) = %v; want %v", name, err, refusal)
		}
	}
}
