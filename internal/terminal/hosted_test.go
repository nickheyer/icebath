package terminal

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	terminalconfig "github.com/nickheyer/icebath/v2/internal/terminal/config"
)

// Places commands run in: one that is part of this computer, and one that sees the profile's folder under a path of its own
type places struct{}

func (places) Backends() []Backend {
	return []Backend{{Name: "here", Title: "Here"}, {Name: "box", Title: "Box", Container: true, Home: "/root/.icebath"},
		{Name: "far", Title: "Far", Remote: true}}
}

func TestPathsOfASandboxAndOfThisComputer(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	base := config.New(dir)
	tm := New(base, hooks.New(base))
	tm.Register(places{})
	if err := base.Load(); err != nil {
		t.Fatal(err)
	}
	if err := base.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		tm.Close()
		base.Close()
	})
	in := func(backend string) *config.Config {
		return base.With(&config.Layer{Values: map[string]any{terminalconfig.Backend: backend}})
	}
	profile := base.ProfileDir("default")
	kept := filepath.Join(profile, "cache", "images", "img_1.png")
	if err := os.MkdirAll(filepath.Dir(kept), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(kept, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if tm.Sandboxed(in("here")) || !tm.Sandboxed(in("box")) || !tm.Sandboxed(in("far")) || tm.Sandboxed(in("nowhere")) {
		t.Error("which places see files of their own is told wrong")
	}
	// A file of the caches is named by the sandbox as the sandbox sees the cache, and stands for the file kept here
	if seen := tm.Visible(in("box"), kept); seen != "/root/.icebath/cache/images/img_1.png" {
		t.Errorf("the sandbox sees the file at %q", seen)
	}
	for backend, named := range map[string]string{"box": "/root/.icebath/cache/images/img_1.png", "here": kept, "far": kept} {
		if host := tm.Hosted(in(backend), named); host != kept {
			t.Errorf("%s names %q, which stands for %q", backend, named, host)
		}
	}
	// A path outside the caches stands for no file here, nor does a cache itself or a path that climbs out of one
	for _, named := range []string{"/root/.icebath/auth.json", "/root/.icebath/cache/images", "/root/.icebath/cache/images/../../auth.json",
		"/etc/passwd", "cache/images/img_1.png", "", filepath.Join(profile, "auth.json"), filepath.Join(profile, "cache", "images")} {
		if host := tm.Hosted(in("box"), named); host != "" {
			t.Errorf("%q stands for %q", named, host)
		}
	}
	// A path under the folder a sandbox shares with this computer is a path of that folder here
	shared := filepath.Join(dir, "project")
	for _, c := range []struct{ path, mount, want string }{{"/workspace/a/b.png", "/workspace", filepath.Join(shared, "a", "b.png")},
		{"/workspace", "/workspace/", shared}, {"/workspace2/a.png", "/workspace", ""}, {"/elsewhere/a.png", "/workspace", ""},
		{"/workspace/../etc/passwd", "/workspace", ""}, {"", "/workspace", ""}, {"/workspace/a.png", "", ""}} {
		if got := Unmounted(c.path, shared, c.mount); got != c.want {
			t.Errorf("Unmounted(%q, %q) = %q, want %q", c.path, c.mount, got, c.want)
		}
	}
	if got := Unmounted("/workspace/a.png", "", "/workspace"); got != "" {
		t.Errorf("a sandbox without a shared folder gave %q", got)
	}
}
