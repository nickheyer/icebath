package status

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/status"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
)

// settings creates a test config for the default profile with an optional tools YAML line.
func settings(t *testing.T, line string) *config.Config {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	toolsconfig.Register(cfg, func() []config.Option { return nil }, nil, nil)
	if line != "" {
		path := filepath.Join(cfg.ProfileDir("default"), "config.yaml")
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("tools:\n  "+line+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	return cfg
}

// Verify phone-number redaction status reflects the profile setting and warns when disabled.
func TestPhoneNumbersInRepliesAreReportedAsTheProfileSetsThem(t *testing.T) {
	for line, want := range map[string]status.Row{
		"":                            {Label: "Phone numbers in replies", Value: "Masked", Mark: status.Good},
		"redact_phone_numbers: true":  {Label: "Phone numbers in replies", Value: "Masked", Mark: status.Good},
		"redact_phone_numbers: false": {Label: "Phone numbers in replies", Value: "Shown in replies and chat messages", Mark: status.Warn},
	} {
		row := phones(settings(t, line))
		if row.Label != want.Label || row.Value != want.Value || row.Mark != want.Mark {
			t.Errorf("with %q: got row %+v", line, row)
		}
		if shown := want.Mark == status.Warn; shown != (len(row.Notes) > 0) {
			t.Errorf("with %q: got notes %q", line, row.Notes)
		}
	}
}
