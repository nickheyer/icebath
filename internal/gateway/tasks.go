package gateway

import (
	"context"
	"errors"
	"slices"
	"strconv"

	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// taskHeading is the header shown on reply task cards.
const taskHeading = "icebath is working"

// ErrNoCard indicates the chat does not support task cards (such as unthreaded Slack channels).
var ErrNoCard = errors.New("This chat does not support task cards.")

// taskWord returns the text label for a task status in text-mode fallback, and an empty string when the status is unknown.
func taskWord(status string) string {
	switch status {
	case TaskRunning:
		return "running"
	case TaskDone:
		return "done"
	case TaskFailed:
		return "failed"
	}
	return ""
}

// card tracks tool call progress for a reply's task card or its editable text fallback.
type card struct {
	tasker Tasker
	chat   Chat
	tasks  []Task
	shown  bool
	failed bool
	text   bool
}

// tasked updates the reply's task card (or text fallback) with active and completed tool calls.
// Calls outside an active non-silent reply (such as transcript replays) are ignored.
func (g *Gateway) tasked(ctx context.Context, f *follow, calls []Call) {
	if !f.replying {
		return
	}
	if f.card == nil {
		f.card = g.carded(f)
	}
	c := f.card
	if c.tasker == nil {
		return
	}
	for _, call := range calls {
		at := -1
		if call.ID != "" {
			at = slices.IndexFunc(c.tasks, func(task Task) bool { return task.ID == call.ID })
		}
		if at < 0 {
			id := call.ID
			if id == "" {
				id = "call-" + strconv.Itoa(len(c.tasks)+1)
			}
			// Redact secrets from tool call titles before display.
			title := terminal.RedactChat(f.link.Config, g.taskTitle(call))
			c.tasks = append(c.tasks, Task{ID: id, Title: title, Status: TaskRunning})
			at = len(c.tasks) - 1
		}
		switch {
		case call.Ended && call.Failed:
			c.tasks[at].Status = TaskFailed
		case call.Ended:
			c.tasks[at].Status = TaskDone
		}
	}
	shown := slices.Clone(c.tasks)
	if c.failed {
		if c.text {
			g.cardText(ctx, f, shown)
		}
		return
	}
	if err := c.tasker.Tasks(ctx, c.chat, taskHeading, shown); err != nil {
		link := f.link
		mode := link.says(gatewayconfig.LeafProgress, "")
		c.failed = true
		c.text = !errors.Is(err, ErrNoCard) || mode == gatewayconfig.ProgressNew || mode == gatewayconfig.ProgressAll ||
			mode == gatewayconfig.ProgressVerbose
		link.Log().Debug().Str("chat", c.chat.ID).Bool("as text", c.text).Err(err).
			Msg("Failed to display reply task card")
		if c.text {
			g.cardText(ctx, f, shown)
		}
		return
	}
	c.shown = true
}

// cardText renders the task list as an editable text message when task cards are unsupported.
func (g *Gateway) cardText(ctx context.Context, f *follow, tasks []Task) {
	t := g.trailOf(f, trailCard)
	if t == nil {
		return
	}
	lines := []string{taskHeading}
	for _, task := range tasks {
		lines = append(lines, "- "+task.Title+" - "+taskWord(task.Status))
	}
	t.mu.Lock()
	t.lines = lines
	t.mu.Unlock()
	g.showLines(ctx, f, t, false)
}

// carded initializes a card for f when TaskCards is enabled and the reply is not silent.
func (g *Gateway) carded(f *follow) *card {
	link, r := f.link, f.route
	cfg, name := link.Config, link.Platform.Name
	if !cfg.GetBool(gatewayconfig.TaskCards(name)) {
		return &card{}
	}
	r.mu.Lock()
	quiet, chat := r.Quiet, r.Chat
	r.mu.Unlock()
	if quiet {
		return &card{}
	}
	conn, err := link.connection()
	if err != nil {
		return &card{}
	}
	tasker, ok := conn.(Tasker)
	if !ok {
		return &card{}
	}
	return &card{tasker: tasker, chat: chat}
}

// untask finalizes the active task card when a reply ends or is unfollowed.
func (g *Gateway) untask(ctx context.Context, f *follow) {
	c := f.card
	f.card, f.replying = nil, false
	if c == nil || !c.shown {
		return
	}
	c.tasker.TasksDone(ctx, c.chat)
}

// taskTitle formats a task card entry using the tool label and call subject.
func (g *Gateway) taskTitle(call Call) string {
	def, _ := g.toolOf(call.Tool)
	title := strs.Filled(def.Label(), "Tool")
	if subject := def.SubjectOf(call.Arguments); subject != "" {
		title += " · " + subject
	}
	return title
}
