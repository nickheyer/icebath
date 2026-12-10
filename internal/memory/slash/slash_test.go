package slash

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/memory"
	memoryconfig "github.com/nickheyer/icebath/v2/internal/memory/config"
)

// settings creates a default profile Config in a temporary directory with memory settings registered.
func settings(t *testing.T, values map[string]any) *config.Config {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	memory.New(cfg, nil, nil)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	return cfg.In("default").With(&config.Layer{Values: values})
}

// TestApprovalIsSaidAsTheGateReadsIt verifies /memory approval status text matches memory.Approval for booleans and strings.
func TestApprovalIsSaidAsTheGateReadsIt(t *testing.T) {
	for _, c := range []struct {
		value any
		on    bool
	}{
		{true, true}, {false, false}, {"yes", true}, {" On ", true}, {"ENABLED", true}, {"1", true}, {"true", true},
		{"maybe", false}, {"approve", false}, {"off", false},
	} {
		cfg := settings(t, map[string]any{memoryconfig.WriteApproval: c.value})
		said := state(cfg)
		asks := strings.HasPrefix(said, "Note changes require approval first")
		if asks != c.on || asks != memoryconfig.Approval(cfg) {
			t.Errorf("memory.write_approval %#v state = %q", c.value, said)
		}
	}
}

// TestAFlaggedChangeSaysWhatItsTextHolds verifies pending refusal messages for invisible-character and prompt-injection findings.
func TestAFlaggedChangeSaysWhatItsTextHolds(t *testing.T) {
	invisible := waits(memory.Result{Problem: memory.Flagged, Detail: "invisible_unicode_U+200B"})
	if !strings.HasPrefix(invisible, "The text contains invisible character U+200B, which can hide instructions. ") ||
		!strings.HasSuffix(invisible, "so it remains pending.") {
		t.Errorf("invisible-character pending refusal = %q", invisible)
	}
	pattern := waits(memory.Result{Problem: memory.Flagged, Detail: "read_secrets"})
	if !strings.HasPrefix(pattern, "The text matches read_secrets, a pattern that could steer the agent. ") ||
		!strings.HasSuffix(pattern, "so it remains pending.") {
		t.Errorf("pattern pending refusal = %q", pattern)
	}
}
