package server

import (
	"context"
	"encoding/base64"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/generation"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	generatev1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/generate/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/generate/v1/generatev1connect"
)

// drawing offers one ready image service that counts the images it makes and makes each one different.
type drawing struct {
	drawn *atomic.Int32
}

func (d drawing) Services(*config.Config) []generation.Service {
	return []generation.Service{{
		Name: "drawer", Title: "Drawer", Ready: func(*config.Config) bool { return true },
		Images: &generation.Images{Section: "fakegen", Model: fakeModel,
			Models:  func(context.Context, *config.Config) []generation.Model { return nil },
			Default: func(context.Context, *config.Config) string { return "model-a" },
			Takes:   func(*config.Config) generation.ImageTakes { return generation.ImageTakes{} },
			Generate: func(context.Context, *generation.Job, generation.ImageRequest) generation.Result {
				made := "image " + strconv.Itoa(int(d.drawn.Add(1)))
				return generation.Result{OK: true, Media: "data:image/png;base64," + base64.StdEncoding.EncodeToString([]byte(made)),
					Model: "model-a", Provider: "drawer"}
			}},
	}}
}

// TestAGenerateSentAgainWithItsRequestIDMakesOneImage verifies that GenerateService.Generate sent again with the request ID of an
// earlier one answers with the first image and makes no second one, and that another request ID, or none, makes another image.
func TestAGenerateSentAgainWithItsRequestIDMakesOneImage(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	services := generation.New(cfg)
	var drawn atomic.Int32
	services.Register(drawing{drawn: &drawn})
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
	generate := func(id string) *generatev1.GenerateResponse {
		t.Helper()
		made, err := client.Generate(t.Context(), &generatev1.GenerateRequest{Profile: "default", Prompt: "A lighthouse at dusk.",
			RequestId: id})
		if err != nil || !made.GetSuccess() || made.GetImageData() == "" {
			t.Fatalf("Generate with request ID %q = %v, %v, want an image", id, made, err)
		}
		return made
	}
	first := generate("image-a")
	if drawn.Load() != 1 {
		t.Fatalf("the first Generate made %d images, want one", drawn.Load())
	}
	if again := generate("image-a"); !proto.Equal(again, first) || drawn.Load() != 1 {
		t.Fatalf("Generate sent again with its request ID = %v after %d images, want the first image after one", again, drawn.Load())
	}
	if other := generate("image-b"); other.GetImageData() == first.GetImageData() || drawn.Load() != 2 {
		t.Fatalf("Generate with another request ID = %v after %d images, want a second image", other, drawn.Load())
	}
	if bare := generate(""); bare.GetImageData() == first.GetImageData() || drawn.Load() != 3 {
		t.Fatalf("Generate with no request ID = %v after %d images, want a third image", bare, drawn.Load())
	}
}
