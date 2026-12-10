package app

import (
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
)

// compose opens the user's external editor to draft a message and sends it on exit.
func (c *chat) compose(seed string) (tea.Cmd, bool) {
	echo := strings.TrimSpace("/prompt " + seed)
	var moved tea.Cmd
	if seed == "" {
		if typed := strings.TrimSpace(c.composer.Value()); typed != "" && !strings.HasPrefix(typed, "/prompt") {
			seed, moved = typed, c.composer.SetValue("")
		}
	}
	typed := seed
	// Seed the editor file with the draft text. Empty content cancels sending.
	text := seed + "\n"
	return tea.Batch(moved, tui.EditText(c.kit.Env.Ctx, "prompt.md", text, func(edited string, err error) tea.Cmd {
		if err != nil {
			c.say(echo, lang.Reason(err))
			if moved != nil {
				return c.composer.SetValue(typed)
			}
			return nil
		}
		text := promptText(edited)
		if text == "" {
			c.say(echo, "Empty message, so nothing was sent.")
			return nil
		}
		if c.readOnly() {
			c.say(echo, c.runBy()+" Could not send message. Clone the session to send it there.")
			return nil
		}
		return c.send(text)
	})), true
}

// promptText trims whitespace from the edited prompt content.
func promptText(data string) string { return strings.TrimSpace(data) }
