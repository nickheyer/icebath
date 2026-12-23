package generation

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	generationconfig "github.com/lotekrelay/icebath/v2/internal/generation/config"
)

// enlarger is a test image service with schema-validated custom arguments and upscale factors.
type enlarger struct {
	asked *UpscaleRequest
}

// enlargerTakes returns the test service's argument schema, defaults, and upscale factors.
func enlargerTakes() ImageTakes {
	return ImageTakes{
		Arguments: map[string]any{"type": "object", "properties": map[string]any{
			"steps":  map[string]any{"type": "integer", "minimum": 1, "maximum": 50},
			"style":  map[string]any{"type": "string", "enum": []any{"ink", "oil"}},
			"seed":   map[string]any{"type": "integer"},
			"prompt": map[string]any{"type": "string"},
		}},
		Defaults: map[string]any{"steps": 20, "missing": true},
		Factors:  []int{2, 4},
	}
}

func (e enlarger) Services(*config.Config) []Service {
	return []Service{{Name: "enlarger", Title: "Enlarger", Images: &Images{Section: "extensions.test.images.enlarger",
		Model: "extensions.test.images.enlarger.model", Takes: func(*config.Config) ImageTakes { return enlargerTakes() },
		Upscale: func(_ context.Context, _ *Job, request UpscaleRequest) Result {
			*e.asked = request
			return Call{Provider: "enlarger"}.Made("/cache/enlarged.png", "image", map[string]any{"upscale_factor": request.Factor})
		}}}}
}

func TestArgumentsCheckedAgainstTheSchema(t *testing.T) {
	takes := enlargerTakes()
	if _, ok := takes.Properties()["prompt"]; ok {
		t.Fatal("shared argument prompt should not be exposed in Properties()")
	}
	got, err := takes.Checked("Enlarger", map[string]any{"style": "ink", "seed": 7})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got["steps"] != 20 || got["style"] != "ink" || got["seed"] != 7 {
		t.Fatalf("Checked() = %v, want steps=20, style=ink, seed=7", got)
	}
	if got, err := takes.Checked("Enlarger", map[string]any{"steps": 30}); err != nil || got["steps"] != 30 {
		t.Fatalf("Checked() did not override default steps: got %v, err=%v", got, err)
	}
	var refused *Refusal
	_, err = takes.Checked("Enlarger", map[string]any{"steps": 80})
	if !errors.As(err, &refused) || !strings.Contains(err.Error(), "steps is 80, above the maximum of 50") {
		t.Fatalf("expected maximum validation error for steps=80, got %v", err)
	}
	_, err = takes.Checked("Enlarger", map[string]any{"style": "watercolour"})
	if !errors.As(err, &refused) || !strings.Contains(err.Error(), `style is "watercolour", expected one of "ink", "oil"`) {
		t.Fatalf("expected enum validation error for style=watercolour, got %v", err)
	}
	_, err = takes.Checked("Enlarger", map[string]any{"guidance": 7.5})
	if !errors.As(err, &refused) || !strings.Contains(err.Error(), "does not accept guidance") ||
		!strings.Contains(err.Error(), "seed, steps and style") {
		t.Fatalf("expected unknown argument refusal, got %v", err)
	}
	if _, err := (ImageTakes{}).Checked("Plain", map[string]any{"steps": 1}); err == nil {
		t.Fatal("expected refusal when passing argument to service with no custom arguments")
	}
	if got, err := (ImageTakes{}).Checked("Plain", nil); got != nil || err != nil {
		t.Fatalf("Checked(nil) on empty ImageTakes = %v, %v, want nil, nil", got, err)
	}
	unread := ImageTakes{Arguments: map[string]any{"type": "object", "properties": map[string]any{"steps": map[string]any{"type": "never"}}}}
	if _, err := unread.Checked("Broken", map[string]any{"steps": 1}); err == nil || !strings.Contains(err.Error(), "is invalid") {
		t.Fatalf("expected invalid schema refusal, got %v", err)
	}
}

func TestUpscaleTakesTheServicesFactors(t *testing.T) {
	var asked UpscaleRequest
	r := &Registry{}
	r.Register(enlarger{asked: &asked})
	services := r.Services(nil)
	if len(services) != 1 || services[0].Images.Upscale == nil {
		t.Fatal("expected Upscale callback to be registered")
	}
	takes := services[0].Images.Takes(nil)
	if factor, err := takes.Factor("Enlarger", 0); err != nil || factor != 2 {
		t.Fatalf("Factor(0) = %d, %v, want 2", factor, err)
	}
	if factor, err := takes.Factor("Enlarger", 4); err != nil || factor != 4 {
		t.Fatalf("Factor(4) = %d, %v, want 4", factor, err)
	}
	if _, err := takes.Factor("Enlarger", 3); err == nil || err.Error() != "Enlarger supports upscale factors 2 or 4, not 3." {
		t.Fatalf("Factor(3) error = %v", err)
	}
	if _, err := (ImageTakes{}).Factor("Plain", 2); err == nil {
		t.Fatal("expected error when service does not support upscaling")
	}
	result := services[0].Images.Upscale(context.Background(), &Job{}, UpscaleRequest{Image: "https://example.com/cat.png", Factor: 4})
	if !result.OK || asked.Factor != 4 || asked.Image != "https://example.com/cat.png" {
		t.Fatalf("Upscale request=%+v, result=%+v", asked, result)
	}
	if envelope := result.Envelope(Image); envelope["image"] != "/cache/enlarged.png" || envelope["upscale_factor"] != 4 {
		t.Fatalf("Envelope = %v", envelope)
	}
}

type studio struct {
	got *ImageRequest
}

func (s studio) Services(*config.Config) []Service {
	return []Service{{
		Name:  "studio",
		Title: "Studio",
		Ready: func(*config.Config) bool { return true },
		Images: &Images{
			Section: "image_gen.studio",
			Model:   "image_gen.studio.model",
			Models: func(context.Context, *config.Config) []Model {
				return []Model{{ID: "model-a", Default: true}, {ID: "model-b"}}
			},
			Default: func(context.Context, *config.Config) string { return "model-a" },
			Takes:   func(*config.Config) ImageTakes { return ImageTakes{} },
			Generate: func(_ context.Context, _ *Job, request ImageRequest) Result {
				*s.got = request
				return Call{Provider: "studio", Model: request.Model, Prompt: request.Prompt}.Made("/cache/out.png", "image", nil)
			},
		},
	}}
}

func TestDrawValidatesAndAppliesModelOverride(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	cfg.Register(config.Sections{{
		Key:   generationconfig.ImageKey,
		Title: "Images",
		Settings: []config.Setting{
			{Key: generationconfig.ImageProvider, Title: "Service", Default: "studio"},
			{Key: "image_gen.studio.model", Title: "Model", Default: "model-a"},
		},
	}})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })

	var asked ImageRequest
	r := &Registry{}
	r.Register(studio{got: &asked})
	job := &Job{Config: cfg}

	drawn := r.Draw(context.Background(), job, ImageRequest{Prompt: "sun"}, map[string]any{"model": "model-b"})
	if !drawn.OK || asked.Model != "model-b" || drawn.Model != "model-b" {
		t.Fatalf("Draw(given model-b) = %+v (asked=%+v), want OK with model-b", drawn.Result, asked)
	}

	// Explicit request.Model takes precedence over given["model"].
	drawn = r.Draw(context.Background(), job, ImageRequest{Prompt: "moon", Model: "model-a"}, map[string]any{"model": "model-b"})
	if !drawn.OK || asked.Model != "model-a" || drawn.Model != "model-a" {
		t.Fatalf("Draw(request model-a over given model-b) = %+v (asked=%+v), want model-a", drawn.Result, asked)
	}

	// An unlisted model ID is refused with the configured model in the message.
	drawn = r.Draw(context.Background(), job, ImageRequest{Prompt: "stars"}, map[string]any{"model": "vendor/model-z"})
	if drawn.OK || drawn.Type != "invalid_request" || !strings.Contains(drawn.Error, "model-a") {
		t.Fatalf("Draw(unlisted model) = %+v, want invalid_request naming model-a", drawn.Result)
	}
}
