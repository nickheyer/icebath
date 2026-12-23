package server

import (
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

// TestHumanInputQuestionsReachTheHooksMasked verifies that masked redacts tokens and hidden characters while preserving commands and plain questions
// (upstream tests/tools/test_human_input_hooks.py).
func TestHumanInputQuestionsReachTheHooksMasked(t *testing.T) {
	cfg := config.New(t.TempDir())
	t.Cleanup(func() { cfg.Close() })
	token := "ghp_" + strings.Repeat("Z", 36)
	command := masked(cfg, "sudo env GITHUB_TOKEN="+token+" apt-get install -y jq")
	if strings.Contains(command, token) || !strings.Contains(command, "apt-get install") {
		t.Errorf("masked command = %q, want token redacted and command preserved", command)
	}
	if got := masked(cfg, "Which database?"); got != "Which database?" {
		t.Errorf("masked question = %q, want %q", got, "Which database?")
	}
	// Right-to-left override reverses following text on screen.
	override := string(rune(0x202e))
	hidden := masked(cfg, "rm -rf /tmp/build"+override+".txt")
	if strings.Contains(hidden, override) || !strings.Contains(hidden, "rm -rf /tmp/build") {
		t.Errorf("masked command with hidden override = %q", hidden)
	}
	if got := masked(cfg, ""); got != "" {
		t.Errorf("masked empty string = %q, want empty", got)
	}
}
