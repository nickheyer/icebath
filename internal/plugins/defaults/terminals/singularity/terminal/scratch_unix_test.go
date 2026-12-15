//go:build !windows

package terminal

import (
	"os"
	"path/filepath"
	"testing"
)

// The account's folder on a scratch volume is often readable by its group or by everyone. It is used as long as nobody else can
// write to it, and its mode is left as it is; only the folder for sandboxes inside it is made this account's alone.
func TestSharedScratchJudgesTheAccountFolderByWhoCanWriteToIt(t *testing.T) {
	t.Parallel()
	for _, row := range []struct {
		mode os.FileMode
		used bool
	}{{0o700, true}, {0o750, true}, {0o755, true}, {0o770, false}, {0o757, false}, {0o775, false}} {
		parent := t.TempDir()
		path := filepath.Join(parent, "icebath-agent")
		if err := os.Chmod(parent, row.mode); err != nil {
			t.Fatal(err)
		}
		if got := prepareSharedScratch(path); got != row.used {
			t.Errorf("prepareSharedScratch below a %o folder = %v, want %v", row.mode, got, row.used)
		}
		if got := verifiedScratchDir(path); got != row.used {
			t.Errorf("verifiedScratchDir below a %o folder = %v, want %v", row.mode, got, row.used)
		}
		if st, err := os.Stat(parent); err != nil || st.Mode().Perm() != row.mode {
			t.Errorf("the %o folder now has mode %v (%v), want it unchanged", row.mode, st.Mode().Perm(), err)
		}
	}
}

// The folder for sandboxes is this account's alone, whatever mode it was left with.
func TestSharedScratchMakesItsOwnFolderPrivate(t *testing.T) {
	t.Parallel()
	parent := t.TempDir()
	path := filepath.Join(parent, "icebath-agent")
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o750); err != nil {
		t.Fatal(err)
	}
	if verifiedScratchDir(path) {
		t.Fatal("a folder for sandboxes that the group can read counted as safe before it was prepared")
	}
	if !prepareSharedScratch(path) || !verifiedScratchDir(path) {
		t.Fatal("failed to secure Icebath's own directory")
	}
	if st, err := os.Stat(path); err != nil || st.Mode().Perm() != 0o700 {
		t.Fatalf("the folder for sandboxes has mode %v (%v), want 0700", st.Mode().Perm(), err)
	}
}

// A scratch volume this account cannot write to is used when an administrator made the account its folder there, and holds nothing
// for an account without one.
func TestSharedScratchUsesAnAccountFolderInAVolumeItCannotWriteTo(t *testing.T) {
	t.Parallel()
	if os.Getuid() == 0 {
		t.Skip("root can write to every folder")
	}
	volume := t.TempDir()
	mine := filepath.Join(volume, "someone")
	if err := os.Mkdir(mine, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(volume, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(volume, 0o700) })
	if usable, refused := sharedScratch(filepath.Join(mine, "icebath-agent")); !usable || refused {
		t.Fatalf("sharedScratch in an account folder of a read-only volume = (%v, %v), want it used", usable, refused)
	}
	missing := filepath.Join(volume, "nobody", "icebath-agent")
	if usable, refused := sharedScratch(missing); usable || refused {
		t.Fatalf("sharedScratch without an account folder in a read-only volume = (%v, %v), want neither used nor refused", usable, refused)
	}
	if _, err := os.Lstat(filepath.Dir(missing)); !os.IsNotExist(err) {
		t.Fatalf("an account folder was made in a volume that cannot be written to: %v", err)
	}
}

// In a scratch volume everyone can write to, the account's folder is made when it is missing, for this account alone.
func TestSharedScratchMakesTheAccountFolderInAVolumeItCanWriteTo(t *testing.T) {
	t.Parallel()
	volume := t.TempDir()
	path := filepath.Join(volume, "someone", "icebath-agent")
	if usable, refused := sharedScratch(path); !usable || refused {
		t.Fatalf("sharedScratch in a writable volume = (%v, %v), want it used", usable, refused)
	}
	for _, dir := range []string{filepath.Dir(path), path} {
		if st, err := os.Stat(dir); err != nil || st.Mode().Perm() != 0o700 {
			t.Fatalf("%s has mode %v (%v), want 0700", dir, st.Mode().Perm(), err)
		}
	}
}
