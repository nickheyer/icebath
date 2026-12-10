package fsx

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// TestAFolderIsOnTheFileSystemOfItsLongestMount verifies MountKindIn selects the longest matching mount, handles stacked mounts, and unescapes octal sequences.
func TestAFolderIsOnTheFileSystemOfItsLongestMount(t *testing.T) {
	table := "22 1 8:1 / / rw,relatime shared:1 - ext4 /dev/sda1 rw\n" +
		"30 22 0:40 / /mnt/host rw,relatime - virtiofs host rw\n" +
		"31 30 0:41 / /mnt/host/local\\040disk rw,relatime shared:5 master:2 - EXT4 /dev/sdb1 rw\n" +
		"32 22 0:42 / /srv/share rw - nfs4 server:/export rw,vers=4.2\n" +
		"33 22 0:43 / /srv/shared rw - tmpfs tmpfs rw\n" +
		"invalid mountinfo line\n" +
		"34 22 0:44 / /srv/broken rw -\n" +
		"35 22 0:45 / /srv/stack rw - ext4 /dev/sdc1 rw\n" +
		"36 35 0:46 / /srv/stack rw - nfs server:/stack rw\n"
	for folder, want := range map[string]string{
		"/srv/stack/runs":            "nfs",
		"/home/me/.icebath":          "ext4",
		"/mnt/host":                  "virtiofs",
		"/mnt/host/profiles/default": "virtiofs",
		"/mnt/host/local disk/runs":  "ext4",
		"/mnt/host/local diskette":   "virtiofs",
		"/srv/share/runs":            "nfs4",
		"/srv/shared/runs":           "tmpfs",
		"/srv/sharedrive":            "ext4",
		"/srv/broken/runs":           "ext4",
	} {
		if got := MountKindIn(table, folder); got != want {
			t.Errorf("MountKindIn(..., %q) = %q, want %q", folder, got, want)
		}
	}
	if got := MountKindIn("", "/home/me"); got != "" {
		t.Errorf("MountKindIn(\"\", \"/home/me\") = %q, want empty", got)
	}
}

// TestAFolderIsOnTheFileSystemItsLinksLeadTo verifies MountKind resolves symlinks and non-existent subdirectories to the target filesystem.
func TestAFolderIsOnTheFileSystemItsLinksLeadTo(t *testing.T) {
	dir := t.TempDir()
	kind := MountKind(dir)
	if runtime.GOOS == "linux" && kind == "" {
		t.Fatalf("MountKind(%q) = empty on Linux", dir)
	}
	linked := filepath.Join(t.TempDir(), "linked")
	if err := os.Symlink(dir, linked); err != nil {
		t.Skipf("symlinks unsupported: %v", err)
	}
	for _, path := range []string{linked, filepath.Join(linked, "missing", "deeper")} {
		if got := MountKind(path); got != kind {
			t.Errorf("MountKind(%q) = %q, want %q", path, got, kind)
		}
	}
	if runtime.GOOS != "linux" {
		return
	}
	proc := filepath.Join(t.TempDir(), "proc")
	if err := os.Symlink("/proc", proc); err != nil {
		t.Fatal(err)
	}
	if got := MountKind(filepath.Join(proc, "self")); got != "proc" {
		t.Errorf("MountKind(symlink to /proc/self) = %q, want proc", got)
	}
}

// TestNoKindIsBothSharedWithAMachineAndOverANetwork verifies VMKinds and NetworkKinds are disjoint and NetworkKinds includes RemoteKind.
func TestNoKindIsBothSharedWithAMachineAndOverANetwork(t *testing.T) {
	network := map[string]bool{}
	for _, kind := range NetworkKinds {
		network[kind] = true
	}
	for _, kind := range VMKinds {
		if network[kind] {
			t.Errorf("%s appears in both VMKinds and NetworkKinds", kind)
		}
	}
	if !network[RemoteKind] {
		t.Errorf("NetworkKinds is missing RemoteKind (%s)", RemoteKind)
	}
}
