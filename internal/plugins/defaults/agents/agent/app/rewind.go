package app

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// escAgain is the timeout after a first Esc press before resetting the rewind trigger.
const escAgain = 2 * time.Second

// rewindPrompts limits how many prior user messages are loaded for rewind.
const rewindPrompts = 500

const rewindContext = "agent.rewind"

var rewindKeys = []keys.Action{
	{ID: "agent.rewind.fork", Context: rewindContext, Label: "clone", Doc: "Clone the session from before this message, ready to edit", Default: []string{"f"}},
}

// rewinding identifies the prompt selected for editing and rewind.
type rewinding struct {
	id     int64
	number int
}

// escape cancels an active rewind edit, or uses a double-Esc press on an empty prompt to open the rewind picker.
func (c *chat) escape() tea.Cmd {
	if c.editing != nil {
		c.unedit()
		c.log.note("Canceled editing. No messages were removed.")
		return nil
	}
	if time.Since(c.primed) > escAgain {
		c.primed = time.Now()
		if !c.log.conversed() {
			return nil
		}
		key := c.kit.WM.Keys().Display("session.stop")
		return c.kit.WM.Toast("Press "+key+" again to rewind to an earlier message.", wm.Info, escAgain)
	}
	c.primed = time.Time{}
	return c.rewindPicker()
}

// unedit clears any armed rewind target and restores the default composer hint.
func (c *chat) unedit() {
	c.editing = nil
	c.composer.Hint = c.hint()
}

// prompts fetches session prompts (newest first) and passes them to the callback, reporting empty or error states.
func (c *chat) prompts(then func(prompts []*sessionsv1.Prompt) tea.Cmd) tea.Cmd {
	id, epoch, on := c.id, c.epoch, c.on()
	read := c.await("Loading earlier messages...")
	return tui.Async(func() func() tea.Cmd {
		response, err := c.desk.sessions.Prompts(c.kit.Env.Ctx, &sessionsv1.PromptsRequest{Id: id, Limit: rewindPrompts, Profile: on})
		return func() tea.Cmd {
			read()
			if epoch != c.epoch {
				return nil
			}
			if err != nil {
				c.say("/rewind", "Could not load earlier messages. "+lang.Reason(err))
				return nil
			}
			if len(response.GetPrompts()) == 0 {
				c.say("/rewind", noRewind)
				return nil
			}
			return then(response.GetPrompts())
		}
	})
}

// noRewind is shown when /rewind runs on a session with no user prompts.
const noRewind = "This session has no user message to rewind to."

// rewindHelp explains /rewind usage and argument forms.
const rewindHelp = "Usage: /rewind " + rewindUsage + ". Pass a 1-based message number to rewind, or clone to branch before it."

// rewind handles /rewind [n | clone n] (fork is accepted as an alias for clone).
func (c *chat) rewind(argument string) (tea.Cmd, bool) {
	echo := strings.TrimSpace("/rewind " + argument)
	words := strings.Fields(argument)
	fork := len(words) > 0 && (words[0] == "clone" || words[0] == "fork")
	if fork {
		words = words[1:]
	}
	number := 0
	if len(words) > 1 {
		c.say(echo, rewindHelp)
		return nil, true
	}
	if len(words) == 1 {
		n, err := strconv.Atoi(words[0])
		if err != nil || n < 1 {
			c.say(echo, rewindHelp)
			return nil, true
		}
		number = n
	}
	switch {
	case c.id == "":
		c.say(echo, noRewind)
		return nil, true
	case c.log.busy:
		c.say(echo, "The agent is still replying. Press "+c.kit.WM.Keys().Display("session.stop")+" to stop the reply, then run /rewind again.")
		return nil, true
	}
	if number == 0 {
		return c.rewindPicker(), true
	}
	return c.prompts(func(prompts []*sessionsv1.Prompt) tea.Cmd {
		if number > len(prompts) {
			c.say(echo, fmt.Sprintf("No message %d. Choose a number from 1 to %d.", number, len(prompts)))
			return nil
		}
		prompt := prompts[len(prompts)-number]
		if fork {
			return c.forkAt(prompt, number)
		}
		return c.arm(prompt, number)
	}), true
}

// unsendable returns the error shown when a prompt contains attachments that cannot be re-sent.
func unsendable(number int) string {
	return fmt.Sprintf("Message %d contains attachments and cannot be re-sent. Choose another message.", number)
}

// rewindPicker opens the overlay list of prior user prompts (newest first) with edit and clone actions.
func (c *chat) rewindPicker() tea.Cmd {
	kit := c.kit
	id, epoch, on := c.id, c.epoch, c.on()
	var hub *cards.Hub
	var list *cards.List
	var prompts []*sessionsv1.Prompt
	var failed error
	loaded := false
	leave := func(cmd tea.Cmd) tea.Cmd { return tea.Batch(kit.WM.DismissCard(hub), cmd) }
	// Cache rows and per-item detail panes per theme and load state.
	var memo rowsMemo
	var details [][]string
	var detailed theme.ID
	list = cards.NewList(kit.Env, cards.ListSpec{
		Title:   "Rewind",
		Glyph:   kit.Env.Theme.Glyphs.Fork,
		Key:     c.key + ":rewind",
		Context: cards.HubContext,
		Shared:  []string{rewindContext},
		Primary: "hub.use",
		Intro: func() []string {
			return []string{"Edit an earlier message in the message box. Sending it removes everything after it."}
		},
		Columns: []render.Column{{Right: true}, {Flex: 1}, {}, {Right: true}},
		Rows: func() [][]string {
			t := kit.Env.Theme
			return memo.of(dayLook(t)+strconv.FormatBool(loaded), func() [][]string {
				total := len(prompts)
				rows := make([][]string, total)
				for i, prompt := range prompts {
					state := ""
					if prompt.GetMedia() {
						state = "has attachments"
					}
					rows[i] = []string{render.Dim(strconv.Itoa(total-i), t), safeLine(prompt.GetPreview()), render.Dim(state, t),
						render.Dim(strs.When(prompt.GetTime().AsTime()), t)}
				}
				return rows
			})
		},
		Detail: func(i int) []string {
			t := kit.Env.Theme
			if detailed != t.ID() || len(details) != len(prompts) {
				details, detailed = make([][]string, len(prompts)), t.ID()
			}
			if i < 0 || i >= len(details) {
				return nil
			}
			if details[i] == nil {
				total := len(prompts)
				lines := strings.Split(strings.TrimRight(safe(prompts[i].GetText()), "\n"), "\n")
				facts := "Message " + strconv.Itoa(total-i) + " of " + strconv.Itoa(total)
				if at := prompts[i].GetTime(); at != nil {
					facts += " · Sent " + at.AsTime().Local().Format("Jan 2 15:04")
				}
				lines = append(append(lines, make([]string, space.Gap)...), render.Dim(facts, t))
				if prompts[i].GetMedia() {
					lines = append(lines, render.Warm("This message contains attachments and cannot be edited or re-sent here.", t))
				}
				details[i] = lines
			}
			return details[i]
		},
		Empty: func() string { return tui.Waiting(loaded, failed, "No messages yet.") },
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 || i >= len(prompts) || prompts[i].GetMedia() {
				return nil
			}
			return []wm.Hint{{Action: "hub.use", Label: "change"}, {Action: "agent.rewind.fork"}}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd {
				if i < 0 || i >= len(prompts) {
					return nil
				}
				return leave(c.arm(prompts[i], len(prompts)-i))
			},
			"agent.rewind.fork": func(_ *cards.List, i int) tea.Cmd {
				if i < 0 || i >= len(prompts) {
					return nil
				}
				return leave(c.forkAt(prompts[i], len(prompts)-i))
			},
		},
		Typed: func(_ *cards.List, text string, _ bool) tea.Cmd {
			return leave(tea.Batch(kit.WM.Focus(c), c.composer.Insert(text)))
		},
	})
	read := tui.Async(func() func() tea.Cmd {
		response, err := c.desk.sessions.Prompts(kit.Env.Ctx, &sessionsv1.PromptsRequest{Id: id, Limit: rewindPrompts, Profile: on})
		return func() tea.Cmd {
			// Discard results if the window switched sessions before loading finished.
			if epoch != c.epoch {
				return kit.WM.DismissCard(hub)
			}
			loaded, failed = err == nil, err
			if err != nil {
				list.Refresh()
				return hub.Fail(lang.Reason(err))
			}
			prompts = response.GetPrompts()
			list.Refresh()
			return nil
		}
	})
	list.ToggleDetail()
	hub = kit.Hub(c.key+":rewind", list)
	return tea.Batch(kit.WM.ShowOverlay(hub), read)
}

// arm loads prompt into the composer so sending replaces it and everything after it.
func (c *chat) arm(prompt *sessionsv1.Prompt, number int) tea.Cmd {
	if prompt.GetMedia() {
		c.say("/rewind", unsendable(number))
		return nil
	}
	c.editing = &rewinding{id: prompt.GetId(), number: number}
	keymap := c.kit.WM.Keys()
	c.composer.Hint = fmt.Sprintf("Editing message %d · %s rewinds and sends · %s cancels", number, keymap.Display("composer.send"),
		keymap.Display("session.stop"))
	// Populate the composer with the sanitized text shown to the user.
	text := safe(prompt.GetText())
	if draft := strings.TrimSpace(c.composer.Value()); draft != "" {
		text += " " + draft
	}
	return tea.Batch(c.kit.WM.Focus(c), c.composer.SetValue(text))
}

// resend submits the edited prompt, rewinding later messages and restoring the draft on failure.
func (c *chat) resend(text string) tea.Cmd {
	if c.readOnly() {
		return nil
	}
	picked, id, epoch, on := c.editing, c.id, c.epoch, c.on()
	c.unedit()
	c.quiet = true
	c.follow = true
	// Record whether this prompt interrupted spoken voice output.
	interrupted := c.desk.voice.cut()
	sent := c.await(fmt.Sprintf("Rewinding to message %d...", picked.number))
	return tui.Async(func() func() tea.Cmd {
		response, err := c.desk.agents.Edit(c.kit.Env.Ctx, &agentv1.EditRequest{SessionId: id, MessageId: picked.id, Text: text, Interrupted: interrupted,
			Profile: on})
		return func() tea.Cmd {
			sent()
			if epoch != c.epoch {
				return nil
			}
			if err != nil {
				c.quiet = false
				c.editing = picked
				said := failed("Could not send edited message.", err)
				// Restore the edited text only if the composer is still empty.
				if !c.composer.Empty() {
					c.log.note(said)
					return nil
				}
				c.log.note(said + " Restored to the message box.")
				return c.composer.SetValue(text)
			}
			c.log.note(fmt.Sprintf("Rewound to message %d and removed %s.", picked.number, strs.Count(int(response.GetRemoved()), "message")))
			return nil
		}
	})
}

// forkAt clones the session before prompt into this window (or starts a fresh session before message 1) with prompt loaded in the composer.
func (c *chat) forkAt(prompt *sessionsv1.Prompt, number int) tea.Cmd {
	if prompt.GetMedia() {
		c.say("/rewind", unsendable(number))
		return nil
	}
	text := safe(prompt.GetText())
	if prompt.GetThrough() == 0 {
		next := c.desk.start(nil, c.on())
		return tea.Batch(next.composer.SetValue(text), c.kit.WM.Replace(c, next))
	}
	return c.clone("", prompt.GetId(), text)
}
