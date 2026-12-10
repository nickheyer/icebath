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

// queueScreen is the overlay key for the pending message queue page.
const queueScreen = "queue"

// queueDockRows is the maximum number of queue dock rows shown before scrolling.
const queueDockRows = 3

// quotedNames formats sanitized names as a quoted, comma-separated list with "and".
func quotedNames(names []string) string {
	quoted := make([]string, len(names))
	for i, name := range names {
		quoted[i] = "“" + safeLine(name) + "”"
	}
	return strs.And(quoted)
}

// whereIs returns a short status string for a pending message (steering, held, or queued).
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

// queueDock renders the pending-message header and indented items above the prompt, or nil if none are waiting.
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
	// Sanitize queued message text since it may originate from another terminal.
	for i, p := range waiting {
		items = append(items, atDepth(1, "", render.Dim(fmt.Sprintf("%d. %s", i+1, safeLine(p.GetText())), t)+cool(" · "+whereIs(p)), w, nil)...)
	}
	return atLead(cool(t.Glyphs.Down), count, w, cool), items
}

// holds reports whether any pending message is in the HELD state.
func holds(waiting []*agentv1.Pending) bool {
	return slices.ContainsFunc(waiting, func(p *agentv1.Pending) bool { return p.GetState() == agentv1.PendingState_PENDING_STATE_HELD })
}

// queue handles /queue list|ls|show and /queue edit|set N locally, delegating other subcommands to the server.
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
			c.say("/queue "+argument, fmt.Sprintf("Cannot change waiting message %d because it is a background result. Send or remove it.", n))
			return nil, true
		}
		// Track the message by ID in case an earlier queued item is consumed before submission.
		c.requeue = waiting[n-1].GetId()
		c.composer.Hint = fmt.Sprintf("Press Enter to replace waiting message %d.", n)
		return c.composer.SetValue(safe(waiting[n-1].GetText())), true
	}
	return nil, false
}

// requeued submits the edited text for the queued message being modified.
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

// queueBoard manages the overlay page for viewing and editing queued messages.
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
			return []string{"Unread messages in queue order."}
		},
		rows:    b.rows,
		empty:   func() string { return tui.Waiting(b.loaded, b.failed, "No waiting messages yet.") },
		refresh: func() tea.Cmd { return b.load() },
	})
	b.hub = kit.Hub(queueScreen, b.list)
	// Register this board on the chat so live queue updates refresh it while open.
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

// follow refreshes the queue board when session queue state changes.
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

// queueChange holds the response text and remaining queued messages from a queue mutation.
type queueChange struct {
	said    string
	waiting []*agentv1.Pending
}

// change runs a queue mutation off the UI loop and updates the list on completion.
func (b *queueBoard) change(call func() (queueChange, error)) tea.Cmd {
	b.hub.Busy("Saving...")
	return tui.Call(b.hub, call, func(changed queueChange) tea.Cmd {
		b.waiting = changed.waiting
		b.list.Refresh()
		return b.hub.Done(changed.said)
	})
}

// Action IDs for editing a waiting message.
const (
	queueEdit  = "change"
	queueSteer = "steer"
	queueSend  = "send"
)

func (b *queueBoard) rows() []pageRow {
	kit, agents, ctx, id, on := b.chat.kit, b.chat.desk.agents, b.chat.kit.Env.Ctx, b.id, b.profile
	t := kit.Env.Theme
	edit := func(p *agentv1.Pending) tea.Cmd {
		// Pre-fill the input with sanitized text and ignore no-op saves.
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
	// Track reorderable (non-steering) messages in display order.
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
			// Already read by subagents, so it cannot be edited.
		default:
			if p.GetResult() {
				// Background result text cannot be edited, so its action sends held messages.
				row.hints = append([]wm.Hint{{Action: "hub.use", Label: "send"}}, row.hints...)
				row.use = func(*cards.List) tea.Cmd { return release() }
			} else {
				row.hints = append([]wm.Hint{{Action: "hub.use", Label: "choose"}}, row.hints...)
				choices := []tui.Choice{{ID: queueEdit, Title: "Change", Detail: "Give it new text"}}
				if b.chat.log.busy && p.GetState() == agentv1.PendingState_PENDING_STATE_QUEUED {
					choices = append(choices, tui.Choice{ID: queueSteer, Title: "Steer", Detail: "Agent reads it on the next step"})
				}
				if p.GetState() == agentv1.PendingState_PENDING_STATE_HELD {
					choices = append(choices, tui.Choice{ID: queueSend, Title: "Send now", Detail: "Send all held messages in order"})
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
