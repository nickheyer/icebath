package app

import (
	"cmp"
	"slices"
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"

	kanbanv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/kanban/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// sheet is one task's page: its About row with the task's details, what can be done with it, then the tasks it depends on and the tasks
// that depend on it, its comments, attempts, files and warnings. It reads the full task each time it comes into view and every few seconds
// while it is the top view, and shows it again after each change made to it.
type sheet struct {
	p  *page
	id string
	// Board the task is on
	board string
	read  *kanbanv1.TaskResponse
	list  *cards.List
	// entries has the page's rows, last made from the task, rows has their cells for the list, and look is the theme they were made in
	entries []entry
	rows    [][]string
	look    theme.ID
	loaded  bool
	err     error
	// Count of the reads asked, and the newest one shown, so a read that answers after a later one or after a change is dropped
	asked, heard int
}

// One row of a task's page under its heading: what it stands for, which keeps the cursor on it as the page is made again, its cells, the
// lines under the list about it, the word of its button, and what enter does on it, nothing for nil
type entry struct {
	key    string
	group  string
	cells  []string
	detail []string
	facts  []render.Fact
	verb   string
	use    func() tea.Cmd
}

// Opens the page of the task over the view in front, the task as the board showed it, with the moves learned of its status, until it is
// read whole
func (p *page) sheet(task *kanbanv1.Row) tea.Cmd {
	s := &sheet{p: p, id: task.GetId(), board: p.board,
		read: &kanbanv1.TaskResponse{Board: p.board, Task: task, Moves: p.moves[task.GetStatus()]}}
	t := p.kit.Env.Theme
	s.list = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   task.GetTitle(),
		Glyph:   t.Glyphs.Card,
		Key:     "kanban.task",
		Context: cards.HubContext,
		Shared:  []string{boardContext},
		Primary: "hub.use",
		Status:  s.status,
		Columns: []render.Column{{}, {Flex: 1}},
		// The rows made as the task was read, handed back as the very rows until a read or the look changes them
		Rows: func() [][]string {
			if s.look != p.kit.Env.Theme.ID() {
				s.remake()
			}
			return s.rows
		},
		Group: func(i int) string { return s.entries[i].group },
		Detail: func(i int) []string {
			if i < 0 || i >= len(s.entries) {
				return nil
			}
			return s.entries[i].detail
		},
		Facts: func(i int) []render.Fact {
			if i < 0 || i >= len(s.entries) {
				return nil
			}
			return s.entries[i].facts
		},
		OnFocus: func(*cards.List) tea.Cmd { return s.load(true) },
		Free: map[string]bool{"hub.edit": true, "hub.rename": true, "hub.remove": true, "hub.refresh": true, "kanban.move": true,
			"kanban.done": true, "kanban.comment": true, "kanban.assign": true, "kanban.session": true, "kanban.events": true},
		Hints: func(_ *cards.List, i int) []wm.Hint { return s.hints(i) },
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd {
				if i < 0 || i >= len(s.entries) || s.entries[i].use == nil {
					return nil
				}
				return s.entries[i].use()
			},
			"hub.edit":       func(*cards.List, int) tea.Cmd { return p.form(s.task(), s.list, nil) },
			"hub.rename":     func(*cards.List, int) tea.Cmd { return p.rename(s.task(), s.list) },
			"hub.remove":     func(*cards.List, int) tea.Cmd { return p.remove(s.task(), s.list) },
			"hub.refresh":    func(*cards.List, int) tea.Cmd { return s.load(true) },
			"kanban.move":    func(*cards.List, int) tea.Cmd { return p.move(s.id, s.list) },
			"kanban.done":    func(*cards.List, int) tea.Cmd { return p.toggle(s.id, s.list) },
			"kanban.comment": func(*cards.List, int) tea.Cmd { return p.comment(s.task(), s.list) },
			"kanban.assign":  func(*cards.List, int) tea.Cmd { return p.assign(s.task(), s.list) },
			"kanban.session": func(*cards.List, int) tea.Cmd { return p.worker(s.read) },
			"kanban.events":  func(*cards.List, int) tea.Cmd { return p.events(s.task()) },
		},
	})
	s.list.ToggleDetail()
	s.remake()
	p.sheets = append(p.sheets, s)
	// The page shows the task's board row at once, with a spinner in the hub's foot until the first full read answers.
	p.hub.Busy("Reading the task...")
	return p.hub.Push(s.list)
}

// The task as last read
func (s *sheet) task() *kanbanv1.Row {
	return s.read.GetTask()
}

// load reads the full task again and shows its current state. A failed read raises its reason as a toast when say is set, on the first
// read, and on the first failure after a good read, so the watch's reads do not repeat it. The page keeps the task's last good state.
func (s *sheet) load(say bool) tea.Cmd {
	p := s.p
	s.asked++
	at := s.asked
	request := &kanbanv1.TaskRequest{Profile: p.profile, Board: s.board, Id: s.id}
	return tui.Async(func() func() tea.Cmd {
		read, err := p.service.Task(p.kit.Env.Ctx, request)
		return func() tea.Cmd {
			if at <= s.heard {
				return nil
			}
			s.heard = at
			first, was := !s.loaded, s.err
			s.loaded, s.err = true, err
			if err != nil {
				if say || first || was == nil {
					return p.hub.Fail(tui.Reason(err))
				}
				return nil
			}
			if first {
				p.hub.Quiet()
			}
			p.taught(read)
			s.show(read)
			return nil
		}
	})
}

// Shows the task as a change left it, a read asked before the change dropped when it answers
func (s *sheet) take(read *kanbanv1.TaskResponse) {
	s.asked++
	s.heard, s.err, s.loaded = s.asked, nil, true
	s.show(read)
}

// Shows the task as it is now: its title, and its rows made again with the cursor kept on the row it was on
func (s *sheet) show(read *kanbanv1.TaskResponse) {
	held := ""
	if i := s.list.Index(); i >= 0 && i < len(s.entries) {
		held = s.entries[i].key
	}
	s.read = read
	s.remake()
	s.list.Retitle(read.GetTask().GetTitle())
	s.list.Refresh()
	if at := slices.IndexFunc(s.entries, func(e entry) bool { return e.key == held }); at >= 0 {
		s.list.Select(at)
	}
}

// remake makes the page's rows again from the last read task in the current theme. Rows that read as before, under the same headings with
// the same buttons and detail lines, stay the same slice the list has, so a read that changed none of them makes the list neither measure
// nor paint again.
func (s *sheet) remake() {
	look := s.p.kit.Env.Theme.ID()
	entries := s.made()
	if s.rows == nil || s.look != look || !slices.EqualFunc(entries, s.entries, alike) {
		s.rows = make([][]string, len(entries))
		for i, e := range entries {
			s.rows[i] = e.cells
		}
	}
	s.entries, s.look = entries, look
}

// Whether two rows of a task's page read the same: what they stand for, their heading, cells, lines under the list and button
func alike(a, b entry) bool {
	return a.key == b.key && a.group == b.group && a.verb == b.verb && (a.use == nil) == (b.use == nil) && slices.Equal(a.cells, b.cells) &&
		slices.Equal(a.detail, b.detail) && slices.Equal(a.facts, b.facts)
}

// status returns the frame's trailer: the task's column and its id.
func (s *sheet) status() string {
	return s.p.label(s.task().GetStatus()) + " · " + s.id
}

// Buttons for the row in hand, then those of the task
func (s *sheet) hints(i int) []wm.Hint {
	var hints []wm.Hint
	if i >= 0 && i < len(s.entries) && s.entries[i].use != nil {
		hints = append(hints, wm.Hint{Action: "hub.use", Label: s.entries[i].verb})
	}
	if len(s.read.GetMoves()) > 0 {
		hints = append(hints, wm.Hint{Action: "kanban.move"})
	}
	switch toggleOf(s.read.GetMoves()).GetVerb() {
	case complete:
		hints = append(hints, wm.Hint{Action: "kanban.done", Label: "done"})
	case reopen:
		hints = append(hints, wm.Hint{Action: "kanban.done", Label: "reopen"})
	}
	hints = append(hints, wm.Hint{Action: "kanban.comment"}, wm.Hint{Action: "kanban.assign"})
	if worked(s.read) != nil {
		hints = append(hints, wm.Hint{Action: "kanban.session"})
	}
	remove := "archive"
	if s.task().GetStatus() == archived {
		remove = "delete"
	}
	return append(hints, wm.Hint{Action: "kanban.events"}, wm.Hint{Action: "hub.edit", Label: "edit"},
		wm.Hint{Action: "hub.rename", Label: "rename"}, wm.Hint{Action: "hub.remove", Label: remove})
}

// The texts that are not empty, in their order
func present(texts ...string) []string {
	var out []string
	for _, text := range texts {
		if text != "" {
			out = append(out, text)
		}
	}
	return out
}

// made returns the page's rows: the About row, with the task's details and facts in its detail pane, what can be done with the task, then
// its links, comments, attempts, files and warnings under their headings.
func (s *sheet) made() []entry {
	p := s.p
	t := p.kit.Env.Theme
	does := func(key, title, about, verb string, use func() tea.Cmd) entry {
		return entry{key: key, cells: []string{title, render.Dim(about, t)}, detail: []string{about}, verb: verb, use: use}
	}
	// The details, the comments and the attempts are long text, so their rows leave it to the detail pane, which shows it in full
	entries := []entry{{key: "about", cells: []string{"About", ""}, detail: p.about(s.task()), facts: p.taskFacts(s.task(), true)}}
	if len(s.read.GetMoves()) > 0 {
		entries = append(entries, does("move", "Move", "Move to another column", "move", func() tea.Cmd { return p.move(s.id, s.list) }))
	}
	entries = append(entries,
		does("edit", "Edit", "Change the title, the details or the priority", "edit", func() tea.Cmd { return p.form(s.task(), s.list, nil) }),
		does("comment", "Comment", "Add a note to the task", "comment", func() tea.Cmd { return p.comment(s.task(), s.list) }),
		does("assign", "Assign", "Assign to a profile", "assign", func() tea.Cmd { return p.assign(s.task(), s.list) }),
		does("events", "Events", "Follow what happens to the task as it happens", "follow", func() tea.Cmd { return p.events(s.task()) }),
		does("context", "Context", "Read the context given to the task's worker", "read",
			func() tea.Cmd { return p.command("context "+s.id, s.board) }))
	if s.task().GetStarted() != nil || len(s.read.GetRuns()) > 0 {
		entries = append(entries, does("log", "Log", "Read the task's worker log", "read",
			func() tea.Cmd { return p.command("log "+s.id, s.board) }))
	}
	switch toggleOf(s.read.GetMoves()).GetVerb() {
	case complete:
		entries = append(entries, does("done", "Done", "Mark the task done", "done", func() tea.Cmd { return p.toggle(s.id, s.list) }))
	case reopen:
		entries = append(entries, does("done", "Reopen", "Move the task back to Ready", "reopen",
			func() tea.Cmd { return p.toggle(s.id, s.list) }))
	}
	if worked(s.read) != nil {
		entries = append(entries, does("session", "Session", "Open the session its worker works in", "open",
			func() tea.Cmd { return p.worker(s.read) }))
	}
	entries = append(entries, does("after", "Add after", "Add a task that starts once this one is done", "add",
		func() tea.Cmd { return p.form(nil, s.list, []string{s.id}) }))
	if s.task().GetStatus() == archived {
		entries = append(entries, does("remove", "Delete", "Permanently delete the archived task", "delete",
			func() tea.Cmd { return p.remove(s.task(), s.list) }))
	} else {
		entries = append(entries, does("remove", "Archive", "Remove the task from the board (it can be reopened)", "archive",
			func() tea.Cmd { return p.remove(s.task(), s.list) }))
	}
	for _, parent := range s.read.GetParents() {
		entries = append(entries, s.linked("Depends on", parent))
	}
	for _, child := range s.read.GetChildren() {
		entries = append(entries, s.linked("Needed by", child))
	}
	for _, comment := range s.read.GetComments() {
		head := render.Dim(strings.Join(present(comment.GetAuthor(), ago(comment.GetAt())), " · "), t)
		entries = append(entries, entry{key: "comment:" + strconv.FormatInt(comment.GetId(), 10), group: "Comments",
			cells: []string{head, ""}, detail: render.Blocks([]string{head}, strings.Split(render.Untab(comment.GetBody()), "\n"))})
	}
	for _, run := range s.read.GetRuns() {
		entries = append(entries, s.attempt(run))
	}
	for _, file := range s.read.GetAttachments() {
		about := strings.Join(present(strs.Size(float64(file.GetSize())), file.GetBy(), ago(file.GetAt())), " · ")
		entries = append(entries, entry{key: "file:" + strconv.FormatInt(file.GetId(), 10), group: "Attachments",
			cells:  []string{file.GetName(), render.Dim(about, t)},
			detail: present(file.GetName(), render.Dim(strings.Join(present(file.GetContentType(), about), " · "), t), file.GetPath())})
	}
	for i, warning := range s.read.GetWarnings() {
		entries = append(entries, s.warned(i, warning))
	}
	return entries
}

// Row of a task the task depends on or one that depends on it, which opens the page of that task
func (s *sheet) linked(group string, task *kanbanv1.Row) entry {
	p := s.p
	about := strings.Join(present(p.label(task.GetStatus()), task.GetAssignee()), " · ")
	return entry{key: group + ":" + task.GetId(), group: group, cells: []string{task.GetTitle(), render.Dim(about, p.kit.Env.Theme)},
		detail: p.about(task), facts: p.taskFacts(task, true), verb: "open", use: func() tea.Cmd { return p.sheet(task) }}
}

// Row of one attempt at the task: who ran it, how it ended and how long ago it started, with what it handed back or why it failed; one
// with a worker session opens it
func (s *sheet) attempt(run *kanbanv1.Run) entry {
	p := s.p
	t := p.kit.Env.Theme
	head := strings.Join(present(run.GetProfile(), cmp.Or(run.GetOutcome(), running), ago(run.GetStarted())), " · ")
	var notes []string
	if run.GetLane() == review {
		notes = append(notes, render.Dim("Taken to review the work.", t))
	}
	if run.GetError() != "" {
		notes = append(notes, render.Bad(run.GetError(), t))
	}
	ended := ""
	if at := timeOf(run.GetEnded()); !at.IsZero() {
		ended = render.Relative(at)
	}
	detail := render.Blocks(append([]string{render.Dim("Attempt "+strconv.FormatInt(run.GetId(), 10)+" · "+head, t)}, notes...),
		strings.Split(render.Untab(run.GetSummary()), "\n"))
	e := entry{key: "run:" + strconv.FormatInt(run.GetId(), 10), group: "Attempts",
		cells: []string{render.Dim(head, t), ""}, detail: detail,
		facts: []render.Fact{{Label: "Ended", Value: ended}}}
	if run.GetSession() != "" {
		e.verb = "session"
		e.use = func() tea.Cmd {
			return tea.Batch(p.hub.Leave(), p.kit.OpenSession(run.GetProfile(), run.GetSession()))
		}
	}
	return e
}

// Row of the warning at place i on the task, in the colour of how urgent it is, which offers what can be done of it
func (s *sheet) warned(i int, warning *kanbanv1.Warning) entry {
	t := s.p.kit.Env.Theme
	paint := render.Bad
	if warning.GetSeverity() == "warning" {
		paint = render.Warm
	}
	head := paint(strings.Join(present(warning.GetSeverity(), warning.GetTitle()), " · "), t)
	detail := []string{head}
	if warning.GetDetail() != "" {
		detail = append(detail, strs.Full(warning.GetDetail()))
	}
	for _, action := range warning.GetActions() {
		detail = append(detail, render.Dim("· "+action.GetLabel(), t))
	}
	e := entry{key: "warning:" + warning.GetKind() + ":" + strconv.Itoa(i), group: "Warnings", cells: []string{head, ""}, detail: detail}
	if len(warning.GetActions()) > 0 {
		e.verb = "act"
		e.use = func() tea.Cmd { return s.remedies(warning) }
	}
	return e
}

// Slash command of another screen a remedy names, such as /profiles or /settings, empty when it names none
func elsewhere(label string) string {
	for _, word := range strings.Fields(label) {
		if word = strings.TrimRight(word, ".,;:)"); strings.HasPrefix(word, "/") && len(word) > 1 && word != "/kanban" {
			return word
		}
	}
	return ""
}

// What can be done of a warning, picked from its actions
func (s *sheet) remedies(warning *kanbanv1.Warning) tea.Cmd {
	actions := warning.GetActions()
	choices := make([]tui.Choice, len(actions))
	for i, action := range actions {
		detail := ""
		switch {
		case action.GetCommand() != "":
			detail = "/kanban " + action.GetCommand()
		case action.GetKind() == "command" && elsewhere(action.GetLabel()) != "":
			detail = "Opens " + elsewhere(action.GetLabel())
		}
		if action.GetSuggested() {
			detail = strings.TrimSpace("Suggested. " + detail)
		}
		choices[i] = tui.Choice{ID: strconv.Itoa(i), Title: action.GetLabel(), Detail: detail}
	}
	return s.p.kit.PickFrom(s.p.hub, warning.GetTitle(), present(strs.Full(warning.GetDetail())), "Do", choices, "",
		func(choice tui.Choice) tea.Cmd {
			at, err := strconv.Atoi(choice.ID)
			if err != nil || at < 0 || at >= len(actions) {
				return nil
			}
			return s.remedy(actions[at])
		})
}

// Does an action of a warning: the screen's own reclaim, reassign and comment, words of /kanban run on the board with what they answered
// on a page, and for a remedy that lies elsewhere the screen it names, opened in place of this one, or where to go said when it names none
func (s *sheet) remedy(action *kanbanv1.Action) tea.Cmd {
	p := s.p
	switch action.GetKind() {
	case "reclaim":
		return s.reclaim()
	case "reassign":
		return p.assign(s.task(), s.list)
	case "comment":
		return p.comment(s.task(), s.list)
	}
	if action.GetCommand() != "" {
		return p.command(action.GetCommand(), s.board)
	}
	if slash := elsewhere(action.GetLabel()); slash != "" {
		if opened, ok := p.kit.Slash(slash); ok {
			return tea.Batch(p.hub.Leave(), opened)
		}
	}
	return p.hub.Say(action.GetLabel(), cards.NoteInfo)
}

// Stops the worker that holds the task and puts it back to start again, after the question
func (s *sheet) reclaim() tea.Cmd {
	p := s.p
	task := s.task()
	s.list.Confirm(cards.Question{Text: "Reclaim " + task.GetTitle() + "? Its worker stops, and the task waits to start again.", Verb: "Reclaim"},
		func() tea.Cmd {
			p.hub.Busy("Saving...")
			return tui.Call(p.hub, func() (*kanbanv1.CommandResponse, error) {
				return p.service.Command(p.kit.Env.Ctx, &kanbanv1.CommandRequest{Profile: p.profile, Board: s.board,
					Words: "reclaim " + task.GetId(), Session: p.chat})
			}, func(ran *kanbanv1.CommandResponse) tea.Cmd {
				said := strs.Full(ran.GetOutput())
				note := p.hub.Done(cmp.Or(said, "Reclaimed "+task.GetTitle()+"."))
				if !ran.GetOk() {
					note = p.hub.Fail(cmp.Or(said, task.GetTitle()+" was not reclaimed."))
				}
				return tea.Batch(note, p.load(nil), s.load(false))
			})
		})
	return p.hub.PopTo(s.list)
}
