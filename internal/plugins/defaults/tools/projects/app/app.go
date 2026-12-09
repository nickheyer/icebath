package app

import (
	"cmp"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"
	"github.com/rs/zerolog/log"
	"go.yaml.in/yaml/v3"
	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/icebath/v2/internal/app"
	"github.com/nickheyer/icebath/v2/internal/profile"
	profileconfig "github.com/nickheyer/icebath/v2/internal/profile/config"
	projectsconfig "github.com/nickheyer/icebath/v2/internal/projects/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	projectsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/projects/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/projects/v1/projectsv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Projects screen ID
const Screen = "projects"

// Keymap context for the project list
const projectsContext = "projects"

// Screen argument that opens the form for a new project over the list. Any other argument runs as a /projects command
const argNew = "new"

// How often the projects are read again while the screen is shown, as other terminals, sessions and the agent change them too
const refresh = 3 * time.Second

// Limit on how long the app waits at start for its profile's active project. A terminal not moved by then stays where it opened, so it
// never moves under someone already working in it
const startWait = 3 * time.Second

var projectKeys = []keys.Action{
	{ID: "projects.use", Context: projectsContext, Label: "use",
		Doc: "Start new sessions in the selected project, and move this session and this terminal into it", Default: []string{"u"}},
	{ID: "projects.enter", Context: projectsContext, Label: "move here",
		Doc: "Move this session into the selected project, new sessions starting where they did", Default: []string{"m"}},
	{ID: "projects.archived", Context: projectsContext, Label: "archived", Doc: "Show or hide the archived projects",
		Default: []string{"tab"}},
}

type screens struct{}

func Register(registry *app.Registry) {
	registry.Register(screens{})
}

func (screens) Screens(conn *connect.Client) []tui.Screen {
	service := projectsv1connect.NewProjectServiceClient(conn)
	// Last profile the app reported for the terminal, used when the screen opens without a profile
	var window string
	follow := func(_ *tui.Kit, value string) tea.Cmd {
		window = scalar(value)
		return nil
	}
	return []tui.Screen{{
		ID:      Screen,
		Group:   tui.GroupAbilities,
		Order:   56,
		Title:   "Projects",
		Short:   "Organize session folders into projects",
		Slash:   []string{"projects"},
		Usage:   "[@profile] [new|<command> ...]",
		Actions: projectKeys,
		Where:   map[string]string{projectsContext: "projects"},
		Pickers: map[string]tui.Picker{projectsconfig.PickProject: {Open: pickProject(service)}},
		Follows: map[string]func(*tui.Kit, string) tea.Cmd{profileconfig.Active: follow},
		Start:   func(kit *tui.Kit) tea.Cmd { return start(kit, service) },
		Open: func(kit *tui.Kit, argument string) tea.Cmd {
			name, rest := profile.Split(argument)
			p := &page{kit: kit, service: service, profile: name, markdown: render.NewMarkdown()}
			p.home, _ = os.UserHomeDir()
			if shown, ok := kit.Focused().(tui.Sessioned); ok {
				p.front = shown.Session()
				// The focused session moves into projects from this screen when it runs on the profile the screen shows
				if name == "" || name == cmp.Or(shown.Profile(), window) {
					p.profile, p.session = cmp.Or(name, shown.Profile()), shown.Session()
				}
			}
			p.named = "this profile"
			if on := cmp.Or(p.profile, window); on != "" {
				p.named = "the " + on + " profile"
			}
			return p.open(rest)
		},
	}}
}

// Reads a value as a YAML string, such as a profile name or a project ID, and returns the trimmed value itself when it does not parse
func scalar(value string) string {
	var text string
	if yaml.Unmarshal([]byte(value), &text) != nil {
		return strings.TrimSpace(value)
	}
	return text
}

// Projects screen for one profile. It reads the projects again after every change, every few seconds while shown, and when the list comes
// back into view
type page struct {
	kit     *tui.Kit
	service projectsv1connect.ProjectServiceClient
	// Profile picked when the screen opened, empty to mean the profile in use, and how the screen refers to it
	profile, named string
	// Focused window's session when the screen opened, on any profile. Empty when no focused window has a session, so working in a project
	// moves the terminal itself
	front string
	// That session again when it runs on the profile the screen shows, which moves into projects from here. Empty otherwise
	session string
	hub     *cards.Hub
	list    *cards.List
	// Last listing: every project including archived projects, the profile's active project, the project and folder the focused session
	// works in, and the task boards
	view *projectsv1.ListResponse
	// Projects in list order: unarchived projects first, then archived projects while those are shown
	rows     []*projectsv1.Project
	archived bool
	loaded   bool
	err      error
	watching bool
	// Count of the reads asked, and the newest one shown, so a read that answers after a later one or after a change is dropped
	asked, heard int
	// A change was sent and not answered yet, so another waits for it: a key pressed twice does not undo what the first press did
	saving bool
	// Draws the markdown output of /projects commands
	markdown *render.Markdown
	// The user's home folder, read as the screen opened
	home string
	// Count of changes to what the rows show: the projects as read, which of them show, and the focused session
	shows int
	// Cached list contents, rebuilt only once the projects, the look or the day changed
	drawn drawing
	// Cached folder offer for forms, kept with the base folder it was made from
	offer struct {
		ok         bool
		base, said string
	}
}

// drawing caches the project list's contents for each project: its row cells, search words, detail lines and facts. It is recreated for
// each change to the projects, each look and each day, because a project created today shows its time without a date.
type drawing struct {
	ok     bool
	shows  int
	look   theme.ID
	day    int
	cells  [][]string
	words  []string
	detail [][]string
	facts  [][]render.Fact
}

// Opens the list and reads the projects, then runs the argument over it: "new" opens the form for a new project, and anything else runs as
// a /projects command
func (p *page) open(argument string) tea.Cmd {
	t := p.kit.Env.Theme
	p.list = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   "Projects",
		Glyph:   t.Glyphs.Plan,
		Key:     Screen,
		Context: cards.HubContext,
		Shared:  []string{projectsContext},
		Primary: "hub.use",
		Columns: []render.Column{{}, {Title: "name", Rank: render.Stays}, {Title: "folders", Rank: -1}, {Title: "what it is for", Flex: 1, Rank: -2}},
		// The very rows made last while nothing they show changed, which the list takes as rows that did not change
		Rows: func() [][]string { return p.drawing().cells },
		Group: func(i int) string {
			if i >= 0 && i < len(p.rows) && p.rows[i].GetArchived() {
				return "Archived"
			}
			return ""
		},
		// A search finds a project by its slug, its id, its folders and their labels, and its boards too
		Words: func(i int) string {
			if words := p.drawing().words; i >= 0 && i < len(words) {
				return words[i]
			}
			return ""
		},
		Detail: func(i int) []string {
			if detail := p.drawing().detail; i >= 0 && i < len(detail) {
				return detail[i]
			}
			return nil
		},
		Facts: func(i int) []render.Fact {
			if facts := p.drawing().facts; i >= 0 && i < len(facts) {
				return facts[i]
			}
			return nil
		},
		Status: p.status,
		Empty:  p.empty,
		// When the list comes back into view, for example after a view over it closed, it reads the projects again and keeps reading them
		// every few seconds
		OnFocus: func(*cards.List) tea.Cmd {
			if !p.loaded {
				return p.watch()
			}
			return tea.Batch(p.load(nil), p.watch())
		},
		Free:  map[string]bool{"hub.add": true, "projects.archived": true, "hub.refresh": true},
		Hints: func(_ *cards.List, i int) []wm.Hint { return p.hints(i) },
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use":        p.with(p.actions),
			"hub.add":        func(*cards.List, int) tea.Cmd { return p.create() },
			"hub.edit":       p.with(p.edit),
			"hub.rename":     p.with(p.rename),
			"hub.remove":     p.with(p.remove),
			"hub.refresh":    func(*cards.List, int) tea.Cmd { return p.reread() },
			"projects.use":   p.with(p.toggle),
			"projects.enter": p.with(p.enter),
			// The read includes archived projects, so they show or hide at once
			"projects.archived": func(*cards.List, int) tea.Cmd {
				p.archived = !p.archived
				p.show(p.view, "")
				return nil
			},
		},
	})
	p.list.ToggleDetail()
	hub, cmd := p.kit.Show(Screen, p.list)
	p.hub = hub
	p.hub.Busy("Reading the projects...")
	var then func() tea.Cmd
	switch words := strings.TrimSpace(argument); {
	case words == "":
	case strings.EqualFold(words, argNew):
		then = p.create
	default:
		then = func() tea.Cmd { return p.command(words) }
	}
	return tea.Batch(cmd, p.load(then), p.watch())
}

// Runs an action on the selected row's project, and does nothing when no row is selected
func (p *page) with(do func(project *projectsv1.Project) tea.Cmd) func(*cards.List, int) tea.Cmd {
	return func(_ *cards.List, i int) tea.Cmd {
		if i < 0 || i >= len(p.rows) {
			return nil
		}
		return do(p.rows[i])
	}
}

// Reads the projects again every few seconds while the screen is visible. It stops once the screen is gone, and the list coming back into
// view starts it again
func (p *page) watch() tea.Cmd {
	if p.watching {
		return nil
	}
	p.watching = true
	return p.tick()
}

// Waits a while, then reads the projects again and waits once more, unless the screen left meanwhile. While a read, a change or a
// /projects command is in flight, it keeps waiting
func (p *page) tick() tea.Cmd {
	return tui.Behind(func() func() tea.Cmd {
		time.Sleep(refresh)
		return func() tea.Cmd {
			switch {
			case !p.hub.Shown():
				p.watching = false
				return nil
			case p.hub.Waiting():
				return p.tick()
			}
			return tea.Batch(p.load(nil), p.tick())
		}
	})
}

// reread reads the projects again when the user asks, with a note under the list until they arrive, unless other work in flight already
// shows a note there. A failed read raises its reason as a toast.
func (p *page) reread() tea.Cmd {
	if p.hub.Waiting() {
		return p.load(nil)
	}
	p.hub.Busy("Reading the projects...")
	return p.load(func() tea.Cmd {
		// A change sent meanwhile says how it went once it is answered
		if !p.saving && p.hub.Waiting() {
			p.hub.Quiet()
		}
		return nil
	})
}

// Reads all projects again, including archived projects, keeps the cursor on its project, then runs then. A read that answers after a
// later read or after a change is dropped, and a read equal to the projects already shown changes nothing in the list. When the window's
// session is gone, for example deleted from another terminal, the screen reads again without a session and forgets it
func (p *page) load(then func() tea.Cmd) tea.Cmd {
	p.asked++
	at, session, before := p.asked, p.session, p.view
	return tui.AsyncTo(p.hub, func() func() tea.Cmd {
		listed, err := p.service.List(p.kit.Env.Ctx, &projectsv1.ListRequest{Profile: p.profile, Archived: true, Session: session})
		// In this request only the session can be missing, so a not found error means the session is gone, without asking again to confirm
		lost := session != "" && connect.CodeOf(err) == connect.CodeNotFound
		if lost {
			listed, err = p.service.List(p.kit.Env.Ctx, &projectsv1.ListRequest{Profile: p.profile, Archived: true})
		}
		same := err == nil && before != nil && proto.Equal(before, listed)
		return func() tea.Cmd {
			if lost {
				p.forget(session)
			}
			var cmds []tea.Cmd
			if at > p.heard {
				p.heard = at
				if !p.loaded {
					p.hub.Quiet()
				}
				if err != nil && (p.err == nil || then != nil) {
					cmds = append(cmds, p.hub.Fail(lang.Reason(err)))
				}
				p.loaded, p.err = true, err
				switch {
				case err != nil:
					p.list.Refresh()
				case !same || p.view != before:
					p.show(listed, "")
				}
			}
			if then != nil {
				cmds = append(cmds, then())
			}
			return tea.Batch(cmds...)
		}
	})
}

// Whether a request sent with the focused window's session was refused because that session is gone, for example deleted from another
// terminal: the request failed with not found, and a project listing sent with only that session fails the same way. Every request the
// screen sends with a session checks this off the UI loop when its answer arrives
func (p *page) lost(session string, err error) bool {
	if session == "" || connect.CodeOf(err) != connect.CodeNotFound {
		return false
	}
	_, err = p.service.List(p.kit.Env.Ctx, &projectsv1.ListRequest{Profile: p.profile, Session: session})
	return connect.CodeOf(err) == connect.CodeNotFound
}

// Drops a session that is gone, so the screen continues as if no session were focused
func (p *page) forget(session string) {
	if p.session == session {
		p.session = ""
		p.shows++
	}
	if p.front == session {
		p.front = ""
	}
}

// Shows the projects as read, unarchived projects first and archived projects after them while those are shown. The cursor goes to the
// project with the given id, otherwise it stays on its project
func (p *page) show(listed *projectsv1.ListResponse, id string) {
	if i := p.list.Index(); id == "" && i >= 0 && i < len(p.rows) {
		id = p.rows[i].GetId()
	}
	p.shows++
	p.view = listed
	p.rows = slices.DeleteFunc(slices.Clone(listed.GetProjects()), func(project *projectsv1.Project) bool {
		return project.GetArchived() && !p.archived
	})
	slices.SortStableFunc(p.rows, func(a, b *projectsv1.Project) int {
		switch {
		case a.GetArchived() == b.GetArchived():
			return 0
		case a.GetArchived():
			return 1
		}
		return -1
	})
	p.list.Refresh()
	if at := slices.IndexFunc(p.rows, func(project *projectsv1.Project) bool { return project.GetId() == id }); at >= 0 {
		p.list.Select(at)
	}
}

// Shows the projects returned by a change, with the cursor on the project with the given id. A read asked before the change is dropped
// when it answers
func (p *page) take(listed *projectsv1.ListResponse, id string) {
	p.asked++
	p.heard, p.loaded, p.err = p.asked, true, nil
	p.show(listed, id)
}

// Returns the cached list contents, rebuilt only once the projects, the look or the day changed. Otherwise it returns the rows, words and
// lines made last, which every row, search keystroke and frame reads
func (p *page) drawing() *drawing {
	now := time.Now()
	look, day := p.kit.Env.Theme.ID(), now.Year()*1000+now.YearDay()
	d := &p.drawn
	if d.ok && d.shows == p.shows && d.look == look && d.day == day {
		return d
	}
	*d = drawing{ok: true, shows: p.shows, look: look, day: day, cells: make([][]string, len(p.rows)), words: make([]string, len(p.rows)),
		detail: make([][]string, len(p.rows)), facts: make([][]render.Fact, len(p.rows))}
	for i, project := range p.rows {
		d.cells[i], d.words[i], d.detail[i], d.facts[i] = p.cells(project), wordsOf(project), p.detail(project), facts(project, p.kit.Env.Theme)
	}
	return d
}

// Finds the listed project with the given id, or returns nil when no project matches
func find(listed *projectsv1.ListResponse, id string) *projectsv1.Project {
	if id == "" {
		return nil
	}
	projects := listed.GetProjects()
	if at := slices.IndexFunc(projects, func(project *projectsv1.Project) bool { return project.GetId() == id }); at >= 0 {
		return projects[at]
	}
	return nil
}

// Returns the project's main folder, or an empty string when it has no folders
func mainOf(project *projectsv1.Project) string {
	if folders := project.GetFolders(); len(folders) > 0 {
		return folders[0].GetPath()
	}
	return ""
}

// Whether the project's main folder is gone from this computer
func gone(project *projectsv1.Project) bool {
	folders := project.GetFolders()
	return len(folders) > 0 && folders[0].GetMissing()
}

// Whether one of the project's folders holds the folder
func holds(project *projectsv1.Project, folder string) bool {
	return slices.ContainsFunc(project.GetFolders(), func(each *projectsv1.Folder) bool { return fsx.Within(folder, each.GetPath()) })
}

// Whether the profile's new sessions start in the project
func (p *page) active(project *projectsv1.Project) bool {
	return p.view.GetActive() != "" && p.view.GetActive() == project.GetId()
}

// Whether the focused session works in the project
func (p *page) here(project *projectsv1.Project) bool {
	return p.session != "" && p.view.GetHere() != "" && p.view.GetHere() == project.GetId()
}

// Whether the focused session can move into the project: a session is focused, the project is not archived and the session works in
// another
func (p *page) enters(project *projectsv1.Project) bool {
	return p.session != "" && !project.GetArchived() && !p.here(project)
}

// Whether the terminal works in the folder the focused session works in, so it moves with the session
func (p *page) follows() bool {
	folder := p.view.GetFolder()
	return p.session != "" && folder != "" && filepath.Clean(p.kit.Env.WorkDir()) == filepath.Clean(folder)
}

// Returns the title of the listed project with the given id, or the id itself when the list does not have it
func (p *page) titled(id string) string {
	if project := find(p.view, id); project != nil {
		return project.GetTitle()
	}
	return id
}

// Task boards a project can be bound to: every board not already bound to it
func (p *page) bindable(project *projectsv1.Project) []*projectsv1.Board {
	return slices.DeleteFunc(slices.Clone(p.view.GetBoards()), func(board *projectsv1.Board) bool {
		return board.GetProject() == project.GetId()
	})
}

// Row cells for a project: the mark for the project new sessions start in, the title with a note when it is archived or holds the focused
// session, the main folder with a note when it is gone and a count of its other folders, and the description on one line
func (p *page) cells(project *projectsv1.Project) []string {
	t := p.kit.Env.Theme
	name := project.GetTitle()
	if project.GetArchived() {
		name += render.Dim(" · archived", t)
	}
	if p.here(project) {
		name += render.Cool(" · this session", t)
	}
	folders := ""
	if all := project.GetFolders(); len(all) > 0 {
		folders = fsx.Tilde(all[0].GetPath())
		if all[0].GetMissing() {
			folders += render.Warm(" · gone", t)
		}
		if n := len(all) - 1; n > 0 {
			folders += " +" + strconv.Itoa(n)
		}
	}
	active := p.view.GetActive()
	return []string{p.kit.Mark(active != "", project.GetId() == active), name, folders, strs.Line(project.GetDescription())}
}

// Search words for a project beyond its cells: its slug, its id, its folders and their labels, and its boards
func wordsOf(project *projectsv1.Project) string {
	said := []string{project.GetSlug(), project.GetId()}
	for _, folder := range project.GetFolders() {
		said = append(said, fsx.Tilde(folder.GetPath()), folder.GetLabel())
	}
	return strings.Join(append(said, project.GetBoards()...), " ")
}

// starts returns the part of the trailer that says where the profile's new sessions start: in the active project, or in your home folder
// while there is none or its main folder is gone.
func (p *page) starts() string {
	switch active := find(p.view, p.view.GetActive()); {
	case active == nil, gone(active):
		return "new sessions start in your home folder"
	default:
		return "new sessions start in " + active.GetTitle()
	}
}

// detail returns the lines under the list about a project: its title with its slug and id, what it is for, and whether new sessions start
// in it and the current session works in it. Its facts follow.
func (p *page) detail(project *projectsv1.Project) []string {
	t := p.kit.Env.Theme
	lines := []string{render.Heading(project.GetTitle(), t) + render.Dim(" · "+project.GetSlug()+" · "+project.GetId(), t)}
	if description := strings.TrimSpace(project.GetDescription()); description != "" {
		lines = append(lines, description)
	}
	switch {
	case !p.active(project):
	case gone(project):
		said := "This profile's new sessions would start here, but its main folder is gone from this computer."
		lines = append(lines, render.Warm(said, t))
	default:
		lines = append(lines, render.Cool("This profile's new sessions start here.", t))
	}
	if p.here(project) {
		lines = append(lines, render.Cool("This session works here, in "+fsx.Tilde(p.view.GetFolder())+".", t))
	}
	return lines
}

// facts returns a project's labeled values: its main folder, its other folders one per line, the boards bound to it, and when it was
// created.
func facts(project *projectsv1.Project, t theme.Theme) []render.Fact {
	var main string
	var others []string
	for i, folder := range project.GetFolders() {
		line := fsx.Tilde(folder.GetPath())
		if label := folder.GetLabel(); label != "" {
			line += " (" + label + ")"
		}
		if folder.GetMissing() {
			line += render.Warm(" · missing", t)
		}
		if i == 0 {
			main = line
			continue
		}
		others = append(others, line)
	}
	created := ""
	if at := project.GetCreated(); at != nil {
		created = strs.When(at.AsTime())
	}
	return []render.Fact{{Label: "Main folder", Value: main}, {Label: "Other folders", Value: strings.Join(others, "\n")},
		{Label: "Boards", Value: strings.Join(project.GetBoards(), ", ")}, {Label: "Created", Value: created}}
}

// status returns the list's trailer: how many projects it shows, whether archived projects are shown or how many are hidden, and where
// new sessions start.
func (p *page) status() string {
	if !p.loaded || p.view == nil {
		return ""
	}
	text := strs.Count(len(p.rows), "project")
	if hidden := len(p.view.GetProjects()) - len(p.rows); p.archived {
		text += " · archived shown"
	} else if hidden > 0 {
		text += " · " + strconv.Itoa(hidden) + " archived hidden"
	}
	return text + " · " + p.starts()
}

// empty returns the list's static empty text, and nothing before the first read, while the hub's foot shows its spinner.
func (p *page) empty() string {
	if !p.loaded {
		return ""
	}
	return tui.Waiting(p.loaded, p.err, "No projects yet.")
}

// Buttons for the selected project, then the screen's own buttons
func (p *page) hints(i int) []wm.Hint {
	archived := wm.Hint{Action: "projects.archived", Label: "show archived"}
	if p.archived {
		archived.Label = "hide archived"
	}
	add := wm.Hint{Action: "hub.add", Label: "add"}
	if i < 0 || i >= len(p.rows) {
		return []wm.Hint{add, archived}
	}
	project := p.rows[i]
	hints := []wm.Hint{{Action: "hub.use", Label: "open"}}
	switch {
	case p.active(project):
		hints = append(hints, wm.Hint{Action: "projects.use", Label: "leave"})
	case !project.GetArchived():
		hints = append(hints, wm.Hint{Action: "projects.use", Label: "use"})
	}
	if p.enters(project) {
		hints = append(hints, wm.Hint{Action: "projects.enter", Label: "move here"})
	}
	remove := "archive"
	if project.GetArchived() {
		remove = "delete"
	}
	return append(hints, wm.Hint{Action: "hub.edit", Label: "edit"}, wm.Hint{Action: "hub.rename", Label: "rename"},
		wm.Hint{Action: "hub.remove", Label: remove}, add, archived)
}

// What can be done with the project, picked from a list that offers each only where it can be done
func (p *page) actions(project *projectsv1.Project) tea.Cmd {
	live, many := !project.GetArchived(), len(project.GetFolders()) > 1
	var choices []tui.Choice
	offer := func(when bool, id, title, detail string) {
		if when {
			choices = append(choices, tui.Choice{ID: id, Title: title, Detail: detail})
		}
	}
	offer(live && !p.active(project), "use", "Use project", p.moves(project))
	offer(p.active(project), "clear", "Stop working in it", "New sessions start in your home folder again")
	offer(p.enters(project), "enter", "Move this session here", p.entering())
	offer(true, "edit", "Edit", "Its name, purpose and mark")
	offer(live, "add-folder", "Add a folder", "Add another folder to the project")
	offer(many, "remove-folder", "Remove a folder", "Remove a folder from the project without deleting it")
	offer(many, "main", "Set the main folder", "The folder its sessions and task worktrees start in")
	offer(live, "label", "Label a folder", "A folder's role in the project, such as web")
	offer(live && len(p.bindable(project)) > 0, "bind", "Bind a board", "Link a task board's new tasks to it")
	offer(len(project.GetBoards()) > 0, "unbind", "Unbind a board", "Stop linking that board's new tasks to a project")
	offer(live, "archive", "Archive", "Hide it, stop matching its folders and unbind its boards")
	offer(!live, "restore", "Restore", "Bring it back from the archive")
	offer(!live, "delete", "Delete", "Remove it permanently. Its folders and tasks are kept")
	return p.kit.Pick(p.hub, project.GetTitle(), "Do", choices, "", func(choice tui.Choice) tea.Cmd {
		switch choice.ID {
		case "use":
			return p.use(project)
		case "clear":
			return p.clear(project)
		case "enter":
			return p.enter(project)
		case "edit":
			return p.edit(project)
		case "add-folder":
			return p.addFolder(project)
		case "remove-folder":
			return p.removeFolder(project)
		case "main":
			return p.setMain(project)
		case "label":
			return p.label(project)
		case "bind":
			return p.bind(project)
		case "unbind":
			return p.unbind(project)
		case "archive":
			return p.archive(project)
		case "restore":
			return p.restore(project)
		case "delete":
			return p.erase(project)
		}
		return nil
	})
}

// Describes what working in the project does besides setting where new sessions start: the focused session moves there, and the terminal's
// folder with it when the terminal works where the session does. With no focused session only the terminal moves. A session or terminal
// already working there does not move, and nothing moves while the main folder is gone, when new sessions start in the home folder until
// it is back
func (p *page) moves(project *projectsv1.Project) string {
	switch {
	case gone(project):
		return "New sessions start in its main folder once it is back on this computer, in your home folder until then"
	case p.here(project):
		return "New sessions start in its main folder. This session is already there"
	case p.follows():
		return "New sessions start in its main folder, and this session and this terminal move there"
	case p.session != "":
		return "New sessions start in its main folder, and this session moves there"
	case p.front != "":
		return "New sessions start in its main folder"
	case holds(project, p.kit.Env.WorkDir()):
		return "New sessions start in its main folder. This terminal is already there"
	}
	return "New sessions start in its main folder, and this terminal moves there"
}

// Describes what moving the focused session into a project moves: the session, and the terminal with it when it works where the session
// does
func (p *page) entering() string {
	if p.follows() {
		return "This session and this terminal move. New sessions start in the same place as before"
	}
	return "Only this session moves. New sessions start in the same place as before"
}

// Runs a /projects command for the profile and the focused session, shows its output on a separate page over the list, and reads the
// projects again. A session the command moved takes the terminal with it, like every session move. A command refused because the session
// is gone, for example deleted from another terminal, runs again without a session
func (p *page) command(words string) tea.Cmd {
	p.hub.Busy("Running /projects " + strings.Fields(words)[0] + "...")
	session := p.session
	return tui.Async(func() func() tea.Cmd {
		ran, err := p.service.Command(p.kit.Env.Ctx, &projectsv1.CommandRequest{Profile: p.profile, Session: session, Words: words})
		lost := p.lost(session, err)
		if lost {
			ran, err = p.service.Command(p.kit.Env.Ctx, &projectsv1.CommandRequest{Profile: p.profile, Words: words})
		}
		return func() tea.Cmd {
			if lost {
				p.forget(session)
			}
			if err != nil {
				return tea.Batch(p.hub.Fail(strs.Full(lang.Reason(err))), p.load(nil))
			}
			p.hub.Quiet()
			cmds := []tea.Cmd{p.load(nil)}
			title := "/projects " + strings.Fields(words)[0]
			// A failure with a one-line output and a success without output report through a toast in place of a page
			switch output := strings.TrimSpace(ran.GetOutput()); {
			case !ran.GetOk() && !strings.Contains(output, "\n"):
				cmds = append(cmds, p.hub.Fail(cmp.Or(strs.Full(output), title+" failed.")))
			case !ran.GetOk():
				cmds = append(cmds, p.hub.Push(p.output(output)), p.hub.Fail(title+" failed."))
			case output == "":
				cmds = append(cmds, p.hub.Done("Ran "+title+"."))
			default:
				cmds = append(cmds, p.hub.Push(p.output(output)))
			}
			return tea.Batch(cmds...)
		}
	})
}

// Builds the page for /projects command output. The markdown is drawn again only when the page width or the style changes
func (p *page) output(text string) *cards.Page {
	text = literal(strings.TrimSpace(text))
	width := 0
	var look theme.ID
	var drawn []string
	return cards.NewPage(p.kit.Env, cards.PageSpec{Title: "/projects", Key: "projects.output", Lines: func(w int) []string {
		if w = max(w, 20); w != width || look != p.kit.Env.Theme.ID() || drawn == nil {
			width, look, drawn = w, p.kit.Env.Theme.ID(), p.markdown.Lines(text, w, p.kit.Env.Theme)
		}
		return drawn
	}})
}

// Escapes each < outside code so markdown keeps it as text: /projects output writes argument names in angle brackets, such as <name>,
// which markdown would read as a tag and drop
func literal(text string) string {
	var out strings.Builder
	for i := 0; i < len(text); {
		switch {
		case text[i] == '\\' && i+1 < len(text):
			// An existing escape is copied unchanged
			out.WriteString(text[i : i+2])
			i += 2
		case text[i] == '`':
			// A run of backticks opens code that the next equally long run closes, and the code is copied unchanged. A run never closed is text
			span := len(text[i:]) - len(strings.TrimLeft(text[i:], "`"))
			if end := ticks(text[i+span:], span); end >= 0 {
				span += end + span
			}
			out.WriteString(text[i : i+span])
			i += span
		case text[i] == '<':
			out.WriteString(`\<`)
			i++
		default:
			out.WriteByte(text[i])
			i++
		}
	}
	return out.String()
}

// Returns where the first run of exactly n backticks starts in the text, or -1 when there is no such run
func ticks(text string, n int) int {
	for i := 0; i < len(text); {
		switch run := len(text[i:]) - len(strings.TrimLeft(text[i:], "`")); run {
		case 0:
			i++
		case n:
			return i
		default:
			i += run
		}
	}
	return -1
}

// Moves a terminal opened in the home folder into the active project's main folder before its first message starts a session there. It
// never moves a resumed session, a terminal opened in any other folder, since that folder shows where the work is, or a terminal once a
// window has a session. A main folder missing on the server's computer or absent from this one, as with a remote server, moves nothing.
// When the service does not answer within a few seconds, the terminal stays where it opened and the app starts as it does with no project
func start(kit *tui.Kit, service projectsv1connect.ProjectServiceClient) tea.Cmd {
	home, err := os.UserHomeDir()
	if err != nil || sessions.Resumed(kit.Env.Ctx) != "" || filepath.Clean(kit.Env.WorkDir()) != filepath.Clean(home) {
		return nil
	}
	return tui.Async(func() func() tea.Cmd {
		ctx, cancel := context.WithTimeout(kit.Env.Ctx, startWait)
		defer cancel()
		listed, err := service.List(ctx, &projectsv1.ListRequest{})
		// Whether the active project's main folder exists on this computer, checked here off the UI loop
		active := find(listed, listed.GetActive())
		there := err == nil && active != nil && !gone(active) && fsx.IsDir(mainOf(active))
		return func() tea.Cmd {
			if err != nil {
				log.Warn().Err(err).
					Msg("The project this profile works in could not be read as the app started, so the terminal stays in the home folder")
				return nil
			}
			if !there || len(kit.Sessions()) > 0 || filepath.Clean(kit.Env.WorkDir()) != filepath.Clean(home) {
				return nil
			}
			if moved := moveWindow(kit, mainOf(active), there); moved != "" {
				return kit.WM.Toast(moved, wm.Warn, wm.DefaultToastTTL)
			}
			return nil
		}
	})
}

// Picker for the project a profile's new sessions start in: every unarchived project, with its main folder. It returns the project's ID.
// The active project is selected, and the empty key clears the setting, so new sessions start in the home folder. When the setting refers
// to a project that cannot start sessions because it is archived or gone, a line above the choices explains why
func pickProject(service projectsv1connect.ProjectServiceClient) func(kit *tui.Kit, hub *cards.Hub, ask tui.Ask) tea.Cmd {
	return func(kit *tui.Kit, hub *cards.Hub, ask tui.Ask) tea.Cmd {
		hub.Busy("Reading the projects...")
		return tui.Call(hub, func() (*projectsv1.ListResponse, error) {
			return service.List(kit.Env.Ctx, &projectsv1.ListRequest{Profile: ask.Profile, Archived: true})
		}, func(listed *projectsv1.ListResponse) tea.Cmd {
			hub.Quiet()
			intro := slices.Clone(ask.Intro)
			// The setting still has a value when its project cannot start sessions, and the empty key clears it
			held := scalar(ask.Values[ask.Key])
			if held != "" && listed.GetActive() == "" {
				intro = append(intro, stale(listed, held))
			}
			var choices []tui.Choice
			for _, project := range listed.GetProjects() {
				if project.GetArchived() {
					continue
				}
				detail := fsx.Tilde(mainOf(project))
				if gone(project) {
					detail += " · gone from this computer"
				}
				choices = append(choices, tui.Choice{ID: project.GetId(), Title: project.GetTitle(), Detail: detail})
			}
			title, verb := cmp.Or(ask.Title, "Start project"), cmp.Or(ask.Verb, "choose")
			return kit.PickAsked(hub, ask, title, intro, verb, choices, cmp.Or(listed.GetActive(), held), func(choice tui.Choice) tea.Cmd {
				return ask.Done(map[string]string{ask.Key: strconv.Quote(choice.ID)})
			})
		})
	}
}

// Line shown above the choices that explains why the project in the setting cannot start sessions: it is archived, or no project matches
// it any longer
func stale(listed *projectsv1.ListResponse, held string) string {
	for _, project := range listed.GetProjects() {
		if strings.EqualFold(project.GetId(), held) || strings.EqualFold(project.GetSlug(), held) ||
			strings.EqualFold(project.GetName(), held) {
			return "New sessions start in your home folder because the selected project, " + project.GetTitle() + ", is archived."
		}
	}
	return "New sessions start in your home folder because the project " + held + " no longer exists."
}
