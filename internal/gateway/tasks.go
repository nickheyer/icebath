package gateway

import (
	"context"
	"errors"
	"slices"
	"strconv"

	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Heading of the card of tasks a reply shows its tool calls on
const taskHeading = "icebath is working"

// Most tasks a card shows, the newest, and most characters of what a task says and of what its call works on
const (
	tasksShown   = 8
	taskTitled   = 120
	taskSubjects = 64
)

// What a Tasker says of a chat it has no place for a card of tasks in, such as a chat of Slack outside a thread: the card shows as text
// there only where the profile shows tool progress in the chats of the app, as any other card the connection could not show does always
var ErrNoCard = errors.New("This chat has no place for a card of tasks.")

// Words a card of tasks shown as text says of how each task stands
var taskWords = map[string]string{TaskRunning: "running", TaskDone: "done", TaskFailed: "failed"}

// Tasks of the reply under way as its card shows them: the tool calls it started, in that order, and whether the connection showed the
// card, or could not, so that the card shows as text in a message the host changes, or not at all. One without a connection that shows
// cards stands for none being shown, and the lines of tool progress take its place
type card struct {
	tasker Tasker
	chat   Chat
	tasks  []Task
	shown  bool
	failed bool
	text   bool
}

// Shows the tool calls of the reply under way on its card of tasks, where the connection shows such cards and the profile asks for them:
// a call that started is added as running, and one that ended is marked done or failed. Calls heard outside a reply, as the session's
// transcript is read out to a chat that starts following it, are no work under way, and a reply that may be left out shows no card. A
// card the connection could not show goes on as text, as ErrNoCard says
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
			c.tasks = append(c.tasks, Task{ID: id, Title: g.taskTitle(call), Status: TaskRunning})
			at = len(c.tasks) - 1
		}
		switch {
		case call.Ended && call.Failed:
			c.tasks[at].Status = TaskFailed
		case call.Ended:
			c.tasks[at].Status = TaskDone
		}
	}
	shown := slices.Clone(c.tasks[max(0, len(c.tasks)-tasksShown):])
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
			Msg("The tools of a reply could not be shown as a card of tasks")
		if c.text {
			g.cardText(ctx, f, shown)
		}
		return
	}
	c.shown = true
}

// Shows the card of tasks a connection could not show as text in a message of the chat the host changes as the tasks do: the heading,
// then a line for each task with how it stands
func (g *Gateway) cardText(ctx context.Context, f *follow, tasks []Task) {
	t := g.trailOf(f, trailCard)
	if t == nil {
		return
	}
	lines := []string{taskHeading}
	for _, task := range tasks {
		lines = append(lines, "- "+task.Title+" - "+taskWords[task.Status])
	}
	t.mu.Lock()
	t.lines = lines
	t.mu.Unlock()
	g.showLines(ctx, f, t, false)
}

// carded returns the card a reply shows its tool calls on, where the app's Task cards switch is on and the chat hears the reply.
// Otherwise it returns a card that stands for none. Task cards is its own switch, read by its value alone.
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

// Settles the card of tasks of the reply that ended, or that the chat stopped hearing of, where it was shown, and readies the chat for
// the next reply
func (g *Gateway) untask(ctx context.Context, f *follow) {
	c := f.card
	f.card, f.replying = nil, false
	if c == nil || !c.shown {
		return
	}
	c.tasker.TasksDone(ctx, c.chat)
}

// What a task says of a tool call: the title the tool is shown by, its name where the host knows no such tool, and what the call works
// on after it
func (g *Gateway) taskTitle(call Call) string {
	def, _ := g.toolOf(call.Tool)
	title := strs.Filled(def.Label(), "Tool")
	if subject := strs.Clip(def.SubjectOf(call.Arguments), taskSubjects); subject != "" {
		title += " · " + subject
	}
	return strs.Clip(title, taskTitled)
}
