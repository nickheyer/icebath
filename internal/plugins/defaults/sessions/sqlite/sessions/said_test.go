package sessions

import (
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	sqliteconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	sessionsconfig "github.com/nickheyer/icebath/v2/internal/sessions/config"
)

// The variable that the database file of TestTheDatabaseFileIsNamedAsWritten names, and its value, which TestMain sets for the process
// before any test runs, so the test sets no variable of its own and runs beside the others
const (
	saidVariable = "ICEBATH_TEST_DATABASE"
	saidValue    = "a-file-never-said.db"
)

// A database file that is no whole path is refused naming it as the settings write it, ${NAME} and all, never the variable's value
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
	if err == nil || !strings.Contains(err.Error(), "${ICEBATH_TEST_DATABASE}") || strings.Contains(err.Error(), "never-said") {
		t.Fatalf("a file that is no whole path says %v", err)
	}
}
