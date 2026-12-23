package server

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/client"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/prompt"
	"github.com/lotekrelay/icebath/v2/internal/server"
	serverserver "github.com/lotekrelay/icebath/v2/internal/server/server"
	"github.com/lotekrelay/icebath/v2/internal/surface"
	promptv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/prompt/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/prompt/v1/promptv1connect"
)

// previewing is a prompt builder that answers every preview with a one-section prompt and remembers the surface each preview was for.
type previewing struct {
	mu    sync.Mutex
	asked []string
}

func (p *previewing) Sections(_ context.Context, env *prompt.Env) ([]prompt.Section, error) {
	return []prompt.Section{{Tier: prompt.Stable, Name: "advice", Text: "Advice for " + env.Platform + "."}}, nil
}

func (p *previewing) Refresh(context.Context, *config.Config, string) error { return nil }

func (p *previewing) Preview(_ context.Context, cfg *config.Config, directory, platform string) (*prompt.Env, map[string]string, error) {
	p.mu.Lock()
	p.asked = append(p.asked, platform)
	p.mu.Unlock()
	return &prompt.Env{Config: cfg, Cwd: directory, Platform: platform}, map[string]string{}, nil
}

// last returns the surface of the latest preview.
func (p *previewing) last() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.asked) == 0 {
		return ""
	}
	return p.asked[len(p.asked)-1]
}

// promptServer serves PromptService and the hello of ServerService over a new settings folder, with the prompt host it serves.
func promptServer(t *testing.T) (*server.Server, *prompt.Prompt) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	srv := server.New(cfg)
	t.Cleanup(func() { srv.Close() })
	p := prompt.New()
	Register(srv, cfg, p)
	serverserver.Register(srv)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	return srv, p
}

// window returns the prompt client of a new window of srv, which says hello as a client of kind when kind is not empty.
func window(t *testing.T, srv *server.Server, kind string) promptv1connect.PromptServiceClient {
	t.Helper()
	id := client.NewIdentity("default")
	conn := client.InProcess(srv.Services, id)
	if kind != "" {
		if _, err := client.Hello(t.Context(), conn, client.Info{Name: "acme", Kind: kind}, nil); err != nil {
			t.Fatalf("Hello as %s: %v", kind, err)
		}
	}
	return promptv1connect.NewPromptServiceClient(conn)
}

// TestTheSurfacesAClientCanPreview verifies that PromptService.Surfaces lists every surface of prompt.Surfaces in order, a client of no
// stated kind first, that a session whose maker names no surface is no terminal session, and that the surface of the caller is the
// client kind its window declared, else that unstated surface.
func TestTheSurfacesAClientCanPreview(t *testing.T) {
	srv, _ := promptServer(t)
	listed, err := window(t, srv, "").Surfaces(t.Context(), &promptv1.SurfacesRequest{})
	if err != nil {
		t.Fatal(err)
	}
	var names, want []string
	for _, each := range listed.GetSurfaces() {
		if each.GetTitle() == "" {
			t.Errorf("surface %q has no title", each.GetName())
		}
		names = append(names, each.GetName())
	}
	for _, each := range prompt.Surfaces() {
		want = append(want, each.Name)
	}
	if !slices.Equal(names, want) {
		t.Errorf("Surfaces() lists %v, want %v", names, want)
	}
	if len(names) == 0 || names[0] != surface.Local || listed.GetUnstated() != surface.Local || listed.GetCaller() != surface.Local {
		t.Errorf("Surfaces() = %v, unstated %q, caller %q, want the client of no stated kind first, unstated and the caller's",
			names, listed.GetUnstated(), listed.GetCaller())
	}
	for _, kind := range surface.Kinds() {
		if !slices.Contains(names, kind) {
			t.Errorf("Surfaces() leaves out the client kind %q", kind)
		}
	}
	if slices.ContainsFunc(listed.GetSurfaces(), func(each *promptv1.Surface) bool {
		return each.GetName() == surface.TUI && each.GetTitle() != "Terminal clients"
	}) {
		t.Error("the terminal surface is not titled as the surface of terminal clients")
	}
	desktop, err := window(t, srv, surface.Desktop).Surfaces(t.Context(), &promptv1.SurfacesRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if desktop.GetCaller() != surface.Desktop || desktop.GetUnstated() != surface.Local {
		t.Errorf("a desktop window is told caller %q and unstated %q, want desktop and local", desktop.GetCaller(), desktop.GetUnstated())
	}
}

// TestASizeIsBuiltForTheCallersSurface verifies that PromptService.Size refuses with no prompt builder, builds the prompt for the
// surface the request names, and with none named for the surface a session of the caller runs on.
func TestASizeIsBuiltForTheCallersSurface(t *testing.T) {
	srv, p := promptServer(t)
	plain := window(t, srv, "")
	if _, err := plain.Size(t.Context(), &promptv1.SizeRequest{}); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Errorf("Size with no prompt builder = %v, want FailedPrecondition", err)
	}
	builder := &previewing{}
	p.Register(builder)
	sized, err := plain.Size(t.Context(), &promptv1.SizeRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if builder.last() != surface.Local || sized.GetPlatform() != surface.Local {
		t.Errorf("Size with no surface from a window of no kind was built for %q and says %q, want local", builder.last(), sized.GetPlatform())
	}
	if len(sized.GetSections()) != 1 || sized.GetSections()[0].GetName() != "advice" || sized.GetChars() == 0 {
		t.Errorf("Size sections = %v, chars %d, want the one advice section", sized.GetSections(), sized.GetChars())
	}
	if _, err := plain.Size(t.Context(), &promptv1.SizeRequest{Platform: " TUI "}); err != nil || builder.last() != surface.TUI {
		t.Errorf("Size for TUI was built for %q (%v), want tui", builder.last(), err)
	}
	if _, err := window(t, srv, surface.Mobile).Size(t.Context(), &promptv1.SizeRequest{}); err != nil || builder.last() != surface.Mobile {
		t.Errorf("Size with no surface from a mobile window was built for %q (%v), want mobile", builder.last(), err)
	}
}
