package generation

import (
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	generationconfig "github.com/lotekrelay/icebath/v2/internal/generation/config"
)

// painter is a test image service.
type painter struct{}

func (painter) Services(*config.Config) []Service {
	return []Service{{Name: "acme", Title: "Acme", Images: &Images{Section: "image_gen.acme", Model: "image_gen.acme.model"}}}
}

// TestChoicesKeepTheirReferences verifies env var references in provider and video settings are validated by expanded value and stored verbatim.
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
		t.Fatal("env var reference was not preserved as written")
	}
	t.Setenv("ICEBATH_TEST_PAINTER", "never-said")
	err := cfg.Change(generationconfig.ImageProvider, "${ICEBATH_TEST_PAINTER}")
	if err == nil || !strings.Contains(err.Error(), "${ICEBATH_TEST_PAINTER}") || strings.Contains(err.Error(), "never-said") {
		t.Fatalf("expected error referencing ${ICEBATH_TEST_PAINTER} without leaking expanded value, got %v", err)
	}
}
