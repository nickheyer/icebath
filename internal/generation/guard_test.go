package generation

import (
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	generationconfig "github.com/nickheyer/icebath/v2/internal/generation/config"
)

// A service that makes images
type painter struct{}

func (painter) Services(*config.Config) []Service {
	return []Service{{Name: "acme", Title: "Acme", Images: &Images{Section: "image_gen.acme", Model: "image_gen.acme.model"}}}
}

// A choice of service or a switch of videos written as a reference to a variable is judged by what the variable gives and kept as it is
// written, and a service no variable names is refused naming the reference
func TestChoicesKeepTheirReferences(t *testing.T) {
	cfg := config.New(t.TempDir())
	cfg.Register(config.Sections{
		{Key: generationconfig.ImageKey, Title: "Images",
			Settings: []config.Setting{{Key: generationconfig.ImageProvider, Title: "Service", Default: ""}}},
		{Key: generationconfig.VideoKey, Title: "Videos",
			Settings: []config.Setting{{Key: generationconfig.VideoEnabled, Title: "On", Default: false}}},
	})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	r := &Registry{}
	r.Register(painter{})
	r.guard(cfg)
	t.Setenv("ICEBATH_TEST_PAINTER", "acme")
	t.Setenv("ICEBATH_TEST_VIDEOS", "true")
	if err := cfg.Change(generationconfig.ImageProvider, "${ICEBATH_TEST_PAINTER}"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Change(generationconfig.VideoEnabled, "${ICEBATH_TEST_VIDEOS}"); err != nil {
		t.Fatal(err)
	}
	if cfg.Written(generationconfig.ImageProvider) != "${ICEBATH_TEST_PAINTER}" || cfg.GetString(generationconfig.ImageProvider) != "acme" ||
		cfg.Written(generationconfig.VideoEnabled) != "${ICEBATH_TEST_VIDEOS}" || !cfg.GetBool(generationconfig.VideoEnabled) {
		t.Fatal("a choice written as a reference was not kept as it is written")
	}
	t.Setenv("ICEBATH_TEST_PAINTER", "never-said")
	err := cfg.Change(generationconfig.ImageProvider, "${ICEBATH_TEST_PAINTER}")
	if err == nil || !strings.Contains(err.Error(), "${ICEBATH_TEST_PAINTER}") || strings.Contains(err.Error(), "never-said") {
		t.Fatalf("a service there is none of is refused as %v", err)
	}
}
