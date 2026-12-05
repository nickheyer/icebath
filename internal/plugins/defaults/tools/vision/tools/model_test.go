package tools

import (
	"testing"

	"github.com/nickheyer/icebath/v2/internal/auxiliary"
	auxiliaryconfig "github.com/nickheyer/icebath/v2/internal/auxiliary/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	visionconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/vision/config"
	"github.com/nickheyer/icebath/v2/internal/tools"
)

// TestTheModelIsNamedAsWritten checks that the log and a failure show the analysis model in its written form, every ${NAME} kept.
func TestTheModelIsNamedAsWritten(t *testing.T) {
	key := auxiliary.Task{Name: visionconfig.Task}.Key(auxiliaryconfig.Model)
	cfg := config.New(t.TempDir())
	cfg.Register(config.Sections{{Key: auxiliaryconfig.Key, Title: "Helper models", Settings: []config.Setting{
		{Key: key, Title: "Model", Default: ""},
	}}})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	t.Setenv("ICEBATH_TEST_VISION", "a-model-never-named")
	if err := cfg.Set(key, "${ICEBATH_TEST_VISION}"); err != nil {
		t.Fatal(err)
	}
	if got := (&registrant{}).model(&tools.Call{Env: &tools.Env{Config: cfg}}, "image"); got != "${ICEBATH_TEST_VISION}" {
		t.Fatalf("the model is named %q", got)
	}
}
