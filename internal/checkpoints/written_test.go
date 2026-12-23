package checkpoints

import (
	"strings"
	"testing"

	checkpointsconfig "github.com/lotekrelay/icebath/v2/internal/checkpoints/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
)

// TestLimitsAreSaidAsWritten verifies that env-var references in config settings are preserved in user-facing messages.
func TestLimitsAreSaidAsWritten(t *testing.T) {
	cfg := config.New(t.TempDir())
	cfg.Register(config.Sections{{Key: toolsconfig.Key, Title: "Tools"}})
	checkpointsconfig.Register(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	t.Setenv("ICEBATH_CHECKPOINT_TIMEOUT", "")
	t.Setenv("ICEBATH_TEST_DISK", "1")
	for key, value := range map[string]any{checkpointsconfig.Enabled: true, checkpointsconfig.MaxTotalSize: "${ICEBATH_TEST_DISK}"} {
		if err := cfg.Set(key, value); err != nil {
			t.Fatal(err)
		}
	}
	s := Open(cfg)
	if s.totalMB != 1 {
		t.Fatalf("totalMB = %d, want 1", s.totalMB)
	}
	note := s.footprint(2 << 20)
	if !strings.Contains(note, "more than the ${ICEBATH_TEST_DISK} limit") {
		t.Fatalf("footprint = %q, want substring %q", note, "more than the ${ICEBATH_TEST_DISK} limit")
	}
	if got := s.told(checkpointsconfig.MaxFileSize, "10 MB"); got != "10 MB" {
		t.Fatalf("told = %q, want %q", got, "10 MB")
	}
}
