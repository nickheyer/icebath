package tools

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/generation"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/tools"
)

// TestMediaResultsStayWholeInPreviews verifies that media generation tools mark their previews as whole.
func TestMediaResultsStayWholeInPreviews(t *testing.T) {
	defs := (&registrant{}).Tools()
	names := []string{Image, Upscale, Video}
	if len(defs) != len(names) {
		t.Fatalf("got %d tools, want %v", len(defs), names)
	}
	for i, def := range defs {
		if p := def.Preview; def.Name != names[i] || !p.Whole || p.Long || len(p.Bodies) > 0 || len(p.Scalars) > 0 {
			t.Errorf("%s preview = %+v, want Whole=true for %s", def.Name, p, names[i])
		}
	}
}

type fakeGen struct{}

func (fakeGen) Services(*config.Config) []generation.Service {
	return []generation.Service{{
		Name:  "fake",
		Title: "Fake",
		Ready: func(*config.Config) bool { return true },
		Images: &generation.Images{
			Section: "image_gen.fake",
			Model:   "image_gen.fake.model",
			Models: func(context.Context, *config.Config) []generation.Model {
				return []generation.Model{{ID: "model-a", Default: true}, {ID: "model-b"}}
			},
			Takes: func(*config.Config) generation.ImageTakes { return generation.ImageTakes{} },
			Generate: func(_ context.Context, _ *generation.Job, req generation.ImageRequest) generation.Result {
				return generation.Call{Provider: "fake", Model: req.Model, Prompt: req.Prompt}.Made("/cache/a.png", "image", nil)
			},
		},
	}}
}

func TestImageGenerateAcceptsDeclaredModelWithoutStrayWarning(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	gen := generation.New(cfg)
	gen.Register(fakeGen{})
	hk := hooks.New(cfg)
	tl := tools.New(cfg, hk)
	tm := terminal.New(cfg, hk)
	Register(&tl.Registry, gen, tm, &tools.Journal{Name: "test"})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = tl.Close()
		cfg.Close()
	})

	out := tl.Invoke(context.Background(), &tools.Call{
		Name: Image,
		Args: map[string]any{"prompt": "red cube", "model": "model-b"},
		Env:  &tools.Env{Config: cfg},
	})
	if !strings.Contains(out, `"model":"model-b"`) {
		t.Fatalf("image_generate output = %s, want model-b", out)
	}
	if strings.Contains(out, "not a parameter") || strings.Contains(out, "unknown parameter") {
		t.Fatalf("image_generate reported model as a stray parameter: %s", out)
	}
}
