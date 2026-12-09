package server

import (
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
)

// The human input hooks read a command's question with its key masked and the command kept, a plain question as it was asked, and every
// hidden character shown (upstream tests/tools/test_human_input_hooks.py)
func TestHumanInputQuestionsReachTheHooksMasked(t *testing.T) {
	cfg := config.New(t.TempDir())
	t.Cleanup(func() { cfg.Close() })
	token := "ghp_" + strings.Repeat("Z", 36)
	command := masked(cfg, "sudo env GITHUB_TOKEN="+token+" apt-get install -y jq")
	if strings.Contains(command, token) || !strings.Contains(command, "apt-get install") {
		t.Errorf("the hooks read the command as %q", command)
	}
	if got := masked(cfg, "Which database?"); got != "Which database?" {
		t.Errorf("the hooks read the question as %q", got)
	}
	// The right-to-left override, which turns the text after it around on screen
	override := string(rune(0x202e))
	hidden := masked(cfg, "rm -rf /tmp/build"+override+".txt")
	if strings.Contains(hidden, override) || !strings.Contains(hidden, "rm -rf /tmp/build") {
		t.Errorf("the hooks read the command with a hidden character as %q", hidden)
	}
	if got := masked(cfg, ""); got != "" {
		t.Errorf("the hooks read no question as %q", got)
	}
}
