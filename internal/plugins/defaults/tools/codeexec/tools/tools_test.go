package tools

import (
	"slices"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
)

// A read of a transcript with previews cuts a script's output inside its JSON object, the envelope of the terminal's (upstream
// GENERIC_LARGE_TEXT_TOOL_NAMES and TOOL_PREVIEW_ENVELOPE_FAMILIES, persistence/conversation/messages.py)
func TestCodeResultsDeclareTheirPreview(t *testing.T) {
	cfg := config.New(t.TempDir())
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	defs := (&registrant{config: cfg}).Tools()
	if len(defs) != 1 || defs[0].Name != Name {
		t.Fatalf("the plugin declares %d tools, want %s", len(defs), Name)
	}
	if p := defs[0].Preview; p.Whole || !p.Long || !slices.Equal(p.Bodies, []string{"output", "stdout", "stderr"}) ||
		!slices.Equal(p.Scalars, []string{"exit_code", "success", "ok", "status", "duration_s", "duration_seconds"}) {
		t.Errorf("%s previews its results as %+v", Name, p)
	}
}
