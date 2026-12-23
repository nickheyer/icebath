package prompt

import (
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/prompt"
)

// Creates a symlink from path to target, skipping if the OS forbids symlinks.
func soulLink(t *testing.T, target, path string) {
	t.Helper()
	if err := os.Symlink(target, path); err != nil {
		t.Skipf("symlinks unsupported: %v", err)
	}
}

// Verifies broken or cyclic SOUL.md symlinks are replaced with a regular file containing defaultIdentity without following the link target, while valid symlinks are preserved.
func TestABrokenSoulLinkIsReplacedByTheDefaultIdentity(t *testing.T) {
	cfg := config.New(t.TempDir())
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	dir := cfg.ProfileDir("default")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path, other := filepath.Join(dir, soulFile), filepath.Join(dir, "other.md")
	env := &prompt.Env{Config: cfg}
	for _, c := range []struct {
		name string
		make func()
	}{
		{"dangling symlink", func() { soulLink(t, filepath.Join(dir, "gone.md"), path) }},
		{"self-referential symlink", func() { soulLink(t, soulFile, path) }},
		{"cyclic symlink", func() {
			soulLink(t, soulFile, other)
			soulLink(t, "other.md", path)
		}},
	} {
		for _, old := range []string{path, other} {
			if err := os.Remove(old); err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
		}
		c.make()
		if got := identity(t.Context(), env); got != defaultIdentity {
			t.Errorf("with %s, identity = %q, want defaultIdentity", c.name, got)
		}
		info, err := os.Lstat(path)
		if err != nil || info.Mode()&fs.ModeSymlink != 0 || !info.Mode().IsRegular() {
			t.Fatalf("with %s, %s mode = %v (%v), want regular file", c.name, soulFile, info, err)
		}
		if data, err := os.ReadFile(path); err != nil || string(data) != defaultIdentity {
			t.Errorf("with %s, %s = %q (%v), want defaultIdentity", c.name, soulFile, data, err)
		}
		if _, err := os.Stat(filepath.Join(dir, "gone.md")); !os.IsNotExist(err) {
			t.Errorf("with %s, dangling symlink target was created: %v", c.name, err)
		}
	}

	own := filepath.Join(dir, "mine.md")
	if err := os.WriteFile(own, []byte("You are a test identity."), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	soulLink(t, own, path)
	if got := identity(t.Context(), env); got != "You are a test identity." {
		t.Errorf("valid symlink identity = %q, want test identity", got)
	}
	if info, err := os.Lstat(path); err != nil || info.Mode()&fs.ModeSymlink == 0 {
		t.Errorf("valid symlink was replaced: %v (%v)", info, err)
	}
}
