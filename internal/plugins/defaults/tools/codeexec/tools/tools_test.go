package tools

import (
	"slices"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
)

// TestCodeResultsDeclareTheirPreview verifies that execute_code declares a long preview envelope matching terminal.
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
		t.Fatalf("got %d tools, want 1 (%s)", len(defs), Name)
	}
	if p := defs[0].Preview; p.Whole || !p.Long || !slices.Equal(p.Bodies, []string{"output", "stdout", "stderr"}) ||
		!slices.Equal(p.Scalars, []string{"exit_code", "success", "ok", "status", "duration_s", "duration_seconds"}) {
		t.Errorf("%s Preview = %+v, want Long=true with output/stdout/stderr bodies and scalars", Name, p)
	}
}
