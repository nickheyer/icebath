package app

import (
	"fmt"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"
	"google.golang.org/protobuf/proto"

	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Screen ID for the page listing the messages a user sent in a window's session that the agent has not read yet
const queueScreen = "queue"

// queueDockRows is the number of rows the queue dock shows under its head before the rest scroll into view beside its scrollbar.
const queueDockRows = 3

// Names in quotes, joined with commas and a final and. A subagent's name comes from the model, so each goes through safeLine
func quotedNames(names []string) string {
	quoted := make([]string, len(names))
	for i, name := range names {
		quoted[i] = "“" + safeLine(name) + "”"
	}
	return strs.And(quoted)
}

// Plain words for the state of a sent message: steering the reply and who read it so far, queued after the reply, or held
func whereIs(p *agentv1.Pending) string {
	switch p.GetState() {
	case agentv1.PendingState_PENDING_STATE_STEERING:
		if subagent := safeLine(p.GetSubagent()); subagent != "" {
			return "for “" + subagent + "” at its next step"
		}
		if reached := p.GetReached(); len(reached) > 0 {
			return "read by " + quotedNames(reached) + " · the agent reads it next"
		}
		return "the agent reads it at its next step"
	case agentv1.PendingState_PENDING_STATE_HELD:
		return "held"
	}
	return "after this reply"
}

// queueDock returns the dock above the prompt that lists the agent's unread messages: the head with the waiting count, then every message
// one nest step in, each with its place in the queue. It returns nil while no message is waiting.
func (c *chat) queueDock(w int) (head, items []string) {
	waiting := c.log.queued.GetMessages()
	if len(waiting) == 0 {
		return nil, nil
	}
	t := c.kit.Env.Theme
	cool := func(text string) string { return render.Cool(text, t) }
	count := strs.Count(len(waiting), "message") + " waiting"
	if held := safeLine(c.log.queued.GetHeld()); held != "" && holds(waiting) {
		count += ", held because " + held
	}
	// A waiting message is stored text, which another terminal on the session can have sent
	for i, p := range waiting {
		items = append(items, atDepth(1, "", render.Dim(fmt.Sprintf("%d. %s", i+1, safeLine(p.GetText())), t)+cool(" · "+whereIs(p)), w, nil)...)
	}
	return atLead(cool(t.Glyphs.Down), count, w, cool), items
}

// Whether any waiting message is held
func holds(waiting []*agentv1.Pending) bool {
	return slices.ContainsFunc(waiting, func(p *agentv1.Pending) bool { return p.GetState() == agentv1.PendingState_PENDING_STATE_HELD })
}

// /queue alone or with list, ls or show opens the waiting messages page, and /queue edit N or set N puts message N in the prompt, where
// sending it replaces the text of message N. With anything else the command goes to the server
func (c *chat) queue(argument string) (tea.Cmd, bool) {
	words := strings.Fields(argument)
	switch {
	case len(words) == 0 || len(words) == 1 && slices.Contains([]string{"list", "ls", "show"}, words[0]):
		if c.id == "" {
			c.say(strings.TrimSpace("/queue "+argument), "No messages are waiting.")
			return nil, true
		}
		return (&queueBoard{chat: c, id: c.id, profile: c.on()}).open(), true
	case len(words) == 2 && (words[0] == "edit" || words[0] == "set"):
		var n int
		if _, err := fmt.Sscan(words[1], &n); err != nil {
			return nil, false
		}
		waiting := c.log.queued.GetMessages()
		if n < 1 || n > len(waiting) {
			c.say("/queue "+argument, fmt.Sprintf("There is no waiting message %d.", n))
			return nil, true
		}
		if waiting[n-1].GetResult() {
			c.say("/queue "+argument, fmt.Sprintf("Waiting message %d was not changed because it is a background result. Send it or remove it.", n))
			return nil, true
		}
		// The message is tracked by its ID, so the edit still changes the right message if the reply takes an earlier one meanwhile
		c.requeue = waiting[n-1].GetId()
		c.composer.Hint = fmt.Sprintf("Enter makes this the text of waiting message %d.", n)
		return c.composer.SetValue(safe(waiting[n-1].GetText())), true
	}
	return nil, false
}

// Sends the prompt's text as the new text of the waiting message being changed
func (c *chat) requeued(text string) tea.Cmd {
	if c.readOnly() {
		return nil
	}
	message, id, on := c.requeue, c.id, c.on()
	c.requeue, c.composer.Hint = "", c.hint()
	changing := c.await("Changing the waiting message...")
	return tui.Async(func() func() tea.Cmd {
		response, err := c.desk.agents.EditQueued(c.kit.Env.Ctx, &agentv1.EditQueuedRequest{SessionId: id, Id: message, Text: text, Profile: on})
		return func() tea.Cmd {
			changing()
			if err != nil {
				c.say("/queue edit", "✗ "+lang.Reason(err))
				return nil
			}
			c.say("/queue edit", response.GetSaid())
			return nil
		}
	})
}

// Page listing the messages a user sent in a window's session that the agent has not read yet. Each message can be changed, taken out,
// moved, added to the running reply or sent at once, and all of them can be taken out together
type queueBoard struct {
	chat    *chat
	id      string
	profile string
	hub     *cards.Hub
	list    *cards.List
	waiting []*agentv1.Pending
	loaded  bool
	failed  error
}

func (b *queueBoard) open() tea.Cmd {
	kit := b.chat.kit
	b.chat.board = b
	b.list = pageList(kit, pageSpec{
		title: "Queue",
		key:   queueScreen + ":" + b.id,
		intro: func() []string {
			return []string{"Messages that the agent has not read yet, in queue order."}
		},
		rows:    b.rows,
		empty:   func() string { return tui.Waiting(b.loaded, b.failed, "No waiting messages yet.") },
		refresh: func() tea.Cmd { return b.load() },
	})
	b.hub = kit.Hub(queueScreen, b.list)
	// The window keeps this page as its board while the page is open, so queue changes reach it, and forgets it once the page closes
	b.hub.OnClose(func() tea.Cmd {
		if b.chat.board == b {
			b.chat.board = nil
		}
		return nil
	})
	return tea.Batch(kit.WM.ShowOverlay(b.hub), b.load())
}

func (b *queueBoard) load() tea.Cmd {
	kit, id, on := b.chat.kit, b.id, b.profile
	return tui.Async(func() func() tea.Cmd {
		response, err := b.chat.desk.agents.ListQueue(kit.Env.Ctx, &agentv1.ListQueueRequest{SessionId: id, Profile: on})
		return func() tea.Cmd {
			b.loaded, b.failed = err == nil, err
			if err != nil {
				b.list.Refresh()
				return b.hub.Fail(lang.Reason(err))
			}
			b.waiting = response.GetMessages()
			b.list.Refresh()
			return nil
		}
	})
}

// Lists the waiting messages in the session's current queue, for example after the agent read one or a subagent read a steer, so every
// row shows the current state of its message
func (b *queueBoard) follow(queue *agentv1.Queue) {
	if !b.loaded {
		return
	}
	waiting := queue.GetMessages()
	if slices.EqualFunc(b.waiting, waiting, func(x, y *agentv1.Pending) bool { return proto.Equal(x, y) }) {
		return
	}
	b.waiting = slices.Clone(waiting)
	b.list.Refresh()
}

// Answer to a queue change: the text shown to the user, and the messages still waiting after the change
type queueChange struct {
	said    string
	waiting []*agentv1.Pending
}

// Runs a queue change off the app's loop, then shows the messages still waiting after the change on the page
func (b *queueBoard) change(call func() (queueChange, error)) tea.Cmd {
	b.hub.Busy("Saving...")
	return tui.Call(b.hub, call, func(changed queueChange) tea.Cmd {
		b.waiting = changed.waiting
		b.list.Refresh()
		return b.hub.Done(changed.said)
	})
}

// Choice IDs for what to do with a waiting message
const (
	queueEdit  = "change"
	queueSteer = "steer"
	queueSend  = "send"
)

func (b *queueBoard) rows() []pageRow {
	kit, agents, ctx, id, on := b.chat.kit, b.chat.desk.agents, b.chat.kit.Env.Ctx, b.id, b.profile
	t := kit.Env.Theme
	edit := func(p *agentv1.Pending) tea.Cmd {
		// The field starts with the message as it is drawn, and a message left as it was changes nothing
		shown := safe(p.GetText())
		field := cards.Field{Label: "Message", Value: shown, Select: true}
		return kit.Ask(b.hub, "Waiting message", field, "Save", func(changed string) tea.Cmd {
			if changed == shown {
				return nil
			}
			return b.change(func() (queueChange, error) {
				response, err := agents.EditQueued(ctx, &agentv1.EditQueuedRequest{SessionId: id, Id: p.GetId(), Text: changed, Profile: on})
				return queueChange{response.GetSaid(), response.GetMessages()}, err
			})
		})
	}
	steer := func(p *agentv1.Pending) tea.Cmd {
		return b.change(func() (queueChange, error) {
			response, err := agents.SteerQueued(ctx, &agentv1.SteerQueuedRequest{SessionId: id, Id: p.GetId(), Profile: on})
			return queueChange{response.GetSaid(), response.GetMessages()}, err
		})
	}
	release := func() tea.Cmd {
		return b.change(func() (queueChange, error) {
			response, err := agents.ReleaseQueue(ctx, &agentv1.ReleaseQueueRequest{SessionId: id, Profile: on})
			return queueChange{response.GetSaid(), response.GetMessages()}, err
		})
	}
	// Places among the queued and held messages, the ones that move
	var lined []*agentv1.Pending
	for _, p := range b.waiting {
		if p.GetState() != agentv1.PendingState_PENDING_STATE_STEERING {
			lined = append(lined, p)
		}
	}
	var rows []pageRow
	for i, p := range b.waiting {
		steering := p.GetState() == agentv1.PendingState_PENDING_STATE_STEERING
		group := "Queued"
		switch {
		case steering:
			group = "Steering the reply"
		case p.GetState() == agentv1.PendingState_PENDING_STATE_HELD:
			group = "Held"
		}
		where := whereIs(p)
		row := pageRow{group: group, cells: []string{render.Dim(fmt.Sprint(i+1), t), safeLine(p.GetText()), render.Dim(where, t)},
			detail: []string{safe(p.GetText()), render.Cool(strs.Capital(where)+".", t)}, words: p.GetText(),
			hints: []wm.Hint{{Action: "hub.remove", Label: "remove"}}}
		row.remove = func(*cards.List) tea.Cmd {
			return b.change(func() (queueChange, error) {
				response, err := agents.RemoveQueued(ctx, &agentv1.RemoveQueuedRequest{SessionId: id, Id: p.GetId(), Profile: on})
				return queueChange{response.GetSaid(), response.GetMessages()}, err
			})
		}
		switch {
		case steering && len(p.GetReached()) == 0:
			row.hints = append([]wm.Hint{{Action: "hub.use", Label: "change"}}, row.hints...)
			row.use = func(*cards.List) tea.Cmd { return edit(p) }
		case steering:
			// Subagents read it already, so it stays unchanged
		default:
			if p.GetResult() {
				// A background result's text can't be changed, so its row only sends the held messages
				row.hints = append([]wm.Hint{{Action: "hub.use", Label: "send"}}, row.hints...)
				row.use = func(*cards.List) tea.Cmd { return release() }
			} else {
				row.hints = append([]wm.Hint{{Action: "hub.use", Label: "choose"}}, row.hints...)
				choices := []tui.Choice{{ID: queueEdit, Title: "Change", Detail: "Give it new text"}}
				if b.chat.log.busy && p.GetState() == agentv1.PendingState_PENDING_STATE_QUEUED {
					choices = append(choices, tui.Choice{ID: queueSteer, Title: "Steer", Detail: "The agent reads it at its next step"})
				}
				if p.GetState() == agentv1.PendingState_PENDING_STATE_HELD {
					choices = append(choices, tui.Choice{ID: queueSend, Title: "Send now", Detail: "Every held message goes, in its order"})
				}
				row.use = func(*cards.List) tea.Cmd {
					return kit.Pick(b.hub, fmt.Sprintf("Waiting message %d", i+1), "choose", choices, "", func(choice tui.Choice) tea.Cmd {
						switch choice.ID {
						case queueSteer:
							return steer(p)
						case queueSend:
							return release()
						}
						return edit(p)
					})
				}
			}
			place := slices.Index(lined, p) + 1
			if place > 1 {
				row.hints = append(row.hints, wm.Hint{Action: "hub.up", Label: "move up"})
			}
			if place < len(lined) {
				row.hints = append(row.hints, wm.Hint{Action: "hub.down", Label: "move down"})
			}
			row.move = func(l *cards.List, by int) tea.Cmd {
				to := place + by
				if to < 1 || to > len(lined) {
					return nil
				}
				l.Move(by)
				return b.change(func() (queueChange, error) {
					response, err := agents.MoveQueued(ctx, &agentv1.MoveQueuedRequest{SessionId: id, Id: p.GetId(), To: int32(to), Profile: on})
					return queueChange{response.GetSaid(), response.GetMessages()}, err
				})
			}
		}
		rows = append(rows, row)
	}
	if holds(b.waiting) {
		rows = append(rows, pageRow{group: "Actions", cells: []string{"Send", "", ""}, detail: []string{"Send queued messages now, in order."},
			hints: []wm.Hint{{Action: "hub.use", Label: "send"}}, use: func(*cards.List) tea.Cmd { return release() }})
	}
	if len(b.waiting) > 1 {
		rows = append(rows, pageRow{group: "Actions", cells: []string{"Clear", "", ""}, detail: []string{"Remove all queued messages."},
			hints: []wm.Hint{{Action: "hub.use", Label: "clear"}}, use: func(l *cards.List) tea.Cmd {
				l.Confirm(cards.Question{Text: "Clear all queued messages?", Verb: "Clear", Deletes: true}, func() tea.Cmd {
					return b.change(func() (queueChange, error) {
						response, err := agents.ClearQueue(ctx, &agentv1.ClearQueueRequest{SessionId: id, Profile: on})
						return queueChange{said: response.GetSaid()}, err
					})
				})
				return nil
			}})
	}
	return rows
}
