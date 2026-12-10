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
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// sheet manages the detail view for a single task, refreshing periodically while visible.
type sheet struct {
	p  *page
	id string
	// Board slug containing the task.
	board string
	read  *kanbanv1.TaskResponse
	list  *cards.List
	// Cached sheet entries, table rows, and theme ID.
	entries []entry
	rows    [][]string
	look    theme.ID
	loaded  bool
	err     error
	// Request counter and latest applied sequence to drop stale responses.
	asked, heard int
}

// entry represents one actionable or informational row in the task sheet.
type entry struct {
	key    string
	group  string
	cells  []string
	detail []string
	facts  []render.Fact
	verb   string
	use    func() tea.Cmd
}

// sheet opens the task detail sheet using cached row data while loading full task details.
func (p *page) sheet(task *kanbanv1.Row) tea.Cmd {
	s := &sheet{p: p, id: task.GetId(), board: p.board,
		read: &kanbanv1.TaskResponse{Board: p.board, Task: task, Moves: p.moves[task.GetStatus()]}}
	t := p.kit.Env.Theme
	s.list = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   plain(task.GetTitle()),
		Glyph:   t.Glyphs.Card,
		Key:     "kanban.task",
		Context: cards.HubContext,
		Shared:  []string{boardContext},
		Primary: "hub.use",
		Status:  s.status,
		Columns: []render.Column{{}, {Flex: 1}},
		// Return cached rows until a refresh or theme change alters them.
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
	// Display cached summary immediately while fetching full details.
	p.hub.Busy("Loading task...")
	return p.hub.Push(s.list)
}

// task returns the most recently loaded task row.
func (s *sheet) task() *kanbanv1.Row {
	return s.read.GetTask()
}

// load fetches full task details; say forces error toasts, while background polls report only the first failure.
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
					return p.hub.Fail(lang.Reason(err))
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

// take applies an updated task response immediately and invalidates prior in-flight reads.
func (s *sheet) take(read *kanbanv1.TaskResponse) {
	s.asked++
	s.heard, s.err, s.loaded = s.asked, nil, true
	s.show(read)
}

// show updates the sheet title and rows while preserving row selection.
func (s *sheet) show(read *kanbanv1.TaskResponse) {
	held := ""
	if i := s.list.Index(); i >= 0 && i < len(s.entries) {
		held = s.entries[i].key
	}
	s.read = read
	s.remake()
	s.list.Retitle(plain(read.GetTask().GetTitle()))
	s.list.Refresh()
	if at := slices.IndexFunc(s.entries, func(e entry) bool { return e.key == held }); at >= 0 {
		s.list.Select(at)
	}
}

// remake rebuilds sheet rows only when entries or theme actually change.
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

// alike reports whether two sheet entries have identical rendered content and actions.
func alike(a, b entry) bool {
	return a.key == b.key && a.group == b.group && a.verb == b.verb && (a.use == nil) == (b.use == nil) && slices.Equal(a.cells, b.cells) &&
		slices.Equal(a.detail, b.detail) && slices.Equal(a.facts, b.facts)
}

// status formats the sheet footer with the task column and ID.
func (s *sheet) status() string {
	return s.p.label(s.task().GetStatus()) + " · " + plain(s.id)
}

// hints returns key hints for the selected row followed by task actions.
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

// present filters out empty strings while preserving order.
func present(texts ...string) []string {
	var out []string
	for _, text := range texts {
		if text != "" {
			out = append(out, text)
		}
	}
	return out
}

// made builds all sheet entries: overview, actions, dependencies, comments, runs, attachments, and warnings.
func (s *sheet) made() []entry {
	p := s.p
	t := p.kit.Env.Theme
	does := func(key, title, about, verb string, use func() tea.Cmd) entry {
		return entry{key: key, cells: []string{title, render.Dim(about, t)}, detail: []string{about}, verb: verb, use: use}
	}
	// Show only headers in list rows for long-form entries; full content renders in the detail pane.
	entries := []entry{{key: "about", cells: []string{"About", ""}, detail: p.about(s.task()), facts: p.taskFacts(s.task(), true)}}
	if len(s.read.GetMoves()) > 0 {
		entries = append(entries, does("move", "Move", "Move to another column", "move", func() tea.Cmd { return p.move(s.id, s.list) }))
	}
	entries = append(entries,
		does("edit", "Edit", "Change the title, the details or the priority", "edit", func() tea.Cmd { return p.form(s.task(), s.list, nil) }),
		does("comment", "Comment", "Add a note to the task", "comment", func() tea.Cmd { return p.comment(s.task(), s.list) }),
		does("assign", "Assign", "Assign to a profile", "assign", func() tea.Cmd { return p.assign(s.task(), s.list) }),
		does("events", "Events", "Stream live task events", "follow", func() tea.Cmd { return p.events(s.task()) }),
		does("context", "Context", "View context provided to the worker", "read",
			func() tea.Cmd { return p.command("context "+s.id, s.board) }))
	if s.task().GetStarted() != nil || len(s.read.GetRuns()) > 0 {
		entries = append(entries, does("log", "Log", "View the task's worker log", "read",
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
		entries = append(entries, does("session", "Session", "Open the worker's session", "open",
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
	// Sanitize all user and worker text fields before display.
	for _, comment := range s.read.GetComments() {
		head := render.Dim(strings.Join(present(plain(comment.GetAuthor()), ago(comment.GetAt())), " · "), t)
		entries = append(entries, entry{key: "comment:" + strconv.FormatInt(comment.GetId(), 10), group: "Comments",
			cells: []string{head, ""}, detail: render.Blocks([]string{head}, strings.Split(render.Untab(drawable(comment.GetBody())), "\n"))})
	}
	for _, run := range s.read.GetRuns() {
		entries = append(entries, s.attempt(run))
	}
	for _, file := range s.read.GetAttachments() {
		about := strings.Join(present(strs.Size(float64(file.GetSize())), plain(file.GetBy()), ago(file.GetAt())), " · ")
		entries = append(entries, entry{key: "file:" + strconv.FormatInt(file.GetId(), 10), group: "Attachments",
			cells: []string{plain(file.GetName()), render.Dim(about, t)},
			detail: present(plain(file.GetName()), render.Dim(strings.Join(present(plain(file.GetContentType()), about), " · "), t),
				plain(file.GetPath()))})
	}
	for i, warning := range s.read.GetWarnings() {
		entries = append(entries, s.warned(i, warning))
	}
	return entries
}

// linked builds a navigable row for a parent or child dependency task.
func (s *sheet) linked(group string, task *kanbanv1.Row) entry {
	p := s.p
	about := strings.Join(present(p.label(task.GetStatus()), plain(task.GetAssignee())), " · ")
	return entry{key: group + ":" + task.GetId(), group: group, cells: []string{plain(task.GetTitle()), render.Dim(about, p.kit.Env.Theme)},
		detail: p.about(task), facts: p.taskFacts(task, true), verb: "open", use: func() tea.Cmd { return p.sheet(task) }}
}

// attempt builds a sheet entry for a worker run, linking to its session if present.
func (s *sheet) attempt(run *kanbanv1.Run) entry {
	p := s.p
	t := p.kit.Env.Theme
	head := strings.Join(present(plain(run.GetProfile()), plain(cmp.Or(run.GetOutcome(), running)), ago(run.GetStarted())), " · ")
	var notes []string
	if run.GetLane() == review {
		notes = append(notes, render.Dim("Claimed from review.", t))
	}
	if run.GetError() != "" {
		notes = append(notes, render.Bad(drawable(run.GetError()), t))
	}
	ended := ""
	if at := timeOf(run.GetEnded()); !at.IsZero() {
		ended = strs.Relative(at)
	}
	detail := render.Blocks(append([]string{render.Dim("Attempt "+strconv.FormatInt(run.GetId(), 10)+" · "+head, t)}, notes...),
		strings.Split(render.Untab(drawable(run.GetSummary())), "\n"))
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

// warned builds a severity-colored sheet entry for a diagnostic warning and its remedies.
func (s *sheet) warned(i int, warning *kanbanv1.Warning) entry {
	t := s.p.kit.Env.Theme
	paint := render.Bad
	if warning.GetSeverity() == "warning" {
		paint = render.Warm
	}
	head := paint(strings.Join(present(plain(warning.GetSeverity()), plain(warning.GetTitle())), " · "), t)
	detail := []string{head}
	if warning.GetDetail() != "" {
		detail = append(detail, strs.Full(drawable(warning.GetDetail())))
	}
	for _, action := range warning.GetActions() {
		detail = append(detail, render.Dim("· "+plain(action.GetLabel()), t))
	}
	e := entry{key: "warning:" + warning.GetKind() + ":" + strconv.Itoa(i), group: "Warnings", cells: []string{head, ""}, detail: detail}
	if len(warning.GetActions()) > 0 {
		e.verb = "act"
		e.use = func() tea.Cmd { return s.remedies(warning) }
	}
	return e
}

// elsewhere extracts a non-kanban slash command mentioned in a remedy label.
func elsewhere(label string) string {
	for _, word := range strings.Fields(label) {
		if word = strings.TrimRight(word, ".,;:)"); strings.HasPrefix(word, "/") && len(word) > 1 && word != "/kanban" {
			return word
		}
	}
	return ""
}

// remedyChoices builds sanitized picker choices for warning remedy actions.
func remedyChoices(actions []*kanbanv1.Action) []tui.Choice {
	choices := make([]tui.Choice, len(actions))
	for i, action := range actions {
		detail := ""
		switch {
		case action.GetCommand() != "":
			detail = "/kanban " + plain(action.GetCommand())
		case action.GetKind() == "command" && elsewhere(action.GetLabel()) != "":
			detail = "Opens " + plain(elsewhere(action.GetLabel()))
		}
		if action.GetSuggested() {
			detail = strings.TrimSpace("Suggested. " + detail)
		}
		choices[i] = tui.Choice{ID: strconv.Itoa(i), Title: plain(action.GetLabel()), Detail: detail}
	}
	return choices
}

// remedies opens a picker to run one of a warning's suggested actions.
func (s *sheet) remedies(warning *kanbanv1.Warning) tea.Cmd {
	actions := warning.GetActions()
	return s.p.kit.PickFrom(s.p.hub, plain(warning.GetTitle()), present(strs.Full(drawable(warning.GetDetail()))), "Do", remedyChoices(actions), "",
		func(choice tui.Choice) tea.Cmd {
			at, err := strconv.Atoi(choice.ID)
			if err != nil || at < 0 || at >= len(actions) {
				return nil
			}
			return s.remedy(actions[at])
		})
}

// remedy executes a warning action (reclaim, reassign, comment, command, screen navigation, or info note).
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

// reclaiming builds the confirmation prompt for stopping a worker and reclaiming its task.
func reclaiming(task *kanbanv1.Row) cards.Question {
	return cards.Question{Text: "Reclaim " + plain(task.GetTitle()) + "? The running worker will stop and the task will return to ready.", Verb: "Reclaim"}
}

// reclaim confirms, stops any running worker, and returns the task to the queue.
func (s *sheet) reclaim() tea.Cmd {
	p := s.p
	task := s.task()
	s.list.Confirm(reclaiming(task),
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
