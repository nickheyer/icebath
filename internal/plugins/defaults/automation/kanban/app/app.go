package app

import (
	"cmp"
	"slices"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/app"
	"github.com/nickheyer/icebath/v2/internal/profile"
	kanbanv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/kanban/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/kanban/v1/kanbanv1connect"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/skills/v1/skillsv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/term"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Screen ID for the task board
const Screen = "kanban"

const boardContext = "kanban"

// How often the board, or a task page open over it, is read again while it is the topmost view on the shown screen
const refresh = 3 * time.Second

// Screen argument that opens the event feed over the board. Any other argument runs as a /kanban command
const argEvents = "events"

// Statuses and moves the screen checks for, spelled exactly like the service sends them
const (
	scheduled     = "scheduled"
	running       = "running"
	blocked       = "blocked"
	review        = "review"
	archived      = "archived"
	specify       = "specify"
	unblock       = "unblock"
	requestReview = "request-review"
	reopenReview  = "reopen-review"
	block         = "block"
	schedule      = "schedule"
	complete      = "complete"
	reopen        = "reopen"
)

var kanbanKeys = []keys.Action{
	{ID: "kanban.move", Context: boardContext, Label: "move", Doc: "Move the selected task to another column", Default: []string{"m"}},
	{ID: "kanban.comment", Context: boardContext, Label: "comment", Doc: "Add a note to the selected task", Default: []string{"c"}},
	{ID: "kanban.assign", Context: boardContext, Label: "assign", Doc: "Assign the selected task to a profile", Default: []string{"p"}},
	{ID: "kanban.boards", Context: boardContext, Label: "boards", Doc: "Switch to another board or make a new one", Default: []string{"b"}},
	{ID: "kanban.archived", Context: boardContext, Label: "archived", Doc: "Show or hide the archived tasks", Default: []string{"tab"}},
	{ID: "kanban.events", Context: boardContext, Label: "events", Doc: "Follow the board's events as they happen", Default: []string{"w"}},
	{ID: "kanban.done", Context: boardContext, Label: "done", Doc: "Mark the selected task done, or reopen it", Default: []string{"d"}},
	{ID: "kanban.session", Context: boardContext, Label: "session", Doc: "Open the selected task's worker session", Default: []string{"s"}},
}

type screens struct{}

func Register(registry *app.Registry) {
	registry.Register(screens{})
}

func (screens) Screens(conn *connect.Client) []tui.Screen {
	service, skills := kanbanv1connect.NewKanbanServiceClient(conn), skillsv1connect.NewSkillsServiceClient(conn)
	return []tui.Screen{{
		ID:      Screen,
		Group:   tui.GroupAutomation,
		Order:   59,
		Title:   "Kanban",
		Short:   "Manage tasks on the shared board",
		Slash:   []string{"kanban"},
		Aliases: []string{"board"},
		Usage:   "[@profile] [events|<command> ...]",
		Actions: kanbanKeys,
		Where:   map[string]string{boardContext: "the task board"},
		Open: func(kit *tui.Kit, argument string) tea.Cmd {
			name, rest := profile.Split(argument)
			p := &page{kit: kit, service: service, skills: skills, profile: name, chat: front(kit), moves: map[string][]*kanbanv1.Move{},
				learning: map[string]bool{}}
			return p.open(rest)
		},
	}}
}

// Session in the front window when the screen opens, which follows the tasks made from it. Empty when no window is open
func front(kit *tui.Kit) string {
	if sessions := kit.Sessions(); len(sessions) > 0 {
		return sessions[0]
	}
	return ""
}

// Board page for one profile, read again while it is shown, with the moves the service reported for each task status
type page struct {
	kit     *tui.Kit
	service kanbanv1connect.KanbanServiceClient
	// skills lists the skills for a new task.
	skills skillsv1connect.SkillsServiceClient
	// Profile chosen when the screen opened. Empty means the profile in use
	profile string
	// Session in the front window when the screen opened, which follows the tasks made here. Empty when no window was open
	chat string
	hub  *cards.Hub
	list *cards.List
	// Board shown: the board in use until the first read returns its name, then that board until another is picked
	board string
	view  *kanbanv1.TasksResponse
	// Tasks in list order with each column's tasks under its heading, each task's heading, and the words a search matches for each task
	// besides its cells. The look the headings were made in, and how many times the tasks were put in order
	rows     []*kanbanv1.Row
	groups   []string
	words    []string
	look     theme.ID
	gen      int
	table    table
	archived bool
	loaded   bool
	err      error
	watching bool
	// A board read was skipped while another view covered the board or the screen was out of view, so the board is read once it is back on top
	stale bool
	// How many board reads were asked, and the number of the newest read shown, so a read that answers after a later one is dropped
	asked, heard int
	// rereading is the number of the read that the user asked for last. Its failure is raised even when the read before it failed too
	rereading int
	// Moves a task can make in each status, keyed by status and learned from full task reads, and the statuses being learned now
	moves    map[string][]*kanbanv1.Move
	learning map[string]bool
	// Task pages opened over the board, which show a change to their task at once
	sheets []*sheet
}

func (p *page) open(argument string) tea.Cmd {
	t := p.kit.Env.Theme
	p.list = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   "Kanban",
		Glyph:   t.Glyphs.Card,
		Key:     Screen,
		Context: cards.HubContext,
		Shared:  []string{boardContext},
		Primary: "hub.use",
		Columns: []render.Column{{}, {Flex: 1, Rank: render.Stays}, {Rank: -1}, {Right: true}},
		// The rows are made again only once the tasks or the look changed, and once a second for how long ago each task was made. Rows that
		// read the same as before come back as the very same slice
		Rows: func() [][]string {
			if p.look != p.kit.Env.Theme.ID() {
				p.order()
			}
			return p.table.of(p.gen, p.look, true, p.made)
		},
		Group: func(i int) string { return p.groups[i] },
		// A search finds a task by its id, tenant, project, maker, skills and column too. Column headings drop out while it narrows
		Words: func(i int) string {
			if i < 0 || i >= len(p.words) {
				return ""
			}
			return p.words[i]
		},
		Detail: func(i int) []string {
			if i < 0 || i >= len(p.rows) {
				return nil
			}
			return p.about(p.rows[i])
		},
		Facts: func(i int) []render.Fact {
			if i < 0 || i >= len(p.rows) {
				return nil
			}
			return p.taskFacts(p.rows[i], false)
		},
		Status: p.status,
		Empty: func() string {
			if !p.loaded {
				// The hub's foot shows the first read's spinner.
				return ""
			}
			return tui.Waiting(p.loaded, p.err, "No tasks yet.")
		},
		// The board back on top is read at once when a read passed it by while it was covered
		OnFocus: func(*cards.List) tea.Cmd {
			if !p.stale {
				return p.watch()
			}
			p.stale = false
			return tea.Batch(p.watch(), p.load(nil))
		},
		Free: map[string]bool{"hub.add": true, "hub.refresh": true, "kanban.boards": true, "kanban.archived": true,
			"kanban.events": true},
		Hints: func(_ *cards.List, i int) []wm.Hint { return p.hints(i) },
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use":        p.with(p.sheet),
			"hub.add":        func(*cards.List, int) tea.Cmd { return p.form(nil, p.list, nil) },
			"hub.edit":       p.with(func(task *kanbanv1.Row) tea.Cmd { return p.form(task, p.list, nil) }),
			"hub.rename":     p.with(func(task *kanbanv1.Row) tea.Cmd { return p.rename(task, p.list) }),
			"hub.remove":     p.with(func(task *kanbanv1.Row) tea.Cmd { return p.remove(task, p.list) }),
			"hub.refresh":    func(*cards.List, int) tea.Cmd { return p.reread() },
			"kanban.move":    p.with(func(task *kanbanv1.Row) tea.Cmd { return p.move(task.GetId(), p.list) }),
			"kanban.done":    p.with(func(task *kanbanv1.Row) tea.Cmd { return p.toggle(task.GetId(), p.list) }),
			"kanban.comment": p.with(func(task *kanbanv1.Row) tea.Cmd { return p.comment(task, p.list) }),
			"kanban.assign":  p.with(func(task *kanbanv1.Row) tea.Cmd { return p.assign(task, p.list) }),
			"kanban.session": p.with(func(task *kanbanv1.Row) tea.Cmd { return p.session(task.GetId()) }),
			"kanban.boards":  func(*cards.List, int) tea.Cmd { return p.boards() },
			"kanban.events":  func(*cards.List, int) tea.Cmd { return p.events(nil) },
			"kanban.archived": func(*cards.List, int) tea.Cmd {
				p.archived = !p.archived
				return p.reread()
			},
		},
	})
	p.list.ToggleDetail()
	hub, cmd := p.kit.Show(Screen, p.list)
	p.hub = hub
	p.hub.Busy("Reading the board...")
	var then func() tea.Cmd
	switch words := strings.TrimSpace(argument); words {
	case "":
	case argEvents:
		then = func() tea.Cmd { return p.events(nil) }
	default:
		then = func() tea.Cmd { return p.command(words, "") }
	}
	return tea.Batch(cmd, p.load(then), p.watch())
}

// Action on the selected row's task, which does nothing when no row is selected
func (p *page) with(do func(task *kanbanv1.Row) tea.Cmd) func(*cards.List, int) tea.Cmd {
	return func(_ *cards.List, i int) tea.Cmd {
		if i < 0 || i >= len(p.rows) {
			return nil
		}
		return do(p.rows[i])
	}
}

// load reads the board again, with the cursor kept on its task, then runs then. A read for a board or for tasks no longer on the screen
// is dropped, and so is a read that answers after a later read was asked. A failed read raises its reason once as a toast: the
// first failure after a good read, or a read the user asked for, so the watch's reads do not repeat it.
func (p *page) load(then func() tea.Cmd) tea.Cmd {
	p.asked++
	at := p.asked
	request := &kanbanv1.TasksRequest{Profile: p.profile, Board: p.board, Archived: p.archived}
	before := p.view
	return tui.AsyncTo(p.hub, func() func() tea.Cmd {
		read, err := p.service.Tasks(p.kit.Env.Ctx, request)
		// A read equal to the board shown when it was asked changes nothing. The comparison runs here, off the UI loop
		same := err == nil && before != nil && proto.Equal(read, before)
		return func() tea.Cmd {
			var cmds []tea.Cmd
			if at > p.heard && request.GetBoard() == p.board && request.GetArchived() == p.archived {
				p.heard = at
				if !p.loaded {
					p.hub.Quiet()
				}
				changed := !same || p.view != before || p.err != nil
				if err != nil && (p.err == nil || at == p.rereading) {
					cmds = append(cmds, p.hub.Fail(lang.Reason(err)))
				}
				p.loaded, p.err = true, err
				switch {
				case err != nil:
					p.list.Refresh()
				case changed:
					held := ""
					if i := p.list.Index(); i >= 0 && i < len(p.rows) {
						held = p.rows[i].GetId()
					}
					p.view, p.board = read, read.GetBoard()
					p.order()
					p.list.Refresh()
					if kept := slices.IndexFunc(p.rows, func(task *kanbanv1.Row) bool { return task.GetId() == held }); kept >= 0 {
						p.list.Select(kept)
					}
					cmds = append(cmds, p.learn())
				}
			}
			if then != nil {
				cmds = append(cmds, then())
			}
			return tea.Batch(cmds...)
		}
	})
}

// reread reads the board again because the user asked, with a spinner in the hub's foot until the newest read answers.
func (p *page) reread() tea.Cmd {
	p.hub.Busy("Reading the board...")
	asked := 0
	cmd := p.load(func() tea.Cmd {
		if asked == p.asked {
			p.hub.Quiet()
		}
		return nil
	})
	asked = p.asked
	p.rereading = asked
	return cmd
}

// Reads the board again every little while it is the topmost view on the shown screen, and a task page while that page is on top. It stops
// once the screen left, and the board coming back into view starts it again. Only the tick ends the chain and clears the flag, so a screen
// that leaves and comes back before the tick wakes keeps a single chain
func (p *page) watch() tea.Cmd {
	if p.watching {
		return nil
	}
	p.watching = true
	return p.tick()
}

func (p *page) tick() tea.Cmd {
	return tui.Behind(func() func() tea.Cmd {
		time.Sleep(refresh)
		return func() tea.Cmd {
			switch {
			case !p.hub.Shown():
				p.watching, p.stale = false, true
				return nil
			case p.hub.Waiting():
				return p.tick()
			}
			cmds := []tea.Cmd{p.tick()}
			// The board is read while it is the view on top. One covered by another view is read once it is back on top
			if p.hub.Top() == wm.Card(p.list) {
				cmds = append(cmds, p.load(nil))
			} else {
				p.stale = true
			}
			// A task a worker runs shows new attempts, comments and column moves while its page is on top
			for _, s := range p.shown() {
				if p.hub.Top() == wm.Card(s.list) {
					cmds = append(cmds, s.load(false))
				}
			}
			return tea.Batch(cmds...)
		}
	})
}

// Board columns in board order, with the archived column after them while archived tasks show
func (p *page) columns() []*kanbanv1.Column {
	columns := p.view.GetColumns()
	if p.archived && !slices.ContainsFunc(columns, func(column *kanbanv1.Column) bool { return column.GetKey() == archived }) {
		columns = append(slices.Clone(columns), &kanbanv1.Column{Key: archived, Label: "Archived"})
	}
	return columns
}

// Puts the tasks under their columns in board order, each column in the service's priority order, and tasks with a status no column has
// after them, under that status. Each task's heading and search words are made once here, in the current look
func (p *page) order() {
	tasks := p.view.GetTasks()
	known := map[string]bool{}
	var statuses []string
	for _, column := range p.columns() {
		known[column.GetKey()] = true
		statuses = append(statuses, column.GetKey())
	}
	under := map[string][]*kanbanv1.Row{}
	for _, task := range tasks {
		if !known[task.GetStatus()] {
			known[task.GetStatus()] = true
			statuses = append(statuses, task.GetStatus())
		}
		under[task.GetStatus()] = append(under[task.GetStatus()], task)
	}
	p.rows, p.groups, p.words = make([]*kanbanv1.Row, 0, len(tasks)), make([]string, 0, len(tasks)), make([]string, 0, len(tasks))
	p.look = p.kit.Env.Theme.ID()
	p.gen++
	for _, status := range statuses {
		label := p.label(status)
		heading := strings.TrimSpace(glyph(p.kit.Env.Theme.Glyphs, status) + " " + label + " · " + strconv.Itoa(len(under[status])))
		for _, task := range under[status] {
			p.rows, p.groups = append(p.rows, task), append(p.groups, heading)
			p.words = append(p.words, strings.Join(append([]string{task.GetId(), task.GetTenant(), task.GetProject(), task.GetCreatedBy(), label},
				task.GetSkills()...), " "))
		}
	}
}

// Cells for every board row, from the current tasks
func (p *page) made() [][]string {
	rows := make([][]string, len(p.rows))
	for i, task := range p.rows {
		rows[i] = p.cells(task)
	}
	return rows
}

// Last rows made for a list and their sources: the generation they show and the look. Rows that tell how long ago something was are made
// again once a second. Rows made again that read the same as before are returned as the earlier slice, so the list finds nothing changed,
// until the minute turns, when the new rows go out so the lines under the list that tell the time are asked for again
type table struct {
	ok   bool
	gen  int
	look theme.ID
	at   time.Time
	rows [][]string
}

// The rows, made by build only once the generation or the look changed since they were last made or, for rows that follow the clock, a
// second went by
func (t *table) of(gen int, look theme.ID, clocked bool, build func() [][]string) [][]string {
	now := time.Now()
	same := t.ok && t.gen == gen && t.look == look
	if same && (!clocked || now.Sub(t.at) < time.Second) {
		return t.rows
	}
	rows := build()
	if same && now.Truncate(time.Minute).Equal(t.at.Truncate(time.Minute)) &&
		slices.EqualFunc(rows, t.rows, func(a, b []string) bool { return slices.Equal(a, b) }) {
		t.at = now
		return t.rows
	}
	t.ok, t.gen, t.look, t.at, t.rows = true, gen, look, now, rows
	return rows
}

// Reads one task for each status on the board with moves the screen has not learned yet, so a row's buttons offer only what its task
// can do
func (p *page) learn() tea.Cmd {
	var cmds []tea.Cmd
	for _, task := range p.rows {
		status := task.GetStatus()
		if _, known := p.moves[status]; known || p.learning[status] {
			continue
		}
		p.learning[status] = true
		request := &kanbanv1.TaskRequest{Profile: p.profile, Board: p.board, Id: task.GetId()}
		cmds = append(cmds, tui.Async(func() func() tea.Cmd {
			read, err := p.service.Task(p.kit.Env.Ctx, request)
			return func() tea.Cmd {
				p.learning[status] = false
				if err == nil {
					p.taught(read)
				}
				return nil
			}
		}))
	}
	return tea.Batch(cmds...)
}

// Keeps the moves the read task's status allows
func (p *page) taught(read *kanbanv1.TaskResponse) {
	if task := read.GetTask(); task != nil {
		p.moves[task.GetStatus()] = read.GetMoves()
	}
}

// Done or reopen, whichever a task in the status can make according to the learned moves. Empty when it can make neither or the moves
// are not learned yet
func (p *page) toggled(status string) string {
	if move := toggleOf(p.moves[status]); move != nil {
		return move.GetVerb()
	}
	return ""
}

// The move to done or the reopen, whichever the moves offer. nil for neither
func toggleOf(moves []*kanbanv1.Move) *kanbanv1.Move {
	for _, verb := range []string{complete, reopen} {
		if at := slices.IndexFunc(moves, func(move *kanbanv1.Move) bool { return move.GetVerb() == verb }); at >= 0 {
			return moves[at]
		}
	}
	return nil
}

// Name of the board shown, safe to draw on one line
func (p *page) name() string {
	return plain(cmp.Or(p.view.GetName(), p.view.GetBoard(), p.board, "the board"))
}

// Name of a column in the board's own words, safe to draw on one line
func (p *page) label(status string) string {
	for _, column := range p.view.GetColumns() {
		if column.GetKey() == status && column.GetLabel() != "" {
			return plain(column.GetLabel())
		}
	}
	if status == archived {
		return "Archived"
	}
	return strs.Capital(plain(status))
}

// drawable returns text from the board, a task, its comments, attempts and events, a worker or the kanban service that is safe to draw
// with its line breaks kept. term.SanitizeDisplay removes the escape sequences and control characters that could restyle the screen or
// hide a line behind a carriage return, and term.StripToolMetadata removes the bidi controls that would turn the text around and the TAG
// characters a terminal never shows.
func drawable(text string) string {
	return term.StripToolMetadata(term.SanitizeDisplay(text))
}

// plain returns such text as one line that is safe to draw, as drawable makes it, with every run of spaces and line breaks as one space.
func plain(text string) string {
	return strs.Line(drawable(text))
}

// safeChoices returns choices that another service listed, such as the profile's skills, with each label on one line and each meaning safe
// to draw. The values stay as they are, because the form sends them
func safeChoices(choices []cards.Choice) []cards.Choice {
	out := make([]cards.Choice, len(choices))
	for i, c := range choices {
		out[i] = cards.Choice{Value: c.Value, Label: plain(c.Label), Meaning: drawable(c.Meaning)}
	}
	return out
}

// Column glyph for a status, taken from the theme so the plain style has them too
func glyph(g theme.Glyphs, status string) string {
	switch status {
	case "triage":
		return g.Flag
	case "todo":
		return g.Todo
	case scheduled:
		return g.Hollow
	case "ready":
		return g.Bullet
	case running:
		return g.Live
	case blocked:
		return g.Fail
	case review:
		return g.Check
	case "done":
		return g.Done
	}
	return g.None
}

// Board trailer: its name, the project linked to its new tasks, how many tasks it shows, and whether archived tasks are shown
func (p *page) status() string {
	if !p.loaded || p.view == nil {
		return ""
	}
	text := p.name()
	if project := p.bound(); project != "" {
		text += " · project " + project
	}
	text += " · " + strs.Count(len(p.view.GetTasks()), "task")
	if p.archived {
		text += " · archived shown"
	}
	return text
}

// Time of a stamp, zero when the stamp is nil
func timeOf(stamp *timestamppb.Timestamp) time.Time {
	if stamp == nil {
		return time.Time{}
	}
	return stamp.AsTime()
}

// How long ago a time was, short: minutes, hours or days. Empty when the stamp is nil
func ago(stamp *timestamppb.Timestamp) string {
	at := timeOf(stamp)
	if at.IsZero() {
		return ""
	}
	switch since := time.Since(at); {
	case since < time.Hour:
		return strconv.Itoa(max(int(since.Minutes()), 0)) + "m"
	case since < 24*time.Hour:
		return strconv.Itoa(int(since.Hours())) + "h"
	default:
		return strconv.Itoa(int(since.Hours()/24)) + "d"
	}
}

// Cells for a task row: its column glyph coloured by state, its title plus the block kind for a blocked task, the assignee, and how long
// ago it was made, or started for a running task
func (p *page) cells(task *kanbanv1.Row) []string {
	t := p.kit.Env.Theme
	title := plain(task.GetTitle())
	if task.GetStatus() == blocked && task.GetBlockKind() != "" {
		title += render.Dim(" · "+plain(task.GetBlockKind()), t)
	}
	since := ago(task.GetCreated())
	if task.GetStatus() == running && task.GetStarted() != nil {
		since = ago(task.GetStarted())
	}
	return []string{p.mark(task), title, plain(task.GetAssignee()), render.Dim(since, t)}
}

// Column glyph for a task: cool when a live worker runs it, warm for a blocked task or a running task with no live worker, good for a done
// task
func (p *page) mark(task *kanbanv1.Row) string {
	t := p.kit.Env.Theme
	g := glyph(t.Glyphs, task.GetStatus())
	switch task.GetStatus() {
	case running:
		if task.GetLive() {
			return render.Cool(g, t)
		}
		return render.Warm(g, t)
	case blocked:
		return render.Warm(g, t)
	case "done":
		return render.Good(g, t)
	}
	return render.Dim(g, t)
}

// about returns the lines that say what a task is: its title with its column and id, who is working on it, its failures and its full
// details. Its facts follow.
func (p *page) about(task *kanbanv1.Row) []string {
	t := p.kit.Env.Theme
	lines := []string{render.Heading(plain(task.GetTitle()), t) + render.Dim(" · "+p.label(task.GetStatus())+" · "+plain(task.GetId()), t)}
	switch {
	case task.GetStatus() != running:
	case task.GetHere():
		lines = append(lines, render.Cool("A worker in this icebath is working on it.", t))
	case task.GetLive():
		lines = append(lines, render.Cool("A worker in another icebath on this computer is working on it.", t))
	default:
		lines = append(lines, render.Warm("No worker holds it now. The board puts it back once it passes over it again.", t))
	}
	if n := task.GetFailures(); n > 0 {
		lines = append(lines, render.Warm("Its last "+strs.Count(int(n), "run")+" failed in a row.", t))
	}
	body := render.Untab(strings.TrimSpace(drawable(task.GetBody())))
	if body == "" {
		return lines
	}
	return render.Blocks(lines, strings.Split(body, "\n"))
}

// taskFacts returns a task's labeled values: who takes it and how, who created it and when, when it was done or wakes, how many tasks it
// depends on and how many need it, and its full result and last error. The rows on the task's own page pass short, which leaves the
// links to the page's rows. Every value from the board reads safe to draw, the result and the last error with their line breaks.
func (p *page) taskFacts(task *kanbanv1.Row, short bool) []render.Fact {
	t := p.kit.Env.Theme
	priority, model, made, done, wakes, parents, children := "", plain(task.GetModel()), "", "", "", "", ""
	if task.GetPriority() != 0 {
		priority = strconv.Itoa(int(task.GetPriority()))
	}
	if model != "" && task.GetProvider() != "" {
		model += " · " + plain(task.GetProvider())
	}
	made = strs.Relative(timeOf(task.GetCreated()))
	if by := plain(task.GetCreatedBy()); by != "" {
		made = strings.TrimSpace(made + " by " + by)
	}
	if at := timeOf(task.GetCompleted()); !at.IsZero() {
		done = strs.Relative(at)
	}
	if at := timeOf(task.GetUntil()); !at.IsZero() && task.GetStatus() == scheduled {
		wakes = strs.Relative(at)
	}
	if n := int(task.GetParents()); n > 0 && !short {
		parents = strs.Count(n, "task")
	}
	if n := int(task.GetChildren()); n > 0 && !short {
		children = strs.Count(n, "task")
	}
	result, failure := strings.TrimSpace(drawable(task.GetResult())), strings.TrimSpace(drawable(task.GetLastError()))
	if failure != "" {
		failure = render.Bad(failure, t)
	}
	skills := make([]string, len(task.GetSkills()))
	for i, skill := range task.GetSkills() {
		skills[i] = plain(skill)
	}
	return []render.Fact{{Label: "Assignee", Value: plain(task.GetAssignee())}, {Label: "Priority", Value: priority},
		{Label: "Skills", Value: strings.Join(skills, ", ")}, {Label: "Model", Value: model}, {Label: "Effort", Value: plain(task.GetEffort())},
		{Label: "Project", Value: plain(task.GetProject())}, {Label: "Workspace", Value: plain(task.GetWorkspace())},
		{Label: "Branch", Value: plain(task.GetBranch())}, {Label: "Tenant", Value: plain(task.GetTenant())}, {Label: "Created", Value: made},
		{Label: "Done", Value: done}, {Label: "Wakes", Value: wakes}, {Label: "Depends on", Value: parents}, {Label: "Needed by", Value: children},
		{Label: "Result", Value: result}, {Label: "Last error", Value: failure}}
}

// Buttons for the selected task, then the board buttons
func (p *page) hints(i int) []wm.Hint {
	board := []wm.Hint{{Action: "hub.add", Label: "add"}, {Action: "kanban.boards"}, {Action: "kanban.archived"}, {Action: "kanban.events"}}
	if i < 0 || i >= len(p.rows) {
		return board
	}
	task := p.rows[i]
	hints := []wm.Hint{{Action: "hub.use", Label: "open"}, {Action: "kanban.move"}}
	switch p.toggled(task.GetStatus()) {
	case complete:
		hints = append(hints, wm.Hint{Action: "kanban.done", Label: "done"})
	case reopen:
		hints = append(hints, wm.Hint{Action: "kanban.done", Label: "reopen"})
	}
	hints = append(hints, wm.Hint{Action: "kanban.comment"}, wm.Hint{Action: "kanban.assign"})
	if task.GetStarted() != nil {
		hints = append(hints, wm.Hint{Action: "kanban.session"})
	}
	remove := "archive"
	if task.GetStatus() == archived {
		remove = "delete"
	}
	hints = append(hints, wm.Hint{Action: "hub.edit", Label: "edit"}, wm.Hint{Action: "hub.rename", Label: "rename"},
		wm.Hint{Action: "hub.remove", Label: remove})
	return append(hints, board...)
}

// Reads the full task, keeps the moves for its status, then passes the task to then
func (p *page) read(id string, then func(read *kanbanv1.TaskResponse) tea.Cmd) tea.Cmd {
	p.hub.Busy("Reading the task...")
	return tui.Call(p.hub, func() (*kanbanv1.TaskResponse, error) {
		return p.service.Task(p.kit.Env.Ctx, &kanbanv1.TaskRequest{Profile: p.profile, Board: p.board, Id: id})
	}, func(read *kanbanv1.TaskResponse) tea.Cmd {
		p.hub.Quiet()
		p.taught(read)
		return then(read)
	})
}

// Changes a task through call with busy shown meanwhile, returns to the given view, and reports the outcome that said builds from the
// changed task, plus any message the board added. The board is read again and every open page for the task shows the change
func (p *page) change(on wm.Card, busy string, call func() (*kanbanv1.TaskResponse, error),
	said func(changed *kanbanv1.TaskResponse) string) tea.Cmd {
	p.hub.Busy(busy)
	return tui.Call(p.hub, call, func(changed *kanbanv1.TaskResponse) tea.Cmd { return p.applied(on, changed, said) })
}

// Change sent from a form: the form refuses a second send until the board answers, and when the board refuses the change, the form
// stays open with the typed values and shows the refusal along the bottom
func (p *page) sent(form *cards.Form, on wm.Card, call func() (*kanbanv1.TaskResponse, error),
	said func(changed *kanbanv1.TaskResponse) string) tea.Cmd {
	form.SetBusy(true)
	p.hub.Busy("Saving...")
	return tui.Async(func() func() tea.Cmd {
		changed, err := call()
		return func() tea.Cmd {
			form.SetBusy(false)
			if err != nil {
				return p.hub.Fail(lang.Reason(err))
			}
			return p.applied(on, changed, said)
		}
	})
}

// Applies a change the board made: keeps the moves for the task's status, updates every open page for the task, closes the views above
// the given view, reports the outcome, and reads the board again
func (p *page) applied(on wm.Card, changed *kanbanv1.TaskResponse, said func(changed *kanbanv1.TaskResponse) string) tea.Cmd {
	p.taught(changed)
	for _, s := range p.shown() {
		if s.id == changed.GetTask().GetId() {
			s.take(changed)
		}
	}
	return tea.Batch(p.hub.PopTo(on), p.hub.Done(told(said(changed), changed.GetMessage())), p.load(nil))
}

// Fixed outcome text for a change, ignoring the changed task
func saying(text string) func(changed *kanbanv1.TaskResponse) string {
	return func(*kanbanv1.TaskResponse) string { return text }
}

// Task pages still open in the hub, after forgetting pages the hub closed
func (p *page) shown() []*sheet {
	p.sheets = slices.DeleteFunc(p.sheets, func(s *sheet) bool { return !p.hub.Holds(s.list) })
	return p.sheets
}

// Outcome text for a change, followed on the same line by any message the board added
func told(said, more string) string {
	if more = strs.Line(more); more != "" {
		return strings.TrimSpace(said + " " + strs.Sentence(more))
	}
	return said
}

// command runs /kanban arguments on the board, or on the board in use when board is empty. Output shows on its own page over the board.
// A command that fails with a one-line output, or that succeeds without output, reports through a toast instead of a page.
func (p *page) command(words, board string) tea.Cmd {
	first, _, _ := strings.Cut(strings.TrimSpace(words), " ")
	title := "/kanban " + plain(first)
	p.hub.Busy("Running " + title + "...")
	return tui.Call(p.hub, func() (*kanbanv1.CommandResponse, error) {
		return p.service.Command(p.kit.Env.Ctx, &kanbanv1.CommandRequest{Profile: p.profile, Board: board, Words: words, Session: p.chat})
	}, func(ran *kanbanv1.CommandResponse) tea.Cmd {
		p.hub.Quiet()
		cmds := []tea.Cmd{p.load(nil)}
		for _, s := range p.shown() {
			cmds = append(cmds, s.load(false))
		}
		output := strings.TrimSpace(ran.GetOutput())
		switch {
		case !ran.GetOk() && !strings.Contains(output, "\n"):
			cmds = append(cmds, p.hub.Fail(cmp.Or(strs.Full(output), title+" failed.")))
		case !ran.GetOk():
			cmds = append(cmds, p.hub.Push(p.output(title, output)), p.hub.Fail(title+" failed."))
		case output == "":
			cmds = append(cmds, p.hub.Done("Ran "+title+"."))
		default:
			cmds = append(cmds, p.hub.Push(p.output(title, output)))
		}
		return tea.Batch(cmds...)
	})
}

// output returns the page with a /kanban command's output, line by line. The output quotes the board's tasks, comments and worker logs,
// so it is made safe to draw first.
func (p *page) output(title, text string) *cards.Page {
	lines := strings.Split(drawable(text), "\n")
	return cards.NewPage(p.kit.Env, cards.PageSpec{Title: plain(title), Key: "kanban.output", Lines: func(int) []string { return lines }})
}
