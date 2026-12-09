package prompt

import (
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/prompt"
)

// Makes a link at the path to the target, skipping the test where the system refuses to make one
func soulLink(t *testing.T, target, path string) {
	t.Helper()
	if err := os.Symlink(target, path); err != nil {
		t.Skipf("the system refuses to make a link: %v", err)
	}
}

// A SOUL.md that is a link pointing nowhere, back at itself or round a cycle of two is replaced by a file holding the default identity, which
// the agent takes, and nothing is written through the link. A link to a file of the user's own stays a link, and the agent takes what the
// file says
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
		{"a link to nothing", func() { soulLink(t, filepath.Join(dir, "gone.md"), path) }},
		{"a link to itself", func() { soulLink(t, soulFile, path) }},
		{"two links to each other", func() {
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
			t.Errorf("with %s, the agent is %q, want the default identity", c.name, got)
		}
		info, err := os.Lstat(path)
		if err != nil || info.Mode()&fs.ModeSymlink != 0 || !info.Mode().IsRegular() {
			t.Fatalf("with %s, %s is left as %v (%v), want a file", c.name, soulFile, info, err)
		}
		if data, err := os.ReadFile(path); err != nil || string(data) != defaultIdentity {
			t.Errorf("with %s, %s holds %q (%v), want the default identity", c.name, soulFile, data, err)
		}
		if _, err := os.Stat(filepath.Join(dir, "gone.md")); !os.IsNotExist(err) {
			t.Errorf("with %s, the file the link named was made through it: %v", c.name, err)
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
		t.Errorf("with a link to a file of the user's own, the agent is %q", got)
	}
	if info, err := os.Lstat(path); err != nil || info.Mode()&fs.ModeSymlink == 0 {
		t.Errorf("a link to a file of the user's own was replaced: %v (%v)", info, err)
	}
}
