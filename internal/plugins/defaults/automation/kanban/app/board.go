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
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Board slug present in every boards folder, which can't be removed
const defaultBoard = "default"

// waitsOn lists what a blocked task may wait on, by the kind the board keeps.
// A task may wait on nothing named.
var waitsOn = []cards.Choice{{Value: "needs_input", Label: "Input", Meaning: "A user's answer"},
	{Value: "dependency", Label: "Dependency", Meaning: "Another task"},
	{Value: "capability", Label: "Capability", Meaning: "An agent able to do it"},
	{Value: "transient", Label: "Retry", Meaning: "A failure that may pass"}}

// Reasoning efforts a new task's worker may run at, least first, with the titles the settings use. Leaving the field unset keeps the
// profile's own effort
func efforts() []cards.Choice {
	var choices []cards.Choice
	for _, option := range provider.EffortChoices() {
		choices = append(choices, cards.Choice{Value: option.Value, Label: option.Title})
	}
	return choices
}

// When a typed wake time falls: a time such as 2026-12-01T09:00:00Z, or a length from now such as 2h or 3d. The zero time when the text
// is blank, and false for text that is neither or for a past time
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

// Problem with a typed wake time. Empty when the text is a future time, a delay or blank
func wake(value string) string {
	if _, ok := wakeOf(value); !ok {
		return "Enter a future RFC 3339 timestamp or a delay such as 30m, 2h or 3d."
	}
	return ""
}

// Asks first along the bottom of the list when a live worker runs the task, because the change stops that worker, then makes the change
func (p *page) stopping(task *kanbanv1.Row, on *cards.List, verb string, change func() tea.Cmd) tea.Cmd {
	if task.GetStatus() != running || !task.GetLive() {
		return change()
	}
	on.Confirm(cards.Question{Text: "Moving " + plain(task.GetTitle()) + " will stop its running worker.", Verb: verb}, change)
	return p.hub.PopTo(on)
}

// moveChoices returns a choice for each move a task can make: the column it goes to, with what the board says the move does as the detail,
// safe to draw
func (p *page) moveChoices(moves []*kanbanv1.Move) []tui.Choice {
	choices := make([]tui.Choice, len(moves))
	for i, move := range moves {
		choices[i] = tui.Choice{ID: move.GetVerb(), Title: p.label(move.GetTo()), Detail: drawable(move.GetAbout())}
	}
	return choices
}

// Moves the task to a column it can go to now. The full task is read first, so only the moves it can make are offered, and a move that
// keeps more than the move itself asks for it
func (p *page) move(id string, on *cards.List) tea.Cmd {
	return p.read(id, func(read *kanbanv1.TaskResponse) tea.Cmd {
		task, moves := read.GetTask(), read.GetMoves()
		if len(moves) == 0 {
			return p.hub.Fail(task.GetTitle() + " can't move from " + p.label(task.GetStatus()) + ".")
		}
		return p.kit.Pick(p.hub, "Move "+plain(task.GetTitle())+" to", "Move", p.moveChoices(moves), "", func(choice tui.Choice) tea.Cmd {
			at := slices.IndexFunc(moves, func(move *kanbanv1.Move) bool { return move.GetVerb() == choice.ID })
			if at < 0 {
				return nil
			}
			move := moves[at]
			// Outcome text reports the column the task landed in, which the board may pick instead of the asked column, for example the to-do
			// column for a block while a parent is open. A task the helper model writes up in the background stays in triage until it is
			// written
			said := func(changed *kanbanv1.TaskResponse) string {
				switch now := changed.GetTask(); {
				case now.GetStatus() == task.GetStatus() && move.GetVerb() == specify:
					return "Writing up " + task.GetTitle() + ". It moves automatically when done."
				case now.GetStatus() == task.GetStatus():
					return task.GetTitle() + " stays in " + p.label(now.GetStatus()) + "."
				case now.GetStatus() == scheduled && now.GetUntil() != nil:
					return "Moved " + task.GetTitle() + " to " + p.label(scheduled) + ", waking " + strs.Relative(timeOf(now.GetUntil())) + "."
				default:
					return "Moved " + task.GetTitle() + " to " + p.label(now.GetStatus()) + "."
				}
			}
			return p.moving(task, move, said, on)
		})
	})
}

// Form fields a move needs before it is made. A move made at once has no form. A block asks why and what the task waits on, a schedule
// asks why and when the task wakes, and any other move that keeps a reason asks why. A completion asks for the resolution, whether the move
// or the done key makes it, and a review request asks for a summary. A sent-back review asks for the changes and an unblock asks for the
// answer. Both are kept as comments the worker reads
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

// Makes the task's move, after a form for the fields the move asks when it asks anything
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
		Intro:  []string{strs.Full(drawable(move.GetAbout()))},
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

// Marks the task done, or reopens a done or archived task, whichever its moves allow
func (p *page) toggle(id string, on *cards.List) tea.Cmd {
	return p.read(id, func(read *kanbanv1.TaskResponse) tea.Cmd {
		task := read.GetTask()
		switch move := toggleOf(read.GetMoves()); move.GetVerb() {
		case complete:
			return p.moving(task, move, saying("Completed "+task.GetTitle()+"."), on)
		case reopen:
			return p.moving(task, move, saying("Reopened "+task.GetTitle()+"."), on)
		}
		return p.hub.Fail(task.GetTitle() + " can't be marked done from " + p.label(task.GetStatus()) + ". Move shows where it can go.")
	})
}

// Asks for a comment and adds it to the task
func (p *page) comment(task *kanbanv1.Row, on *cards.List) tea.Cmd {
	field := cards.Field{ID: "comment", Label: "Comment", Help: "Kept on the task for its worker and whoever reads it"}
	return p.kit.Ask(p.hub, plain(task.GetTitle()), field, "Comment", func(text string) tea.Cmd {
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

// linking returns every project new tasks may join, the board's own project first, archived or not.
func (p *page) linking() []cards.Choice {
	var choices []cards.Choice
	if own := p.view.GetProject(); own != "" {
		choices = append(choices, cards.Choice{Value: own, Label: p.bound()})
	}
	for _, place := range p.view.GetProjects() {
		if place.GetId() != p.view.GetProject() {
			choices = append(choices, cards.Choice{Value: place.GetId(), Label: plain(place.GetTitle())})
		}
	}
	return choices
}

// Title for the shown board's bound project, even an archived project, or its id when the project is gone, safe to draw on one line. Empty
// when the board has no project
func (p *page) bound() string {
	return plain(cmp.Or(p.view.GetProjectTitle(), p.view.GetProject()))
}

// Picks the profile the task goes to. The empty key takes the task off every profile, so it waits for one. A running task's worker is
// stopped first, after the question, even when the task keeps the profile it already has
func (p *page) assign(task *kanbanv1.Row, on *cards.List) tea.Cmd {
	// to is the profile the task goes to, empty to unassign it
	give := func(to string) tea.Cmd {
		stop := task.GetStatus() == running
		if !stop && to == task.GetAssignee() {
			return nil
		}
		told := task.GetTitle() + " now goes to " + to + "."
		if to == "" {
			told = task.GetTitle() + " is unassigned."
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
		on.Confirm(handing(task, to), save)
		return p.hub.PopTo(on)
	}
	ask := tui.Ask{Empty: func() tea.Cmd { return give("") }}
	return p.kit.PickAsked(p.hub, ask, "Assign "+plain(task.GetTitle()), nil, "Assign", p.people(task.GetAssignee()), task.GetAssignee(),
		func(choice tui.Choice) tea.Cmd {
			return give(choice.ID)
		})
}

// people returns a choice for each profile a task can be given to, the one it names kept, each name safe to draw
func (p *page) people(current string) []tui.Choice {
	var choices []tui.Choice
	for _, name := range p.assignees(current) {
		choices = append(choices, tui.Choice{ID: name, Title: plain(name)})
	}
	return choices
}

// handing is the question asked along the bottom of the list before a running task goes to the profile to, or to none for an empty to,
// which stops its worker or puts it back
func handing(task *kanbanv1.Row, to string) cards.Question {
	title, goes := plain(task.GetTitle()), "goes to "+plain(to)
	if to == "" {
		goes = "is unassigned"
	}
	question := title + " is running with no worker holding it. It is put back, and " + goes + "."
	if task.GetLive() {
		question = "A worker is running " + title + " now. It is stopped, and the task " + goes + "."
	}
	return cards.Question{Text: question, Verb: "Assign"}
}

// Opens the choices for a form field in a picker and commits the chosen value to the field
func (p *page) choose(f *cards.Form, field cards.Field) tea.Cmd {
	choices := make([]tui.Choice, len(field.Choices))
	for i, choice := range field.Choices {
		choices[i] = tui.Choice{ID: choice.Value, Title: choice.Label}
	}
	return p.kit.Pick(p.hub, field.Label, "Choose", choices, f.Values()[field.ID], func(choice tui.Choice) tea.Cmd {
		return f.Commit(field.ID, choice.ID)
	})
}

// whole returns a priority field's problem when its text is neither empty nor a whole number.
func whole(value string) string {
	if text := strings.TrimSpace(value); text != "" {
		if _, err := strconv.Atoi(text); err != nil {
			return "not a whole number"
		}
	}
	return ""
}

// Task form for a new task or the given task: its title, details, priority and writable folders, and for a new task the assignee, the
// tasks it waits on, the skills it loads, the effort it runs at, whether it waits in triage for a write-up first, and the project it is
// linked to while there are projects. The tasks given in after are filled in as its dependencies. The form refuses a second send until
// the board answers, and stays open with the typed values when the board refuses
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
	fields := p.taskFields(task, creating, after, skills)
	title, submit := "Edit "+plain(task.GetTitle()), "Save"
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
			request := edited(task, values)
			request.Profile, request.Board = p.profile, p.board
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

// taskFields returns the fields of a task's form, of a new task's when creating: its title, details, priority and writable folders, and
// for a new task the assignee, the tasks it waits on with after filled in, the skills it loads picked from those given, the effort, the
// write-up first and the project while there are projects. A field opens with the task's stored text made safe to draw, a field the user
// leaves as it opened changes nothing (edited), and every choice and every item outside the choices reads safe to draw, while the values
// the form sends stay as they are stored
func (p *page) taskFields(task *kanbanv1.Row, creating bool, after []string, skills []cards.Choice) []cards.Field {
	fields := []cards.Field{
		{ID: "title", Label: "Title", Value: plain(task.GetTitle()), Required: true},
		{ID: "body", Label: "Details", Value: drawable(task.GetBody()), Help: "What done looks like, links, anything the worker needs"},
		{ID: "priority", Label: "Priority", Kind: cards.FieldNumber, Value: strconv.Itoa(int(task.GetPriority())),
			Help: "Tasks with a higher number go first", Check: whole},
		{ID: "writable", Label: "Writable folders", Kind: cards.FieldList, Value: cards.ItemsValue(task.GetWritable()), Path: cards.PathFolder,
			Says: plain, More: true, Adding: "Add a folder", Help: "Folders the worker may write to."},
	}
	if !creating {
		return fields
	}
	var people []cards.Choice
	for _, name := range p.assignees("") {
		people = append(people, cards.Choice{Value: name, Label: plain(name)})
	}
	// The board's tasks it may wait on, shown by title.
	var tasks []cards.Choice
	for _, row := range p.rows {
		tasks = append(tasks, cards.Choice{Value: row.GetId(), Label: plain(row.GetTitle()), Meaning: plain(row.GetStatus())})
	}
	fields = append(fields,
		cards.Field{ID: "assignee", Label: "Assignee", Kind: cards.FieldChoice, Choices: people, Unset: true, Says: plain,
			Help: "Profile that picks the task up"},
		cards.Field{ID: "parents", Label: "Depends on", Kind: cards.FieldList, Value: cards.ItemsValue(after), Choices: tasks, Says: plain,
			More: len(after) == 0, Help: "Tasks it waits on. It starts once they are done."},
		cards.Field{ID: "skills", Label: "Skills", Kind: cards.FieldList, Choices: safeChoices(skills), Says: plain, More: true,
			Adding: "Add a skill", Help: "Skills for the worker to load"},
		cards.Field{ID: "effort", Label: "Effort", Kind: cards.FieldChoice, Choices: efforts(), Unset: true, More: true,
			Help: "How hard the worker's model thinks"},
		cards.Field{ID: "triage", Label: "Spec first", Kind: cards.FieldBool, Value: "false", More: true,
			Help: "Park it in triage so a helper model writes it up first"})
	if len(p.view.GetProjects()) > 0 || p.view.GetProject() != "" {
		fields = append(fields, cards.Field{ID: "project", Label: "Project", Kind: cards.FieldChoice, Value: p.view.GetProject(),
			Choices: p.linking(), Unset: true, Says: plain, More: true,
			Help: "The task's project. The worker uses a worktree in the project's repository, or the project's main folder"})
	}
	return fields
}

// edited returns the save request from the values of the form of a task that exists, with only what the user changed: the title, the
// details, the priority and the writable folders. A title or details left as the form opened them, safe to draw, change nothing, so a task
// never changes only because the form showed it
func edited(task *kanbanv1.Row, values map[string]string) *kanbanv1.SaveRequest {
	name, body := strings.TrimSpace(values["title"]), strings.TrimSpace(values["body"])
	rank, _ := strconv.Atoi(cmp.Or(strings.TrimSpace(values["priority"]), "0"))
	request := &kanbanv1.SaveRequest{Id: task.GetId()}
	if name != plain(task.GetTitle()) {
		request.Title = proto.String(name)
	}
	if body != strings.TrimSpace(drawable(task.GetBody())) {
		request.Body = proto.String(body)
	}
	if rank != int(task.GetPriority()) {
		request.Priority = proto.Int32(int32(rank))
	}
	if folders := cards.ItemsOf(values["writable"]); !slices.Equal(folders, task.GetWritable()) {
		request.Writable = &kanbanv1.Folders{Folders: folders}
	}
	return request
}

// Asks the task's new title and gives it to the task. The title opens safe to draw, and a title left as it opened changes nothing
func (p *page) rename(task *kanbanv1.Row, on *cards.List) tea.Cmd {
	shown := plain(task.GetTitle())
	field := cards.Field{Label: "Title", Value: shown, Select: true, Help: "One line naming the work"}
	return p.kit.Ask(p.hub, "Rename "+shown, field, "Rename", func(title string) tea.Cmd {
		if title == shown {
			return nil
		}
		return p.change(on, "Saving...", func() (*kanbanv1.TaskResponse, error) {
			return p.service.Save(p.kit.Env.Ctx, &kanbanv1.SaveRequest{Profile: p.profile, Board: p.board, Id: task.GetId(),
				Title: proto.String(title)})
		}, saying("Saved "+title+"."))
	})
}

// removing is the question asked along the bottom of the list before the task is archived, or before an archived task is deleted for good
func removing(task *kanbanv1.Row) cards.Question {
	title := plain(task.GetTitle())
	question := cards.Question{Text: "Archive the task " + title + "?", Verb: "Archive"}
	switch {
	case task.GetStatus() == archived:
		question = cards.Question{Text: "Delete " + title + "?", Verb: "Delete", Deletes: true}
	case task.GetStatus() == running && task.GetLive():
		question.Text += " The worker running it stops."
	}
	return question
}

// Archives the task after the question, or deletes an archived task for good and closes its open page
func (p *page) remove(task *kanbanv1.Row, on *cards.List) tea.Cmd {
	gone := task.GetStatus() == archived
	busy, said := "Archiving...", "Archived "+task.GetTitle()+"."
	if gone {
		busy, said = "Deleting...", "Deleted "+task.GetTitle()+"."
	}
	on.Confirm(removing(task), func() tea.Cmd {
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

// Reads the full task, then opens the session its newest worker worked in
func (p *page) session(id string) tea.Cmd {
	return p.read(id, p.worker)
}

// Run with a worker session that started last, nil when no run has a session
func worked(read *kanbanv1.TaskResponse) *kanbanv1.Run {
	var newest *kanbanv1.Run
	for _, run := range read.GetRuns() {
		if run.GetSession() != "" && (newest == nil || !timeOf(run.GetStarted()).Before(timeOf(newest.GetStarted()))) {
			newest = run
		}
	}
	return newest
}

// Opens the newest worker's session in its own window, on the profile that ran it
func (p *page) worker(read *kanbanv1.TaskResponse) tea.Cmd {
	run := worked(read)
	if run == nil {
		return p.hub.Fail("No worker for " + read.GetTask().GetTitle() + " has a session yet.")
	}
	return tea.Batch(p.hub.Leave(), p.kit.OpenSession(run.GetProfile(), run.GetSession()))
}

// How many tasks each column has, in board order and then any other status by name, leaving out empty ones. Empty when no task is counted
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

// Boards page for this computer: it marks the board shown, enter shows the selected board, and boards are made, changed, archived,
// brought back or deleted for good from it
type shelf struct {
	p    *page
	list *cards.List
	// Every board as last read with archived boards after the rest, whether archived boards show, and the boards the page lists from them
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

// Opens the boards page over the board, with the shown board selected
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
		Columns: []render.Column{{}, {Flex: 1, Rank: render.Stays}, {Rank: -1}, {Right: true}},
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
		Facts:  func(i int) []render.Fact { return s.facts(i) },
		Status: s.status,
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

// Picks the boards the page lists, once the boards were read or archived boards were shown or hidden: boards not archived, then archived
// boards while they show
func (s *shelf) sift() {
	s.shown = s.boards
	if !s.archived {
		s.shown = slices.DeleteFunc(slices.Clone(s.boards), func(board *kanbanv1.Board) bool { return board.GetArchived() })
	}
	s.gen++
}

// Board on row i. Nil on the row that makes a new board and when no row is selected
func (s *shelf) board(i int) *kanbanv1.Board {
	if i < 1 || i > len(s.shown) {
		return nil
	}
	return s.shown[i-1]
}

// Shows the boards again with the cursor on the board with the given slug, where it is listed
func (s *shelf) refresh(held string) {
	s.list.Refresh()
	if kept := slices.IndexFunc(s.shown, func(board *kanbanv1.Board) bool { return board.GetSlug() == held }); kept >= 0 {
		s.list.Select(kept + 1)
	}
}

// Action on the selected row's board, which does nothing on the row that makes a new board or when no row is selected
func (s *shelf) with(do func(board *kanbanv1.Board) tea.Cmd) func(*cards.List, int) tea.Cmd {
	return func(_ *cards.List, i int) tea.Cmd {
		if board := s.board(i); board != nil {
			return do(board)
		}
		return nil
	}
}

// Board with the given slug as last read, nil when no board has it
func (s *shelf) find(slug string) *kanbanv1.Board {
	if at := slices.IndexFunc(s.boards, func(board *kanbanv1.Board) bool { return board.GetSlug() == slug }); at >= 0 {
		return s.boards[at]
	}
	return nil
}

// load reads every board again, archived boards too, so an archived board's short name is known as taken. The cursor stays on its
// board, and starts on the shown board at the first read. A failed read raises its reason once as a toast.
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
			if err != nil {
				return p.hub.Fail(lang.Reason(err))
			}
			return nil
		}
	})
}

// Cells for a board row: a mark on the board shown, the icon and name, the slug and bound project, and the task count
func (s *shelf) cells(board *kanbanv1.Board) []string {
	p := s.p
	t := p.kit.Env.Theme
	name := titled(board)
	tasks := strs.Count(int(board.GetTotal()), "task")
	if board.GetArchived() {
		name, tasks = render.Dim(name, t), ""
	}
	slug := plain(board.GetSlug())
	if board.GetProject() != "" {
		slug += " · project " + plain(cmp.Or(board.GetProjectTitle(), board.GetProject()))
	}
	return []string{p.kit.Mark(true, board.GetSlug() == p.board), name, render.Dim(slug, t), render.Dim(tasks, t)}
}

// titled returns a board's icon and name, or its slug when it has no name, safe to draw on one line
func titled(board *kanbanv1.Board) string {
	return strings.TrimSpace(plain(board.GetIcon()) + " " + plain(cmp.Or(board.GetName(), board.GetSlug())))
}

// named returns a board's name, or its slug when it has no name, safe to draw on one line
func named(board *kanbanv1.Board) string {
	return plain(cmp.Or(board.GetName(), board.GetSlug()))
}

// detail returns the lines under the list about the board of row i: its name and slug, what it is for, and whether it is archived or the
// one in use. Its facts follow.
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
	lines := []string{render.Heading(titled(board), t) + render.Dim(" · "+plain(board.GetSlug()), t)}
	if description := strings.TrimSpace(drawable(board.GetDescription())); description != "" {
		lines = append(lines, description)
	}
	switch {
	case board.GetArchived():
		lines = append(lines, render.Warm("Archived. Restoring it brings back its tasks too.", t))
	case board.GetCurrent():
		lines = append(lines, render.Dim("The board in use where none is named.", t))
	}
	return lines
}

// facts returns row i's board as labeled values: the repository its worktree tasks use, the project it links new tasks to, its color and
// the task count in each column.
func (s *shelf) facts(i int) []render.Fact {
	board := s.board(i)
	if board == nil {
		return nil
	}
	project := ""
	if board.GetProject() != "" {
		project = plain(cmp.Or(board.GetProjectTitle(), board.GetProject()))
	}
	return []render.Fact{{Label: "Repository", Value: plain(board.GetWorkdir())}, {Label: "Project", Value: project},
		{Label: "Color", Value: plain(board.GetColor())}, {Label: "Tasks", Value: s.p.tally(board.GetCounts())}}
}

// Boards page trailer: how many boards are listed, and whether archived boards are shown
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

// Buttons for the selected row, then the page buttons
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

// Shows the board, makes it the board in use where none is named, and closes the boards page
func (s *shelf) use(board *kanbanv1.Board) tea.Cmd {
	p := s.p
	name := named(board)
	p.hub.Busy("Saving...")
	return tui.Call(p.hub, func() (*kanbanv1.BoardsResponse, error) {
		return p.service.UseBoard(p.kit.Env.Ctx, &kanbanv1.UseBoardRequest{Profile: p.profile, Slug: board.GetSlug()})
	}, func(used *kanbanv1.BoardsResponse) tea.Cmd {
		p.board = cmp.Or(used.GetCurrent(), board.GetSlug())
		return tea.Batch(p.hub.PopTo(p.list), p.hub.Done(told("Showing the board "+name+".", used.GetMessage())), p.load(nil))
	})
}

// restoring is the question asked along the bottom of the boards page before an archived board comes back
func restoring(board *kanbanv1.Board) cards.Question {
	return cards.Question{Text: "Bring the board " + named(board) + " back with its tasks?", Verb: "Restore"}
}

// Brings the archived board back with its tasks, after the question
func (s *shelf) restore(board *kanbanv1.Board) tea.Cmd {
	p := s.p
	name := named(board)
	s.list.Confirm(restoring(board), func() tea.Cmd {
		p.hub.Busy("Saving...")
		return tui.Call(p.hub, func() (*kanbanv1.BoardsResponse, error) {
			return p.service.SaveBoard(p.kit.Env.Ctx, &kanbanv1.SaveBoardRequest{Profile: p.profile, Slug: board.GetSlug(), Create: true})
		}, func(saved *kanbanv1.BoardsResponse) tea.Cmd {
			return tea.Batch(p.hub.Done(told("Brought back the board "+name+".", saved.GetMessage())), s.load())
		})
	})
	return p.hub.PopTo(s.list)
}

// unboarding is the question asked along the bottom of the boards page before a board is archived, or before an archived board is deleted
// for good
func unboarding(board *kanbanv1.Board) cards.Question {
	name := named(board)
	if board.GetArchived() {
		return cards.Question{Text: "Delete the board " + name + " for good? Its tasks, files and logs go with it.", Verb: "Delete",
			Deletes: true}
	}
	return cards.Question{Text: "Archive the board " + name + "? Its tasks go with it, and it can be brought back.", Verb: "Archive"}
}

// Archives the board after the question, or deletes an archived one for good. The board shown, once gone, gives way to the board in use
func (s *shelf) remove(board *kanbanv1.Board) tea.Cmd {
	p := s.p
	name := named(board)
	gone := board.GetArchived()
	busy, said := "Archiving...", "Archived the board "+name+"."
	if gone {
		busy, said = "Deleting...", "Deleted the board "+name+"."
	}
	s.list.Confirm(unboarding(board), func() tea.Cmd {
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

// boardFields returns the fields of a board's form, of a new board's when creating: the short name for a new board, its name, and behind
// more its description, icon, color, repository, writable folders and the project its new tasks link to. A field opens with the board's
// stored text made safe to draw, a field the user leaves as it opened changes nothing (boardChanges), and every choice and every item
// outside the choices reads safe to draw, while the values the form sends stay as they are stored
func (s *shelf) boardFields(board *kanbanv1.Board, creating bool) []cards.Field {
	var fields []cards.Field
	if creating {
		fields = append(fields, cards.Field{ID: "slug", Label: "Short name", Required: true,
			Help: "Letters, digits and dashes, used in commands"})
	}
	fields = append(fields,
		cards.Field{ID: "name", Label: "Name", Value: plain(board.GetName())},
		cards.Field{ID: "description", Label: "Description", Value: drawable(board.GetDescription()), More: true},
		cards.Field{ID: "icon", Label: "Icon", Value: plain(board.GetIcon()), More: true, Help: "An emoji or one character shown before its name"},
		cards.Field{ID: "color", Label: "Color", Value: plain(board.GetColor()), More: true, Help: "A hex color"},
		cards.Field{ID: "workdir", Label: "Repository", Value: drawable(board.GetWorkdir()), Path: cards.PathFolder, More: true,
			Help: "Repository its worktree tasks are made in"},
		cards.Field{ID: "writable", Label: "Writable folders", Kind: cards.FieldList, Value: cards.ItemsValue(board.GetWritable()),
			Path: cards.PathFolder, Says: plain, More: true, Adding: "Add a folder", Help: "Folders its tasks may write to."})
	if len(s.projects) > 0 || board.GetProject() != "" {
		var places []cards.Choice
		for _, place := range s.projects {
			places = append(places, cards.Choice{Value: place.GetId(), Label: plain(place.GetTitle())})
		}
		// A project archived or gone since the board was bound to it is still offered with the title the board stored, or its id, until
		// another is chosen
		if own := board.GetProject(); own != "" && !slices.ContainsFunc(s.projects, func(place *kanbanv1.Project) bool {
			return place.GetId() == own
		}) {
			places = append(places, cards.Choice{Value: own, Label: plain(cmp.Or(board.GetProjectTitle(), own))})
		}
		fields = append(fields, cards.Field{ID: "project", Label: "Project", Kind: cards.FieldChoice, Choices: places,
			Value: board.GetProject(), Unset: true, Says: plain, More: true, Help: "New tasks on the board are linked to it"})
	}
	return fields
}

// boardChanges puts into request what the user changed on a board's form: its name, description, icon, color, repository, project and
// writable folders. A text left as the form opened it, safe to draw, changes nothing, so a board never changes only because the form
// showed it
func boardChanges(board *kanbanv1.Board, values map[string]string, request *kanbanv1.SaveBoardRequest) {
	for _, change := range []struct {
		to  **string
		id  string
		was string
	}{{&request.Name, "name", plain(board.GetName())}, {&request.Description, "description", strings.TrimSpace(drawable(board.GetDescription()))},
		{&request.Icon, "icon", plain(board.GetIcon())}, {&request.Color, "color", plain(board.GetColor())},
		{&request.Workdir, "workdir", strings.TrimSpace(drawable(board.GetWorkdir()))}, {&request.Project, "project", board.GetProject()}} {
		if value := strings.TrimSpace(values[change.id]); value != change.was {
			*change.to = proto.String(value)
		}
	}
	if folders := cards.ItemsOf(values["writable"]); !slices.Equal(folders, board.GetWritable()) {
		request.Writable = &kanbanv1.Folders{Folders: folders}
	}
}

// Board form for a new board or the given board: the short name for a new board, its name, and, behind more, its description, icon, color,
// worktree repository, writable folders and the project its new tasks link to. A new board is shown once made, and a short name that
// belongs to an archived board brings that board back. The form refuses a second send until the board answers, and stays open with the
// typed values when refused
func (s *shelf) form(board *kanbanv1.Board) tea.Cmd {
	p := s.p
	creating := board == nil
	if creating {
		board = &kanbanv1.Board{}
	}
	title, submit := "Edit "+named(board), "Save"
	if creating {
		title, submit = "New board", "Create board"
	}
	form := cards.NewForm(p.kit.Env, cards.FormSpec{
		Title:  title,
		Fields: s.boardFields(board, creating),
		Submit: submit,
		Done: func(f *cards.Form, values map[string]string) tea.Cmd {
			slug := cmp.Or(board.GetSlug(), strings.ToLower(strings.TrimSpace(values["slug"])))
			request := &kanbanv1.SaveBoardRequest{Profile: p.profile, Slug: slug, Create: creating, Use: creating}
			boardChanges(board, values, request)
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
						return p.hub.Fail(lang.Reason(err))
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
