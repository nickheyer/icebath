package slash

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/memory"
	memoryconfig "github.com/nickheyer/icebath/v2/internal/memory/config"
)

// Settings of the default profile in a folder of the test's own, with memory's settings declared, under the values a session sets over
// them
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

// /memory approval says changes ask first exactly where the memory gate holds them: memory.write_approval as a bool, or as text that reads
// on, true, yes, 1 or enabled trimmed in any case. Anything else says they are made without asking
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
		asks := strings.HasPrefix(said, "Changes to the agent's notes ask for your approval first")
		if asks != c.on || asks != memoryconfig.Approval(cfg) {
			t.Errorf("memory.write_approval %#v is said as %q", c.value, said)
		}
	}
}

// A held change the scan of memory flags still waits, saying in a sentence what its text holds: an invisible character by its code point,
// any other finding by the pattern it matches
func TestAFlaggedChangeSaysWhatItsTextHolds(t *testing.T) {
	invisible := waits(memory.Result{Problem: memory.Flagged, Detail: "invisible_unicode_U+200B"})
	if !strings.HasPrefix(invisible, "The text holds the invisible character U+200B, which can hide instructions. ") ||
		!strings.HasSuffix(invisible, "so it still waits.") {
		t.Errorf("a change holding an invisible character still waits as %q", invisible)
	}
	pattern := waits(memory.Result{Problem: memory.Flagged, Detail: "read_secrets"})
	if !strings.HasPrefix(pattern, "The text matches read_secrets, a pattern of text that could steer the agent. ") ||
		!strings.HasSuffix(pattern, "so it still waits.") {
		t.Errorf("a change matching a pattern still waits as %q", pattern)
	}
}
