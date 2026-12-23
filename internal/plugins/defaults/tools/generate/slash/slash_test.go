package slash

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/generation"
	generateserver "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/generate/server"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/server/servertest"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// Settings the fake service keeps its image model and its video model in.
const (
	fakeModel      = "fakegen.model"
	fakeVideoModel = "fakegen.video_model"
)

// fakeSection declares the fake service's model settings, as a real service declares one for each kind it makes.
type fakeSection struct{}

func (fakeSection) Sections(*config.Config) []config.Section {
	return []config.Section{{Key: "fakegen", Title: "Fake service", About: "Settings of the service the tests choose",
		Settings: []config.Setting{{Key: fakeModel, Title: "Model", About: "Model the fake service makes images with.", Default: ""},
			{Key: fakeVideoModel, Title: "Video model", About: "Model the fake service makes videos with.", Default: ""}}}}
}

// fakeServices offers one image service, ready, that lists two models, and one that makes videos.
type fakeServices struct{}

func (fakeServices) Services(*config.Config) []generation.Service {
	listed := func(context.Context, *config.Config) []generation.Model {
		return []generation.Model{{ID: "model-a", Title: "Model A", Default: true}, {ID: "model-b", Title: "Model B"}}
	}
	first := func(context.Context, *config.Config) string { return "model-a" }
	return []generation.Service{{
		Name: "fake", Title: "Fake", Ready: func(*config.Config) bool { return true },
		Images: &generation.Images{Section: "fakegen", Model: fakeModel, Models: listed, Default: first,
			Takes: func(*config.Config) generation.ImageTakes { return generation.ImageTakes{} }},
		Videos: &generation.Videos{Section: "fakegen", Model: fakeVideoModel, Models: listed, Default: first},
	}}
}

// TestImagesAndVideosRunTheirVerbs checks that /images and /videos choose a service, list and set its model and turn video generation
// on through the verbs GenerateService runs, and that words that are no verb search the services.
func TestImagesAndVideosRunTheirVerbs(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	services := generation.New(cfg)
	services.Register(fakeServices{})
	cfg.Register(fakeSection{})
	srv := server.New(cfg)
	verbs := generateserver.Register(&srv.Registry, cfg, services, nil, &tools.Journal{Name: "test"}, &sessions.Registry{}, nil, &tools.Registry{})
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	c := commands{services: services, verbs: verbs}
	run := func(kind generation.Kind, argument string) string {
		t.Helper()
		said, err := c.kind(kind)(t.Context(), &slash.Call{Config: cfg, Argument: argument})
		if err != nil {
			t.Fatalf("/%s %s failed: %v", strings.ToLower(string(kind)), argument, err)
		}
		return said
	}

	if said := run(generation.Image, "fake"); !strings.Contains(said, "Fake") || generation.Chosen(cfg, generation.Image) != "fake" {
		t.Errorf("/images fake = %q, chosen %q, want the fake service chosen", said, generation.Chosen(cfg, generation.Image))
	}
	if said := run(generation.Image, "models"); !strings.Contains(said, "`model-a` Model A") || !strings.Contains(said, "(in use, the default)") {
		t.Errorf("/images models = %q, want both models with model-a in use as the default", said)
	}
	if said := run(generation.Image, "model MODEL-B"); !strings.Contains(said, "model-b") || cfg.GetString(fakeModel) != "model-b" {
		t.Errorf("/images model MODEL-B = %q with %s = %q, want model-b set", said, fakeModel, cfg.GetString(fakeModel))
	}
	if said, err := c.kind(generation.Image)(t.Context(), &slash.Call{Config: cfg, Argument: "model model-z"}); err == nil ||
		!strings.Contains(err.Error(), `does not list model "model-z"`) || cfg.GetString(fakeModel) != "model-b" {
		t.Errorf("/images model model-z = (%q, %v), want a refusal naming the models the service lists", said, err)
	}
	if said := run(generation.Video, "on"); said != "Video generation enabled." || !generation.On(cfg, generation.Video) {
		t.Errorf("/videos on = %q, video on %v, want video generation enabled", said, generation.On(cfg, generation.Video))
	}
	if said := run(generation.Image, "nothing like it"); !strings.Contains(said, "No image service matches") {
		t.Errorf("/images nothing like it = %q, want no service found", said)
	}
}

// TestChoosingAServiceOrItsModelNeedsTheGrantItsRPCHolds verifies that /images and /videos hold choosing the service, by auto or by its
// name, choosing its model and turning videos on to a connection whose ticket carries CanLower, as GenerateService.Choose, Model and
// Videos hold them, and refuse a sender who may not lower a protection, while listing the models and searching need no grant.
func TestChoosingAServiceOrItsModelNeedsTheGrantItsRPCHolds(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	services := generation.New(cfg)
	services.Register(fakeServices{})
	cfg.Register(fakeSection{})
	// Ticketed hosts the server of this configuration and registers its settings, so the verbs go on a registry of their own.
	verbs := generateserver.Register(&server.Registry{}, cfg, services, nil, &tools.Journal{Name: "test"}, &sessions.Registry{}, nil,
		&tools.Registry{})
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	ticketed := servertest.Ticketed(t, cfg)
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	// The rules are the commands', so each command is run as the registry gives it.
	registry := slash.New()
	Register(&registry.Registry, services, verbs)
	command := func(name string) slash.Command {
		t.Helper()
		found, _, ok := registry.Command(cfg, "/"+name)
		if !ok {
			t.Fatalf("/%s is not registered", name)
		}
		return found
	}
	images, videos := command("images"), command("videos")
	run := func(ctx context.Context, command slash.Command, argument string) (string, error) {
		return command.Run(ctx, &slash.Call{Config: cfg, Argument: argument})
	}
	ticketed("default", server.PurposeNativeHTTP, server.ScopeProfile, func(ctx context.Context) {
		for _, held := range []struct {
			command  slash.Command
			argument string
			// Whether a rule of the command holds it, which names the grant, or the verb that finds the service by its name.
			ruled bool
		}{{images, "auto", true}, {images, "model model-b", true}, {images, "fake", false}, {videos, "on", true},
			{videos, "off", true}, {videos, "model model-b", true}} {
			said, err := run(ctx, held.command, held.argument)
			switch {
			case err == nil:
				t.Errorf("/%s %s through a ticket without CanLower = %q, want it refused", held.command.Name, held.argument, said)
			case held.ruled && !strings.Contains(err.Error(), "does not carry the grant "+server.CanLower):
				t.Errorf("/%s %s through a ticket without CanLower = %v, want the rule's refusal naming the grant", held.command.Name,
					held.argument, err)
			}
		}
		if model := cfg.GetString(fakeModel); model != "" {
			t.Errorf("%s = %q after refused calls, want it unchanged", fakeModel, model)
		}
		if said, err := run(ctx, images, "models"); err != nil || !strings.Contains(said, "model-a") {
			t.Errorf("/images models through a ticket without CanLower = %q, %v, want the models listed", said, err)
		}
		if said, err := run(ctx, images, "auto fake"); err != nil {
			t.Errorf("/images auto fake through a ticket without CanLower = %q, %v, want it read as a search", said, err)
		}
	})
	// A sender who may not lower a protection, such as a client icebath cannot verify, is refused before the model changes.
	guarded := tools.WithGuard(context.Background(), "icebath cannot verify that you started this client.")
	if said, err := run(guarded, images, "model model-b"); err == nil ||
		!strings.Contains(err.Error(), "/images model changes the model the agent makes images with, so it was not run.") {
		t.Errorf("/images model from a guarded sender = %q, %v, want it refused", said, err)
	}
	if model := cfg.GetString(fakeModel); model != "" {
		t.Errorf("%s = %q after a refused call, want it unchanged", fakeModel, model)
	}
}
