package app

import (
	"cmp"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/app/known"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/runner"
	kanbanv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/kanban/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Board every folder of boards has, which can't be removed
const defaultBoard = "default"

// waitsOn lists what a blocked task may wait on, by the kind the board keeps.
// A task may wait on nothing named.
var waitsOn = []cards.Choice{{Value: "needs_input", Label: "Input", Meaning: "A user's answer"},
	{Value: "dependency", Label: "Dependency", Meaning: "Another task"},
	{Value: "capability", Label: "Capability", Meaning: "An agent able to do it"},
	{Value: "transient", Label: "Retry", Meaning: "A failure that may pass"}}

// Reasoning efforts a new task's worker may run at, the profile's own first, each named as the settings name it
func efforts() []cards.Choice {
	var choices []cards.Choice
	for _, option := range provider.EffortChoices() {
		choices = append(choices, cards.Choice{Value: option.Value, Label: option.Title})
	}
	return choices
}

// When a wake time as typed falls: a time such as 2026-12-01T09:00:00Z, or a length from now such as 2h or 3d. The zero time for none,
// false for text that is neither or a time gone by
func wakeOf(text string) (time.Time, bool) {
	text = strings.TrimSpace(text)
	if text == "" {
		return time.Time{}, true
	}
	if at, err := time.Parse(time.RFC3339, text); err == nil {
		return at, at.After(time.Now())
	}
	if length, ok := runner.Interval(text); ok {
		return time.Now().Add(length), true
	}
	return time.Time{}, false
}

// What is wrong with a wake time as typed, empty for one to come or none
func wake(value string) string {
	if _, ok := wakeOf(value); !ok {
		return "A wake time is a time to come in RFC 3339, or a length from now in m, h or d."
	}
	return ""
}

// Asks first along the bottom of the list when a worker runs the task now, as the change stops it, then makes the change
func (p *page) stopping(task *kanbanv1.Row, on *cards.List, verb string, change func() tea.Cmd) tea.Cmd {
	if task.GetStatus() != running || !task.GetLive() {
		return change()
	}
	on.Confirm(cards.Question{Text: "A worker is running " + task.GetTitle() + " now, and it stops once the task moves on.", Verb: verb}, change)
	return p.hub.PopTo(on)
}

// Moves the task to a column it can go to now. It is read whole first, so only the moves it can make are offered, and a move that keeps
// more than the move itself asks for it
func (p *page) move(id string, on *cards.List) tea.Cmd {
	return p.read(id, func(read *kanbanv1.TaskResponse) tea.Cmd {
		task, moves := read.GetTask(), read.GetMoves()
		if len(moves) == 0 {
			return p.hub.Fail(task.GetTitle() + " can't move from " + p.label(task.GetStatus()) + ".")
		}
		choices := make([]tui.Choice, len(moves))
		for i, move := range moves {
			choices[i] = tui.Choice{ID: move.GetVerb(), Title: p.label(move.GetTo()), Detail: move.GetAbout()}
		}
		return p.kit.Pick(p.hub, "Move "+task.GetTitle()+" to", "Move", choices, "", func(choice tui.Choice) tea.Cmd {
			at := slices.IndexFunc(moves, func(move *kanbanv1.Move) bool { return move.GetVerb() == choice.ID })
			if at < 0 {
				return nil
			}
			move := moves[at]
			// Said of the column the task landed in, which the board may choose over the one asked, such as todo for a block while a
			// parent is open. A task the helper model writes up in the background stays in triage until it is written
			said := func(changed *kanbanv1.TaskResponse) string {
				switch now := changed.GetTask(); {
				case now.GetStatus() == task.GetStatus() && move.GetVerb() == specify:
					return "Writing up " + task.GetTitle() + ". It moves automatically when done."
				case now.GetStatus() == task.GetStatus():
					return task.GetTitle() + " stays in " + p.label(now.GetStatus()) + "."
				case now.GetStatus() == scheduled && now.GetUntil() != nil:
					return "Moved " + task.GetTitle() + " to " + p.label(scheduled) + ", waking " + render.Relative(timeOf(now.GetUntil())) + "."
				default:
					return "Moved " + task.GetTitle() + " to " + p.label(now.GetStatus()) + "."
				}
			}
			return p.moving(task, move, said, on)
		})
	})
}

// Fields a move asks before it is made, none for one made at once: why, for the moves that keep a reason, with when a scheduled task wakes
// and what a blocked one waits on. What was done, for a completion, whether the move or the done key makes it, and the summary of a review
// asked for. What a review sends back for, and what an unblocked task waited for, each kept as a comment its worker reads
func (p *page) asks(move *kanbanv1.Move) []cards.Field {
	why := cards.Field{ID: "reason", Label: "Why"}
	switch move.GetVerb() {
	case block:
		return []cards.Field{why, {ID: "kind", Label: "Waits on", Kind: cards.FieldChoice, Choices: waitsOn, Unset: true}}
	case schedule:
		return []cards.Field{why, {ID: "until", Label: "Until", Check: wake}}
	case complete:
		return []cards.Field{{ID: "reason", Label: "Resolution"}}
	case requestReview:
		return []cards.Field{{ID: "reason", Label: "Summary"}}
	case reopenReview:
		return []cards.Field{{ID: "reason", Label: "Changes"}}
	case unblock:
		return []cards.Field{{ID: "reason", Label: "Answer"}}
	}
	if move.GetAsks() {
		return []cards.Field{why}
	}
	return nil
}

// Makes the move of the task, after a form of what the move asks when it asks anything
func (p *page) moving(task *kanbanv1.Row, move *kanbanv1.Move, said func(changed *kanbanv1.TaskResponse) string, on *cards.List) tea.Cmd {
	request := &kanbanv1.MoveRequest{Profile: p.profile, Board: p.board, Id: task.GetId(), Verb: move.GetVerb()}
	fields := p.asks(move)
	if len(fields) == 0 {
		return p.moved(task, request, said, on)
	}
	to := p.label(move.GetTo())
	var form *cards.Form
	form = cards.NewForm(p.kit.Env, cards.FormSpec{
		Title:  to,
		Intro:  []string{strs.Full(move.GetAbout())},
		Fields: fields,
		Submit: to,
		Pick:   p.choose,
		Done: func(_ *cards.Form, values map[string]string) tea.Cmd {
			request.Reason, request.Kind = strings.TrimSpace(values["reason"]), values["kind"]
			if at, _ := wakeOf(values["until"]); !at.IsZero() {
				request.Until = timestamppb.New(at)
			}
			// The form goes at once, so a second send finds none
			return tea.Batch(p.hub.Close(form), p.moved(task, request, said, on))
		},
	})
	return p.hub.Push(form)
}

// Makes the move the request names, asking first when it stops a worker
func (p *page) moved(task *kanbanv1.Row, request *kanbanv1.MoveRequest, said func(changed *kanbanv1.TaskResponse) string,
	on *cards.List) tea.Cmd {
	return p.stopping(task, on, "Move", func() tea.Cmd {
		return p.change(on, "Saving...", func() (*kanbanv1.TaskResponse, error) {
			return p.service.Move(p.kit.Env.Ctx, request)
		}, said)
	})
}

// Marks the task done, or reopens a done or archived one, as its moves allow
func (p *page) toggle(id string, on *cards.List) tea.Cmd {
	return p.read(id, func(read *kanbanv1.TaskResponse) tea.Cmd {
		task := read.GetTask()
		switch move := toggleOf(read.GetMoves()); move.GetVerb() {
		case complete:
			return p.moving(task, move, saying("Completed "+task.GetTitle()+"."), on)
		case reopen:
			return p.moving(task, move, saying("Reopened "+task.GetTitle()+"."), on)
		}
		return p.hub.Fail(task.GetTitle() + " can't be marked done from " + p.label(task.GetStatus()) + ". " +
			p.kit.Env.Keys.Display("kanban.move") + " shows where it can go.")
	})
}

// Asks for a comment and adds it to the task
func (p *page) comment(task *kanbanv1.Row, on *cards.List) tea.Cmd {
	field := cards.Field{ID: "comment", Label: "Comment", Help: "Kept on the task for its worker and whoever reads it"}
	return p.kit.Ask(p.hub, task.GetTitle(), field, "Comment", func(text string) tea.Cmd {
		return p.change(on, "Saving...", func() (*kanbanv1.TaskResponse, error) {
			return p.service.Comment(p.kit.Env.Ctx, &kanbanv1.CommentRequest{Profile: p.profile, Board: p.board, Id: task.GetId(), Text: text})
		}, saying("Added a comment to "+task.GetTitle()+"."))
	})
}

// Profiles a task can be given to, the one it names kept when it is no longer among them
func (p *page) assignees(current string) []string {
	names := slices.Clone(p.view.GetAssignees())
	if current != "" && !slices.Contains(names, current) {
		names = append(names, current)
	}
	return names
}

// linking returns every project a new task may join, the board's own first, archived or not.
func (p *page) linking() []cards.Choice {
	var choices []cards.Choice
	if own := p.view.GetProject(); own != "" {
		choices = append(choices, cards.Choice{Value: own, Label: p.bound()})
	}
	for _, place := range p.view.GetProjects() {
		if place.GetId() != p.view.GetProject() {
			choices = append(choices, cards.Choice{Value: place.GetId(), Label: place.GetTitle()})
		}
	}
	return choices
}

// Title of the project the board shown is bound to, archived ones too, its id when the project is gone. Empty for none
func (p *page) bound() string {
	return cmp.Or(p.view.GetProjectTitle(), p.view.GetProject())
}

// Picks the profile the task goes to. The empty key takes the task off every profile, so it waits for one. The worker of a running task
// is stopped first, after the question, and the profile it has already is left as it is
func (p *page) assign(task *kanbanv1.Row, on *cards.List) tea.Cmd {
	var choices []tui.Choice
	for _, name := range p.assignees(task.GetAssignee()) {
		choices = append(choices, tui.Choice{ID: name, Title: name})
	}
	// to is the profile the task goes to, empty for none
	give := func(to string) tea.Cmd {
		stop := task.GetStatus() == running
		if !stop && to == task.GetAssignee() {
			return nil
		}
		told, goes := task.GetTitle()+" now goes to "+to+".", "goes to "+to
		if to == "" {
			told, goes = task.GetTitle()+" is unassigned.", "is unassigned"
		}
		save := func() tea.Cmd {
			return p.change(on, "Saving...", func() (*kanbanv1.TaskResponse, error) {
				return p.service.Assign(p.kit.Env.Ctx, &kanbanv1.AssignRequest{Profile: p.profile, Board: p.board, Id: task.GetId(),
					Assignee: to, Reclaim: stop})
			}, saying(told))
		}
		if !stop {
			return save()
		}
		question := task.GetTitle() + " is running with no worker holding it. It is put back, and " + goes + "."
		if task.GetLive() {
			question = "A worker is running " + task.GetTitle() + " now. It is stopped, and the task " + goes + "."
		}
		on.Confirm(cards.Question{Text: question, Verb: "Assign"}, save)
		return p.hub.PopTo(on)
	}
	ask := tui.Ask{Empty: func() tea.Cmd { return give("") }}
	return p.kit.PickAsked(p.hub, ask, "Assign "+task.GetTitle(), nil, "Assign", choices, task.GetAssignee(), func(choice tui.Choice) tea.Cmd {
		return give(choice.ID)
	})
}

// Opens a long list of choices of a form's field in a picker, the one chosen kept in the field
func (p *page) choose(f *cards.Form, field cards.Field) tea.Cmd {
	choices := make([]tui.Choice, len(field.Choices))
	for i, choice := range field.Choices {
		choices[i] = tui.Choice{ID: choice.Value, Title: choice.Label}
	}
	return p.kit.Pick(p.hub, field.Label, "Choose", choices, f.Values()[field.ID], func(choice tui.Choice) tea.Cmd {
		return f.Commit(field.ID, choice.ID)
	})
}

// What is wrong with a priority as typed, empty for a whole number or none
func whole(value string) string {
	if text := strings.TrimSpace(value); text != "" {
		if _, err := strconv.Atoi(text); err != nil {
			return "a whole number"
		}
	}
	return ""
}

// The form of a new task, or of the task given: its title, details and priority, and for a new one who takes it, the tasks it waits on,
// the skills it loads, the effort it runs at, whether it waits in triage for a write-up first and the project it is linked to while there
// are projects. The tasks given as those it waits on are filled in. It takes no second send while the board has not answered, and stays
// open with what was typed when the board refused
func (p *page) form(task *kanbanv1.Row, on *cards.List, after []string) tea.Cmd {
	if task != nil {
		return p.formOf(task, on, after, nil)
	}
	// A new task picks from the profile's skills, which are read off the UI loop first.
	p.hub.Busy("Reading the skills...")
	return tui.Async(func() func() tea.Cmd {
		skills := known.Skills(p.kit.Env.Ctx, p.skills, p.profile)
		return func() tea.Cmd {
			p.hub.Quiet()
			return p.formOf(task, on, after, skills)
		}
	})
}

// formOf is the form of form, a new task's skills picked from those given.
func (p *page) formOf(task *kanbanv1.Row, on *cards.List, after []string, skills []cards.Choice) tea.Cmd {
	creating := task == nil
	if creating {
		task = &kanbanv1.Row{}
	}
	fields := []cards.Field{
		{ID: "title", Label: "Title", Value: task.GetTitle(), Required: true},
		{ID: "body", Label: "Details", Value: task.GetBody(), Help: "What done looks like, links, anything the worker needs"},
		{ID: "priority", Label: "Priority", Kind: cards.FieldNumber, Value: strconv.Itoa(int(task.GetPriority())),
			Help: "Tasks with a higher number go first", Check: whole},
		{ID: "writable", Label: "Writable folders", Kind: cards.FieldList, Value: cards.ItemsValue(task.GetWritable()), Path: cards.PathFolder,
			More: true, Adding: "Add a folder", Help: "Folders the worker may write to."},
	}
	if creating {
		var people []cards.Choice
		for _, name := range p.assignees("") {
			people = append(people, cards.Choice{Value: name, Label: name})
		}
		// The board's tasks it may wait on, shown by title.
		var tasks []cards.Choice
		for _, row := range p.rows {
			tasks = append(tasks, cards.Choice{Value: row.GetId(), Label: row.GetTitle(), Meaning: row.GetStatus()})
		}
		fields = append(fields,
			cards.Field{ID: "assignee", Label: "Assignee", Kind: cards.FieldChoice, Choices: people, Unset: true,
				Help: "Profile that picks the task up"},
			cards.Field{ID: "parents", Label: "Depends on", Kind: cards.FieldList, Value: cards.ItemsValue(after), Choices: tasks,
				More: len(after) == 0, Help: "Tasks it waits on. It starts once they are done."},
			cards.Field{ID: "skills", Label: "Skills", Kind: cards.FieldList, Choices: skills, More: true, Adding: "Add a skill",
				Help: "Skills for the worker to load"},
			cards.Field{ID: "effort", Label: "Effort", Kind: cards.FieldChoice, Choices: efforts(), Unset: true, More: true,
				Help: "How hard the worker's model thinks"},
			cards.Field{ID: "triage", Label: "Spec first", Kind: cards.FieldBool, Value: "false", More: true,
				Help: "Park it in triage so a helper model writes it up first"})
		if len(p.view.GetProjects()) > 0 || p.view.GetProject() != "" {
			fields = append(fields, cards.Field{ID: "project", Label: "Project", Kind: cards.FieldChoice, Value: p.view.GetProject(),
				Choices: p.linking(), Unset: true, More: true,
				Help: "The task's project. The worker uses a worktree in the project's repository, or the project's main folder"})
		}
	}
	title, submit := "Edit "+task.GetTitle(), "Save"
	if creating {
		title, submit = "New task", "Add task"
	}
	form := cards.NewForm(p.kit.Env, cards.FormSpec{
		Title:  title,
		Fields: fields,
		Submit: submit,
		Pick:   p.choose,
		Done: func(f *cards.Form, values map[string]string) tea.Cmd {
			name, body := strings.TrimSpace(values["title"]), strings.TrimSpace(values["body"])
			typed := strings.TrimSpace(values["priority"])
			rank, _ := strconv.Atoi(cmp.Or(typed, "0"))
			if creating {
				// The service links a task sent with no project to the board's project, so an emptied one is sent as none
				project := values["project"]
				if project == "" && p.view.GetProject() != "" {
					project = "none"
				}
				request := &kanbanv1.SaveRequest{Profile: p.profile, Board: p.board, Title: proto.String(name), Assignee: values["assignee"],
					Parents: cards.ItemsOf(values["parents"]), Skills: cards.ItemsOf(values["skills"]), Effort: values["effort"],
					Triage: values["triage"] == "true", Session: p.chat, Project: project,
					Writable: &kanbanv1.Folders{Folders: cards.ItemsOf(values["writable"])}}
				if body != "" {
					request.Body = proto.String(body)
				}
				if typed != "" {
					request.Priority = proto.Int32(int32(rank))
				}
				return p.sent(f, on, func() (*kanbanv1.TaskResponse, error) {
					return p.service.Save(p.kit.Env.Ctx, request)
				}, saying("Added "+name+"."))
			}
			request := &kanbanv1.SaveRequest{Profile: p.profile, Board: p.board, Id: task.GetId()}
			if name != task.GetTitle() {
				request.Title = proto.String(name)
			}
			if body != strings.TrimSpace(task.GetBody()) {
				request.Body = proto.String(body)
			}
			if rank != int(task.GetPriority()) {
				request.Priority = proto.Int32(int32(rank))
			}
			if folders := cards.ItemsOf(values["writable"]); !slices.Equal(folders, task.GetWritable()) {
				request.Writable = &kanbanv1.Folders{Folders: folders}
			}
			if request.Title == nil && request.Body == nil && request.Priority == nil && request.Writable == nil {
				return p.hub.PopTo(on)
			}
			return p.sent(f, on, func() (*kanbanv1.TaskResponse, error) {
				return p.service.Save(p.kit.Env.Ctx, request)
			}, saying("Saved "+name+"."))
		},
	})
	return p.hub.Push(form)
}

// Asks the task's new title and gives it to the task
func (p *page) rename(task *kanbanv1.Row, on *cards.List) tea.Cmd {
	field := cards.Field{Label: "Title", Value: task.GetTitle(), Select: true, Help: "One line naming the work"}
	return p.kit.Ask(p.hub, "Rename "+task.GetTitle(), field, "Rename", func(title string) tea.Cmd {
		if title == strings.TrimSpace(task.GetTitle()) {
			return nil
		}
		return p.change(on, "Saving...", func() (*kanbanv1.TaskResponse, error) {
			return p.service.Save(p.kit.Env.Ctx, &kanbanv1.SaveRequest{Profile: p.profile, Board: p.board, Id: task.GetId(),
				Title: proto.String(title)})
		}, saying("Saved "+title+"."))
	})
}

// Archives the task after the question, or deletes an archived one for good, its page closing with it
func (p *page) remove(task *kanbanv1.Row, on *cards.List) tea.Cmd {
	gone := task.GetStatus() == archived
	question := cards.Question{Text: "Archive the task " + task.GetTitle() + "?", Verb: "Archive"}
	busy, said := "Archiving...", "Archived "+task.GetTitle()+"."
	switch {
	case gone:
		question = cards.Question{Text: "Delete " + task.GetTitle() + "?", Verb: "Delete", Deletes: true}
		busy, said = "Deleting...", "Deleted "+task.GetTitle()+"."
	case task.GetStatus() == running && task.GetLive():
		question.Text += " The worker running it stops."
	}
	on.Confirm(question, func() tea.Cmd {
		p.hub.Busy(busy)
		return tui.Call(p.hub, func() (*kanbanv1.RemoveResponse, error) {
			return p.service.Remove(p.kit.Env.Ctx, &kanbanv1.RemoveRequest{Profile: p.profile, Board: p.board, Id: task.GetId(), Delete: gone})
		}, func(removed *kanbanv1.RemoveResponse) tea.Cmd {
			cmds := []tea.Cmd{p.hub.Done(told(said, removed.GetMessage())), p.load(nil)}
			for _, s := range p.shown() {
				switch {
				case s.id != task.GetId():
				case gone:
					cmds = append(cmds, p.hub.Close(s.list))
				default:
					cmds = append(cmds, s.load(false))
				}
			}
			return tea.Batch(cmds...)
		})
	})
	return p.hub.PopTo(on)
}

// Opens the session the newest worker of the task worked in, read whole first
func (p *page) session(id string) tea.Cmd {
	return p.read(id, p.worker)
}

// Newest run of the task that has a worker session, nil for none
func worked(read *kanbanv1.TaskResponse) *kanbanv1.Run {
	var newest *kanbanv1.Run
	for _, run := range read.GetRuns() {
		if run.GetSession() != "" && (newest == nil || !timeOf(run.GetStarted()).Before(timeOf(newest.GetStarted()))) {
			newest = run
		}
	}
	return newest
}

// Opens the session of the task's newest worker in a window of its own, on the profile that ran it
func (p *page) worker(read *kanbanv1.TaskResponse) tea.Cmd {
	run := worked(read)
	if run == nil {
		return p.hub.Fail("No worker of " + read.GetTask().GetTitle() + " has a session yet.")
	}
	return tea.Batch(p.hub.Leave(), p.kit.OpenSession(run.GetProfile(), run.GetSession()))
}

// How many tasks each column holds, in board order, the columns holding none left out. Empty for none
func (p *page) tally(counts map[string]int32) string {
	var parts []string
	seen := map[string]bool{}
	for _, column := range p.view.GetColumns() {
		seen[column.GetKey()] = true
		if n := counts[column.GetKey()]; n > 0 {
			parts = append(parts, p.label(column.GetKey())+" "+strconv.Itoa(int(n)))
		}
	}
	for _, status := range slices.Sorted(maps.Keys(counts)) {
		if n := counts[status]; n > 0 && !seen[status] {
			parts = append(parts, p.label(status)+" "+strconv.Itoa(int(n)))
		}
	}
	return strings.Join(parts, " · ")
}

// The page of the boards of this computer: the board shown marked, enter showing the board in hand, and a board made, changed, archived,
// brought back or deleted for good from it
type shelf struct {
	p    *page
	list *cards.List
	// Every board as last read, the archived ones after the others, whether the archived ones show, and the boards the page lists of them
	boards   []*kanbanv1.Board
	archived bool
	shown    []*kanbanv1.Board
	// Count of the times the boards listed changed, the board the board's page showed when the rows were last made, which they mark, and the
	// rows as last made
	gen    int
	marked string
	table  table
	loaded bool
	err    error
	// The note along the bottom says the boards are being read, which it stops saying once they are
	reading bool
	// Projects not archived a board can be bound to, as last read
	projects []*kanbanv1.Project
	// Count of the reads asked, and the newest one shown, so a read that answers after a later one is dropped
	asked, heard int
}

// Opens the page of the boards over the board, the one shown in hand
func (p *page) boards() tea.Cmd {
	t := p.kit.Env.Theme
	s := &shelf{p: p}
	s.list = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   "Boards",
		Glyph:   t.Glyphs.Card,
		Key:     "kanban.boards",
		Context: cards.HubContext,
		Shared:  []string{boardContext},
		Primary: "hub.use",
		Columns: []render.Column{{}, {Flex: 1}, {Max: 24}, {Right: true}},
		Yield:   []int{2},
		// The rows are made again only once the boards listed, the board shown or the look changed
		Rows: func() [][]string {
			if s.marked != p.board {
				s.marked = p.board
				s.gen++
			}
			return s.table.of(s.gen, p.kit.Env.Theme.ID(), false, func() [][]string {
				rows := [][]string{{"", "+ new board", "", ""}}
				for _, board := range s.shown {
					rows = append(rows, s.cells(board))
				}
				return rows
			})
		},
		Group: func(i int) string {
			switch board := s.board(i); {
			case board == nil:
				return ""
			case board.GetArchived():
				return "Archived"
			}
			return "Boards"
		},
		Detail: func(i int) []string { return s.detail(i) },
		Status: s.status,
		Banner: s.banner,
		Free:   map[string]bool{"hub.add": true, "hub.refresh": true, "kanban.archived": true},
		Hints:  func(_ *cards.List, i int) []wm.Hint { return s.hints(i) },
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd {
				board := s.board(i)
				switch {
				case i == 0:
					return s.form(nil)
				case board == nil:
					return nil
				case board.GetArchived():
					return s.restore(board)
				}
				return s.use(board)
			},
			"hub.add": func(*cards.List, int) tea.Cmd { return s.form(nil) },
			"hub.edit": s.with(func(board *kanbanv1.Board) tea.Cmd {
				if board.GetArchived() {
					return nil
				}
				return s.form(board)
			}),
			"hub.remove": s.with(s.remove),
			"hub.refresh": func(*cards.List, int) tea.Cmd {
				p.hub.Busy("Reading the boards...")
				s.reading = true
				return s.load()
			},
			"kanban.archived": func(_ *cards.List, i int) tea.Cmd {
				held := s.board(i).GetSlug()
				s.archived = !s.archived
				s.sift()
				s.refresh(held)
				return nil
			},
		},
	})
	s.list.ToggleDetail()
	p.hub.Busy("Reading the boards...")
	s.reading = true
	return tea.Batch(p.hub.Push(s.list), s.load())
}

// Picks the boards the page lists, once the boards were read or the archived ones shown or hidden: those not archived, then the archived
// ones while they show
func (s *shelf) sift() {
	s.shown = s.boards
	if !s.archived {
		s.shown = slices.DeleteFunc(slices.Clone(s.boards), func(board *kanbanv1.Board) bool { return board.GetArchived() })
	}
	s.gen++
}

// Board of row i, nil for the row that makes a new one and for no row
func (s *shelf) board(i int) *kanbanv1.Board {
	if i < 1 || i > len(s.shown) {
		return nil
	}
	return s.shown[i-1]
}

// Shows the boards again with the cursor on the board of the slug, where it is listed
func (s *shelf) refresh(held string) {
	s.list.Refresh()
	if kept := slices.IndexFunc(s.shown, func(board *kanbanv1.Board) bool { return board.GetSlug() == held }); kept >= 0 {
		s.list.Select(kept + 1)
	}
}

// Action on the board of the row in hand, nothing on the row that makes a new one or on no row
func (s *shelf) with(do func(board *kanbanv1.Board) tea.Cmd) func(*cards.List, int) tea.Cmd {
	return func(_ *cards.List, i int) tea.Cmd {
		if board := s.board(i); board != nil {
			return do(board)
		}
		return nil
	}
}

// Board of the slug as last read, nil for none
func (s *shelf) find(slug string) *kanbanv1.Board {
	if at := slices.IndexFunc(s.boards, func(board *kanbanv1.Board) bool { return board.GetSlug() == slug }); at >= 0 {
		return s.boards[at]
	}
	return nil
}

// Reads every board again, archived ones too, so a short name an archived board holds is known as one. The cursor kept on the board it
// was on, and on the board shown at the first read
func (s *shelf) load() tea.Cmd {
	p := s.p
	s.asked++
	at := s.asked
	request := &kanbanv1.BoardsRequest{Profile: p.profile, Archived: true}
	return tui.Async(func() func() tea.Cmd {
		listed, err := p.service.Boards(p.kit.Env.Ctx, request)
		return func() tea.Cmd {
			if at <= s.heard {
				return nil
			}
			s.heard = at
			held := p.board
			if s.loaded {
				held = s.board(s.list.Index()).GetSlug()
			}
			if s.reading {
				s.reading = false
				p.hub.Quiet()
			}
			s.loaded, s.err = true, err
			if err == nil {
				s.projects = listed.GetProjects()
				s.boards = slices.Clone(listed.GetBoards())
				slices.SortStableFunc(s.boards, func(a, b *kanbanv1.Board) int {
					switch {
					case a.GetArchived() == b.GetArchived():
						return 0
					case a.GetArchived():
						return 1
					}
					return -1
				})
				s.sift()
			}
			s.refresh(held)
			return nil
		}
	})
}

// Cells of a board's row: the mark of the board shown, its icon and name, its slug with the project it is bound to, and how many tasks it
// holds
func (s *shelf) cells(board *kanbanv1.Board) []string {
	p := s.p
	t := p.kit.Env.Theme
	name := strings.TrimSpace(board.GetIcon() + " " + cmp.Or(board.GetName(), board.GetSlug()))
	tasks := strs.Count(int(board.GetTotal()), "task")
	if board.GetArchived() {
		name, tasks = render.Dim(name, t), ""
	}
	slug := board.GetSlug()
	if board.GetProject() != "" {
		slug += " · project " + cmp.Or(board.GetProjectTitle(), board.GetProject())
	}
	return []string{p.kit.Mark(true, board.GetSlug() == p.board), name, render.Dim(slug, t), render.Dim(tasks, t)}
}

// Lines under the list about the board of row i: its name and slug, what it is for, whether it is archived or the one in use, the
// repository of its worktree tasks, the project its new tasks are linked to, its color and how many tasks each column holds
func (s *shelf) detail(i int) []string {
	p := s.p
	t := p.kit.Env.Theme
	board := s.board(i)
	if board == nil {
		if i == 0 {
			return []string{"Make a board and show it."}
		}
		return nil
	}
	field := func(label, value string) string { return render.Dim(label+": ", t) + value }
	name := strings.TrimSpace(board.GetIcon() + " " + cmp.Or(board.GetName(), board.GetSlug()))
	lines := []string{render.Heading(name, t) + "  " + render.Dim(board.GetSlug(), t)}
	if description := strings.TrimSpace(board.GetDescription()); description != "" {
		lines = append(lines, description)
	}
	switch {
	case board.GetArchived():
		lines = append(lines, render.Warm("Archived: "+p.kit.Env.Keys.Display("hub.use")+" brings it back with its tasks.", t))
	case board.GetCurrent():
		lines = append(lines, render.Dim("The board in use where none is named.", t))
	}
	if board.GetWorkdir() != "" {
		lines = append(lines, field("Repository", board.GetWorkdir()))
	}
	if board.GetProject() != "" {
		lines = append(lines, field("Project", cmp.Or(board.GetProjectTitle(), board.GetProject())))
	}
	if board.GetColor() != "" {
		lines = append(lines, field("Color", board.GetColor()))
	}
	if tally := p.tally(board.GetCounts()); tally != "" {
		lines = append(lines, field("Tasks", tally))
	}
	return lines
}

// Trailer of the boards: how many are listed, and whether archived ones are among them
func (s *shelf) status() string {
	if !s.loaded {
		return ""
	}
	text := strs.Count(len(s.shown), "board")
	if s.archived {
		text += " · archived shown"
	}
	return text
}

// Line above the rows while the boards could not be read
func (s *shelf) banner() string {
	if s.err == nil {
		return ""
	}
	return render.Warm("The boards could not be read. "+strs.Full(tui.Reason(s.err)), s.p.kit.Env.Theme)
}

// Buttons for the row in hand, then those of the page
func (s *shelf) hints(i int) []wm.Hint {
	archived := wm.Hint{Action: "kanban.archived"}
	board := s.board(i)
	switch {
	case i == 0:
		return []wm.Hint{{Action: "hub.use", Label: "make"}, archived}
	case board == nil:
		return []wm.Hint{{Action: "hub.add", Label: "new board"}, archived}
	case board.GetArchived():
		return []wm.Hint{{Action: "hub.use", Label: "restore"}, {Action: "hub.remove", Label: "delete"}, archived}
	}
	hints := []wm.Hint{{Action: "hub.use", Label: "show"}, {Action: "hub.edit", Label: "edit"}}
	if board.GetSlug() != defaultBoard {
		hints = append(hints, wm.Hint{Action: "hub.remove", Label: "archive"})
	}
	return append(hints, wm.Hint{Action: "hub.add", Label: "new board"}, archived)
}

// Shows the board, made the one in use where none is named, and closes the page of the boards
func (s *shelf) use(board *kanbanv1.Board) tea.Cmd {
	p := s.p
	name := cmp.Or(board.GetName(), board.GetSlug())
	p.hub.Busy("Saving...")
	return tui.Call(p.hub, func() (*kanbanv1.BoardsResponse, error) {
		return p.service.UseBoard(p.kit.Env.Ctx, &kanbanv1.UseBoardRequest{Profile: p.profile, Slug: board.GetSlug()})
	}, func(used *kanbanv1.BoardsResponse) tea.Cmd {
		p.board = cmp.Or(used.GetCurrent(), board.GetSlug())
		return tea.Batch(p.hub.PopTo(p.list), p.hub.Done(told("Showing the board "+name+".", used.GetMessage())), p.load(nil))
	})
}

// Brings the archived board back with its tasks, after the question
func (s *shelf) restore(board *kanbanv1.Board) tea.Cmd {
	p := s.p
	name := cmp.Or(board.GetName(), board.GetSlug())
	s.list.Confirm(cards.Question{Text: "Bring the board " + name + " back with its tasks?", Verb: "Restore"}, func() tea.Cmd {
		p.hub.Busy("Saving...")
		return tui.Call(p.hub, func() (*kanbanv1.BoardsResponse, error) {
			return p.service.SaveBoard(p.kit.Env.Ctx, &kanbanv1.SaveBoardRequest{Profile: p.profile, Slug: board.GetSlug(), Create: true})
		}, func(saved *kanbanv1.BoardsResponse) tea.Cmd {
			return tea.Batch(p.hub.Done(told("Brought back the board "+name+".", saved.GetMessage())), s.load())
		})
	})
	return p.hub.PopTo(s.list)
}

// Archives the board after the question, or deletes an archived one for good. The board shown, once gone, gives way to the board in use
func (s *shelf) remove(board *kanbanv1.Board) tea.Cmd {
	p := s.p
	name := cmp.Or(board.GetName(), board.GetSlug())
	gone := board.GetArchived()
	question := cards.Question{Text: "Archive the board " + name + "? Its tasks go with it, and it can be brought back.", Verb: "Archive"}
	busy, said := "Archiving...", "Archived the board "+name+"."
	if gone {
		question = cards.Question{Text: "Delete the board " + name + " for good? Its tasks, files and logs go with it.", Verb: "Delete",
			Deletes: true}
		busy, said = "Deleting...", "Deleted the board "+name+"."
	}
	s.list.Confirm(question, func() tea.Cmd {
		p.hub.Busy(busy)
		return tui.Call(p.hub, func() (*kanbanv1.BoardsResponse, error) {
			return p.service.RemoveBoard(p.kit.Env.Ctx, &kanbanv1.RemoveBoardRequest{Profile: p.profile, Slug: board.GetSlug(), Delete: gone})
		}, func(removed *kanbanv1.BoardsResponse) tea.Cmd {
			if p.board == board.GetSlug() {
				p.board = removed.GetCurrent()
			}
			return tea.Batch(p.hub.Done(told(said, removed.GetMessage())), s.load(), p.load(nil))
		})
	})
	return p.hub.PopTo(s.list)
}

// The form of a new board, or of the board given: the short name of a new one, its name, and behind more what it is for, its icon, its
// color, the repository its worktree tasks are made in and the project its new tasks are linked to. A new board is shown once made, and a
// short name an archived board has brings that board back. It takes no second send while the board has not answered, and stays open with
// what was typed when refused
func (s *shelf) form(board *kanbanv1.Board) tea.Cmd {
	p := s.p
	creating := board == nil
	if creating {
		board = &kanbanv1.Board{}
	}
	var fields []cards.Field
	if creating {
		fields = append(fields, cards.Field{ID: "slug", Label: "Short name", Required: true,
			Help: "Letters, digits and dashes, used in commands"})
	}
	fields = append(fields,
		cards.Field{ID: "name", Label: "Name", Value: board.GetName()},
		cards.Field{ID: "description", Label: "Description", Value: board.GetDescription(), More: true},
		cards.Field{ID: "icon", Label: "Icon", Value: board.GetIcon(), More: true, Help: "An emoji or one character shown before its name"},
		cards.Field{ID: "color", Label: "Color", Value: board.GetColor(), More: true, Help: "A hex color"},
		cards.Field{ID: "workdir", Label: "Repository", Value: board.GetWorkdir(), Path: cards.PathFolder, More: true,
			Help: "Repository its worktree tasks are made in"},
		cards.Field{ID: "writable", Label: "Writable folders", Kind: cards.FieldList, Value: cards.ItemsValue(board.GetWritable()),
			Path: cards.PathFolder, More: true, Adding: "Add a folder", Help: "Folders its tasks may write to."})
	if len(s.projects) > 0 || board.GetProject() != "" {
		var places []cards.Choice
		for _, place := range s.projects {
			places = append(places, cards.Choice{Value: place.GetId(), Label: place.GetTitle()})
		}
		// A project archived or gone since the board was bound to it is shown as the board names it, until another is chosen
		if own := board.GetProject(); own != "" && !slices.ContainsFunc(s.projects, func(place *kanbanv1.Project) bool {
			return place.GetId() == own
		}) {
			places = append(places, cards.Choice{Value: own, Label: cmp.Or(board.GetProjectTitle(), own)})
		}
		fields = append(fields, cards.Field{ID: "project", Label: "Project", Kind: cards.FieldChoice, Choices: places,
			Value: board.GetProject(), Unset: true, More: true, Help: "New tasks on the board are linked to it"})
	}
	title, submit := "Edit "+cmp.Or(board.GetName(), board.GetSlug()), "Save"
	if creating {
		title, submit = "New board", "Create board"
	}
	form := cards.NewForm(p.kit.Env, cards.FormSpec{
		Title:  title,
		Fields: fields,
		Submit: submit,
		Done: func(f *cards.Form, values map[string]string) tea.Cmd {
			slug := cmp.Or(board.GetSlug(), strings.ToLower(strings.TrimSpace(values["slug"])))
			request := &kanbanv1.SaveBoardRequest{Profile: p.profile, Slug: slug, Create: creating, Use: creating}
			for _, change := range []struct {
				to  **string
				id  string
				was string
			}{{&request.Name, "name", board.GetName()}, {&request.Description, "description", board.GetDescription()},
				{&request.Icon, "icon", board.GetIcon()}, {&request.Color, "color", board.GetColor()},
				{&request.Workdir, "workdir", board.GetWorkdir()}, {&request.Project, "project", board.GetProject()}} {
				if value := strings.TrimSpace(values[change.id]); value != change.was {
					*change.to = proto.String(value)
				}
			}
			if folders := cards.ItemsOf(values["writable"]); !slices.Equal(folders, board.GetWritable()) {
				request.Writable = &kanbanv1.Folders{Folders: folders}
			}
			name := cmp.Or(strings.TrimSpace(values["name"]), board.GetName(), slug)
			said := "Saved the board " + name + "."
			switch known := s.find(slug); {
			case !creating:
				if request.Name == nil && request.Description == nil && request.Icon == nil && request.Color == nil && request.Workdir == nil &&
					request.Project == nil && request.Writable == nil {
					return p.hub.PopTo(s.list)
				}
			case known != nil && !known.GetArchived():
				return p.hub.Fail("There is a board " + slug + " already. Pick it from the list, or give the new one another short name.")
			case known != nil:
				said = "Brought back the board " + cmp.Or(strings.TrimSpace(values["name"]), known.GetName(), slug) + "."
			default:
				said = "Created the board " + name + "."
			}
			f.SetBusy(true)
			p.hub.Busy("Saving...")
			return tui.Async(func() func() tea.Cmd {
				saved, err := p.service.SaveBoard(p.kit.Env.Ctx, request)
				return func() tea.Cmd {
					f.SetBusy(false)
					if err != nil {
						return p.hub.Fail(tui.Reason(err))
					}
					done := p.hub.Done(told(said, saved.GetMessage()))
					if !creating {
						return tea.Batch(p.hub.PopTo(s.list), done, s.load(), p.load(nil))
					}
					p.board = cmp.Or(saved.GetCurrent(), slug)
					return tea.Batch(p.hub.PopTo(p.list), done, p.load(nil))
				}
			})
		},
	})
	return p.hub.Push(form)
}
