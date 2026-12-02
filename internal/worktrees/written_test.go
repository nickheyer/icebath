package worktrees

import (
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
	worktreesconfig "github.com/nickheyer/icebath/v2/internal/worktrees/config"
)

// How long archives are kept reads the variable the settings name, and is said as the settings write it
func TestRetentionIsSaidAsWritten(t *testing.T) {
	cfg := config.New(t.TempDir())
	cfg.Register(config.Sections{{Key: toolsconfig.Key, Title: "Tools"}})
	worktreesconfig.Register(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	t.Setenv("ICEBATH_TEST_KEEP", "72h")
	if err := cfg.Set(worktreesconfig.ArchiveRetention, "${ICEBATH_TEST_KEEP}"); err != nil {
		t.Fatal(err)
	}
	settings := (&Worktrees{}).Settings(cfg)
	if settings.ArchiveRetentionDays != 3 || settings.ArchiveRetention != "${ICEBATH_TEST_KEEP}" {
		t.Fatalf("archives are kept %v days, said as %q", settings.ArchiveRetentionDays, settings.ArchiveRetention)
	}
	if err := cfg.Set(worktreesconfig.ArchiveRetention, "48h"); err != nil {
		t.Fatal(err)
	}
	if settings := (&Worktrees{}).Settings(cfg); settings.ArchiveRetention != "2 days" {
		t.Fatalf("archives kept as written are said as %q", settings.ArchiveRetention)
	}
}
