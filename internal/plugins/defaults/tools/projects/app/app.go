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
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Screen of the projects
const Screen = "projects"

// Keymap context of the list of projects
const projectsContext = "projects"

// What the argument of the screen opens over the list, besides words of /projects
const argNew = "new"

// How often the projects are read again while the screen is shown, as other terminals, sessions and the agent change them too
const refresh = 3 * time.Second

// Longest the app waits as it starts for the project its profile works in: a terminal not moved by then stays where it opened, rather than
// move under someone at work in it already
const startWait = 3 * time.Second

var projectKeys = []keys.Action{
	{ID: "projects.use", Context: projectsContext, Label: "work in it",
		Doc: "Start new sessions in the project in hand, and move this session and this terminal into it", Default: []string{"u"}},
	{ID: "projects.enter", Context: projectsContext, Label: "move here",
		Doc: "Move this session into the project in hand, new sessions starting where they did", Default: []string{"m"}},
	{ID: "projects.archived", Context: projectsContext, Label: "archived", Doc: "Show or hide the archived projects",
		Default: []string{"tab"}},
}

type screens struct{}

func Register(registry *app.Registry) {
	registry.Register(screens{})
}

func (screens) Screens(conn *connect.Client) []tui.Screen {
	service := projectsv1connect.NewProjectServiceClient(conn)
	// Profile the terminal runs on, as the app last said it, which the screen names when it was opened on none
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
		Short:   "Named groups of folders sessions work in",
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
				// The session in front moves into projects from here when it runs on the profile the screen shows
				if name == "" || name == cmp.Or(shown.Profile(), window) {
					p.profile, p.session = cmp.Or(name, shown.Profile()), shown.Session()
				}
			}
			p.named = cmp.Or(p.profile, window, "this profile")
			return p.open(rest)
		},
	}}
}

// Text a value holds as YAML, such as the name of a profile or the id of a project, else the value itself trimmed
func scalar(value string) string {
	var text string
	if yaml.Unmarshal([]byte(value), &text) != nil {
		return strings.TrimSpace(value)
	}
	return text
}

// The projects of this computer on one profile's screen, read again after every change, every little while it is shown and as the list
// comes back into view
type page struct {
	kit     *tui.Kit
	service projectsv1connect.ProjectServiceClient
	// Profile the screen was opened on, the one in use when empty, and the name the screen says it by
	profile, named string
	// Session of the window in front as the screen opened, whatever profile it runs on; empty when no window with a session is in front,
	// so working in a project moves the terminal itself
	front string
	// That session again when it runs on the profile the screen shows, which moves into projects from here; empty otherwise
	session string
	hub     *cards.Hub
	list    *cards.List
	// Every project as last read, the archived ones too, with the one the profile works in, the one the session in front works in, its folder
	// and the boards of tasks
	view *projectsv1.ListResponse
	// Projects in the order the list shows them: those not archived, then the archived ones while they show
	rows     []*projectsv1.Project
	archived bool
	loaded   bool
	err      error
	watching bool
	// Count of the reads asked, and the newest one shown, so a read that answers after a later one or after a change is dropped
	asked, heard int
	// A change was sent and not answered yet, so another waits for it: a key pressed twice does not undo what the first press did
	saving bool
	// Draws what words of /projects answered
	markdown *render.Markdown
	// The user's home folder, read as the screen opened
	home string
	// Count of the changes to what the rows show: the projects as read, which of them show, and the session in front
	shows int
	// What the list shows of the projects as last made, made again only once they changed, the look changed or a day began
	drawn drawing
	// Folder a form offers to add as last made, and the folder it was made of
	offer struct {
		ok         bool
		base, said string
	}
}

// What the list shows of the projects, made once for each change of them, each look and each day, as the day a project was made reads
// as its time on that day alone: the cells of each row, the words a search reads of each, the lines of the detail of each and the lines
// above the rows
type drawing struct {
	ok     bool
	shows  int
	look   theme.ID
	day    int
	cells  [][]string
	words  []string
	detail [][]string
	intro  []string
}

// Opens the list and reads the projects, then runs what the argument asks over it: the form of a new project, or words of /projects
func (p *page) open(argument string) tea.Cmd {
	t := p.kit.Env.Theme
	p.list = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   "Projects",
		Glyph:   t.Glyphs.Plan,
		Key:     Screen,
		Context: cards.HubContext,
		Shared:  []string{projectsContext},
		Primary: "hub.use",
		Intro:   func() []string { return p.drawing().intro },
		Columns: []render.Column{{}, {Title: "name", Max: 28}, {Title: "folders", Max: 44}, {Title: "what it is for", Flex: 1}},
		Yield:   []int{3, 2},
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
		Status: p.status,
		Banner: p.banner,
		Empty:  p.empty,
		// Back in view, such as once a view over it closed, the list reads the projects again, and every little while from then on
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
			// Every project is read, the archived ones too, so they show or hide at once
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

// Action on the project of the row in hand, nothing on no row
func (p *page) with(do func(project *projectsv1.Project) tea.Cmd) func(*cards.List, int) tea.Cmd {
	return func(_ *cards.List, i int) tea.Cmd {
		if i < 0 || i >= len(p.rows) {
			return nil
		}
		return do(p.rows[i])
	}
}

// Reads the projects again every little while, while the screen is in view. It stops once the screen left, and the list coming back into
// view starts it again
func (p *page) watch() tea.Cmd {
	if p.watching {
		return nil
	}
	p.watching = true
	return p.tick()
}

// Waits a while, then reads the projects again and waits once more, unless the screen left meanwhile; while a read, a change or words of
// /projects are in flight it waits on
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

// Reads the projects again on the person's word, saying so under the list until they come unless other work in flight says something
// there already; why they could not be read shows above the rows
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

// Reads the projects again, the archived ones too, the cursor kept on the project it was on, then runs then. A read that answers after a
// later one or after a change is dropped, and one that reads as the projects shown already changes nothing the list shows. A window whose
// session is gone, such as one deleted from another terminal, is read as no session
func (p *page) load(then func() tea.Cmd) tea.Cmd {
	p.asked++
	at, session, before := p.asked, p.session, p.view
	return tui.AsyncTo(p.hub, func() func() tea.Cmd {
		listed, err := p.service.List(p.kit.Env.Ctx, &projectsv1.ListRequest{Profile: p.profile, Archived: true, Session: session})
		// The projects read with a session name no project, so not found here says the session is gone, with nothing asked again to tell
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

// Whether a request sent with the session of the window in front was refused because that session is gone, such as deleted from another
// terminal: it was not found, and neither are the projects read with that session, which names no project. Every request the screen sends
// a session with asks it, off the UI loop as its answer comes
func (p *page) lost(session string, err error) bool {
	if session == "" || connect.CodeOf(err) != connect.CodeNotFound {
		return false
	}
	_, err = p.service.List(p.kit.Env.Ctx, &projectsv1.ListRequest{Profile: p.profile, Session: session})
	return connect.CodeOf(err) == connect.CodeNotFound
}

// Goes on as with no session in front once the session that was in front is gone
func (p *page) forget(session string) {
	if p.session == session {
		p.session = ""
		p.shows++
	}
	if p.front == session {
		p.front = ""
	}
}

// Shows the projects as read, those not archived first and the archived ones while they show, the cursor on the project of the id, else
// on the project it was on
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

// Shows the projects as a change left them, the cursor on the project of the id; a read asked before the change is dropped when it answers
func (p *page) take(listed *projectsv1.ListResponse, id string) {
	p.asked++
	p.heard, p.loaded, p.err = p.asked, true, nil
	p.show(listed, id)
}

// What the list shows of the projects now: made again only once they changed, the look changed or a day began, and else the very rows,
// words and lines made last, which every row, keystroke of a search and frame reads
func (p *page) drawing() *drawing {
	now := time.Now()
	look, day := p.kit.Env.Theme.ID(), now.Year()*1000+now.YearDay()
	d := &p.drawn
	if d.ok && d.shows == p.shows && d.look == look && d.day == day {
		return d
	}
	*d = drawing{ok: true, shows: p.shows, look: look, day: day, cells: make([][]string, len(p.rows)), words: make([]string, len(p.rows)),
		detail: make([][]string, len(p.rows)), intro: p.intro()}
	for i, project := range p.rows {
		d.cells[i], d.words[i], d.detail[i] = p.cells(project), wordsOf(project), p.detail(project)
	}
	return d
}

// Project of the id among those listed, nil for none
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

// Main folder of the project, empty for none
func mainOf(project *projectsv1.Project) string {
	if folders := project.GetFolders(); len(folders) > 0 {
		return folders[0].GetPath()
	}
	return ""
}

// Whether the main folder of the project is gone from this computer
func gone(project *projectsv1.Project) bool {
	folders := project.GetFolders()
	return len(folders) > 0 && folders[0].GetMissing()
}

// Whether one of the project's folders holds the folder
func holds(project *projectsv1.Project, folder string) bool {
	return slices.ContainsFunc(project.GetFolders(), func(each *projectsv1.Folder) bool { return fsx.Within(folder, each.GetPath()) })
}

// Whether new sessions of the profile start in the project
func (p *page) active(project *projectsv1.Project) bool {
	return p.view.GetActive() != "" && p.view.GetActive() == project.GetId()
}

// Whether the session in front works in the project
func (p *page) here(project *projectsv1.Project) bool {
	return p.session != "" && p.view.GetHere() != "" && p.view.GetHere() == project.GetId()
}

// Whether the session in front can move into the project: a session is in front, the project is not archived and the session works in
// another
func (p *page) enters(project *projectsv1.Project) bool {
	return p.session != "" && !project.GetArchived() && !p.here(project)
}

// Whether the terminal works in the folder the session in front works in, so it moves with the session
func (p *page) follows() bool {
	folder := p.view.GetFolder()
	return p.session != "" && folder != "" && filepath.Clean(p.kit.Env.WorkDir()) == filepath.Clean(folder)
}

// Title of the project of the id as the list holds it, the id itself for one it does not hold
func (p *page) titled(id string) string {
	if project := find(p.view, id); project != nil {
		return project.GetTitle()
	}
	return id
}

// Boards of tasks a project can be bound to: each board not bound to it already
func (p *page) bindable(project *projectsv1.Project) []*projectsv1.Board {
	return slices.DeleteFunc(slices.Clone(p.view.GetBoards()), func(board *projectsv1.Board) bool {
		return board.GetProject() == project.GetId()
	})
}

// Cells of a project's row: the mark of the one new sessions start in, its title with whether it is archived or holds the session in front,
// its main folder with whether it is gone and how many more folders it has, and what it is for on one line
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

// Words a search reads of a project besides its cells: its slug, its id, its folders and their labels, and its boards
func wordsOf(project *projectsv1.Project) string {
	said := []string{project.GetSlug(), project.GetId()}
	for _, folder := range project.GetFolders() {
		said = append(said, fsx.Tilde(folder.GetPath()), folder.GetLabel())
	}
	return strings.Join(append(said, project.GetBoards()...), " ")
}

// Lines above the rows: where new sessions of the profile start, and where the session in front works; made into the drawing once the
// projects changed
func (p *page) intro() []string {
	if p.view == nil {
		return nil
	}
	var lines []string
	switch active := find(p.view, p.view.GetActive()); {
	case active == nil:
		lines = append(lines, "New sessions of "+p.named+" start in your home folder.")
	case gone(active):
		lines = append(lines, "New sessions of "+p.named+" start in your home folder, as the main folder "+fsx.Tilde(mainOf(active))+" of "+
			active.GetTitle()+" is gone from this computer.")
	default:
		lines = append(lines, "New sessions of "+p.named+" start in "+active.GetTitle()+", in "+fsx.Tilde(mainOf(active))+".")
	}
	if folder := p.view.GetFolder(); p.session != "" && folder != "" {
		if here := find(p.view, p.view.GetHere()); here != nil {
			lines = append(lines, "This session works in "+here.GetTitle()+", in "+fsx.Tilde(folder)+".")
		} else {
			lines = append(lines, "This session works in no project, in "+fsx.Tilde(folder)+".")
		}
	}
	return lines
}

// Lines under the list about a project: its title with its slug and id, what it is for, whether new sessions start in it and the session
// in front works in it, the boards bound to it, its folders, the main one first, and when it was made
func (p *page) detail(project *projectsv1.Project) []string {
	t := p.kit.Env.Theme
	lines := []string{render.Heading(project.GetTitle(), t) + "  " + render.Dim(project.GetSlug()+" · "+project.GetId(), t)}
	if description := strings.TrimSpace(project.GetDescription()); description != "" {
		lines = append(lines, description)
	}
	switch {
	case !p.active(project):
	case gone(project):
		said := "New sessions of this profile would start here, but its main folder is gone from this computer."
		lines = append(lines, render.Warm(said, t))
	default:
		lines = append(lines, render.Cool("New sessions of this profile start here.", t))
	}
	if p.here(project) {
		lines = append(lines, render.Cool("This session works here, in "+fsx.Tilde(p.view.GetFolder())+".", t))
	}
	if boards := project.GetBoards(); len(boards) > 0 {
		lines = append(lines, render.Dim("Boards: "+strings.Join(boards, ", "), t))
	}
	for i, folder := range project.GetFolders() {
		line := "  " + fsx.Tilde(folder.GetPath())
		if i == 0 {
			line = "★ " + fsx.Tilde(folder.GetPath())
		}
		if label := folder.GetLabel(); label != "" {
			line += " (" + label + ")"
		}
		if folder.GetMissing() {
			line += render.Warm(" · gone", t)
		}
		lines = append(lines, line)
	}
	if created := project.GetCreated(); created != nil {
		lines = append(lines, render.Dim("Made "+render.When(created.AsTime()), t))
	}
	return lines
}

// Trailer of the list: how many projects it shows, and whether archived ones are among them
func (p *page) status() string {
	if !p.loaded || p.view == nil {
		return ""
	}
	text := strs.Count(len(p.rows), "project")
	if p.archived {
		text += " · archived shown"
	}
	return text
}

// Line above the rows while the projects could not be read again and the rows are those the list held before
func (p *page) banner() string {
	if p.err == nil || len(p.rows) == 0 {
		return ""
	}
	said := "The projects could not be read again, so the list shows what it held before. " + strs.Full(tui.Reason(p.err))
	return render.Warm(said, p.kit.Env.Theme)
}

// What the list says while it shows no project: why the projects could not be read, that every project is archived while those are
// hidden, else how to make one
func (p *page) empty() string {
	switch {
	case !p.loaded:
		// The spinner along the bottom tells of the first read
		return ""
	case p.err != nil:
		return "The projects could not be read. " + strs.Full(tui.Reason(p.err)) + " " + p.kit.Env.Keys.Display("hub.refresh") +
			" reads them again."
	case len(p.view.GetProjects()) > 0:
		return "Every project is archived. " + p.kit.Env.Keys.Display("projects.archived") + " shows them."
	case p.offered() == "":
		return "No projects yet. Add one, naming the folder of your work, such as ~/code/site."
	}
	return "No projects yet. Add one, such as the folder " + p.whose() + " works in."
}

// Buttons for the project in hand, then those of the screen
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
		hints = append(hints, wm.Hint{Action: "projects.use", Label: "stop working in it"})
	case !project.GetArchived():
		hints = append(hints, wm.Hint{Action: "projects.use", Label: "work in it"})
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
	offer(live && !p.active(project), "use", "Work in it", p.moves(project))
	offer(p.active(project), "clear", "Stop working in it", "New sessions start in your home folder again")
	offer(p.enters(project), "enter", "Move this session here", p.entering())
	offer(true, "edit", "Edit", "Its name, what it is for and its mark")
	offer(live, "add-folder", "Add a folder", "One more folder the project holds")
	offer(many, "remove-folder", "Remove a folder", "Take a folder out of it; the folder itself stays")
	offer(many, "main", "Set the main folder", "The folder its sessions and task worktrees start in")
	offer(live, "label", "Label a folder", "What a folder is to the project, such as web")
	offer(live && len(p.bindable(project)) > 0, "bind", "Bind a board", "New tasks of a board of the task board are linked to it")
	offer(len(project.GetBoards()) > 0, "unbind", "Unbind a board", "New tasks of that board are linked to no project")
	offer(live, "archive", "Archive", "Hide it and stop matching its folders; its boards are unbound")
	offer(!live, "restore", "Restore", "Bring it back from the archive")
	offer(!live, "delete", "Delete", "Remove it for good; its folders and tasks stay")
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

// What working in the project does besides where new sessions start: the session in front moves there, and the terminal's folder with it
// when the terminal works where the session does; with no session in front the terminal moves alone; nothing moves that works in it
// already, nor while its main folder is gone, where new sessions start in the home folder until it is back
func (p *page) moves(project *projectsv1.Project) string {
	switch {
	case gone(project):
		return "New sessions start in its main folder once it is back on this computer, in your home folder until then"
	case p.here(project):
		return "New sessions start in its main folder; this session works in it already"
	case p.follows():
		return "New sessions start in its main folder, and this session and this terminal move there"
	case p.session != "":
		return "New sessions start in its main folder, and this session moves there"
	case p.front != "":
		return "New sessions start in its main folder"
	case holds(project, p.kit.Env.WorkDir()):
		return "New sessions start in its main folder; this terminal works in it already"
	}
	return "New sessions start in its main folder, and this terminal moves there"
}

// What moving the session in front into a project moves: the session, and the terminal with it when it works where the session does
func (p *page) entering() string {
	if p.follows() {
		return "This session and this terminal move; new sessions start where they did"
	}
	return "Only this session moves; new sessions start where they did"
}

// Runs words of /projects as the profile and the session in front, shows what they answered on a page of its own over the list, and reads
// the projects again; a session the words moved takes the terminal with it, as for every move of a session. Words refused as the session
// is gone, such as deleted from another terminal, run again as from no session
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
				return tea.Batch(p.hub.Fail(strs.Full(tui.Reason(err))), p.load(nil))
			}
			p.hub.Quiet()
			cmds := []tea.Cmd{p.hub.Push(p.output(ran.GetOutput())), p.load(nil)}
			if !ran.GetOk() {
				cmds = append(cmds, p.hub.Fail(cmp.Or(strs.Last(ran.GetOutput()), "That did not work.")))
			}
			return tea.Batch(cmds...)
		}
	})
}

// Page of what words of /projects answered, its markdown drawn again only when the width it is read at or the style changes
func (p *page) output(text string) *cards.Page {
	text = literal(cmp.Or(strings.TrimSpace(text), "It answered nothing."))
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

// Markdown of the text with each < outside code read as itself: the answers of /projects name what a word stands for in angle brackets,
// such as <name>, which markdown would read as a tag and drop
func literal(text string) string {
	var out strings.Builder
	for i := 0; i < len(text); {
		switch {
		case text[i] == '\\' && i+1 < len(text):
			// An escape written already stays as it is
			out.WriteString(text[i : i+2])
			i += 2
		case text[i] == '`':
			// A run of backticks opens code that the next run of as many closes, kept as it is; a run never closed is text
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

// Where the first run of exactly n backticks starts in the text, -1 for none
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

// Moves a terminal opened in the home folder into the main folder of the project its profile works in, before its first message makes a
// session there. Never for a session the app was asked to resume, nor for a terminal opened in any other folder, which names the folder of
// the work, nor once a window has a session; a main folder gone from the server's computer or not on this one, as for a server elsewhere,
// moves nothing. A service that does not answer within a few seconds leaves the terminal where it opened, the app starting as it does with no
// project
func start(kit *tui.Kit, service projectsv1connect.ProjectServiceClient) tea.Cmd {
	home, err := os.UserHomeDir()
	if err != nil || sessions.Resumed(kit.Env.Ctx) != "" || filepath.Clean(kit.Env.WorkDir()) != filepath.Clean(home) {
		return nil
	}
	return tui.Async(func() func() tea.Cmd {
		ctx, cancel := context.WithTimeout(kit.Env.Ctx, startWait)
		defer cancel()
		listed, err := service.List(ctx, &projectsv1.ListRequest{})
		// Whether the main folder of the project the profile works in is a folder of this computer, looked at here off the UI loop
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

// Picker of the project new sessions of a profile start in: the home folder first, as the asker names it when it does, then each project
// not archived with its main folder. It hands back the id of the project, or null for the home folder. The project the profile works in
// is in hand; a project the setting names that starts no session, archived or gone, is said above the choices, the home folder in hand
func pickProject(service projectsv1connect.ProjectServiceClient) func(kit *tui.Kit, hub *cards.Hub, ask tui.Ask) tea.Cmd {
	return func(kit *tui.Kit, hub *cards.Hub, ask tui.Ask) tea.Cmd {
		hub.Busy("Reading the projects...")
		return tui.Call(hub, func() (*projectsv1.ListResponse, error) {
			return service.List(kit.Env.Ctx, &projectsv1.ListRequest{Profile: ask.Profile, Archived: true})
		}, func(listed *projectsv1.ListResponse) tea.Cmd {
			hub.Quiet()
			intro := slices.Clone(ask.Intro)
			if held := scalar(ask.Values[ask.Key]); held != "" && listed.GetActive() == "" {
				intro = append(intro, stale(listed, held))
			}
			choices := homeFirst(ask.First)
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
			return kit.PickAsked(hub, ask, title, intro, verb, choices, listed.GetActive(), func(choice tui.Choice) tea.Cmd {
				if choice.ID == "" {
					return ask.Done(map[string]string{ask.Key: "null"})
				}
				return ask.Done(map[string]string{ask.Key: strconv.Quote(choice.ID)})
			})
		})
	}
}

// Why the project the setting names starts no session, as a line above the choices: it is archived, or no project is named so any longer
func stale(listed *projectsv1.ListResponse, held string) string {
	for _, project := range listed.GetProjects() {
		if strings.EqualFold(project.GetId(), held) || strings.EqualFold(project.GetSlug(), held) ||
			strings.EqualFold(project.GetName(), held) {
			return "New sessions start in your home folder, as " + project.GetTitle() + ", the project picked, is archived."
		}
	}
	return "New sessions start in your home folder, as no project is " + held + " any longer."
}

// Choices a picker of the project lists before the projects: those the asker gives, such as what is in effect when nothing is picked, the
// one that stands for none saying it is the home folder; the home folder first when none stands for none
func homeFirst(first []tui.Choice) []tui.Choice {
	home := tui.Choice{Title: "Home folder", Detail: "New sessions start in your home folder"}
	choices := slices.Clone(first)
	at := slices.IndexFunc(choices, func(choice tui.Choice) bool { return choice.ID == "" })
	if at < 0 {
		return append([]tui.Choice{home}, choices...)
	}
	choices[at].Title, choices[at].Detail = cmp.Or(choices[at].Title, home.Title), cmp.Or(choices[at].Detail, home.Detail)
	return choices
}
