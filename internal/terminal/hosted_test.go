package terminal

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	terminalconfig "github.com/nickheyer/icebath/v2/internal/terminal/config"
)

// places provides local, container, and remote test backends.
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
		t.Error("Sandboxed returned unexpected result")
	}
	// Sandbox paths inside CacheDirs map back to host files.
	if seen := tm.Visible(in("box"), kept); seen != "/root/.icebath/cache/images/img_1.png" {
		t.Errorf("Visible returned %q", seen)
	}
	for backend, named := range map[string]string{"box": "/root/.icebath/cache/images/img_1.png", "here": kept, "far": kept} {
		if host := tm.Hosted(in(backend), named); host != kept {
			t.Errorf("Hosted(%s, %q) = %q, want %q", backend, named, host, kept)
		}
	}
	// Paths outside CacheDirs, bare cache directories, and traversal paths do not resolve to host files.
	for _, named := range []string{"/root/.icebath/auth.json", "/root/.icebath/cache/images", "/root/.icebath/cache/images/../../auth.json",
		"/etc/passwd", "cache/images/img_1.png", "", filepath.Join(profile, "auth.json"), filepath.Join(profile, "cache", "images")} {
		if host := tm.Hosted(in("box"), named); host != "" {
			t.Errorf("Hosted(%q) = %q, want empty", named, host)
		}
	}
	// Paths under the mounted host folder map to the corresponding host path.
	shared := filepath.Join(dir, "project")
	for _, c := range []struct{ path, mount, want string }{{"/workspace/a/b.png", "/workspace", filepath.Join(shared, "a", "b.png")},
		{"/workspace", "/workspace/", shared}, {"/workspace2/a.png", "/workspace", ""}, {"/elsewhere/a.png", "/workspace", ""},
		{"/workspace/../etc/passwd", "/workspace", ""}, {"", "/workspace", ""}, {"/workspace/a.png", "", ""}} {
		if got := Unmounted(c.path, shared, c.mount); got != c.want {
			t.Errorf("Unmounted(%q, %q) = %q, want %q", c.path, c.mount, got, c.want)
		}
	}
	if got := Unmounted("/workspace/a.png", "", "/workspace"); got != "" {
		t.Errorf("Unmounted without host folder = %q, want empty", got)
	}
}
