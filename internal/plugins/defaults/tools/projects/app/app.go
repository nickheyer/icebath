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

// Screen argument that opens the new-project form over the list. Other arguments run as /projects commands
const argNew = "new"

// Refresh interval while the screen is visible, since other terminals, sessions, and the agent can modify projects
const refresh = 3 * time.Second

// Timeout waiting for the active project at startup. Terminals stay in the initial folder if this expires
const startWait = 3 * time.Second

var projectKeys = []keys.Action{
	{ID: "projects.use", Context: projectsContext, Label: "use",
		Doc: "Start new sessions in the selected project, and move this session and this terminal into it", Default: []string{"u"}},
	{ID: "projects.enter", Context: projectsContext, Label: "move here",
		Doc: "Move this session into the selected project without changing where new sessions start", Default: []string{"m"}},
	{ID: "projects.archived", Context: projectsContext, Label: "archived", Doc: "Show or hide the archived projects",
		Default: []string{"tab"}},
}

type screens struct{}

func Register(registry *app.Registry) {
	registry.Register(screens{})
}

func (screens) Screens(conn *connect.Client) []tui.Screen {
	service := projectsv1connect.NewProjectServiceClient(conn)
	// Last profile reported for the terminal, used when the screen opens without a profile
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
				// Move the focused session into projects only when it belongs to the displayed profile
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

// Parses value as a YAML string, returning the trimmed input if parsing fails
func scalar(value string) string {
	var text string
	if yaml.Unmarshal([]byte(value), &text) != nil {
		return strings.TrimSpace(value)
	}
	return text
}

// Projects screen for a single profile, refreshed after changes, on focus, and on a timer while visible
type page struct {
	kit     *tui.Kit
	service projectsv1connect.ProjectServiceClient
	// Selected profile (empty uses the active profile) and its display label
	profile, named string
	// Focused window's session on any profile when opened, or empty to move the terminal directly
	front string
	// Focused session ID when it runs on the displayed profile, or empty
	session string
	hub     *cards.Hub
	list    *cards.List
	// Latest project listing, including archived projects, active project, current session location, and task boards
	view *projectsv1.ListResponse
	// Projects in display order, with unarchived entries first
	rows     []*projectsv1.Project
	archived bool
	loaded   bool
	err      error
	watching bool
	// Monotonic read counters to discard stale responses
	asked, heard int
	// True while a mutation is in flight to prevent duplicate submissions
	saving bool
	// Renders markdown output from /projects commands
	markdown *render.Markdown
	// User's home folder captured when the screen opened
	home string
	// Revision counter incremented whenever displayed rows change
	shows int
	// Cached list cells, rebuilt when data, theme, or calendar day changes
	drawn drawing
	// Cached default folder suggestion paired with its base directory
	offer struct {
		ok         bool
		base, said string
	}
}

// Cached row rendering state, invalidated when data, theme, or day changes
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

// Opens the project list, loads projects, and opens the creation form or runs a /projects command if requested
func (p *page) open(argument string) tea.Cmd {
	t := p.kit.Env.Theme
	p.list = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   "Projects",
		Glyph:   t.Glyphs.Plan,
		Key:     Screen,
		Context: cards.HubContext,
		Shared:  []string{projectsContext},
		Primary: "hub.use",
		Columns: []render.Column{{}, {Title: "name", Rank: render.Stays}, {Title: "folders", Rank: -1}, {Title: "purpose", Flex: 1, Rank: -2}},
		// Reuse the cached slice when unchanged so the list skips re-rendering
		Rows: func() [][]string { return p.drawing().cells },
		Group: func(i int) string {
			if i >= 0 && i < len(p.rows) && p.rows[i].GetArchived() {
				return "Archived"
			}
			return ""
		},
		// Index projects by slug, ID, folder paths, labels, and boards for search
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
		// Refresh projects and resume polling when the list regains focus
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
			// Archived projects are always fetched so toggling visibility is instant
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
	p.hub.Busy("Loading projects...")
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

// Wraps a project action to ignore calls without a selected row
func (p *page) with(do func(project *projectsv1.Project) tea.Cmd) func(*cards.List, int) tea.Cmd {
	return func(_ *cards.List, i int) tea.Cmd {
		if i < 0 || i >= len(p.rows) {
			return nil
		}
		return do(p.rows[i])
	}
}

// Starts periodic polling while the screen is visible
func (p *page) watch() tea.Cmd {
	if p.watching {
		return nil
	}
	p.watching = true
	return p.tick()
}

// Schedules the next refresh tick while the screen stays visible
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

// Reloads projects on user request and shows a busy indicator if none is active
func (p *page) reread() tea.Cmd {
	if p.hub.Waiting() {
		return p.load(nil)
	}
	p.hub.Busy("Loading projects...")
	return p.load(func() tea.Cmd {
		// Clear the busy note unless an in-flight save owns it
		if !p.saving && p.hub.Waiting() {
			p.hub.Quiet()
		}
		return nil
	})
}

// Fetches all projects, drops stale responses, clears missing sessions, and runs then
func (p *page) load(then func() tea.Cmd) tea.Cmd {
	p.asked++
	at, session, before := p.asked, p.session, p.view
	return tui.AsyncTo(p.hub, func() func() tea.Cmd {
		listed, err := p.service.List(p.kit.Env.Ctx, &projectsv1.ListRequest{Profile: p.profile, Archived: true, Session: session})
		// NotFound here only occurs when the session no longer exists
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

// Reports whether an error occurred because the session no longer exists
func (p *page) lost(session string, err error) bool {
	if session == "" || connect.CodeOf(err) != connect.CodeNotFound {
		return false
	}
	_, err = p.service.List(p.kit.Env.Ctx, &projectsv1.ListRequest{Profile: p.profile, Session: session})
	return connect.CodeOf(err) == connect.CodeNotFound
}

// Clears a deleted session so the screen operates without one
func (p *page) forget(session string) {
	if p.session == session {
		p.session = ""
		p.shows++
	}
	if p.front == session {
		p.front = ""
	}
}

// Updates the displayed rows and selects id or preserves the current selection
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

// Applies a listing returned by a mutation and invalidates earlier in-flight reads
func (p *page) take(listed *projectsv1.ListResponse, id string) {
	p.asked++
	p.heard, p.loaded, p.err = p.asked, true, nil
	p.show(listed, id)
}

// Returns cached row cells, search text, details, and facts, rebuilding when stale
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

// Returns the listed project matching id, or nil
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

// Returns the project's primary folder path, or empty
func mainOf(project *projectsv1.Project) string {
	if folders := project.GetFolders(); len(folders) > 0 {
		return folders[0].GetPath()
	}
	return ""
}

// Reports whether the project's main folder is missing on disk
func gone(project *projectsv1.Project) bool {
	folders := project.GetFolders()
	return len(folders) > 0 && folders[0].GetMissing()
}

// Reports whether any project folder contains folder
func holds(project *projectsv1.Project, folder string) bool {
	return slices.ContainsFunc(project.GetFolders(), func(each *projectsv1.Folder) bool { return fsx.Within(folder, each.GetPath()) })
}

// Reports whether new sessions for this profile start in project
func (p *page) active(project *projectsv1.Project) bool {
	return p.view.GetActive() != "" && p.view.GetActive() == project.GetId()
}

// Reports whether the focused session is inside project
func (p *page) here(project *projectsv1.Project) bool {
	return p.session != "" && p.view.GetHere() != "" && p.view.GetHere() == project.GetId()
}

// Reports whether the focused session can switch into project
func (p *page) enters(project *projectsv1.Project) bool {
	return p.session != "" && !project.GetArchived() && !p.here(project)
}

// Reports whether the terminal shares the focused session's working folder
func (p *page) follows() bool {
	folder := p.view.GetFolder()
	return p.session != "" && folder != "" && filepath.Clean(p.kit.Env.WorkDir()) == filepath.Clean(folder)
}

// Returns the title for project id, falling back to id
func (p *page) titled(id string) string {
	if project := find(p.view, id); project != nil {
		return project.GetTitle()
	}
	return id
}

// Returns task boards not currently bound to project
func (p *page) bindable(project *projectsv1.Project) []*projectsv1.Board {
	return slices.DeleteFunc(slices.Clone(p.view.GetBoards()), func(board *projectsv1.Board) bool {
		return board.GetProject() == project.GetId()
	})
}

// Formats table cells for project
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
			folders += render.Warm(" · missing", t)
		}
		if n := len(all) - 1; n > 0 {
			folders += " +" + strconv.Itoa(n)
		}
	}
	active := p.view.GetActive()
	return []string{p.kit.Mark(active != "", project.GetId() == active), name, folders, strs.Line(project.GetDescription())}
}

// Builds extra searchable text for project
func wordsOf(project *projectsv1.Project) string {
	said := []string{project.GetSlug(), project.GetId()}
	for _, folder := range project.GetFolders() {
		said = append(said, fsx.Tilde(folder.GetPath()), folder.GetLabel())
	}
	return strings.Join(append(said, project.GetBoards()...), " ")
}

// Summarizes where new sessions for this profile start
func (p *page) starts() string {
	switch active := find(p.view, p.view.GetActive()); {
	case active == nil, gone(active):
		return "new sessions start in your home folder"
	default:
		return "new sessions start in " + active.GetTitle()
	}
}

// Builds the detail lines for project
func (p *page) detail(project *projectsv1.Project) []string {
	t := p.kit.Env.Theme
	lines := []string{render.Heading(project.GetTitle(), t) + render.Dim(" · "+project.GetSlug()+" · "+project.GetId(), t)}
	if description := strings.TrimSpace(project.GetDescription()); description != "" {
		lines = append(lines, description)
	}
	switch {
	case !p.active(project):
	case gone(project):
		said := "This profile's new sessions would start here, but its main folder is missing from this computer."
		lines = append(lines, render.Warm(said, t))
	default:
		lines = append(lines, render.Cool("This profile's new sessions start here.", t))
	}
	if p.here(project) {
		lines = append(lines, render.Cool("This session is running in "+fsx.Tilde(p.view.GetFolder())+".", t))
	}
	return lines
}

// Builds labeled metadata rows for project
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

// Formats the list footer summary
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

// Returns the empty-state message once projects finish loading
func (p *page) empty() string {
	if !p.loaded {
		return ""
	}
	return tui.Waiting(p.loaded, p.err, "No projects yet.")
}

// Builds key hints for the selected project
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

// Opens the action picker for project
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
	offer(true, "edit", "Edit", "Name, purpose, and icon")
	offer(live, "add-folder", "Add a folder", "Add another folder to the project")
	offer(many, "remove-folder", "Remove a folder", "Remove a folder from the project without deleting it")
	offer(many, "main", "Set the main folder", "Default folder for sessions and task worktrees")
	offer(live, "label", "Label a folder", "Set a folder's role in the project, such as web")
	offer(live && len(p.bindable(project)) > 0, "bind", "Bind a board", "Link a task board's new tasks to it")
	offer(len(project.GetBoards()) > 0, "unbind", "Unbind a board", "Stop linking that board's new tasks to a project")
	offer(live, "archive", "Archive", "Hide it, stop matching its folders and unbind its boards")
	offer(!live, "restore", "Restore", "Bring it back from the archive")
	offer(!live, "delete", "Delete", "Remove it permanently while keeping its folders and tasks")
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

// Explains how switching to project affects new sessions, the focused session, and the terminal
func (p *page) moves(project *projectsv1.Project) string {
	switch {
	case gone(project):
		return "New sessions will use its main folder once restored, and your home folder until then"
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

// Explains whether moving the focused session also moves the terminal
func (p *page) entering() string {
	if p.follows() {
		return "This session and this terminal move. New sessions start in the same place as before"
	}
	return "Only this session moves. New sessions start in the same place as before"
}

// Runs a /projects command, retries without the session if deleted, and displays the result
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
			// Show short errors and empty successes as toasts instead of pushing a page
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

// Builds a scrollable markdown page for /projects command output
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

// Escapes < outside code spans so markdown renders argument placeholders like <name> literally
func literal(text string) string {
	var out strings.Builder
	for i := 0; i < len(text); {
		switch {
		case text[i] == '\\' && i+1 < len(text):
			// Preserve existing backslash escapes
			out.WriteString(text[i : i+2])
			i += 2
		case text[i] == '`':
			// Preserve inline or fenced backtick spans unchanged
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

// Returns the starting index of n consecutive backticks, or -1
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

// Moves a fresh terminal started in the home folder into the active project's main folder if present
func start(kit *tui.Kit, service projectsv1connect.ProjectServiceClient) tea.Cmd {
	home, err := os.UserHomeDir()
	if err != nil || sessions.Resumed(kit.Env.Ctx) != "" || filepath.Clean(kit.Env.WorkDir()) != filepath.Clean(home) {
		return nil
	}
	return tui.Async(func() func() tea.Cmd {
		ctx, cancel := context.WithTimeout(kit.Env.Ctx, startWait)
		defer cancel()
		listed, err := service.List(ctx, &projectsv1.ListRequest{})
		// Check off the UI thread whether the active project's main folder exists locally
		active := find(listed, listed.GetActive())
		there := err == nil && active != nil && !gone(active) && fsx.IsDir(mainOf(active))
		return func() tea.Cmd {
			if err != nil {
				log.Warn().Err(err).
					Msg("Could not load active project at startup. Keeping terminal in home folder")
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

// Picker for the profile's default project for new sessions
func pickProject(service projectsv1connect.ProjectServiceClient) func(kit *tui.Kit, hub *cards.Hub, ask tui.Ask) tea.Cmd {
	return func(kit *tui.Kit, hub *cards.Hub, ask tui.Ask) tea.Cmd {
		hub.Busy("Loading projects...")
		return tui.Call(hub, func() (*projectsv1.ListResponse, error) {
			return service.List(kit.Env.Ctx, &projectsv1.ListRequest{Profile: ask.Profile, Archived: true})
		}, func(listed *projectsv1.ListResponse) tea.Cmd {
			hub.Quiet()
			intro := slices.Clone(ask.Intro)
			// Explain why a configured project is inactive before showing choices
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
					detail += " · missing from this computer"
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

// Explains why the configured default project is inactive
func stale(listed *projectsv1.ListResponse, held string) string {
	for _, project := range listed.GetProjects() {
		if strings.EqualFold(project.GetId(), held) || strings.EqualFold(project.GetSlug(), held) ||
			strings.EqualFold(project.GetName(), held) {
			return "New sessions start in your home folder because the selected project, " + project.GetTitle() + ", is archived."
		}
	}
	return "New sessions start in your home folder because the project " + held + " no longer exists."
}
