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

// defaultBoard is the built-in board slug that cannot be removed.
const defaultBoard = "default"

// waitsOn lists block reasons for blocked tasks.
var waitsOn = []cards.Choice{{Value: "needs_input", Label: "Input", Meaning: "A user's answer"},
	{Value: "dependency", Label: "Dependency", Meaning: "Another task"},
	{Value: "capability", Label: "Capability", Meaning: "An agent able to do it"},
	{Value: "transient", Label: "Retry", Meaning: "A failure that may pass"}}

// efforts returns reasoning effort choices from provider settings; leaving it unset uses the profile default.
func efforts() []cards.Choice {
	var choices []cards.Choice
	for _, option := range provider.EffortChoices() {
		choices = append(choices, cards.Choice{Value: option.Value, Label: option.Title})
	}
	return choices
}

// wakeOf parses an RFC 3339 timestamp or duration offset (e.g. 2h, 3d), returning zero/true if blank or zero/false if invalid or past.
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

// wake validates a wake time string, returning an error message if invalid.
func wake(value string) string {
	if _, ok := wakeOf(value); !ok {
		return "Enter a future RFC 3339 timestamp or a delay such as 30m, 2h or 3d."
	}
	return ""
}

// stopping prompts for confirmation if a live worker is running the task, then applies change.
func (p *page) stopping(task *kanbanv1.Row, on *cards.List, verb string, change func() tea.Cmd) tea.Cmd {
	if task.GetStatus() != running || !task.GetLive() {
		return change()
	}
	on.Confirm(cards.Question{Text: "Moving " + plain(task.GetTitle()) + " will stop its running worker.", Verb: verb}, change)
	return p.hub.PopTo(on)
}

// moveChoices builds sanitized picker choices for valid task transitions.
func (p *page) moveChoices(moves []*kanbanv1.Move) []tui.Choice {
	choices := make([]tui.Choice, len(moves))
	for i, move := range moves {
		choices[i] = tui.Choice{ID: move.GetVerb(), Title: p.label(move.GetTo()), Detail: drawable(move.GetAbout())}
	}
	return choices
}

// move fetches valid transitions for the task, prompts the user to pick a target, and applies it.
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
			// Report the actual target status returned by the server, as dependencies or background triage may override it.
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

// asks returns extra form fields required by move before submission.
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

// moving prompts for any required move fields and submits the transition.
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
			// Close the form immediately to prevent duplicate submissions.
			return tea.Batch(p.hub.Close(form), p.moved(task, request, said, on))
		},
	})
	return p.hub.Push(form)
}

// moved executes a MoveRequest, confirming first if it will stop a live worker.
func (p *page) moved(task *kanbanv1.Row, request *kanbanv1.MoveRequest, said func(changed *kanbanv1.TaskResponse) string,
	on *cards.List) tea.Cmd {
	return p.stopping(task, on, "Move", func() tea.Cmd {
		return p.change(on, "Saving...", func() (*kanbanv1.TaskResponse, error) {
			return p.service.Move(p.kit.Env.Ctx, request)
		}, said)
	})
}

// toggle completes or reopens the task depending on its available moves.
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

// comment prompts for comment text and posts it to the task.
func (p *page) comment(task *kanbanv1.Row, on *cards.List) tea.Cmd {
	field := cards.Field{ID: "comment", Label: "Comment", Help: "Visible to the worker and anyone reading the task"}
	return p.kit.Ask(p.hub, plain(task.GetTitle()), field, "Comment", func(text string) tea.Cmd {
		return p.change(on, "Saving...", func() (*kanbanv1.TaskResponse, error) {
			return p.service.Comment(p.kit.Env.Ctx, &kanbanv1.CommentRequest{Profile: p.profile, Board: p.board, Id: task.GetId(), Text: text})
		}, saying("Added a comment to "+task.GetTitle()+"."))
	})
}

// assignees returns available profile names, preserving current even if removed.
func (p *page) assignees(current string) []string {
	names := slices.Clone(p.view.GetAssignees())
	if current != "" && !slices.Contains(names, current) {
		names = append(names, current)
	}
	return names
}

// linking returns project choices for new tasks, listing the board's bound project first.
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

// bound returns the sanitized title or ID of the board's bound project, or "" if unset.
func (p *page) bound() string {
	return plain(cmp.Or(p.view.GetProjectTitle(), p.view.GetProject()))
}

// assign prompts to pick an assignee (or unassign), confirming first if a running worker must be stopped.
func (p *page) assign(task *kanbanv1.Row, on *cards.List) tea.Cmd {
	// to is the target profile name, or empty to unassign.
	give := func(to string) tea.Cmd {
		stop := task.GetStatus() == running
		if !stop && to == task.GetAssignee() {
			return nil
		}
		told := task.GetTitle() + " assigned to " + to + "."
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

// people builds sanitized picker choices for all assignable profiles.
func (p *page) people(current string) []tui.Choice {
	var choices []tui.Choice
	for _, name := range p.assignees(current) {
		choices = append(choices, tui.Choice{ID: name, Title: plain(name)})
	}
	return choices
}

// handing() builds the confirmation prompt for reassigning or unassigning a running task.
func handing(task *kanbanv1.Row, to string) cards.Question {
	title, goes := plain(task.GetTitle()), "will be assigned to "+plain(to)
	if to == "" {
		goes = "will be unassigned"
	}
	question := title + " is running without an active worker. It will be requeued and " + goes + "."
	if task.GetLive() {
		question = "A worker is running " + title + ". Reassigning stops the worker and the task " + goes + "."
	}
	return cards.Question{Text: question, Verb: "Assign"}
}

// choose opens a picker for a form field and commits the selection.
func (p *page) choose(f *cards.Form, field cards.Field) tea.Cmd {
	choices := make([]tui.Choice, len(field.Choices))
	for i, choice := range field.Choices {
		choices[i] = tui.Choice{ID: choice.Value, Title: choice.Label}
	}
	return p.kit.Pick(p.hub, field.Label, "Choose", choices, f.Values()[field.ID], func(choice tui.Choice) tea.Cmd {
		return f.Commit(field.ID, choice.ID)
	})
}

// whole validates that a priority string is blank or an integer.
func whole(value string) string {
	if text := strings.TrimSpace(value); text != "" {
		if _, err := strconv.Atoi(text); err != nil {
			return "not a whole number"
		}
	}
	return ""
}

// form opens the task creation or edit form, loading profile skills first when creating.
func (p *page) form(task *kanbanv1.Row, on *cards.List, after []string) tea.Cmd {
	if task != nil {
		return p.formOf(task, on, after, nil)
	}
	// Fetch profile skills off the UI thread before opening the creation form.
	p.hub.Busy("Loading skills...")
	return tui.Async(func() func() tea.Cmd {
		skills := known.Skills(p.kit.Env.Ctx, p.skills, p.profile)
		return func() tea.Cmd {
			p.hub.Quiet()
			return p.formOf(task, on, after, skills)
		}
	})
}

// formOf builds and pushes the task creation or edit form.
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
				// Send "none" explicitly when unlinking from the board's default project.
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

// taskFields returns sanitized form fields for creating or editing a task.
func (p *page) taskFields(task *kanbanv1.Row, creating bool, after []string, skills []cards.Choice) []cards.Field {
	fields := []cards.Field{
		{ID: "title", Label: "Title", Value: plain(task.GetTitle()), Required: true},
		{ID: "body", Label: "Details", Value: drawable(task.GetBody()), Help: "Acceptance criteria, links, or instructions for the worker"},
		{ID: "priority", Label: "Priority", Kind: cards.FieldNumber, Value: strconv.Itoa(int(task.GetPriority())),
			Help: "Tasks with a higher number go first", Check: whole},
		{ID: "writable", Label: "Writable folders", Kind: cards.FieldList, Value: cards.ItemsValue(task.GetWritable()), Path: cards.PathFolder,
			Served: true, Says: plain, More: true, Adding: "Add a folder", Help: "Folders where the worker may write."},
	}
	if !creating {
		return fields
	}
	var people []cards.Choice
	for _, name := range p.assignees("") {
		people = append(people, cards.Choice{Value: name, Label: plain(name)})
	}
	// Existing board tasks available as dependencies.
	var tasks []cards.Choice
	for _, row := range p.rows {
		tasks = append(tasks, cards.Choice{Value: row.GetId(), Label: plain(row.GetTitle()), Meaning: plain(row.GetStatus())})
	}
	fields = append(fields,
		cards.Field{ID: "assignee", Label: "Assignee", Kind: cards.FieldChoice, Choices: people, Unset: true, Says: plain,
			Help: "Profile assigned to work on the task"},
		cards.Field{ID: "parents", Label: "Depends on", Kind: cards.FieldList, Value: cards.ItemsValue(after), Choices: tasks, Says: plain,
			More: len(after) == 0, Help: "Blocking tasks; this task starts once they finish."},
		cards.Field{ID: "skills", Label: "Skills", Kind: cards.FieldList, Choices: safeChoices(skills), Says: plain, More: true,
			Adding: "Add a skill", Help: "Skills for the worker to load"},
		cards.Field{ID: "effort", Label: "Effort", Kind: cards.FieldChoice, Choices: efforts(), Unset: true, More: true,
			Help: "Reasoning effort level for the worker"},
		cards.Field{ID: "triage", Label: "Spec first", Kind: cards.FieldBool, Value: "false", More: true,
			Help: "Hold in triage for specification by a helper model"})
	if len(p.view.GetProjects()) > 0 || p.view.GetProject() != "" {
		fields = append(fields, cards.Field{ID: "project", Label: "Project", Kind: cards.FieldChoice, Value: p.view.GetProject(),
			Choices: p.linking(), Unset: true, Says: plain, More: true,
			Help: "The task's project. The worker uses a worktree in the project's repository, or the project's main folder"})
	}
	return fields
}

// edited builds a SaveRequest containing only fields modified from their initial sanitized values.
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

// rename prompts for a new task title and saves it if changed.
func (p *page) rename(task *kanbanv1.Row, on *cards.List) tea.Cmd {
	shown := plain(task.GetTitle())
	field := cards.Field{Label: "Title", Value: shown, Select: true, Help: "Single-line summary of the task"}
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

// removing builds the confirmation prompt for archiving or deleting a task.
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

// remove confirms and archives an active task, or permanently deletes an archived task.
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

// session fetches the full task and opens its latest worker session.
func (p *page) session(id string) tea.Cmd {
	return p.read(id, p.worker)
}

// worked returns the most recent run with a session ID, or nil if absent.
func worked(read *kanbanv1.TaskResponse) *kanbanv1.Run {
	var newest *kanbanv1.Run
	for _, run := range read.GetRuns() {
		if run.GetSession() != "" && (newest == nil || !timeOf(run.GetStarted()).Before(timeOf(newest.GetStarted()))) {
			newest = run
		}
	}
	return newest
}

// worker opens the latest run's session in a new window.
func (p *page) worker(read *kanbanv1.TaskResponse) tea.Cmd {
	run := worked(read)
	if run == nil {
		return p.hub.Fail("No worker for " + read.GetTask().GetTitle() + " has a session yet.")
	}
	return tea.Batch(p.hub.Leave(), p.kit.OpenSession(run.GetProfile(), run.GetSession()))
}

// tally formats non-zero task counts per column in board order.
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

// shelf manages the boards list overlay for switching, creating, editing, archiving, and deleting boards.
type shelf struct {
	p    *page
	list *cards.List
	// Full board list, archive visibility toggle, and filtered display slice.
	boards   []*kanbanv1.Board
	archived bool
	shown    []*kanbanv1.Board
	// Change generation, active board slug for row marking, and cached table rows.
	gen    int
	marked string
	table  table
	loaded bool
	err    error
	// True while a user-initiated board list load is in progress.
	reading bool
	// Active projects available for board binding.
	projects []*kanbanv1.Project
	// Request counter and latest applied response sequence to drop stale responses.
	asked, heard int
}

// boards opens the boards list overlay.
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
		// Rebuild rows only when board list, active board, or theme changes.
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
				p.hub.Busy("Loading boards...")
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
	p.hub.Busy("Loading boards...")
	s.reading = true
	return tea.Batch(p.hub.Push(s.list), s.load())
}

// sift filters boards according to archive visibility and increments the table generation.
func (s *shelf) sift() {
	s.shown = s.boards
	if !s.archived {
		s.shown = slices.DeleteFunc(slices.Clone(s.boards), func(board *kanbanv1.Board) bool { return board.GetArchived() })
	}
	s.gen++
}

// board returns the board at display row i, or nil if i is the create row or out-of-bounds.
func (s *shelf) board(i int) *kanbanv1.Board {
	if i < 1 || i > len(s.shown) {
		return nil
	}
	return s.shown[i-1]
}

// refresh updates the board list and restores selection to held if present.
func (s *shelf) refresh(held string) {
	s.list.Refresh()
	if kept := slices.IndexFunc(s.shown, func(board *kanbanv1.Board) bool { return board.GetSlug() == held }); kept >= 0 {
		s.list.Select(kept + 1)
	}
}

// with wraps a board action for the selected row, ignoring the create row or invalid indices.
func (s *shelf) with(do func(board *kanbanv1.Board) tea.Cmd) func(*cards.List, int) tea.Cmd {
	return func(_ *cards.List, i int) tea.Cmd {
		if board := s.board(i); board != nil {
			return do(board)
		}
		return nil
	}
}

// find returns the cached board matching slug, or nil if absent.
func (s *shelf) find(slug string) *kanbanv1.Board {
	if at := slices.IndexFunc(s.boards, func(board *kanbanv1.Board) bool { return board.GetSlug() == slug }); at >= 0 {
		return s.boards[at]
	}
	return nil
}

// load fetches all boards (including archived) and projects, preserving the selected board cursor.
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

// cells formats the table row cells for a board.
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

// titled returns the sanitized single-line icon and name (or slug) of a board.
func titled(board *kanbanv1.Board) string {
	return strings.TrimSpace(plain(board.GetIcon()) + " " + plain(cmp.Or(board.GetName(), board.GetSlug())))
}

// named returns the sanitized single-line name (or slug) of a board.
func named(board *kanbanv1.Board) string {
	return plain(cmp.Or(board.GetName(), board.GetSlug()))
}

// detail returns the sanitized description and status lines for board row i.
func (s *shelf) detail(i int) []string {
	p := s.p
	t := p.kit.Env.Theme
	board := s.board(i)
	if board == nil {
		if i == 0 {
			return []string{"Create and switch to a new board."}
		}
		return nil
	}
	lines := []string{render.Heading(titled(board), t) + render.Dim(" · "+plain(board.GetSlug()), t)}
	if description := strings.TrimSpace(drawable(board.GetDescription())); description != "" {
		lines = append(lines, description)
	}
	switch {
	case board.GetArchived():
		lines = append(lines, render.Warm("Archived. Restoring it recovers its tasks too.", t))
	case board.GetCurrent():
		lines = append(lines, render.Dim("Default board used when no board is specified.", t))
	}
	return lines
}

// facts returns labeled metadata pairs for board row i.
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

// status formats the boards list footer.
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

// hints returns key hints for the selected board row and list actions.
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

// use sets board as the active default board and switches to it.
func (s *shelf) use(board *kanbanv1.Board) tea.Cmd {
	p := s.p
	name := named(board)
	p.hub.Busy("Saving...")
	return tui.Call(p.hub, func() (*kanbanv1.BoardsResponse, error) {
		return p.service.UseBoard(p.kit.Env.Ctx, &kanbanv1.UseBoardRequest{Profile: p.profile, Slug: board.GetSlug()})
	}, func(used *kanbanv1.BoardsResponse) tea.Cmd {
		p.board = cmp.Or(used.GetCurrent(), board.GetSlug())
		return tea.Batch(p.hub.PopTo(p.list), p.hub.Done(told("Switched to board "+name+".", used.GetMessage())), p.load(nil))
	})
}

// restoring builds the confirmation prompt for restoring an archived board.
func restoring(board *kanbanv1.Board) cards.Question {
	return cards.Question{Text: "Restore board " + named(board) + " and its tasks?", Verb: "Restore"}
}

// restore confirms and restores an archived board.
func (s *shelf) restore(board *kanbanv1.Board) tea.Cmd {
	p := s.p
	name := named(board)
	s.list.Confirm(restoring(board), func() tea.Cmd {
		p.hub.Busy("Saving...")
		return tui.Call(p.hub, func() (*kanbanv1.BoardsResponse, error) {
			return p.service.SaveBoard(p.kit.Env.Ctx, &kanbanv1.SaveBoardRequest{Profile: p.profile, Slug: board.GetSlug(), Create: true})
		}, func(saved *kanbanv1.BoardsResponse) tea.Cmd {
			return tea.Batch(p.hub.Done(told("Restored board "+name+".", saved.GetMessage())), s.load())
		})
	})
	return p.hub.PopTo(s.list)
}

// unboarding builds the confirmation prompt for archiving or deleting a board.
func unboarding(board *kanbanv1.Board) cards.Question {
	name := named(board)
	if board.GetArchived() {
		return cards.Question{Text: "Permanently delete board " + name + "? Its tasks, files, and logs will be deleted.", Verb: "Delete",
			Deletes: true}
	}
	return cards.Question{Text: "Archive board " + name + "? Its tasks are archived with it and can be restored later.", Verb: "Archive"}
}

// remove confirms and archives a board, or permanently deletes an archived board.
func (s *shelf) remove(board *kanbanv1.Board) tea.Cmd {
	p := s.p
	name := named(board)
	gone := board.GetArchived()
	busy, said := "Archiving...", "Archived board "+name+"."
	if gone {
		busy, said = "Deleting...", "Deleted board "+name+"."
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

// boardFields returns sanitized form fields for creating or editing a board.
func (s *shelf) boardFields(board *kanbanv1.Board, creating bool) []cards.Field {
	var fields []cards.Field
	if creating {
		fields = append(fields, cards.Field{ID: "slug", Label: "Short name", Required: true,
			Help: "Letters, digits and dashes, used in commands"})
	}
	fields = append(fields,
		cards.Field{ID: "name", Label: "Name", Value: plain(board.GetName())},
		cards.Field{ID: "description", Label: "Description", Value: drawable(board.GetDescription()), More: true},
		cards.Field{ID: "icon", Label: "Icon", Value: plain(board.GetIcon()), More: true, Help: "Emoji or character shown before the board name"},
		cards.Field{ID: "color", Label: "Color", Value: plain(board.GetColor()), More: true, Help: "A hex color"},
		cards.Field{ID: "workdir", Label: "Repository", Value: drawable(board.GetWorkdir()), Path: cards.PathFolder, Served: true, More: true,
			Help: "Git repository used for worktree tasks"},
		cards.Field{ID: "writable", Label: "Writable folders", Kind: cards.FieldList, Value: cards.ItemsValue(board.GetWritable()),
			Path: cards.PathFolder, Served: true, Says: plain, More: true, Adding: "Add a folder",
			Help: "Default writable folders for tasks on this board."})
	if len(s.projects) > 0 || board.GetProject() != "" {
		var places []cards.Choice
		for _, place := range s.projects {
			places = append(places, cards.Choice{Value: place.GetId(), Label: plain(place.GetTitle())})
		}
		// Preserve an archived or deleted bound project as an option until changed.
		if own := board.GetProject(); own != "" && !slices.ContainsFunc(s.projects, func(place *kanbanv1.Project) bool {
			return place.GetId() == own
		}) {
			places = append(places, cards.Choice{Value: own, Label: plain(cmp.Or(board.GetProjectTitle(), own))})
		}
		fields = append(fields, cards.Field{ID: "project", Label: "Project", Kind: cards.FieldChoice, Choices: places,
			Value: board.GetProject(), Unset: true, Says: plain, More: true, Help: "Default project linked to new tasks"})
	}
	return fields
}

// boardChanges populates request with fields modified from their initial sanitized values.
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

// form pushes the board creation or edit form.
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
			said := "Saved board " + name + "."
			switch known := s.find(slug); {
			case !creating:
				if request.Name == nil && request.Description == nil && request.Icon == nil && request.Color == nil && request.Workdir == nil &&
					request.Project == nil && request.Writable == nil {
					return p.hub.PopTo(s.list)
				}
			case known != nil && !known.GetArchived():
				return p.hub.Fail("Board " + slug + " already exists. Select it from the list or choose another short name.")
			case known != nil:
				said = "Restored board " + cmp.Or(strings.TrimSpace(values["name"]), known.GetName(), slug) + "."
			default:
				said = "Created board " + name + "."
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
