package tools

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/auxiliary"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/models"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/speech"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/internal/transport"
)

// TestSpeechResultsStayWholeInPreviews verifies that text_to_speech results use whole-card previews.
func TestSpeechResultsStayWholeInPreviews(t *testing.T) {
	defs := (&registrant{}).Tools()
	if len(defs) != 1 || defs[0].Name != Name {
		t.Fatalf("got %d tools, want %s", len(defs), Name)
	}
	if p := defs[0].Preview; !p.Whole || p.Long || len(p.Bodies) > 0 || len(p.Scalars) > 0 {
		t.Errorf("%s preview = %+v, want Preview{Whole: true}", Name, p)
	}
}

// TestRelativeOutputPathLandsInTheSessionFolder checks that a relative output_path is saved in the session's folder and reported to
// checkpoints as that folder, that an absolute path and a path under the home folder are kept as given, and that a relative path in a
// session with no folder is refused.
func TestRelativeOutputPathLandsInTheSessionFolder(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir).In("default")
	host := terminal.New(cfg, hooks.New(cfg))
	t.Cleanup(func() { host.Close() })
	r := &registrant{terminal: host}
	session := filepath.Join(dir, "session")
	asking := func(path, cwd string) *tools.Call {
		return &tools.Call{Name: Name, SessionID: "session-a", Args: map[string]any{"output_path": path}, Env: &tools.Env{Config: cfg, Cwd: cwd}}
	}
	relative := filepath.Join("clips", "a.mp3")
	if path, refusal := r.placed(asking(relative, session)); refusal != "" || filepath.Clean(path) != filepath.Join(session, relative) {
		t.Fatalf("placed(%s) = %q, %q; want it in %s", relative, path, refusal, session)
	}
	if _, folder, ok := r.saving(asking(relative, session)); !ok || folder != filepath.Join(session, "clips") {
		t.Fatalf("saving(%s) reports folder %q, %t; want %s", relative, folder, ok, filepath.Join(session, "clips"))
	}
	for _, given := range []string{filepath.Join(dir, "elsewhere", "a.mp3"), "~/clips/a.mp3"} {
		if path, refusal := r.placed(asking(given, session)); refusal != "" || path != given {
			t.Fatalf("placed(%s) = %q, %q; want it kept as given", given, path, refusal)
		}
	}
	if path, refusal := r.placed(asking(relative, "")); path != "" || !strings.Contains(refusal, "is relative") {
		t.Fatalf("placed(%s) with no session folder = %q, %q; want a refusal", relative, path, refusal)
	}
	if path, refusal := r.placed(asking("", session)); path != "" || refusal != "" {
		t.Fatalf("placed with no output_path = %q, %q; want neither", path, refusal)
	}
}

// heard counts the starts a Starter registrant hears of, by tool call ID.
type heard map[string]int

func (h heard) Tools() []tools.Def { return nil }

func (h heard) Starting(_ context.Context, call *tools.Call) { h[call.ToolCallID]++ }

// TestRefusedOutputPathNeverStarts runs text_to_speech through a registry with a relative output_path in a session that has no folder,
// and checks that the call is refused before a Starter hears of it.
func TestRefusedOutputPathNeverStarts(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	providers := provider.New(cfg)
	helpers := auxiliary.New(cfg, &providers.Registry, models.New(cfg, &providers.Registry), nil)
	points := hooks.New(cfg)
	host := terminal.New(cfg, points)
	t.Cleanup(func() { host.Close() })
	sp := speech.New(cfg, packages.New(cfg), host, &providers.Registry, &credentials.New().Registry, &transport.New(cfg).Registry, helpers,
		points, &tools.New(cfg, nil).Registry)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	r := &registrant{speech: sp, terminal: host}
	starts := heard{}
	registry := &tools.Registry{}
	registry.Register(starts)
	def := r.Tools()[0]
	out := registry.Whole(t.Context(), def, &tools.Call{Name: Name, ToolCallID: "call-relative", SessionID: "session-a",
		Args: map[string]any{"text": "Hello there.", "output_path": "a.mp3"}, Env: &tools.Env{Config: cfg}})
	if !strings.Contains(out, "is relative") || starts["call-relative"] != 0 {
		t.Fatalf("result %q with %d starts heard, want the relative path refused and no start", out, starts["call-relative"])
	}
	if _, err := os.Lstat("a.mp3"); err == nil {
		t.Fatal("a.mp3 was written in the process's working folder")
	}
}
