package server

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/generation"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	generatev1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/generate/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/generate/v1/generatev1connect"
)

// The setting the fake service keeps its model in.
const fakeModel = "fakegen.model"

// fakeSection declares the fake service's model setting.
type fakeSection struct{}

func (fakeSection) Sections(*config.Config) []config.Section {
	return []config.Section{{Key: "fakegen", Title: "Fake service", About: "Settings of the service the tests choose",
		Settings: []config.Setting{{Key: fakeModel, Title: "Model", About: "Model the fake service makes images with.", Default: ""}}}}
}

// fakeServices offers one ready image service that lists two models.
type fakeServices struct{}

func (fakeServices) Services(*config.Config) []generation.Service {
	return []generation.Service{{
		Name: "fake", Title: "Fake", Ready: func(*config.Config) bool { return true },
		Images: &generation.Images{Section: "fakegen", Model: fakeModel,
			Models: func(context.Context, *config.Config) []generation.Model {
				return []generation.Model{{ID: "model-a", Default: true}, {ID: "model-b"}}
			},
			Default: func(context.Context, *config.Config) string { return "model-a" },
			Takes:   func(*config.Config) generation.ImageTakes { return generation.ImageTakes{} }},
	}}
}

// TestModelSetsTheModelOfAService verifies that GenerateService.Model sets the model of the service in use to a model it lists,
// matched in any letter case, refuses one it does not list with InvalidArgument and leaves the setting as it was, goes back to the
// default for an empty model, and that Models lists the models of the service in use when no service is named.
func TestModelSetsTheModelOfAService(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	services := generation.New(cfg)
	services.Register(fakeServices{})
	cfg.Register(fakeSection{})
	srv := server.New(cfg)
	Register(&srv.Registry, cfg, services, nil, &tools.Journal{Name: "test"}, &sessions.Registry{}, nil, &tools.Registry{})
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
	client := generatev1connect.NewGenerateServiceClient(connect.NewClient(connectinprocess.New(srv.Services())))

	listed, err := client.Models(t.Context(), &generatev1.ModelsRequest{Kind: generatev1.Kind_KIND_IMAGE})
	if err != nil || len(listed.GetModels()) != 2 || listed.GetDefault() != "model-a" {
		t.Fatalf("Models() = %v, %v, want the two models of the service in use", listed, err)
	}
	set, err := client.Model(t.Context(), &generatev1.ModelRequest{Kind: generatev1.Kind_KIND_IMAGE, Model: "MODEL-B"})
	if err != nil || cfg.GetString(fakeModel) != "model-b" || !strings.Contains(set.GetNote(), "model-b") {
		t.Fatalf("Model(MODEL-B) = %v, %v with %s = %q, want model-b set", set, err, fakeModel, cfg.GetString(fakeModel))
	}
	if _, err := client.Model(t.Context(), &generatev1.ModelRequest{Kind: generatev1.Kind_KIND_IMAGE, Model: "model-z"}); connect.CodeOf(err) !=
		connect.CodeInvalidArgument || cfg.GetString(fakeModel) != "model-b" {
		t.Errorf("Model(model-z) error = %v with %s = %q, want InvalidArgument and model-b kept", err, fakeModel, cfg.GetString(fakeModel))
	}
	if back, err := client.Model(t.Context(), &generatev1.ModelRequest{Kind: generatev1.Kind_KIND_IMAGE, Service: "fake"}); err != nil ||
		cfg.GetString(fakeModel) != "" || !strings.Contains(back.GetNote(), "default model, model-a") {
		t.Errorf("Model(empty) = %v, %v with %s = %q, want the default back", back, err, fakeModel, cfg.GetString(fakeModel))
	}
}
