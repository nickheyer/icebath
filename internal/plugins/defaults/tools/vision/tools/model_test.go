package tools

import (
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/auxiliary"
	auxiliaryconfig "github.com/lotekrelay/icebath/v2/internal/auxiliary/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
	visionconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/vision/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// TestTheModelIsNamedAsWritten verifies that model() preserves unexpanded ${NAME} placeholders.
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
		t.Fatalf("model() = %q, want ${ICEBATH_TEST_VISION}", got)
	}
}
