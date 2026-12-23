package terminal

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	terminalconfig "github.com/lotekrelay/icebath/v2/internal/terminal/config"
)

func TestWithheldPlacesAProfileFolderDeclaredUnderTheHome(t *testing.T) {
	for _, c := range []struct {
		p, home, profile string
		kept             bool
	}{
		{"/home/u/.icebath-remote/x/credentials/a", "/home/u", "~/.icebath-remote", true},
		{"/home/u/.icebath-remote/x/skills/s/SKILL.md", "/home/u/", "~/.icebath-remote", true},
		{"/home/u/.icebath-remote", "/home/u", "~/.icebath-remote", true},
		{"/home/u/project/out.png", "/home/u", "~/.icebath-remote", false},
		{"/home/u/.icebath-remotely/out.png", "/home/u", "~/.icebath-remote", false},
		{"/srv/u/.icebath-remote/x/skills/s/SKILL.md", "/home/u", "~/.icebath-remote", false},
		// An unknown home matches the folder wherever it sits.
		{"/home/u/.icebath-remote/x/skills/s/SKILL.md", "", "~/.icebath-remote", true},
		{"/srv/u/.icebath-remote/x/skills/s/SKILL.md", "", "~/.icebath-remote", true},
		{"/home/u/project/out.png", "", "~/.icebath-remote", false},
		{"/home/u/.icebath-remotely/out.png", "", "~/.icebath-remote", false},
		// A profile folder that is a home withholds every path when that home is unknown.
		{"/home/u/x", "/home/u", "~", true},
		{"/tmp/x", "/home/u", "~", false},
		{"/tmp/x", "", "~", true},
		{"/tmp/x", "/home/u", "~other", true},
		// Another account's home is never the sandbox home.
		{"/home/other/.icebath/a", "/home/u", "~other/.icebath", true},
		{"/home/u/out.png", "/home/u", "~other/.icebath", false},
		{"/root/.icebath/a", "/root", "/root/.icebath", true},
		{"/root/out.png", "/root", "/root/.icebath", false},
		// The real folders behind common linked system folders.
		{"/run/secrets/kubernetes.io/serviceaccount/token", "/home/u", "", true},
		{"/private/etc/master.passwd", "/Users/u", "", true},
		{"/private/var/root/.ssh/id_ed25519", "/Users/u", "", true},
		{"/private/tmp/out.png", "/Users/u", "", false},
	} {
		if got := Withheld(config.Secrets{}, c.p, c.home, c.profile); got != c.kept {
			t.Errorf("Withheld(%q, home %q, profile %q) = %v, want %v", c.p, c.home, c.profile, got, c.kept)
		}
	}
}

// remotes provides a test backend that keeps each profile's files in a folder under the remote user's home, the way the SSH backend does.
type remotes struct{}

func (remotes) Backends() []Backend {
	return []Backend{{Name: "far", Title: "Far", Remote: true, Home: "~/.icebath-remote",
		HomeFor: func(*config.Config) string { return "~/.icebath-remote/x" }}}
}

// farbox is a remote environment with a file system kept in a folder on this computer, which is the root of that file system.
type farbox struct {
	Environment
	root string
	// Sandbox user's home, or empty when the backend could not tell
	home string
}

func (f *farbox) SandboxHome() string     { return f.home }
func (f *farbox) Mount() (string, string) { return "", "" }

func (f *farbox) FetchRealpath(_ context.Context, remote string) string {
	real, err := filepath.EvalSymlinks(filepath.Join(f.root, filepath.FromSlash(remote)))
	if err != nil {
		return ""
	}
	rel, err := filepath.Rel(f.root, real)
	if err != nil || !filepath.IsLocal(rel) && rel != "." {
		return ""
	}
	return filepath.ToSlash(filepath.Join("/", rel))
}

func (f *farbox) FetchFile(_ context.Context, remote, local string, _ int) error {
	data, err := os.ReadFile(filepath.Join(f.root, filepath.FromSlash(remote)))
	if err != nil {
		return &FetchError{Reason: "the file could not be read"}
	}
	return os.WriteFile(local, data, 0o600)
}

// far is a profile set to the far backend, the terminal serving it, and a remote environment with an empty file system.
type far struct {
	cfg *config.Config
	tm  *Terminal
	box *farbox
}

// newFar builds a default profile that runs commands on the far backend, over a remote file system in a temporary folder.
func newFar(t *testing.T) *far {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	base := config.New(filepath.Join(dir, "home"))
	tm := New(base, hooks.New(base))
	tm.Register(remotes{})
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
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return &far{cfg: base.With(&config.Layer{Values: map[string]any{terminalconfig.Backend: "far"}}), tm: tm, box: &farbox{root: root}}
}

// planted writes data at path, a host path or a remote path when root is the remote file system's folder.
func planted(t *testing.T, root, path string, data []byte) string {
	t.Helper()
	at := filepath.Join(root, filepath.FromSlash(path))
	if err := os.MkdirAll(filepath.Dir(at), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(at, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return at
}

// fetch runs Fetched for named on a far environment lease.
func (f *far) fetch(t *testing.T, named string) (string, *Unsent) {
	t.Helper()
	backend, err := f.tm.Configured(f.cfg)
	if err != nil {
		t.Fatal(err)
	}
	lease := &Lease{Env: f.box, Backend: backend, t: f.tm, cfg: f.cfg}
	return f.tm.Fetched(t.Context(), f.cfg, func() *Lease { return lease }, named, false, 1<<20)
}

// shot is a small file that reads as an image.
var shot = append([]byte("\x89PNG\r\n\x1a\n"), bytes.Repeat([]byte{7}, 56)...)

func TestFetchedWithholdsTheRemoteProfileFolder(t *testing.T) {
	f := newFar(t)
	kept := []string{"/home/u/.icebath-remote/x/credentials/a", "/home/u/.icebath-remote/x/skills/s/SKILL.md",
		"/home/u/.icebath-remote/y/skills/s/SKILL.md"}
	for _, named := range kept {
		planted(t, f.box.root, named, []byte("token"))
	}
	planted(t, f.box.root, "/home/u/project/out.png", shot)
	for _, home := range []string{"/home/u", ""} {
		f.box.home = home
		for _, named := range kept {
			if got, unsent := f.fetch(t, named); unsent == nil || unsent.Kind != UnsentKept {
				t.Errorf("with home %q, %s gave %q, %+v; want it withheld", home, named, got, unsent)
			}
		}
		got, unsent := f.fetch(t, "/home/u/project/out.png")
		if unsent != nil {
			t.Fatalf("with home %q, a project file was not sent: %+v", home, unsent)
		}
		if data, err := os.ReadFile(got); err != nil || !bytes.Equal(data, shot) {
			t.Errorf("with home %q, the project file was sent as %q holding %d bytes (%v)", home, got, len(data), err)
		}
	}
	f.box.home = "/home/u"
	if got, unsent := f.fetch(t, "~/.icebath-remote/x/credentials/a"); unsent == nil || unsent.Kind != UnsentKept {
		t.Errorf("the profile folder named under ~ gave %q, %+v; want it withheld", got, unsent)
	}
}

func TestFetchedReadsACachedFileFromThisComputerByItsRemotePath(t *testing.T) {
	f := newFar(t)
	f.box.home = "/home/u"
	host := planted(t, f.cfg.ProfileDir(f.cfg.Profile()), "cache/images/img_1.png", shot)
	// The remote copy is stale, so a send that reads it differs from one that reads this computer's file.
	planted(t, f.box.root, "/home/u/.icebath-remote/x/cache/images/img_1.png", []byte("stale"))
	for _, named := range []string{"/home/u/.icebath-remote/x/cache/images/img_1.png", "~/.icebath-remote/x/cache/images/img_1.png"} {
		if got, unsent := f.fetch(t, named); unsent != nil || got != host {
			t.Errorf("%s gave %q, %+v; want this computer's %q", named, got, unsent, host)
		}
	}
	if got, unsent := f.fetch(t, "/home/u/.icebath-remote/x/cache/images/none.png"); unsent == nil || unsent.Kind != UnsentMissing {
		t.Errorf("a cached file missing here gave %q, %+v; want it missing", got, unsent)
	}
}

func TestFetchedWithholdsAProfileFolderReachedThroughALinkedHome(t *testing.T) {
	f := newFar(t)
	f.box.home = "/home/u"
	planted(t, f.box.root, "/data/u/.icebath-remote/x/credentials/a", []byte("token"))
	planted(t, f.box.root, "/data/u/.aws/credentials", []byte("token"))
	planted(t, f.box.root, "/data/u/project/out.png", shot)
	if err := os.MkdirAll(filepath.Join(f.box.root, "home"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("..", "data", "u"), filepath.Join(f.box.root, "home", "u")); err != nil {
		t.Skipf("symbolic links cannot be made here: %v", err)
	}
	for name, target := range map[string]string{"key.png": "../.icebath-remote/x/credentials/a", "aws.png": "../.aws/credentials"} {
		if err := os.Symlink(filepath.FromSlash(target), filepath.Join(f.box.root, "data", "u", "project", name)); err != nil {
			t.Fatal(err)
		}
	}
	for _, named := range []string{"/home/u/project/key.png", "/data/u/project/key.png", "/data/u/.icebath-remote/x/credentials/a",
		"/home/u/project/aws.png", "/data/u/.aws/credentials"} {
		if got, unsent := f.fetch(t, named); unsent == nil || unsent.Kind != UnsentKept {
			t.Errorf("%s gave %q, %+v; want it withheld", named, got, unsent)
		}
	}
	got, unsent := f.fetch(t, "/home/u/project/out.png")
	if unsent != nil {
		t.Fatalf("a project file in the linked home was not sent: %+v", unsent)
	}
	if data, err := os.ReadFile(got); err != nil || !bytes.Equal(data, shot) {
		t.Errorf("the project file was sent as %q holding %d bytes (%v)", got, len(data), err)
	}
}
