package fsx

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// A folder is on the file system of the longest mount point that holds it, and of the later mount where two share that point, as the mount
// table names the kind, with the escapes of the table undone
func TestAFolderIsOnTheFileSystemOfItsLongestMount(t *testing.T) {
	table := "22 1 8:1 / / rw,relatime shared:1 - ext4 /dev/sda1 rw\n" +
		"30 22 0:40 / /mnt/host rw,relatime - virtiofs host rw\n" +
		"31 30 0:41 / /mnt/host/local\\040disk rw,relatime shared:5 master:2 - EXT4 /dev/sdb1 rw\n" +
		"32 22 0:42 / /srv/share rw - nfs4 server:/export rw,vers=4.2\n" +
		"33 22 0:43 / /srv/shared rw - tmpfs tmpfs rw\n" +
		"a line that is no mount\n" +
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
			t.Errorf("the folder %s is on %q, want %q", folder, got, want)
		}
	}
	if got := MountKindIn("", "/home/me"); got != "" {
		t.Errorf("a folder with no mount table is on %q, want no kind", got)
	}
}

// A link to a folder is on the file system of the folder it leads to, and so is a path below it that is not there yet, so a profile folder
// that is a link into a shared mount is on the kind of that mount. On Linux a link to /proc leads onto the proc file system
func TestAFolderIsOnTheFileSystemItsLinksLeadTo(t *testing.T) {
	dir := t.TempDir()
	kind := MountKind(dir)
	if runtime.GOOS == "linux" && kind == "" {
		t.Fatalf("the folder %s is on no kind of file system", dir)
	}
	linked := filepath.Join(t.TempDir(), "linked")
	if err := os.Symlink(dir, linked); err != nil {
		t.Skipf("the system refuses to make a link: %v", err)
	}
	for _, path := range []string{linked, filepath.Join(linked, "missing", "deeper")} {
		if got := MountKind(path); got != kind {
			t.Errorf("%s is on %q, want %q as the folder its link leads to", path, got, kind)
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
		t.Errorf("a link to /proc leads onto %q, want proc", got)
	}
}

// Every kind a folder shared with a virtual machine or a network share is named by is in one list only, so no file system is both
func TestNoKindIsBothSharedWithAMachineAndOverANetwork(t *testing.T) {
	network := map[string]bool{}
	for _, kind := range NetworkKinds {
		network[kind] = true
	}
	for _, kind := range VMKinds {
		if network[kind] {
			t.Errorf("%s is both a kind shared with a virtual machine and a network kind", kind)
		}
	}
	if !network[RemoteKind] {
		t.Errorf("the kind Windows gives a network share, %s, is not a network kind", RemoteKind)
	}
}
