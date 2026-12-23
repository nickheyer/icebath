package terminal

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	terminalconfig "github.com/lotekrelay/icebath/v2/internal/terminal/config"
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

// cellar provides a container test backend whose profile folder is declared with an absolute path.
type cellar struct{}

func (cellar) Backends() []Backend {
	return []Backend{{Name: "cellar", Title: "Cellar", Container: true, Home: "/root/.icebath"}}
}

// Verify a cache path in the profile's sandbox folder maps to this computer's file in both its absolute and its ~ form once an environment
// the profile keeps running tells the sandbox home, for a folder declared under ~ and for one declared with an absolute path, and that no
// running environment, another profile's environment, another home and another profile's folder place nothing.
func TestHostedPlacesTheProfileFolderInTheSandboxHome(t *testing.T) {
	f := newFar(t)
	f.tm.Register(cellar{})
	host := filepath.Join(f.cfg.ProfileDir(f.cfg.Profile()), "cache", "images", "img_1.png")
	keep := func(key string, env Environment, cfg *config.Config) {
		backend, err := f.tm.Configured(cfg)
		if err != nil {
			t.Fatal(err)
		}
		f.tm.mu.Lock()
		f.tm.kept[key] = &kept{env: env, backend: backend, config: cfg, sessions: map[string]bool{"s": true}}
		f.tm.mu.Unlock()
		t.Cleanup(func() {
			f.tm.mu.Lock()
			delete(f.tm.kept, key)
			f.tm.mu.Unlock()
		})
	}
	absolute, tilde := "/home/u/.icebath-remote/x/cache/images/img_1.png", "~/.icebath-remote/x/cache/images/img_1.png"
	if got := f.tm.Hosted(f.cfg, tilde); got != host {
		t.Errorf("Hosted(%q) = %q, want %q", tilde, got, host)
	}
	if got := f.tm.Hosted(f.cfg, absolute); got != "" {
		t.Errorf("with no environment running, Hosted(%q) = %q, want empty", absolute, got)
	}
	work := f.cfg.In("work").With(&config.Layer{Values: map[string]any{terminalconfig.Backend: "far"}})
	keep("work/far/session:s", &farbox{root: f.box.root, home: "/home/u"}, work)
	if got := f.tm.Hosted(f.cfg, absolute); got != "" {
		t.Errorf("with only another profile's environment running, Hosted(%q) = %q, want empty", absolute, got)
	}
	f.box.home = "/home/u/"
	keep("default/far/session:s", f.box, f.cfg)
	for _, named := range []string{absolute, tilde, "/home/u/.icebath-remote/x/cache/images/../images/img_1.png"} {
		if got := f.tm.Hosted(f.cfg, named); got != host {
			t.Errorf("Hosted(%q) = %q, want %q", named, got, host)
		}
	}
	for _, named := range []string{"/home/u/.icebath-remote/y/cache/images/img_1.png", "/srv/u/.icebath-remote/x/cache/images/img_1.png",
		"/home/u/.icebath-remote/x/auth.json", "/home/u/.icebath-remote/x/cache/images", "~other/.icebath-remote/x/cache/images/img_1.png"} {
		if got := f.tm.Hosted(f.cfg, named); got != "" {
			t.Errorf("Hosted(%q) = %q, want empty", named, got)
		}
	}
	room := f.cfg.With(&config.Layer{Values: map[string]any{terminalconfig.Backend: "cellar"}})
	if got := f.tm.Hosted(room, "~/.icebath/cache/images/img_1.png"); got != "" {
		t.Errorf("with no environment running, Hosted(~ form) = %q, want empty", got)
	}
	keep("default/cellar/session:s", &farbox{root: f.box.root, home: "/root"}, room)
	for _, named := range []string{"/root/.icebath/cache/images/img_1.png", "~/.icebath/cache/images/img_1.png"} {
		if got := f.tm.Hosted(room, named); got != host {
			t.Errorf("Hosted(%q) = %q, want %q", named, got, host)
		}
	}
}
