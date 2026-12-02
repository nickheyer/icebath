package checkpoints

import (
	"strings"
	"testing"

	checkpointsconfig "github.com/nickheyer/icebath/v2/internal/checkpoints/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
)

// A limit the settings write with a reference holds what the variable names, and is said as the settings write it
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
		t.Fatalf("the store may take %d MB", s.totalMB)
	}
	note := s.footprint(2 << 20)
	if !strings.Contains(note, "the limit of ${ICEBATH_TEST_DISK}") {
		t.Fatalf("a store over its limit says %q", note)
	}
	if got := s.told(checkpointsconfig.MaxFileSize, "10 MB"); got != "10 MB" {
		t.Fatalf("a limit written as it is is said as %q", got)
	}
}
