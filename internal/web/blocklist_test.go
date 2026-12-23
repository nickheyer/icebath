package web

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	webconfig "github.com/lotekrelay/icebath/v2/internal/web/config"
)

// TestBlocksAreToldAsWritten verifies that env-var rules match resolved domains while reporting unexpanded variable names.
func TestBlocksAreToldAsWritten(t *testing.T) {
	dir := t.TempDir()
	cfg := config.New(dir)
	cfg.Register(config.Sections{{Key: webconfig.Key, Title: "Web"}, {Key: webconfig.Blocklist, Parent: webconfig.Key, Title: "Blocklist",
		Settings: []config.Setting{
			{Key: webconfig.BlocklistEnabled, Title: "On", Default: false},
			{Key: webconfig.BlocklistDomains, Title: "Domains", Default: []string{}},
			{Key: webconfig.BlocklistSharedFiles, Title: "Shared files", Default: []string{}},
		}}})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	list := filepath.Join(dir, "blocked-list.txt")
	if err := os.WriteFile(list, []byte("filed.example.com\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ICEBATH_TEST_BLOCKED", "blocked.example.com")
	t.Setenv("ICEBATH_TEST_LIST", list)
	for key, value := range map[string]any{webconfig.BlocklistEnabled: true, webconfig.BlocklistDomains: []string{"${ICEBATH_TEST_BLOCKED}"},
		webconfig.BlocklistSharedFiles: []string{"${ICEBATH_TEST_LIST}"}} {
		if err := cfg.Set(key, value); err != nil {
			t.Fatal(err)
		}
	}
	block := Blocked(cfg, "https://blocked.example.com/page")
	if block == nil || block.Rule != "${ICEBATH_TEST_BLOCKED}" || block.Source != "config" ||
		!strings.Contains(block.Message, "matched rule '${ICEBATH_TEST_BLOCKED}' from config") {
		t.Fatalf("env-var domain block = %+v, want Rule=${ICEBATH_TEST_BLOCKED} Source=config", block)
	}
	block = Blocked(cfg, "https://filed.example.com/")
	if block == nil || block.Source != "${ICEBATH_TEST_LIST}" || strings.Contains(block.Message, "blocked-list") {
		t.Fatalf("env-var file block = %+v, want Source=${ICEBATH_TEST_LIST}", block)
	}
}
