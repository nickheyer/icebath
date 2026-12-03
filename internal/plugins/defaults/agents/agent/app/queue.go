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
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Page of the messages the person sent that the agent has not read yet in a window's session
const queueScreen = "queue"

// Messages the queue dock lists at most before it says how many more wait
const queueDockRows = 3

// Names in quotes as a person lists them
func quotedNames(names []string) string {
	quoted := make([]string, len(names))
	for i, name := range names {
		quoted[i] = "“" + name + "”"
	}
	return strs.And(quoted)
}

// Where a message the person sent is, in plain words: steering the reply and who read it so far, queued after it, or held
func whereIs(p *agentv1.Pending) string {
	switch p.GetState() {
	case agentv1.PendingState_PENDING_STATE_STEERING:
		if p.GetSubagent() != "" {
			return "for “" + p.GetSubagent() + "” at its next step"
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

// The rows above the prompt that list the messages the agent has not read yet, at most limit of them: the head with how many wait, then
// as many of them as fit with where each is, the last row saying how many more wait when not all fit; the head alone when only it fits
func (c *chat) queueDock(w, limit int) []string {
	waiting := c.log.queued.GetMessages()
	if len(waiting) == 0 || limit < 1 {
		return nil
	}
	t := c.kit.Env.Theme
	cols := max(w-2, 8)
	head := strs.Count(len(waiting), "message") + " waiting · /queue changes them"
	if held := c.log.queued.GetHeld(); held != "" && holds(waiting) {
		head = strs.Count(len(waiting), "message") + " waiting, held because " + held + " · your next message or /queue send sends them"
	}
	rows := []string{"  " + render.Truncate(render.Cool(t.Glyphs.Down+" "+head, t), cols, t)}
	room := min(limit-1, queueDockRows)
	shown := 0
	switch {
	case len(waiting) <= room:
		shown = len(waiting)
	case room >= 2:
		shown = room - 1
	}
	for i, p := range waiting[:shown] {
		line := fmt.Sprintf("  %d. %s", i+1, strs.Line(p.GetText()))
		rows = append(rows, "  "+render.Truncate(render.Dim(line, t)+render.Cool(" · "+whereIs(p), t), cols, t))
	}
	if more := len(waiting) - shown; shown > 0 && more > 0 {
		rows = append(rows, "  "+render.Dim(fmt.Sprintf("  and %d more", more), t))
	}
	return rows
}

// Whether a hold keeps any of the messages out of line
func holds(waiting []*agentv1.Pending) bool {
	return slices.ContainsFunc(waiting, func(p *agentv1.Pending) bool { return p.GetState() == agentv1.PendingState_PENDING_STATE_HELD })
}

// /queue alone or with list opens the page of the waiting messages, and /queue edit N puts message N in the prompt, sending it changing the
// message in its place; with anything else the command goes to the server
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
		// The message is held to by its id, so the reply taking one of those before it meanwhile changes the right one
		c.requeue = waiting[n-1].GetId()
		c.composer.Hint = fmt.Sprintf("Enter makes this the text of waiting message %d.", n)
		return c.composer.SetValue(waiting[n-1].GetText()), true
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
				c.say("/queue edit", "✗ "+tui.Reason(err))
				return nil
			}
			c.say("/queue edit", response.GetSaid())
			return nil
		}
	})
}

// Page of the messages the person sent that the agent has not read yet in a window's session: each one to change, take out, move, add to the
// reply running or send now, and all of them to take out
type queueBoard struct {
	chat    *chat
	id      string
	profile string
	hub     *cards.Hub
	list    *cards.List
	waiting []*agentv1.Pending
	held    string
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
			lines := []string{"Messages you sent that the agent has not read yet, in the order they go."}
			if b.held != "" && holds(b.waiting) {
				lines = append(lines, render.Warm("They are held because "+b.held+". They go with your next message, or Send them now.", kit.Env.Theme))
			}
			return lines
		},
		rows:    b.rows,
		empty:   func() string { return tui.Waiting(b.loaded, b.failed, "No messages are waiting.") },
		refresh: func() tea.Cmd { return b.load() },
	})
	b.hub = kit.Hub(queueScreen, b.list)
	// The window keeps the page to the queue while it shows alone, and lets go of it once it closed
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
			if err == nil {
				b.waiting, b.held = response.GetMessages(), response.GetHeld()
			}
			b.list.Refresh()
			return nil
		}
	})
}

// Lists the waiting messages as the session's queue has them now, such as once the agent read one or a subagent read a steer, so every
// row the page changes is where that message is
func (b *queueBoard) follow(queue *agentv1.Queue) {
	if !b.loaded {
		return
	}
	waiting := queue.GetMessages()
	same := b.held == queue.GetHeld() && slices.EqualFunc(b.waiting, waiting, func(x, y *agentv1.Pending) bool { return proto.Equal(x, y) })
	if same {
		return
	}
	b.waiting, b.held = slices.Clone(waiting), queue.GetHeld()
	b.list.Refresh()
}

// What a change of the queue answers: what the person is told, and the messages that wait after it
type queueChange struct {
	said    string
	waiting []*agentv1.Pending
}

// Runs a change of the queue off the app's loop, the page showing the messages that wait after it
func (b *queueBoard) change(call func() (queueChange, error)) tea.Cmd {
	b.hub.Busy("Saving...")
	return tui.Call(b.hub, call, func(changed queueChange) tea.Cmd {
		b.waiting = changed.waiting
		b.list.Refresh()
		return b.hub.Done(changed.said)
	})
}

// Choices of what to do with a waiting message, by the id each choice has
const (
	queueEdit  = "change"
	queueSteer = "steer"
	queueSend  = "send"
)

func (b *queueBoard) rows() []pageRow {
	kit, agents, ctx, id, on := b.chat.kit, b.chat.desk.agents, b.chat.kit.Env.Ctx, b.id, b.profile
	t := kit.Env.Theme
	edit := func(p *agentv1.Pending) tea.Cmd {
		field := cards.Field{Label: "Message", Value: p.GetText(), Select: true}
		return kit.Ask(b.hub, "Waiting message", field, "Save", func(changed string) tea.Cmd {
			if changed == p.GetText() {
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
		row := pageRow{group: group, cells: []string{render.Dim(fmt.Sprint(i+1), t), strs.Line(p.GetText()), render.Dim(where, t)},
			detail: []string{p.GetText(), render.Cool(strs.Capital(where)+".", t)}, words: p.GetText(),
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
			// Subagents read it already, so it stays as it is
		default:
			row.hints = append([]wm.Hint{{Action: "hub.use", Label: "choose"}}, row.hints...)
			choices := []tui.Choice{{ID: queueEdit, Title: "Change", Detail: "Give it new text"}}
			if b.chat.log.busy && p.GetState() == agentv1.PendingState_PENDING_STATE_QUEUED {
				choices = append(choices, tui.Choice{ID: queueSteer, Title: "Steer", Detail: "The agent reads it at its next step"})
			}
			if p.GetState() == agentv1.PendingState_PENDING_STATE_HELD {
				choices = append(choices, tui.Choice{ID: queueSend, Title: "Send now", Detail: "Every held message goes, in its order"})
			}
			row.use = func(*cards.List) tea.Cmd {
				return kit.Pick(b.hub, strs.Clip(strs.Line(p.GetText()), 40), "choose", choices, "", func(choice tui.Choice) tea.Cmd {
					switch choice.ID {
					case queueSteer:
						return steer(p)
					case queueSend:
						return release()
					}
					return edit(p)
				})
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
		rows = append(rows, pageRow{group: "Actions", cells: []string{"Send", "", ""}, detail: []string{"Send the held messages now, in their order."},
			hints: []wm.Hint{{Action: "hub.use", Label: "send"}}, use: func(*cards.List) tea.Cmd { return release() }})
	}
	if len(b.waiting) > 1 {
		rows = append(rows, pageRow{group: "Actions", cells: []string{"Clear", "", ""}, detail: []string{"Take every waiting message out."},
			hints: []wm.Hint{{Action: "hub.use", Label: "clear"}}, use: func(l *cards.List) tea.Cmd {
				l.Confirm(cards.Question{Text: "Take every waiting message out?", Verb: "Clear", Deletes: true}, func() tea.Cmd {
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
