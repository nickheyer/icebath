package sessions

import (
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	sqliteconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	sessionsconfig "github.com/lotekrelay/icebath/v2/internal/sessions/config"
)

// Environment variable and dummy value set once in TestMain so this test runs safely in parallel.
const (
	saidVariable = "ICEBATH_TEST_DATABASE"
	saidValue    = "a-file-never-expanded.db"
)

// Relative or unexpanded database paths are rejected using the literal setting text rather than the expanded value.
func TestTheDatabaseFileIsNamedAsWritten(t *testing.T) {
	t.Parallel()
	cfg := config.New(t.TempDir())
	cfg.Register(config.Sections{{Key: sessionsconfig.Key, Title: "Sessions"}, {Key: sqliteconfig.Key, Parent: sessionsconfig.Key, Title: "SQLite",
		Settings: []config.Setting{
			{Key: sqliteconfig.Path, Title: "Database file", Default: ""},
		}}})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	if err := cfg.Set(sqliteconfig.Path, "${ICEBATH_TEST_DATABASE}"); err != nil {
		t.Fatal(err)
	}
	_, err := (&store{config: cfg}).file()
	if err == nil || !strings.Contains(err.Error(), "${ICEBATH_TEST_DATABASE}") || strings.Contains(err.Error(), "never-expanded") {
		t.Fatalf("expected unexpanded path error containing literal setting, got: %v", err)
	}
}
