package server

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	configv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/config/v1"
)

// TestDefaultShownIsTheProgramsOwnText verifies that ConfigService says each setting's default as Say says it, at each place it is said
// (a setting with choices that may change, a setting whose default is cached, and the absolute path of a default inside the profile):
// the choice's title, a count with its unit, the path as it is, items joined as Say joins them, and no redactor, so a profile that holds
// the same text as a secret does not mask the program's own text.
func TestDefaultShownIsTheProgramsOwnText(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	cfg.Register(config.Sections{{Key: "net", Title: "Net", Settings: []config.Setting{
		{Key: "net.mode", Title: "Mode", Default: "careful", Options: config.Options(config.Option{Value: "quick", Title: "Quick"},
			config.Option{Value: "careful", Title: "Careful mode"})},
		{Key: "net.limit", Title: "Limit", Default: 2048, Counts: "tokens"},
		{Key: "net.notes", Title: "Notes", Default: "notes-folder", Path: &config.Path{Kind: config.PathFolder, InProfile: true}},
		{Key: "net.extra", Title: "Extra", Default: []string{"one-folder", "two-folder"}, Path: &config.Path{Kind: config.PathFolder,
			InProfile: true}},
	}}})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	notes := filepath.Join(cfg.ProfileDir("default"), "notes-folder")
	redact.Publish("default-shown-test", "env", map[string]string{"NOTES_API_KEY": notes, "MODE_API_KEY": "Careful mode",
		"LIMIT_API_KEY": "2,048 tokens"}, 0)
	t.Cleanup(func() { redact.Publish("default-shown-test", "env", nil, 0) })
	s := &service{config: cfg, providers: &provider.Registry{}}
	listed, err := s.List(context.Background(), &configv1.ListRequest{})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"net.mode": "Careful mode", "net.limit": "2,048 tokens", "net.notes": notes,
		"net.extra": "one-folder, two-folder"}
	seen := 0
	for _, setting := range listed.GetSettings() {
		if shown, ok := want[setting.GetKey()]; ok {
			seen++
			if setting.GetDefaultShown() != shown {
				t.Errorf("%s DefaultShown = %q, want %q", setting.GetKey(), setting.GetDefaultShown(), shown)
			}
		}
	}
	if seen != len(want) {
		t.Fatalf("List holds %d of the %d settings", seen, len(want))
	}
}
