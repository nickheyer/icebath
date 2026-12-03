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
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Screen of the task board
const Screen = "kanban"

const boardContext = "kanban"

// How often the board, or the page of a task in view over it, is read again while it is the view on top of the screen shown
const refresh = 3 * time.Second

// What the argument of the screen opens over the board, besides words of /kanban
const argEvents = "events"

// Statuses and moves the screen tells apart, as the service names them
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
	{ID: "kanban.move", Context: boardContext, Label: "move", Doc: "Put the task in hand in another column", Default: []string{"m"}},
	{ID: "kanban.comment", Context: boardContext, Label: "comment", Doc: "Add a note to the task in hand", Default: []string{"c"}},
	{ID: "kanban.assign", Context: boardContext, Label: "assign", Doc: "Give the task in hand to a profile", Default: []string{"p"}},
	{ID: "kanban.boards", Context: boardContext, Label: "boards", Doc: "Switch to another board or make a new one", Default: []string{"b"}},
	{ID: "kanban.archived", Context: boardContext, Label: "archived", Doc: "Show or hide the archived tasks", Default: []string{"tab"}},
	{ID: "kanban.events", Context: boardContext, Label: "events", Doc: "Follow the board's events as they happen", Default: []string{"w"}},
	{ID: "kanban.done", Context: boardContext, Label: "done", Doc: "Mark the task in hand done, or reopen it", Default: []string{"d"}},
	{ID: "kanban.session", Context: boardContext, Label: "session", Doc: "Open the worker session of the task in hand", Default: []string{"s"}},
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
		Short:   "The shared task board: add, move, assign and close tasks",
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

// Session of the window in front as the screen opens, which follows the tasks made from it; empty when no window is open
func front(kit *tui.Kit) string {
	if sessions := kit.Sessions(); len(sessions) > 0 {
		return sessions[0]
	}
	return ""
}

// The board of one profile's screen, read again while it is shown, with the moves a task of each status can make as the service told them
type page struct {
	kit     *tui.Kit
	service kanbanv1connect.KanbanServiceClient
	// skills lists the skills for a new task.
	skills skillsv1connect.SkillsServiceClient
	// Profile the screen was opened on, the one in use when empty
	profile string
	// Session of the window in front as the screen opened, which follows the tasks made here; empty for none
	chat string
	hub  *cards.Hub
	list *cards.List
	// Board shown: the one in use until the first read names it, then that one until another is picked
	board string
	view  *kanbanv1.TasksResponse
	// Tasks in the order the list shows them, each column's under its heading, the heading of each and what a search reads of each besides
	// its cells; the look the headings were made in, and the count of the times the tasks were put in order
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
	// A read of the board passed it by while another view covered it or the screen was out of view, so it is read once it is back on top
	stale bool
	// Count of the reads of the board asked, and the newest one shown, so a read that answers after a later one is dropped
	asked, heard int
	// Moves a task of each status can make, by status, learned from the tasks read whole, and the statuses being learned now
	moves    map[string][]*kanbanv1.Move
	learning map[string]bool
	// Pages of tasks opened over the board, which a change of their task shows at once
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
		Intro:   p.intro,
		Columns: []render.Column{{}, {Flex: 1}, {Max: 18}, {Right: true}},
		Yield:   []int{2},
		// The rows are made again only once the tasks or the look changed, and once a second for how long ago each task was made, the very
		// rows handed back while they read the same
		Rows: func() [][]string {
			if p.look != p.kit.Env.Theme.ID() {
				p.order()
			}
			return p.table.of(p.gen, p.look, true, p.made)
		},
		Group: func(i int) string { return p.groups[i] },
		// A search finds a task by its id, tenant, project, maker, skills and column too, the headings of the columns dropped while it narrows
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
			return p.about(p.rows[i], false)
		},
		Status: p.status,
		Banner: p.banner,
		Empty: func() string {
			if !p.loaded {
				// The spinner along the bottom tells of the first read
				return ""
			}
			return tui.Waiting(p.loaded, p.err, "No tasks on "+p.name()+". "+p.kit.Env.Keys.Reach("hub.add")+" adds one.")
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

// Action on the task of the row in hand, nothing on no row
func (p *page) with(do func(task *kanbanv1.Row) tea.Cmd) func(*cards.List, int) tea.Cmd {
	return func(_ *cards.List, i int) tea.Cmd {
		if i < 0 || i >= len(p.rows) {
			return nil
		}
		return do(p.rows[i])
	}
}

// Reads the board again, the cursor kept on the task it was on, then runs then. A read of a board or a set of tasks the screen no longer
// shows is dropped, and so is one that answers after a read asked later
func (p *page) load(then func() tea.Cmd) tea.Cmd {
	p.asked++
	at := p.asked
	request := &kanbanv1.TasksRequest{Profile: p.profile, Board: p.board, Archived: p.archived}
	before := p.view
	return tui.AsyncTo(p.hub, func() func() tea.Cmd {
		read, err := p.service.Tasks(p.kit.Env.Ctx, request)
		// A read that answers what the board held as it was asked changes nothing, which is told here, off the UI loop
		same := err == nil && before != nil && proto.Equal(read, before)
		return func() tea.Cmd {
			var cmds []tea.Cmd
			if at > p.heard && request.GetBoard() == p.board && request.GetArchived() == p.archived {
				p.heard = at
				if !p.loaded {
					p.hub.Quiet()
				}
				changed := !same || p.view != before || p.err != nil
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

// Reads the board again as the person asked, saying so along the bottom until the newest read asked answers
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
	return cmd
}

// Reads the board again every little while it is the view on top of the screen in view, and the page of a task while that is. It stops once
// the screen left, and the board coming back into view starts it again. Only the tick ends the chain and lets the flag go, so a screen that
// leaves and comes back before the tick wakes keeps the one chain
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
			// The board is read while it is the view on top; one covered by another view is read once it is back on top
			if p.hub.Top() == wm.Card(p.list) {
				cmds = append(cmds, p.load(nil))
			} else {
				p.stale = true
			}
			// A task a worker runs shows its attempts, comments and column as they come while its page is in view
			for _, s := range p.shown() {
				if p.hub.Top() == wm.Card(s.list) {
					cmds = append(cmds, s.load(false))
				}
			}
			return tea.Batch(cmds...)
		}
	})
}

// Columns of the board in board order, the archived one after them while archived tasks show
func (p *page) columns() []*kanbanv1.Column {
	columns := p.view.GetColumns()
	if p.archived && !slices.ContainsFunc(columns, func(column *kanbanv1.Column) bool { return column.GetKey() == archived }) {
		columns = append(slices.Clone(columns), &kanbanv1.Column{Key: archived, Label: "Archived"})
	}
	return columns
}

// Puts the tasks under their columns in board order, the highest priority first as the service lists them, and a task of a status no
// column names after them under its status; the heading of each and what a search reads of each made once here, in the look of now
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

// Cells of every row of the board as the tasks stand now
func (p *page) made() [][]string {
	rows := make([][]string, len(p.rows))
	for i, task := range p.rows {
		rows[i] = p.cells(task)
	}
	return rows
}

// Rows of a list as last made and what they were made from: the generation of what they show and the look. Rows that tell how long ago
// something was are made again once a second; rows made again that read as before are handed back as the rows made before, so the list
// finds nothing changed, until the minute turns, when they go anew so the lines under the list that tell the time are asked for again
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

// Reads one task of each status the board shows whose moves the screen has not learned yet, so the buttons of a row offer only what its
// task can do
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

// Keeps the moves a task of the status of the task read can make
func (p *page) taught(read *kanbanv1.TaskResponse) {
	if task := read.GetTask(); task != nil {
		p.moves[task.GetStatus()] = read.GetMoves()
	}
}

// Done or reopen, whichever a task of the status can make, as the screen learned its moves; empty when it can make neither or the moves
// are not learned yet
func (p *page) toggled(status string) string {
	if move := toggleOf(p.moves[status]); move != nil {
		return move.GetVerb()
	}
	return ""
}

// The move to done or the reopen, whichever of the moves offers; nil for neither
func toggleOf(moves []*kanbanv1.Move) *kanbanv1.Move {
	for _, verb := range []string{complete, reopen} {
		if at := slices.IndexFunc(moves, func(move *kanbanv1.Move) bool { return move.GetVerb() == verb }); at >= 0 {
			return moves[at]
		}
	}
	return nil
}

// Name of the board shown
func (p *page) name() string {
	return cmp.Or(p.view.GetName(), p.view.GetBoard(), p.board, "the board")
}

// Name of a column in the board's own words
func (p *page) label(status string) string {
	for _, column := range p.view.GetColumns() {
		if column.GetKey() == status && column.GetLabel() != "" {
			return column.GetLabel()
		}
	}
	if status == archived {
		return "Archived"
	}
	return strs.Capital(status)
}

// Glyph of the column of a status, from the theme so the plain style has them too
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

// Lines above the rows: ready work the board has not started for a while, and why the ready tasks of a profile wait
func (p *page) intro() []string {
	t := p.kit.Env.Theme
	var lines []string
	if stuck := p.view.GetStuck(); stuck != "" {
		lines = append(lines, render.Warm(strs.Full(stuck), t))
	}
	for _, wait := range p.view.GetWaits() {
		lines = append(lines, render.Warm(strs.Full(wait), t))
	}
	return lines
}

// Line above the rows while the board could not be read again and the rows are those it held before
func (p *page) banner() string {
	if p.err == nil || len(p.rows) == 0 {
		return ""
	}
	return render.Warm("The board could not be read again, so it shows what it held before. "+strs.Full(tui.Reason(p.err)), p.kit.Env.Theme)
}

// Trailer of the board: its name, the project its new tasks are linked to, how many tasks it shows, and whether archived ones are among
// them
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

// Time of a stamp, zero for none
func timeOf(stamp *timestamppb.Timestamp) time.Time {
	if stamp == nil {
		return time.Time{}
	}
	return stamp.AsTime()
}

// How long ago a time was, short: minutes, hours or days; empty for none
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

// Cells of a task's row: the glyph of its column in the colour of how it stands, its title with what a blocked one waits on, who takes it,
// and how long ago it was made, or started for a running one
func (p *page) cells(task *kanbanv1.Row) []string {
	t := p.kit.Env.Theme
	title := task.GetTitle()
	if task.GetStatus() == blocked && task.GetBlockKind() != "" {
		title += render.Dim(" · "+task.GetBlockKind(), t)
	}
	since := ago(task.GetCreated())
	if task.GetStatus() == running && task.GetStarted() != nil {
		since = ago(task.GetStarted())
	}
	return []string{p.mark(task), title, task.GetAssignee(), render.Dim(since, t)}
}

// Glyph of a task's column, cool for a worker at it, warm for a running task no worker holds or a blocked one, good for a done one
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

// Lines that say what a task is: its title with its column and id, who takes it and how, who made it and when, how many tasks it waits on
// and how many wait on it, its details, its result and its last error; the details cut short and the links left to the rows where the lines
// lead a page of their own
func (p *page) about(task *kanbanv1.Row, short bool) []string {
	t := p.kit.Env.Theme
	field := func(label, value string) string { return render.Dim(label+": ", t) + value }
	lines := []string{render.Heading(task.GetTitle(), t) + "  " + render.Dim(p.label(task.GetStatus())+" · "+task.GetId(), t)}
	if task.GetAssignee() != "" {
		lines = append(lines, field("Assignee", task.GetAssignee()))
	}
	if task.GetPriority() != 0 {
		lines = append(lines, field("Priority", strconv.Itoa(int(task.GetPriority()))))
	}
	if len(task.GetSkills()) > 0 {
		lines = append(lines, field("Skills", strings.Join(task.GetSkills(), ", ")))
	}
	if model := task.GetModel(); model != "" {
		if task.GetProvider() != "" {
			model += " · " + task.GetProvider()
		}
		lines = append(lines, field("Model", model))
	}
	if task.GetEffort() != "" {
		lines = append(lines, field("Effort", task.GetEffort()))
	}
	if task.GetProject() != "" {
		lines = append(lines, field("Project", task.GetProject()))
	}
	if task.GetWorkspace() != "" {
		lines = append(lines, field("Workspace", task.GetWorkspace()))
	}
	if task.GetBranch() != "" {
		lines = append(lines, field("Branch", task.GetBranch()))
	}
	if task.GetTenant() != "" {
		lines = append(lines, field("Tenant", task.GetTenant()))
	}
	made := render.Relative(timeOf(task.GetCreated()))
	if by := task.GetCreatedBy(); by != "" {
		made = strings.TrimSpace(made + " by " + by)
	}
	if made != "" {
		lines = append(lines, field("Made", made))
	}
	if done := timeOf(task.GetCompleted()); !done.IsZero() {
		lines = append(lines, field("Done", render.Relative(done)))
	}
	if until := timeOf(task.GetUntil()); !until.IsZero() && task.GetStatus() == scheduled {
		lines = append(lines, field("Wakes", render.Relative(until)))
	}
	if n := int(task.GetParents()); n > 0 && !short {
		lines = append(lines, field("Depends on", strs.Count(n, "task")))
	}
	if n := int(task.GetChildren()); n > 0 && !short {
		lines = append(lines, field("Needed by", strs.Count(n, "task")))
	}
	switch {
	case task.GetStatus() != running:
	case task.GetHere():
		lines = append(lines, render.Cool("A worker of this icebath works on it.", t))
	case task.GetLive():
		lines = append(lines, render.Cool("A worker of another icebath of this computer works on it.", t))
	default:
		lines = append(lines, render.Warm("No worker holds it now. The board puts it back once it passes over it again.", t))
	}
	if n := task.GetFailures(); n > 0 {
		lines = append(lines, render.Warm("Its last "+strs.Count(int(n), "run")+" failed in a row.", t))
	}
	body, result, failure := strings.TrimSpace(task.GetBody()), strings.TrimSpace(task.GetResult()), strings.TrimSpace(task.GetLastError())
	if short {
		body, result, failure = strs.Clip(body, 400), strs.Clip(result, 200), strs.Clip(failure, 200)
	}
	if body != "" {
		lines = append(lines, "", body)
	}
	if result != "" {
		lines = append(lines, "", field("Result", result))
	}
	if failure != "" {
		lines = append(lines, render.Bad("Last error: "+failure, t))
	}
	return lines
}

// Buttons for the task in hand, then those of the board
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

// Reads the task whole, then does what is given with it, the moves of its status kept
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

// Changes a task through the call, saying what goes on meanwhile and then what was done, as said makes it of the task as it is now, with
// what more the board said of it, back on the view given; the board is read again and every page of the task shows it as it is now
func (p *page) change(on wm.Card, busy string, call func() (*kanbanv1.TaskResponse, error),
	said func(changed *kanbanv1.TaskResponse) string) tea.Cmd {
	p.hub.Busy(busy)
	return tui.Call(p.hub, call, func(changed *kanbanv1.TaskResponse) tea.Cmd { return p.applied(on, changed, said) })
}

// Change as a form sends it: the form takes no second send while the board has not answered, and stays open with what was typed when the
// board refused the change, its refusal said along the bottom
func (p *page) sent(form *cards.Form, on wm.Card, call func() (*kanbanv1.TaskResponse, error),
	said func(changed *kanbanv1.TaskResponse) string) tea.Cmd {
	form.SetBusy(true)
	p.hub.Busy("Saving...")
	return tui.Async(func() func() tea.Cmd {
		changed, err := call()
		return func() tea.Cmd {
			form.SetBusy(false)
			if err != nil {
				return p.hub.Fail(tui.Reason(err))
			}
			return p.applied(on, changed, said)
		}
	})
}

// What follows a change the board made: the moves of the task's status kept, every page of the task showing it as it is now, the views
// over the one given closed, what was done said, and the board read again
func (p *page) applied(on wm.Card, changed *kanbanv1.TaskResponse, said func(changed *kanbanv1.TaskResponse) string) tea.Cmd {
	p.taught(changed)
	for _, s := range p.shown() {
		if s.id == changed.GetTask().GetId() {
			s.take(changed)
		}
	}
	return tea.Batch(p.hub.PopTo(on), p.hub.Done(told(said(changed), changed.GetMessage())), p.load(nil))
}

// What the screen says of a change that reads the same whatever became of the task
func saying(text string) func(changed *kanbanv1.TaskResponse) string {
	return func(*kanbanv1.TaskResponse) string { return text }
}

// Pages of tasks the hub holds now, those it closed forgotten
func (p *page) shown() []*sheet {
	p.sheets = slices.DeleteFunc(p.sheets, func(s *sheet) bool { return !p.hub.Holds(s.list) })
	return p.sheets
}

// What the screen says of a change, with what more the board said of it on the same line
func told(said, more string) string {
	if more = strs.Line(more); more != "" {
		return strings.TrimSpace(said + " " + strs.Sentence(more))
	}
	return said
}

// Runs words of /kanban on the board, the one in use for none, and shows what they answered on a page of its own over the board
func (p *page) command(words, board string) tea.Cmd {
	first, _, _ := strings.Cut(strings.TrimSpace(words), " ")
	title := "/kanban " + first
	p.hub.Busy("Running " + title + "...")
	return tui.Call(p.hub, func() (*kanbanv1.CommandResponse, error) {
		return p.service.Command(p.kit.Env.Ctx, &kanbanv1.CommandRequest{Profile: p.profile, Board: board, Words: words, Session: p.chat})
	}, func(ran *kanbanv1.CommandResponse) tea.Cmd {
		p.hub.Quiet()
		cmds := []tea.Cmd{p.hub.Push(p.output(title, ran.GetOutput())), p.load(nil)}
		for _, s := range p.shown() {
			cmds = append(cmds, s.load(false))
		}
		if !ran.GetOk() {
			cmds = append(cmds, p.hub.Fail(cmp.Or(strs.Last(ran.GetOutput()), "That did not work.")))
		}
		return tea.Batch(cmds...)
	})
}

// Page of what words of /kanban answered, line by line as it came
func (p *page) output(title, text string) *cards.Page {
	lines := strings.Split(cmp.Or(strings.TrimRight(text, "\n"), "It answered nothing."), "\n")
	return cards.NewPage(p.kit.Env, cards.PageSpec{Title: title, Key: "kanban.output", Lines: func(int) []string { return lines }})
}
