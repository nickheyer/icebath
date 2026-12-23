package tools

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/generation"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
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

// madeGen is an image service that returns a file it was given as what it made.
type madeGen struct {
	file string
}

func (g madeGen) Services(*config.Config) []generation.Service {
	return []generation.Service{{
		Name:  "made",
		Title: "Made",
		Ready: func(*config.Config) bool { return true },
		Images: &generation.Images{
			Section: "image_gen.made",
			Model:   "image_gen.made.model",
			Takes:   func(*config.Config) generation.ImageTakes { return generation.ImageTakes{} },
			Generate: func(_ context.Context, _ *generation.Job, req generation.ImageRequest) generation.Result {
				return generation.Call{Provider: "made", Model: req.Model, Prompt: req.Prompt}.Made(g.file, "text", nil)
			},
		},
	}}
}

// TestImageResultNamesItsFileForAClient verifies that a generated image's result says what a client needs to size and fetch it in
// full: the file on the server's computer, which the declared result shape marks as a saved file, its MIME type, its size in bytes, and
// its width and height in pixels.
func TestImageResultNamesItsFileForAClient(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, image.NewNRGBA(image.Rect(0, 0, 5, 3))); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "made.png")
	if err := os.WriteFile(file, encoded.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := config.New(dir)
	gen := generation.New(cfg)
	gen.Register(madeGen{file: file})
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
	out := tl.Invoke(context.Background(), &tools.Call{Name: Image, Args: map[string]any{"prompt": "red cube"}, Env: &tools.Env{Config: cfg}})
	var result map[string]any
	if err := json.Unmarshal([]byte(out[:strings.LastIndex(out, "}")+1]), &result); err != nil {
		t.Fatalf("image_generate output = %s, not a JSON object: %v", out, err)
	}
	if result["file"] != file || result["mime_type"] != "image/png" || result["bytes"] != float64(encoded.Len()) ||
		result["width"] != float64(5) || result["height"] != float64(3) {
		t.Errorf("image_generate result = %v, want file %s, image/png, %d bytes, 5 by 3", result, file, encoded.Len())
	}
	def, ok := tl.Def(Image)
	if !ok {
		t.Fatal("image_generate is not registered")
	}
	declared, _ := def.Returns["properties"].(map[string]any)
	if field, _ := declared["file"].(map[string]any); field["format"] != tools.SavedFormat {
		t.Errorf("image_generate declares file as %v, want a saved file", field)
	}
}

// TestVideoSizeReadsTheTrackHeader verifies that the size of an MP4 video is read from the header of its video track, past an audio
// track whose header has no size and a media data box before the movie box.
func TestVideoSizeReadsTheTrackHeader(t *testing.T) {
	box := func(kind string, body ...[]byte) []byte {
		joined := bytes.Join(body, nil)
		head := make([]byte, 8)
		binary.BigEndian.PutUint32(head, uint32(8+len(joined)))
		copy(head[4:], kind)
		return append(head, joined...)
	}
	header := func(width, height uint32) []byte {
		body := make([]byte, 84)
		binary.BigEndian.PutUint32(body[76:], width<<16)
		binary.BigEndian.PutUint32(body[80:], height<<16)
		return box("tkhd", body)
	}
	movie := bytes.Join([][]byte{box("ftyp", []byte("isom\x00\x00\x02\x00isomiso2mp41")), box("mdat", make([]byte, 4096)),
		box("moov", box("mvhd", make([]byte, 100)), box("trak", header(0, 0)), box("trak", header(640, 360)))}, nil)
	if width, height := videoSize(bytes.NewReader(movie), int64(len(movie))); width != 640 || height != 360 {
		t.Errorf("videoSize = %d, %d, want 640, 360", width, height)
	}
	if width, height := videoSize(bytes.NewReader(movie[:200]), 200); width != 0 || height != 0 {
		t.Errorf("videoSize(cut file) = %d, %d, want 0, 0", width, height)
	}
}
