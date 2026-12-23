package worktrees

import (
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
	worktreesconfig "github.com/lotekrelay/icebath/v2/internal/worktrees/config"
)

// TestRetentionIsSaidAsWritten verifies that env-var archive retention parses to days while preserving the unexpanded variable for display.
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
		t.Fatalf("ArchiveRetention = (%v days, %q), want (3, ${ICEBATH_TEST_KEEP})", settings.ArchiveRetentionDays, settings.ArchiveRetention)
	}
	if err := cfg.Set(worktreesconfig.ArchiveRetention, "48h"); err != nil {
		t.Fatal(err)
	}
	if settings := (&Worktrees{}).Settings(cfg); settings.ArchiveRetention != "2 days" {
		t.Fatalf("ArchiveRetention = %q, want \"2 days\"", settings.ArchiveRetention)
	}
}
