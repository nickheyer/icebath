package tools

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	terminalconfig "github.com/lotekrelay/icebath/v2/internal/terminal/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// shelf is a remote test sandbox holding files by their sandbox path, whose home is known or, when home is empty, unknown.
type shelf struct {
	home  string
	files map[string][]byte
}

func (s *shelf) Execute(context.Context, string, terminal.Exec) (*terminal.Result, error) {
	return &terminal.Result{}, nil
}
func (s *shelf) Cleanup(bool) error      { return nil }
func (s *shelf) Backend() string         { return "shelf" }
func (s *shelf) Cwd() string             { return "/srv/project" }
func (s *shelf) SetCwd(string)           {}
func (s *shelf) TempDir() string         { return "/tmp" }
func (s *shelf) Mount() (string, string) { return "", "" }
func (s *shelf) SandboxHome() string     { return s.home }
func (s *shelf) Persistent() bool        { return false }
func (s *shelf) SessionScoped() bool     { return true }
func (s *shelf) HostFiles() bool         { return false }

func (s *shelf) FetchRealpath(_ context.Context, remote string) string {
	if _, ok := s.files[remote]; ok {
		return remote
	}
	return ""
}

func (s *shelf) FetchFile(_ context.Context, remote, local string, _ int) error {
	data, ok := s.files[remote]
	if !ok {
		return &terminal.FetchError{Reason: "the file is not in the sandbox"}
	}
	return os.WriteFile(local, data, 0o600)
}

// shelves provides the remote shelf backend.
type shelves struct {
	box *shelf
}

func (s shelves) Backends() []terminal.Backend {
	return []terminal.Backend{{Name: "shelf", Title: "Shelf", Remote: true, Home: "/root/.icebath",
		Create: func(context.Context, *terminal.Spec) (terminal.Environment, error) { return s.box, nil }}}
}

// Verify a sandbox source named under ~ is read from the sandbox home once it is known, is refused while the home is unknown instead of
// being looked for in a folder called ~ inside the working folder, and that another account's home is refused.
func TestASandboxSourceUnderTheHomeNeedsTheHome(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	shells := terminal.New(cfg, hooks.New(cfg))
	box := &shelf{files: map[string][]byte{"/home/u/pic.png": []byte("picture"), "/srv/project/~/pic.png": []byte("wrong")}}
	shells.Register(shelves{box: box})
	t.Cleanup(func() {
		shells.Close()
		cfg.Close()
	})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	settings := cfg.With(&config.Layer{Values: map[string]any{terminalconfig.Backend: "shelf"}})
	r := &registrant{terminal: shells}
	call := &tools.Call{SessionID: "s", Env: &tools.Env{Config: settings, Cwd: "/srv/project"}}
	for named, said := range map[string]string{"~/pic.png": "no known home folder", "~other/pic.png": "another account's home folder"} {
		data, err := r.read(t.Context(), call, named)
		var refused *refusal
		if !errors.As(err, &refused) || refused.kind != "SourceNotFound" || !strings.Contains(refused.text, said) {
			t.Errorf("%s read %q, %v; want it refused saying %q", named, data, err, said)
		}
	}
	box.home = "/home/u"
	if data, err := r.read(t.Context(), call, "~/pic.png"); err != nil || string(data) != "picture" {
		t.Errorf("with the home known, ~/pic.png read %q, %v; want the file in the home", data, err)
	}
}
