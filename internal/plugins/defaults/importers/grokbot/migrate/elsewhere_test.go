package migrate

import (
	"encoding/base32"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/migrate"
)

// TestAnExportPastedFromElsewhereIsNotComparedWithThisComputer verifies that a Grok Bot export pasted by a caller elsewhere is not
// compared with the Grok Bot app's cache on the computer that runs icebath, which such a caller has nothing read on, while one pasted
// on that computer still is.
func TestAnExportPastedFromElsewhereIsNotComparedWithThisComputer(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(filepath.Join(dir, "icebath"))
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

	// The app's cache on this computer knows a bot the export does not carry.
	cache := filepath.Join(dir, ".config", "Grok Bot", cacheFolder)
	if err := os.MkdirAll(cache, 0o700); err != nil {
		t.Fatal(err)
	}
	name := strings.TrimRight(base32.StdEncoding.EncodeToString([]byte(slicePrefix+"account.someone.roster.last-roster")), "=")
	roster := `{"value": {"rows": [{"id": "b1", "name": "Hostonly"}]}}`
	if err := os.WriteFile(filepath.Join(cache, name+".blob"), []byte(roster), 0o600); err != nil {
		t.Fatal(err)
	}

	mg := migrate.New(cfg, nil, nil)
	Register(&mg.Registry)
	export := `{"format": "grok-bot-export", "version": 1, "bots": [{"name": "Helper", "instructions": "Help with the work."}]}`
	noted := func(elsewhere bool) string {
		plan, err := mg.Plan(t.Context(), cfg, migrate.Ask{Source: Name, Text: export, Elsewhere: elsewhere})
		if err != nil {
			t.Fatalf("Plan (elsewhere %t) = %v", elsewhere, err)
		}
		return strings.Join(plan.Notes, "\n")
	}
	if notes := noted(false); !strings.Contains(notes, "Hostonly") {
		t.Fatalf("notes of an export pasted on this computer = %q, want the bot the app's cache knows named", notes)
	}
	if notes := noted(true); strings.Contains(notes, "Hostonly") {
		t.Errorf("notes of an export pasted from elsewhere = %q, want nothing read from the app's cache on this computer", notes)
	}
}
