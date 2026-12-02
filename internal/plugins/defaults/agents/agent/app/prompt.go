package app

import (
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/pkg/tui"
)

// Lines of the file /prompt opens that are not sent: they start with this
const promptComment = "<!--"

// Opens the person's editor on a markdown file holding what is typed after /prompt, else what the composer holds, which moves there, and
// sends what the file holds once the editor closes; nothing is sent when it is left empty, and what moved from the composer goes back to it
// when the editor could not open
func (c *chat) compose(seed string) (tea.Cmd, bool) {
	echo := strings.TrimSpace("/prompt " + seed)
	var moved tea.Cmd
	if seed == "" {
		if typed := strings.TrimSpace(c.composer.Value()); typed != "" && !strings.HasPrefix(typed, "/prompt") {
			seed, moved = typed, c.composer.SetValue("")
		}
	}
	id, typed := c.id, seed
	text := seed + "\n\n" + promptComment + " Write your message above, then save and close the editor to send it. Leave it empty to send nothing. -->\n"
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
		if c.id != id {
			c.say(echo, "The chat moved to another session while you wrote, so your message is in the composer instead.")
			return c.composer.SetValue(text)
		}
		return c.send(text)
	})), true
}

// What the person wrote in the file /prompt opened: its lines without the comment lines, trimmed
func promptText(data string) string {
	var kept []string
	for line := range strings.SplitSeq(data, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), promptComment) {
			continue
		}
		kept = append(kept, line)
	}
	return strings.TrimSpace(strings.Join(kept, "\n"))
}
