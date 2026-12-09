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

// How long the first esc on the empty idle prompt waits for the second that opens the rewind picker
const escAgain = 2 * time.Second

// Limit on how many prompts a rewind reads
const rewindPrompts = 500

const rewindContext = "agent.rewind"

var rewindKeys = []keys.Action{
	{ID: "agent.rewind.fork", Context: rewindContext, Label: "clone", Doc: "Clone the session from before this message, ready to change it", Default: []string{"f"}},
}

// Prompt picked to rewind to: the message and its number among the session's prompts
type rewinding struct {
	id     int64
	number int
}

// Esc on an idle session's empty prompt: cancels a picked edit, otherwise the first press primes and the second opens the rewind picker
func (c *chat) escape() tea.Cmd {
	if c.editing != nil {
		c.unedit()
		c.log.note("Stopped changing the message. Nothing was taken back.")
		return nil
	}
	if time.Since(c.primed) > escAgain {
		c.primed = time.Now()
		if !c.log.conversed() {
			return nil
		}
		key := c.kit.WM.Keys().Display("session.stop")
		return c.kit.WM.Toast("Press "+key+" again to go back to an earlier message.", wm.Info, escAgain)
	}
	c.primed = time.Time{}
	return c.rewindPicker()
}

// Forgets the edit picked
func (c *chat) unedit() {
	c.editing = nil
	c.composer.Hint = c.hint()
}

// Reads the session's prompts, newest first, and passes them to then, while the transcript shows that it is reading them. Says noRewind
// when the session has no prompts, and the reason when the read fails
func (c *chat) prompts(then func(prompts []*sessionsv1.Prompt) tea.Cmd) tea.Cmd {
	id, epoch, on := c.id, c.epoch, c.on()
	read := c.await("Reading your earlier messages...")
	return tui.Async(func() func() tea.Cmd {
		response, err := c.desk.sessions.Prompts(c.kit.Env.Ctx, &sessionsv1.PromptsRequest{Id: id, Limit: rewindPrompts, Profile: on})
		return func() tea.Cmd {
			read()
			if epoch != c.epoch {
				return nil
			}
			if err != nil {
				c.say("/rewind", "Your earlier messages could not be read. "+lang.Reason(err))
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

// Reply to /rewind when the session has no user messages
const noRewind = "This session has no user message to rewind to."

// Usage reply to a mistyped /rewind: how to type it and what each form does
const rewindHelp = "Usage: /rewind " + rewindUsage + ". A number goes back to that message, counting your first as 1. clone clones the session from before it."

// /rewind [n | clone n], fork standing for clone too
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
			c.say(echo, fmt.Sprintf("There is no message %d. Pick a number from 1 to %d.", number, len(prompts)))
			return nil
		}
		prompt := prompts[len(prompts)-number]
		if fork {
			return c.forkAt(prompt, number)
		}
		return c.arm(prompt, number)
	}), true
}

// Reply for a picked message that has more than text, which can't be sent again
func unsendable(number int) string {
	return fmt.Sprintf("Message %d holds more than text, so it can't be sent again. Pick another message.", number)
}

// rewindPicker opens the list of the session's messages, newest first: enter puts the picked message back in the box to change, the branch
// key starts a new session from before it, and typing continues in the box, because a second esc that opens the list may be a mistake. It
// shows immediately, with a spinner beside a reading line until the messages arrive.
func (c *chat) rewindPicker() tea.Cmd {
	kit := c.kit
	id, epoch, on := c.id, c.epoch, c.on()
	var hub *cards.Hub
	var list *cards.List
	var prompts []*sessionsv1.Prompt
	var failed error
	loaded := false
	leave := func(cmd tea.Cmd) tea.Cmd { return tea.Batch(kit.WM.DismissCard(hub), cmd) }
	// The messages stay as they were read, so their rows are made again only once they are read, or for another look or another day. The
	// detail pane text for a message is made once per look, the first time the list asks for it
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
					lines = append(lines, render.Warm("This message holds more than text, so it can't be changed or sent again from here.", t))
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
			// The window moved on to another session meanwhile, so these messages belong to a different session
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

// Picks the message to change: it fills the box, and the next line sent takes it and everything after it back and goes in its place
func (c *chat) arm(prompt *sessionsv1.Prompt, number int) tea.Cmd {
	if prompt.GetMedia() {
		c.say("/rewind", unsendable(number))
		return nil
	}
	c.editing = &rewinding{id: prompt.GetId(), number: number}
	keymap := c.kit.WM.Keys()
	c.composer.Hint = fmt.Sprintf("Changing message %d · %s takes back everything after it and sends · %s stops", number, keymap.Display("composer.send"),
		keymap.Display("session.stop"))
	// The box shows the stored message as it is drawn, so what goes back to the model is what the user sees
	text := safe(prompt.GetText())
	if draft := strings.TrimSpace(c.composer.Value()); draft != "" {
		text += " " + draft
	}
	return tea.Batch(c.kit.WM.Focus(c), c.composer.SetValue(text))
}

// Sends the line in place of the prompt picked, which goes back with all after it. The line comes back to the prompt when that fails
func (c *chat) resend(text string) tea.Cmd {
	if c.readOnly() {
		return nil
	}
	picked, id, epoch, on := c.editing, c.id, c.epoch, c.on()
	c.unedit()
	c.quiet = true
	c.follow = true
	// The text sent in the prompt's place tells the model when the user cut a spoken reply off before it, the same way every message does
	interrupted := c.desk.voice.cut()
	sent := c.await(fmt.Sprintf("Going back to message %d...", picked.number))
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
				said := failed("The changed message was not sent.", err)
				// The text goes back only into an empty message box, and only then is it said to be there
				if !c.composer.Empty() {
					c.log.note(said)
					return nil
				}
				c.log.note(said + " Your text is back in the message box.")
				return c.composer.SetValue(text)
			}
			c.log.note(fmt.Sprintf("Went back to message %d and took back %s.", picked.number, strs.Count(int(response.GetRemoved()), "message")))
			return nil
		}
	})
}

// Clones the session from before the prompt into a new one that takes this window's place, with the prompt in its box ready to change
// and send. Before the first message there is nothing to clone, so a new session with the prompt in its box takes the window's place
// instead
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
