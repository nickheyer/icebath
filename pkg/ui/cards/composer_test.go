package cards

import (
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"

	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

func TestComposerHintSitsDirectlyAbovePrompt(t *testing.T) {
	c := NewComposer(theme.Blackwall(), keys.Default(), "", nil)
	c.Hint = "Message the agent · / for commands · ! for zsh commands"
	c.SetFocus(true)
	c.Fit(100)

	// 1 hint row + 2 minInputRows = 3 rows total (no blank gap separating hint from $).
	if got := c.Height(); got != 3 {
		t.Fatalf("Height() = %d, want 3", got)
	}
	lines := strings.Split(c.View(100, c.Height()), "\n")
	if len(lines) != 3 {
		t.Fatalf("rendered %d lines, want 3", len(lines))
	}
	if !strings.Contains(ansi.Strip(lines[0]), "Message the agent") {
		t.Errorf("row 0 = %q, want hint line", ansi.Strip(lines[0]))
	}
	if !strings.HasPrefix(ansi.Strip(lines[1]), theme.Blackwall().Glyphs.Prompt) {
		t.Errorf("row 1 = %q, want prompt line directly under hint", ansi.Strip(lines[1]))
	}
	if cur := c.Cursor(); cur == nil || cur.Y != 1 {
		t.Errorf("cursor = %+v, want Y=1", cur)
	}
	if c.button.y != 1 {
		t.Errorf("send button row = %d, want 1", c.button.y)
	}
}
