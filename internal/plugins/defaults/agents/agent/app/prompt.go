package app

import (
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/pkg/tui"
)

// Opens the user's editor on a markdown file holding what is typed after /prompt, otherwise what the composer holds, which moves there, and
// sends what the file holds once the editor closes. Nothing is sent when it is left empty, and what moved from the composer goes back to it
// when the editor could not open
func (c *chat) compose(seed string) (tea.Cmd, bool) {
	echo := strings.TrimSpace("/prompt " + seed)
	var moved tea.Cmd
	if seed == "" {
		if typed := strings.TrimSpace(c.composer.Value()); typed != "" && !strings.HasPrefix(typed, "/prompt") {
			seed, moved = typed, c.composer.SetValue("")
		}
	}
	typed := seed
	// The file has the message alone. Saving sends it, and an empty file sends nothing.
	text := seed + "\n"
	return tea.Batch(moved, tui.EditText(c.kit.Env.Ctx, "prompt.md", text, func(edited string, err error) tea.Cmd {
		if err != nil {
			c.say(echo, tui.Reason(err))
			if moved != nil {
				return c.composer.SetValue(typed)
			}
			return nil
		}
		text := promptText(edited)
		if text == "" {
			c.say(echo, "Nothing was written, so nothing was sent.")
			return nil
		}
		if c.readOnly() {
			c.say(echo, c.runBy()+" Your message was not sent. Clone the session to send it there.")
			return nil
		}
		return c.send(text)
	})), true
}

// promptText returns the edited file's text, trimmed.
func promptText(data string) string { return strings.TrimSpace(data) }
