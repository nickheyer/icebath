package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/board"
	kanbanconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Events a read takes when it wants every one of a task
const everything = 1 << 30

// What a user reads of a change the board refused of a task: missing for a task that is not on the board, with the board that has it
// when another one does. Moved for one the change does not fit when the verb has a line of its own for that, otherwise the head with the
// board's reason. false for an error that is no refusal
func (v *Verbs) refused(ctx context.Context, store *board.Store, err error, id, missing, moved, head string) (string, bool) {
	if errors.Is(err, board.ErrNoTask) {
		return v.missing(ctx, store, missing, id), true
	}
	refusal, ok := errors.AsType[*board.Refusal](err)
	switch {
	case !ok:
		return "", false
	case refusal.Kind == board.RefusedState && moved != "":
		return moved, true
	}
	return strs.Sentence(head + ": " + refusal.Message), true
}

// What a user reads of a task the board does not have: the text, with the board that has the task when another board of this computer
// does, as an id typed on the wrong board
func (v *Verbs) missing(ctx context.Context, store *board.Store, text, id string) string {
	boards, err := v.boards.List(false)
	if err != nil || strings.TrimSpace(id) == "" {
		return text
	}
	for _, other := range boards {
		// Opening the default board makes it, and a search of the other boards never makes one
		if other.Slug == store.Slug() || !v.boards.Made(other.Slug) {
			continue
		}
		opened, err := v.boards.Open(other.Slug)
		if err != nil {
			continue
		}
		if _, err := opened.Task(ctx, id); err == nil {
			return fmt.Sprintf("%s (it is on the board %s: name that board with --board %s)", text, other.Slug, other.Slug)
		}
	}
	return text
}

// What one change answers: what became of the task, or an error of it when it was refused
func answer(said string, ok bool, err error) (string, error) {
	switch {
	case err != nil:
		return "", err
	case !ok:
		return "", errors.New(said)
	}
	return said, nil
}

// Makes the change to each task in turn: what became of each, a line each, as an error when any was refused or failed. A failure of one
// task goes on to the next, said as the verb that failed. Once the request ended, the tasks not reached are named as left as they were
func bulk(ctx context.Context, targets []string, verb string, change func(id string) (string, bool, error)) (string, error) {
	var lines []string
	failed := false
	for i, id := range targets {
		if ctx.Err() != nil {
			kept := "was not changed"
			if len(targets[i:]) > 1 {
				kept = "were not changed"
			}
			lines, failed = append(lines, fmt.Sprintf("The request ended, so %s %s.", strs.And(targets[i:]), kept)), true
			break
		}
		said, ok, err := change(id)
		if err != nil {
			said, ok = strs.Sentence("cannot "+verb+" "+id+": "+strs.Line(err.Error())), false
		}
		failed = failed || !ok
		lines = append(lines, said)
	}
	if failed {
		return "", errors.New(strings.Join(lines, "\n"))
	}
	return strings.Join(lines, "\n"), nil
}

// Keeps why a user moved the task as a comment of theirs after the mark of the move, such as BLOCKED. Nothing for no reason
func remark(ctx context.Context, store *board.Store, actor, id, mark, reason string) {
	if reason == "" {
		return
	}
	if _, err := store.Comment(ctx, id, actor, mark+": "+reason); err != nil {
		log.Warn().Str("board", store.Slug()).Str("task", id).Err(err).Msg("A task's move reason was not saved as a comment")
	}
}

// Reasoning effort as a task keeps it, refused when it is none a model can be told
func effortOf(text string) (string, error) {
	effort := strings.ToLower(strings.TrimSpace(text))
	if effort != "" && !slices.Contains(provider.Efforts, effort) {
		return "", fmt.Errorf("Reasoning effort must be %s.", strs.Or(provider.Efforts))
	}
	return effort, nil
}

// What a word names, as typed. Empty for none, - or null
func cleared(word string) string {
	switch strings.ToLower(strings.TrimSpace(word)) {
	case "none", "-", "null":
		return ""
	}
	return strings.TrimSpace(word)
}

// Profile a word names, in lower case as every profile name is. Empty for none, - or null
func nobody(word string) string {
	return strings.ToLower(cleared(word))
}

// Reasoning effort --effort names, a usage error when it is none a model can be told
func (c *call) effort() (string, error) {
	effort, err := effortOf(c.Value("effort"))
	if err != nil {
		return "", c.Wrong(err.Error())
	}
	return effort, nil
}

// JSON object --metadata holds, nil when it was not given
func (c *call) metadata() (map[string]any, error) {
	if !c.Has("metadata") {
		return nil, nil
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(c.Value("metadata")), &out); err != nil || out == nil {
		return nil, c.Wrong("--metadata must be a JSON object, such as {\"pr\": 12}.")
	}
	return out, nil
}

// Length of time the option was given: a number of seconds, or a length such as 90s, 30m, 2h or 1d. Zero when it was not given
func (c *call) length(name string) (time.Duration, error) {
	if !c.Has(name) {
		return 0, nil
	}
	text := c.Value(name)
	if n, err := strconv.Atoi(text); err == nil && n >= 0 {
		return time.Duration(n) * time.Second, nil
	}
	if length, ok := runner.Interval(text); ok {
		return length, nil
	}
	return 0, c.Wrong(fmt.Sprintf("--%s: malformed duration '%s' (expected 30s, 5m, 2h, 1d, or a number).", name, text))
}

// Time --until names: a time of this computer's zone such as 2026-12-01 09:00 or a day alone, one with its zone such as
// 2026-12-01T09:00:00Z, or a length counted from the moment the words run, such as 2h or 3d. The zero time when it was not given
func (c *call) until() (time.Time, error) {
	if !c.Has("until") {
		return time.Time{}, nil
	}
	text := c.Value("until")
	for _, layout := range []string{time.RFC3339, time.DateTime, "2006-01-02 15:04", "2006-01-02T15:04", time.DateOnly} {
		at, err := time.ParseInLocation(layout, text, time.Local)
		if err != nil {
			continue
		}
		if !at.After(time.Now()) {
			return time.Time{}, c.Wrong(fmt.Sprintf("--until is %s, which is in the past. Give a future time.", text))
		}
		return at, nil
	}
	if length, ok := runner.Interval(text); ok {
		return time.Now().Add(length), nil
	}
	return time.Time{}, c.Wrong(fmt.Sprintf("--until takes a time such as 2026-12-01 09:00, a day such as 2026-12-01, or a length from now "+
		"such as 2h or 3d, not %s.", text))
}

// Workspace the text and --branch name: scratch, worktree or dir, the folder after a colon, and the branch, which the board checks against
// the kind and the rules of git. The project's or the board's default for no text. The folder is a file of this computer the words name,
// so a session names one inside its own folder alone. Named is what the words call the text, such as the option it was given to
func (v *Verbs) workspace(c *call, text, named string) (board.Workspace, error) {
	var out board.Workspace
	kind, path, pathed := strings.Cut(text, ":")
	kind = strings.ToLower(strings.TrimSpace(kind))
	switch {
	case text == "":
	case kind != board.Scratch && kind != board.Worktree && kind != board.Dir, pathed && kind == board.Scratch:
		return board.Workspace{}, c.Wrong(fmt.Sprintf("Unknown %s value '%s': use scratch, worktree, worktree:<path>, dir or "+
			"dir:<path>.", named, text))
	case pathed && strings.TrimSpace(path) == "":
		return board.Workspace{}, c.Wrong(fmt.Sprintf("%s %s: requires a path after the colon.", named, kind))
	case pathed:
		folder, err := v.path(c, path)
		if err != nil {
			return board.Workspace{}, err
		}
		out.Kind, out.Path = kind, folder
	default:
		out.Kind = kind
	}
	if !c.Has("branch") {
		return out, nil
	}
	// A task of a project works in a worktree when it names no kind, so the board, which knows the project, says whether a branch fits
	branch := c.Value("branch")
	if branch == "" {
		return board.Workspace{}, c.Wrong("--branch requires a non-empty name.")
	}
	out.Branch = branch
	return out, nil
}

// Project --project names, and whether it names no project: none in any case, or -
func (c *call) project() (string, bool) {
	text := c.Value("project")
	if board.NoProject(text) {
		return "", true
	}
	return text, false
}

// Text of a file of this computer the words name, for the details of a task: what the tools may read, at most what one attachment holds
func (v *Verbs) read(c *call, typed string) (string, error) {
	if strings.TrimSpace(typed) == "" {
		return "", c.Wrong("--body-file needs a file path after it.")
	}
	path, err := v.path(c, typed)
	if err != nil {
		return "", err
	}
	if refusal := v.host.Unreadable(v.boards.Settings(c.from.Profile), path); refusal != "" {
		return "", errors.New(strs.Full(refusal))
	}
	info, err := os.Stat(path)
	switch {
	case err != nil || !info.Mode().IsRegular():
		return "", fmt.Errorf("There is no file %s on this computer.", path)
	case info.Size() > board.AttachmentLimit:
		return "", fmt.Errorf("The file %s is over the %s limit for task details from a file.", path,
			strs.Size(board.AttachmentLimit))
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return strings.ToValidUTF8(strings.TrimPrefix(string(data), string(rune(0xfeff))), string(utf8.RuneError)), nil
}

// Runs of the outcome --outcome names, every run when it names none. Running names the runs that go on
func (c *call) outcomes(runs []board.Run) ([]board.Run, error) {
	want := strings.ToLower(c.Value("outcome"))
	switch {
	case want == "":
		return runs, nil
	case !slices.Contains(endings, want):
		return nil, c.Wrong(fmt.Sprintf("--outcome is %s, not %s.", strs.Or(endings), strs.Typed(want)))
	}
	return slices.DeleteFunc(slices.Clone(runs), func(run board.Run) bool {
		if want == "running" {
			return !run.Ended.IsZero()
		}
		return run.Outcome != want
	}), nil
}

// Lists the tasks of the board the options take, once the tasks whose parents are done moved on
func (v *Verbs) list(c *call) (string, error) {
	if err := c.bare(); err != nil {
		return "", err
	}
	assignee := c.Value("assignee")
	if c.Has("mine") && assignee == "" {
		assignee = c.actor()
	}
	// The project by its id, slug or name, or none for the tasks linked to no project
	project, unlinked := c.project()
	if project != "" {
		var err error
		if project, err = v.boards.ProjectID(project); err != nil {
			return "", err
		}
	}
	if _, err := c.store.Recompute(c.ctx, v.config.GetInt(kanbanconfig.FailureLimit)); err != nil {
		return "", err
	}
	tasks, err := c.store.Tasks(c.ctx, board.Filter{Assignee: assignee, Status: c.Value("status"), Tenant: c.Value("tenant"),
		Session: c.Value("session"), Project: project, Unlinked: unlinked, Archived: c.Has("archived"), Sort: c.Value("sort")})
	if err != nil {
		return "", err
	}
	if c.Has("json") {
		out := make([]object, len(tasks))
		for i, task := range tasks {
			out[i] = v.taskDict(c.store, task)
		}
		return jsonText(out)
	}
	var lines []string
	if boards, err := v.boards.List(false); err == nil {
		// The list leads with the default board before it is made, which counts as no board
		others := len(boards) - 1
		if !v.boards.Made(board.Default) && c.slug != board.Default {
			others--
		}
		if others > 0 {
			lines = append(lines, fmt.Sprintf("Board: %s (%d other board%s — `/kanban boards`)", c.slug, others, plural(others)), "")
		}
	}
	if len(tasks) == 0 {
		lines = append(lines, "(no matching tasks)")
	}
	for _, task := range tasks {
		lines = append(lines, entry(task))
	}
	return strings.Join(lines, "\n"), nil
}

// The line of the failures a task is blocked after: its own limit, otherwise the setting's, and where the limit comes from
func (v *Verbs) retries(task board.Task) string {
	if task.MaxRetries > 0 {
		return fmt.Sprintf("max-retries: %d (task)", task.MaxRetries)
	}
	limit := v.config.GetInt(kanbanconfig.FailureLimit)
	if _, setting, ok := v.config.Setting(kanbanconfig.FailureLimit); ok && setting.Default != any(limit) {
		return fmt.Sprintf("max-retries: %d (setting Failure limit)", limit)
	}
	return fmt.Sprintf("max-retries: %d (default)", limit)
}

// Shows a task whole: its fields and warnings, the tasks it waits on and that wait on it, its words, its comments, its last events and
// its runs, of the outcome asked alone when one is. With --json an object of the task, its latest summary, the ids of its parents and
// children, its comments, every event, its runs and its warnings
func (v *Verbs) show(c *call) (string, error) {
	id, err := c.One("Give the task to show.")
	if err != nil {
		return "", err
	}
	task, err := c.store.Task(c.ctx, id)
	if errors.Is(err, board.ErrNoTask) {
		return "", errors.New(v.missing(c.ctx, c.store, "no such task: "+id, id))
	}
	if err != nil {
		return "", err
	}
	parents, err := c.store.Parents(c.ctx, task.ID)
	if err != nil {
		return "", err
	}
	children, err := c.store.Children(c.ctx, task.ID)
	if err != nil {
		return "", err
	}
	comments, err := c.store.Comments(c.ctx, task.ID)
	if err != nil {
		return "", err
	}
	events, _, err := c.store.Events(c.ctx, board.EventQuery{Task: task.ID, Limit: everything})
	if err != nil {
		return "", err
	}
	every, err := c.store.Runs(c.ctx, task.ID)
	if err != nil {
		return "", err
	}
	runs, err := c.outcomes(every)
	if err != nil {
		return "", err
	}
	latest := ""
	for _, run := range slices.Backward(every) {
		if run.Summary != "" {
			latest = run.Summary
			break
		}
	}
	diagnoses, err := c.store.Diagnose(c.ctx, task.ID, v.plans.Health())
	if err != nil {
		return "", err
	}
	if c.Has("json") {
		said := make([]object, len(comments))
		for i, comment := range comments {
			said[i] = object{{"author", comment.Author}, {"body", comment.Body}, {"created_at", seconds(comment.At)}}
		}
		happened := make([]object, len(events))
		for i, event := range events {
			happened[i] = object{{"kind", event.Kind}, {"payload", held(event.Payload)}, {"created_at", seconds(event.At)},
				{"run_id", some(event.Run)}}
		}
		attempts := make([]object, len(runs))
		for i, run := range runs {
			attempts[i] = runDict(run, false)
		}
		// The warnings the words show of the task come last, under the name the screen's service uses
		warnings := make([]object, len(diagnoses))
		for i, diagnosis := range diagnoses {
			warnings[i] = diagnosisDict(diagnosis)
		}
		return jsonText(object{{"task", v.taskDict(c.store, task)}, {"latest_summary", strs.Nullable(latest)},
			{"parents", ids(parents)}, {"children", ids(children)}, {"comments", said}, {"events", happened}, {"runs", attempts},
			{"warnings", warnings}})
	}
	lines := []string{fmt.Sprintf("Task %s: %s", task.ID, task.Title)}
	field := func(label, value string) {
		lines = append(lines, fmt.Sprintf("  %-11s%s", label+":", value))
	}
	section := func(title string, body ...string) {
		lines = append(append(lines, "", title), body...)
	}
	field("status", task.Status)
	field("assignee", cmp.Or(task.Assignee, "-"))
	if task.Tenant != "" {
		field("tenant", task.Tenant)
	}
	field("priority", strconv.Itoa(task.Priority))
	workspace := task.Workspace.Kind
	if task.Workspace.Path != "" {
		workspace += " @ " + task.Workspace.Path
	}
	field("workspace", workspace)
	if task.Workspace.Branch != "" {
		field("branch", task.Workspace.Branch)
	}
	if task.Project != "" {
		// Its title and slug, archived when it is, or its id when the project is gone, as /kanban boards show names a board's
		field("project", v.bound(task.Project))
	}
	if len(task.Skills) > 0 {
		field("skills", strings.Join(task.Skills, ", "))
	}
	if task.Model != "" {
		model := task.Model
		if task.Provider != "" {
			model += " (provider: " + task.Provider + ")"
		}
		field("model", model)
	}
	if task.Effort != "" {
		field("effort", task.Effort)
	}
	if task.Goal {
		goal := "on"
		if task.GoalTurns > 0 {
			goal += fmt.Sprintf(", at most %d turns", task.GoalTurns)
		}
		field("goal", goal)
	}
	if contract, _ := board.Contract(""); task.Contract != "" && task.Contract != contract {
		field("contract", task.Contract)
	}
	if task.Role != "" {
		field("role", task.Role)
	}
	if !task.Until.IsZero() {
		field("until", when(task.Until))
	}
	if task.Failures > 0 {
		field("failures", strconv.Itoa(task.Failures))
	}
	lines = append(lines, "  "+v.retries(task))
	field("created", when(task.Created)+" by "+cmp.Or(task.CreatedBy, "-"))
	if len(diagnoses) > 0 {
		lines = append(lines, "", fmt.Sprintf("  Diagnostics (%d):", len(diagnoses)))
		lines = append(lines, warned(diagnoses, "    ", false)...)
	}
	if !task.Started.IsZero() {
		field("started", when(task.Started))
	}
	if !task.Completed.IsZero() {
		field("completed", when(task.Completed))
	}
	if len(parents) > 0 {
		field("parents", strings.Join(ids(parents), ", "))
	}
	if len(children) > 0 {
		field("children", strings.Join(ids(children), ", "))
	}
	if task.Body != "" {
		section("Body:", task.Body)
	}
	switch {
	case task.Result != "":
		section("Result:", task.Result)
	case latest != "":
		section("Latest summary:", latest)
	}
	if task.LastFailure != "" {
		section("Last error:", task.LastFailure)
	}
	if len(comments) > 0 {
		said := make([]string, len(comments))
		for i, comment := range comments {
			said[i] = fmt.Sprintf("  [%s] %s: %s", when(comment.At), comment.Author, comment.Body)
		}
		section(fmt.Sprintf("Comments (%d):", len(comments)), said...)
	}
	if len(events) > 0 {
		var happened []string
		for _, event := range events[max(len(events)-20, 0):] {
			run := ""
			if event.Run != 0 {
				run = fmt.Sprintf(" [run %d]", event.Run)
			}
			happened = append(happened, fmt.Sprintf("  [%s]%s %s%s", when(event.At), run, event.Kind, carried(event.Payload)))
		}
		section(fmt.Sprintf("Events (%d):", len(events)), happened...)
	}
	if len(runs) > 0 {
		var attempts []string
		for _, run := range runs {
			outcome, elapsed := cmp.Or(run.Outcome, "active"), "active"
			if !run.Ended.IsZero() {
				elapsed = fmt.Sprintf("%ds", max(int64(run.Ended.Sub(run.Started)/time.Second), 0))
			}
			attempts = append(attempts, fmt.Sprintf("  #%-3d %-12s @%s  %s  %s", run.ID, outcome, cmp.Or(run.Profile, "-"), elapsed,
				when(run.Started)))
			if run.Summary != "" {
				attempts = append(attempts, indented("        → ", run.Summary))
			}
			if run.Error != "" {
				attempts = append(attempts, indented("        ! ", run.Error))
			}
		}
		section(fmt.Sprintf("Runs (%d):", len(runs)), attempts...)
	}
	return strings.Join(lines, "\n"), nil
}

// Makes a task of the options: the place it was made from follows it, and why it would wait in ready is said
func (v *Verbs) create(c *call) (string, error) {
	title := joined(c.Words)
	if title == "" {
		return "", c.Wrong("Give the task a title.")
	}
	body := c.Value("body")
	if c.Has("body-file") {
		if c.Has("body") {
			return "", c.Wrong("Give the details with --body or with --body-file, not both.")
		}
		var err error
		if body, err = v.read(c, c.Value("body-file")); err != nil {
			return "", err
		}
	}
	workspace, err := v.workspace(c, c.Value("workspace"), "--workspace")
	if err != nil {
		return "", err
	}
	priority, _, err := c.number("priority")
	if err != nil {
		return "", err
	}
	runtime, err := c.length("max-runtime")
	if err != nil {
		return "", err
	}
	retries, limited, err := c.number("max-retries")
	switch {
	case err != nil:
		return "", err
	case limited && retries < 1:
		return "", c.Wrong(fmt.Sprintf("--max-retries must be >= 1 (got %d). Use 1 to trip on the first failure.", retries))
	}
	turns, capped, err := c.number("goal-turns")
	switch {
	case err != nil:
		return "", err
	case capped && turns < 1:
		return "", c.Wrong(fmt.Sprintf("--goal-turns must be >= 1 (got %d).", turns))
	}
	effort, err := c.effort()
	if err != nil {
		return "", err
	}
	project, unlinked := c.project()
	created, err := c.store.Create(c.ctx, board.Spec{Title: title, Body: body, Assignee: nobody(c.Value("assignee")),
		Parents: c.All("parent"), Workspace: workspace, Tenant: c.Value("tenant"), Priority: priority, Triage: c.Has("triage"),
		Key: c.Value("key"), MaxRuntime: runtime, MaxRetries: retries, Skills: c.All("skill"), Model: c.Value("model"),
		Provider: c.Value("provider"), Effort: effort, Goal: c.Has("goal"), GoalTurns: turns, Contract: c.Value("contract"),
		Blocked: c.Has("blocked"), Session: c.from.Session, CreatedBy: c.actor(), Project: project, Unlinked: unlinked})
	if err != nil {
		return "", err
	}
	task := created.Task
	if c.Has("json") {
		// The place it was made from follows it as it does for the answer in words
		v.follow(c.ctx, c.from, c.store, task.ID)
		return jsonText(v.taskDict(c.store, task))
	}
	lines := []string{fmt.Sprintf("Created %s  (%s, assignee=%s)", task.ID, task.Status, cmp.Or(task.Assignee, "-"))}
	if created.Existing {
		lines = append(lines, fmt.Sprintf("(the key %s made it before, so no second task was made)", task.Key))
	}
	if task.Project != "" {
		lines = append(lines, v.linked(task))
	}
	return strings.Join(append(lines, v.after(c.ctx, c.from, c.store, task)...), "\n"), nil
}

// What a user is told of the project a task made is linked to, and where that has it work
func (v *Verbs) linked(task board.Task) string {
	project := v.boards.ProjectName(task.Project)
	switch {
	case task.Workspace.Kind == board.Worktree && task.Workspace.Path != "" && task.Workspace.Branch != "":
		return fmt.Sprintf("(project %s: a worktree at %s on the branch %s, which stays once the task is done)", project,
			task.Workspace.Path, task.Workspace.Branch)
	case task.Workspace.Kind == board.Dir && task.Workspace.Path != "":
		return fmt.Sprintf("(project %s: it works in %s)", project, task.Workspace.Path)
	}
	return fmt.Sprintf("(project %s)", project)
}

// What a user is told of a task made besides its line: that the place it was made from follows it, and why it would wait in ready
func (v *Verbs) after(ctx context.Context, from From, store *board.Store, task board.Task) []string {
	var lines []string
	if v.follow(ctx, from, store, task.ID) {
		lines = append(lines, fmt.Sprintf("(subscribed: you'll be notified when %s completes or blocks)", task.ID))
	}
	if task.Status == board.Ready {
		if why := v.dispatcher.Presence(task.Assignee); why != "" {
			lines = append(lines, "", "⚠ "+why)
		}
	}
	return lines
}

// Lays out a swarm of the goal: a root, a task of each worker, a verifier that gates their work and a synthesizer that sums it up
func (v *Verbs) swarm(c *call) (string, error) {
	goal := c.Rest(0)
	if goal == "" {
		return "", c.Wrong("Give the swarm a goal.")
	}
	var workers []board.SwarmWorker
	for _, text := range c.All("worker") {
		worker, err := board.ParseWorker(text)
		if err != nil {
			return "", c.Wrong(err.Error())
		}
		workers = append(workers, worker)
	}
	switch {
	case len(workers) == 0:
		return "", c.Wrong("At least one --worker is required.")
	case c.Value("verifier") == "":
		return "", c.Wrong("Set the verifier profile with --verifier.")
	case c.Value("synthesizer") == "":
		return "", c.Wrong("Set the synthesizer profile with --synthesizer.")
	}
	priority, _, err := c.number("priority")
	if err != nil {
		return "", err
	}
	effort, err := c.effort()
	if err != nil {
		return "", err
	}
	workspace, err := v.workspace(c, c.Value("workspace"), "--workspace")
	if err != nil {
		return "", err
	}
	project, unlinked := c.project()
	laid, err := c.store.Swarm(c.ctx, board.SwarmSpec{Goal: goal, Title: c.Value("title"), Workers: workers,
		Verifier: nobody(c.Value("verifier")), Synthesizer: nobody(c.Value("synthesizer")), Tenant: c.Value("tenant"), Key: c.Value("key"),
		CreatedBy: c.actor(), Priority: priority, Workspace: workspace, Effort: effort, Project: project, Unlinked: unlinked})
	if err != nil {
		return "", err
	}
	if c.Has("json") {
		return jsonText(object{{"root_id", laid.Root}, {"worker_ids", strs.List(laid.Workers)}, {"verifier_id", laid.Verifier},
			{"synthesizer_id", laid.Synthesizer}})
	}
	return fmt.Sprintf("Swarm root: %s\nWorkers: %s\nVerifier: %s\nSynthesizer: %s", laid.Root, strings.Join(laid.Workers, ", "), laid.Verifier,
		laid.Synthesizer), nil
}

// What a user is told of a task given to a profile while it is ready: why it would wait there rather than start, nothing when it
// starts
func (v *Verbs) waits(status, profile string) string {
	if status != board.Ready {
		return ""
	}
	if why := v.dispatcher.Presence(profile); why != "" {
		return "\n\n⚠ " + why
	}
	return ""
}

// Gives the task to a profile, or to nobody
func (v *Verbs) assign(c *call) (string, error) {
	if len(c.Words) != 2 {
		return "", c.Wrong("Give the task, then the profile to assign. Use none to unassign it.")
	}
	id, profile := c.Words[0], nobody(c.Words[1])
	landed, err := c.store.Assign(c.ctx, id, profile, c.actor(), "")
	if said, ok := v.refused(c.ctx, c.store, err, id, "no such task: "+id, "", "cannot assign "+id); ok {
		return "", errors.New(said)
	}
	if err != nil {
		return "", err
	}
	return "Assigned " + id + " to " + cmp.Or(profile, "(unassigned)") + v.waits(landed.Status, profile), nil
}

// Gives the task to another profile, stopping the worker that runs it first when asked
func (v *Verbs) reassign(c *call) (string, error) {
	if len(c.Words) != 2 {
		return "", c.Wrong("Give the task, then the profile to assign.")
	}
	id, profile := c.Words[0], nobody(c.Words[1])
	failed := fmt.Sprintf("cannot reassign %s (unknown id, or still running: add --reclaim to stop it first)", id)
	task, err := c.store.Task(c.ctx, id)
	switch {
	case errors.Is(err, board.ErrNoTask):
		return "", errors.New(v.missing(c.ctx, c.store, failed, id))
	case err != nil:
		return "", err
	}
	reclaimed := false
	if task.Status == board.Running {
		if !c.Has("reclaim") {
			return "", errors.New(failed)
		}
		_, err := c.store.Reclaim(c.ctx, id, c.Value("reason"), c.actor())
		if said, ok := v.refused(c.ctx, c.store, err, id, failed, "", "cannot reassign "+id); ok {
			return "", errors.New(said)
		}
		if err != nil {
			return "", err
		}
		reclaimed = true
	}
	landed, err := c.store.Assign(c.ctx, id, profile, c.actor(), "")
	if said, ok := v.refused(c.ctx, c.store, err, id, failed, "", "cannot reassign "+id); ok {
		return "", errors.New(said)
	}
	if err != nil {
		return "", err
	}
	done := "Reassigned " + id + " to " + cmp.Or(profile, "(unassigned)")
	if reclaimed {
		done += " (claim reclaimed)"
	}
	return done + v.waits(landed.Status, profile), nil
}

// Holds the worker of the task to a model, its provider and a reasoning effort from its next run on, or leaves it on the profile's own.
// The model named, none clearing it with its provider. With no model named, the id alone clears it as well, and --provider or --effort
// alone change only what they name, the rest of what the task holds kept
func (v *Verbs) setModel(c *call) (string, error) {
	if len(c.Words) == 0 || len(c.Words) > 2 {
		return "", c.Wrong("Give the task, then the model. Use none to keep the worker on its profile's model.")
	}
	id := c.Words[0]
	task, err := c.store.Task(c.ctx, id)
	switch {
	case errors.Is(err, board.ErrNoTask):
		return "", errors.New(v.missing(c.ctx, c.store, "no such task: "+id, id))
	case err != nil:
		return "", err
	}
	model, vendor, effort := task.Model, task.Provider, task.Effort
	switch {
	case len(c.Words) == 2:
		model, vendor = cleared(c.Words[1]), ""
	case !c.Has("provider") && !c.Has("effort"):
		model, vendor = "", ""
	}
	if c.Has("provider") {
		vendor = cleared(c.Value("provider"))
	}
	if c.Has("effort") {
		if effort, err = c.effort(); err != nil {
			return "", err
		}
	}
	_, err = c.store.SetModel(c.ctx, id, model, vendor, effort, c.actor())
	if said, ok := v.refused(c.ctx, c.store, err, id, "no such task: "+id, "", "cannot set the model for "+id); ok {
		return "", errors.New(said)
	}
	if err != nil {
		return "", err
	}
	switch {
	case model != "":
		label := model
		if vendor != "" {
			label = vendor + ":" + model
		}
		if effort != "" {
			label += ", reasoning effort " + effort
		}
		return fmt.Sprintf("Set model override on %s: %s (applies on next dispatch)", id, label), nil
	case task.Model == "" && effort != "":
		return fmt.Sprintf("Set reasoning effort on %s: %s (applies on next dispatch)", id, effort), nil
	case effort != "":
		return fmt.Sprintf("Cleared model override on %s (worker uses its profile default), reasoning effort %s (applies on next dispatch)",
			id, effort), nil
	}
	return fmt.Sprintf("Cleared model override on %s (worker uses its profile default)", id), nil
}

// rehome points the task at another workspace from its next run, given in create's --workspace and --branch syntax. It fixes a task
// that an import parked because its folder was on the original computer
func (v *Verbs) rehome(c *call) (string, error) {
	if len(c.Words) != 2 {
		return "", c.Wrong("Give the task, then its workspace: scratch, worktree, worktree:<path>, dir or dir:<path>.")
	}
	id := c.Words[0]
	workspace, err := v.workspace(c, c.Words[1], "workspace")
	if err != nil {
		return "", err
	}
	landed, err := c.store.Rehome(c.ctx, id, workspace, c.actor())
	if said, ok := v.refused(c.ctx, c.store, err, id, "no such task: "+id, "", "cannot set the workspace for "+id); ok {
		return "", errors.New(said)
	}
	if err != nil {
		return "", err
	}
	task, err := c.store.Task(c.ctx, id)
	if err != nil {
		return "", err
	}
	where := task.Workspace.Kind
	switch {
	case task.Workspace.Path != "":
		where += " @ " + task.Workspace.Path
	case task.Workspace.Kind == board.Scratch:
		where += ", a private folder created by the board"
	case task.Workspace.Kind == board.Worktree:
		where += ", created on start under .worktrees in the board's default repository"
	}
	if task.Workspace.Branch != "" {
		where += " on the branch " + task.Workspace.Branch
	}
	lines := []string{fmt.Sprintf("Workspace for %s: %s (applies on next dispatch)", id, where)}
	if landed.Note != "" {
		lines = append(lines, landed.Note)
	}
	if task.Status == board.Triage {
		lines = append(lines, fmt.Sprintf("It waits in triage: /kanban specify %s writes it up and moves it on.", id))
	}
	return strings.Join(lines, "\n"), nil
}

// Stops the worker that runs the task and puts the task back where it was claimed from
func (v *Verbs) reclaim(c *call) (string, error) {
	id, err := c.One("Give the task to reclaim.")
	if err != nil {
		return "", err
	}
	failed := "cannot reclaim " + id + " (not running or unknown id)"
	_, err = c.store.Reclaim(c.ctx, id, c.Value("reason"), c.actor())
	if said, ok := v.refused(c.ctx, c.store, err, id, failed, failed, "cannot reclaim "+id); ok {
		return "", errors.New(said)
	}
	if err != nil {
		return "", err
	}
	return "Reclaimed " + id, nil
}

// Adds a comment to the task: the rest of the line after its id as typed, its line breaks kept, cut to --max-len characters when given
func (v *Verbs) comment(c *call) (string, error) {
	if len(c.Words) < 2 {
		return "", c.Wrong("Give the task, then the comment.")
	}
	id, body := c.Words[0], c.Text(1)
	most, given, err := c.number("max-len")
	switch {
	case err != nil:
		return "", err
	case given && most < 1:
		return "", c.Wrong("--max-len takes a number of characters of 1 or more.")
	case given && utf8.RuneCountInString(body) > most:
		mark := fmt.Sprintf("\n\n[trimmed to %d chars by --max-len]", most)
		body = strings.TrimRightFunc(strs.Head(body, max(most-utf8.RuneCountInString(mark), 0)), unicode.IsSpace) + mark
	}
	_, err = c.store.Comment(c.ctx, id, c.actor(), body)
	switch {
	case errors.Is(err, board.ErrNoTask):
		return "", errors.New(v.missing(c.ctx, c.store, "no such task: "+id, id))
	case err != nil:
		return "", err
	}
	return "Comment added to " + id, nil
}

// Keeps a file of this computer as an attachment of the task, one the tools may read, inside the session's own folder for words typed in a session
func (v *Verbs) attach(c *call) (string, error) {
	if len(c.Words) != 2 {
		return "", c.Wrong("Give the task, then the file to attach.")
	}
	id := c.Words[0]
	path, err := v.path(c, c.Words[1])
	if err != nil {
		return "", err
	}
	if refusal := v.host.Unreadable(v.boards.Settings(c.from.Profile), path); refusal != "" {
		return "", errors.New(strs.Full(refusal))
	}
	if !fsx.IsFile(path) {
		return "", errors.New("kanban: no such file: " + path)
	}
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	kept, err := c.store.Attach(c.ctx, id, cmp.Or(c.Value("name"), filepath.Base(path)), c.Value("type"), file, c.actor())
	switch {
	case errors.Is(err, board.ErrNoTask):
		return "", errors.New(v.missing(c.ctx, c.store, "no such task: "+id, id))
	case err != nil:
		return "", err
	}
	return fmt.Sprintf("Attached %s to %s (attachment %d, %d bytes)", kept.Name, id, kept.ID, kept.Size), nil
}

// Lists the files kept with the task
func (v *Verbs) attachments(c *call) (string, error) {
	id, err := c.One("Give the task to list attachments for.")
	if err != nil {
		return "", err
	}
	if _, err := c.store.Task(c.ctx, id); errors.Is(err, board.ErrNoTask) {
		return "", errors.New(v.missing(c.ctx, c.store, "no such task: "+id, id))
	} else if err != nil {
		return "", err
	}
	kept, err := c.store.Attachments(c.ctx, id)
	if err != nil {
		return "", err
	}
	if c.Has("json") {
		out := make([]object, len(kept))
		for i, file := range kept {
			out[i] = object{{"id", file.ID}, {"filename", file.Name}, {"content_type", strs.Nullable(file.Type)}, {"size", file.Size},
				{"uploaded_by", strs.Nullable(file.By)}, {"stored_path", file.Path}, {"created_at", seconds(file.At)}}
		}
		return jsonText(out)
	}
	if len(kept) == 0 {
		return "No attachments on " + id, nil
	}
	lines := []string{fmt.Sprintf("Attachments on %s:", id)}
	for _, file := range kept {
		lines = append(lines, fmt.Sprintf("  [%d] %s  (%d bytes, %s, by %s)", file.ID, file.Name, file.Size, cmp.Or(file.Type, "-"),
			cmp.Or(file.By, "-")), "        "+file.Path)
	}
	return strings.Join(lines, "\n"), nil
}

// Removes an attachment by its number
func (v *Verbs) detach(c *call) (string, error) {
	word, err := c.One("Give the attachment number. /kanban attachments <id> lists a task's attachments.")
	if err != nil {
		return "", err
	}
	number, err := strconv.ParseInt(word, 10, 64)
	if err != nil {
		return "", c.Wrong(fmt.Sprintf("An attachment is named by its number, such as 3, not %s.", strs.Typed(word)))
	}
	kept, err := c.store.Detach(c.ctx, number)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("Deleted attachment %d (%s) from %s", number, kept.Name, kept.Task), nil
}

// Marks each task done, the goal judge asked first of a goal-mode one
func (v *Verbs) complete(c *call) (string, error) {
	targets := c.targets(c.Words)
	if len(targets) == 0 {
		return "", c.Wrong("Give one or more tasks to complete.")
	}
	if len(targets) > 1 && (c.Has("summary") || c.Has("metadata")) {
		return "", c.Wrong("--summary / --metadata are per-task and can't be used with multiple ids (would apply the same handoff to every " +
			"task). Complete tasks one at a time, or drop the flags for the bulk close.")
	}
	metadata, err := c.metadata()
	if err != nil {
		return "", err
	}
	done := board.Completion{Force: c.Has("force"), Summary: c.Value("summary"), Result: c.Value("result"), Metadata: metadata,
		Actor: c.actor()}
	return bulk(c.ctx, targets, "complete", func(id string) (string, bool, error) {
		return v.completed(c.ctx, c.from, c.store, id, done)
	})
}

// Marks the task done with the hand-off, the goal judge asked first of a goal-mode task: what became of it, false when it was refused
func (v *Verbs) completed(ctx context.Context, from From, store *board.Store, id string, done board.Completion) (string, bool, error) {
	failed := "cannot complete " + id + " (unknown id or terminal state)"
	task, err := store.Task(ctx, id)
	switch {
	case errors.Is(err, board.ErrNoTask):
		return v.missing(ctx, store, failed, id), false, nil
	case err != nil:
		return "", false, err
	}
	if task.Goal {
		evidence := cmp.Or(strings.TrimSpace(done.Summary), strings.TrimSpace(done.Result))
		if said := v.judged(ctx, from, store, task, evidence, "completion",
			"Re-scope the task with /kanban edit, or block it with /kanban block.",
			"Provide evidence matching the task's acceptance criteria."); said != "" {
			return said, false, nil
		}
	}
	_, _, err = store.Complete(ctx, id, done)
	if refusal, ok := errors.AsType[*board.Refusal](err); ok {
		switch refusal.Kind {
		case board.RefusedLive:
			return fmt.Sprintf("cannot complete %s: a worker is running it. Wait for it, /kanban reclaim %s to stop it, or add --force.",
				id, id), false, nil
		case board.RefusedEvidence:
			return fmt.Sprintf("cannot complete %s: %s. Pass --result/--summary describing what was done (an empty completion is not "+
				"evidence).", id, refusal.Message), false, nil
		}
	}
	if said, ok := v.refused(ctx, store, err, id, failed, failed, "cannot complete "+id); ok {
		return said, false, nil
	}
	if err != nil {
		return "", false, err
	}
	return "Completed " + id, true, nil
}

// What the goal judge says against handing the goal-mode task off with the evidence: the line that refuses it, empty to let it through. It
// judges on the session the words were typed in, otherwise on the last worker session of the task. A judge that can't be reached, or no
// session to judge on, lets the hand-off through. A judge that finds the goal not met yet with no word of why still refuses it
func (v *Verbs) judged(ctx context.Context, from From, store *board.Store, task board.Task, evidence, handoff, blocked, more string) string {
	session := from.Session
	if session == "" {
		runs, err := store.Runs(ctx, task.ID)
		if err != nil {
			log.Warn().Str("task", task.ID).Err(err).
				Msg("A goal-mode task's runs could not be read for its goal judge, so its handoff was accepted")
			return ""
		}
		for _, run := range slices.Backward(runs) {
			if run.Session != "" {
				session = run.Session
				break
			}
		}
	}
	if session == "" {
		log.Info().Str("task", task.ID).
			Msg("A goal-mode task was handed off with no session for the goal judge to judge on, so it went through")
		return ""
	}
	verdict, err := v.host.Judge(ctx, v.boards.Settings(from.Profile), session, strings.TrimSpace(task.Title+"\n\n"+task.Body), evidence)
	if err != nil {
		log.Warn().Str("task", task.ID).Err(err).
			Msg("The goal judge could not be reached, so a goal-mode task's handoff was accepted")
		return ""
	}
	reason := cmp.Or(strings.TrimSuffix(strings.TrimSpace(verdict.Reason), "."), "the judge did not give a reason")
	switch {
	case verdict.Done:
		return ""
	case verdict.Blocked:
		return fmt.Sprintf("kanban: goal %s for %s rejected because the judge ruled the goal unachievable: %s. %s", handoff, task.ID, reason,
			blocked)
	}
	return fmt.Sprintf("kanban: goal %s for %s rejected by judge: %s. %s", handoff, task.ID, reason, more)
}

// Changes the title, the details or the priority of the task, or the result of a done task with the summary and metadata of its last
// completion
func (v *Verbs) edit(c *call) (string, error) {
	id, err := c.One("Give the task to edit.")
	if err != nil {
		return "", err
	}
	if !c.Has("result") && (c.Has("summary") || c.Has("metadata")) {
		return "", c.Wrong("--summary and --metadata require --result.")
	}
	change := board.Edit{Title: c.Pointer("title"), Body: c.Pointer("body"), Result: c.Pointer("result"), Summary: c.Pointer("summary")}
	priority, given, err := c.number("priority")
	if err != nil {
		return "", err
	}
	if given {
		change.Priority = &priority
	}
	if change.Metadata, err = c.metadata(); err != nil {
		return "", err
	}
	if change.Title == nil && change.Body == nil && change.Priority == nil && change.Result == nil {
		return "", c.Wrong("Provide --title, --body, --priority, or --result.")
	}
	failed := "cannot edit " + id + " (unknown id, or --result used on a task that is not done)"
	_, err = c.store.Edit(c.ctx, id, change, c.actor())
	if said, ok := v.refused(c.ctx, c.store, err, id, failed, failed, "cannot edit "+id); ok {
		return "", errors.New(said)
	}
	if err != nil {
		return "", err
	}
	return "Edited " + id, nil
}

// Blocks the task, and those --ids names, the words after its id kept as why
func (v *Verbs) block(c *call) (string, error) {
	if len(c.Words) == 0 {
		return "", c.Wrong("Give the task to block, then the reason.")
	}
	reason, kind := c.Rest(1), c.Value("kind")
	return bulk(c.ctx, c.targets(c.Words[:1]), "block", func(id string) (string, bool, error) {
		return v.blocked(c.ctx, c.store, c.actor(), id, 0, kind, reason)
	})
}

// Blocks the task of the kind for the reason, kept as a comment, closing the run given, none for a task no worker holds: where it landed,
// false when it was refused
func (v *Verbs) blocked(ctx context.Context, store *board.Store, actor, id string, run int64, kind, reason string) (string, bool, error) {
	reason = strings.TrimSpace(reason)
	landed, err := store.Block(ctx, id, board.Blocking{Run: run, Reason: reason, Kind: kind, Actor: actor})
	if said, ok := v.refused(ctx, store, err, id, "cannot block "+id, "cannot block "+id, "cannot block "+id); ok {
		return said, false, nil
	}
	if err != nil {
		return "", false, err
	}
	remark(ctx, store, actor, id, "BLOCKED", reason)
	switch {
	case landed.Status == board.Todo:
		return id + " → todo (dependency wait)" + suffix(reason), true, nil
	case landed.Status == board.Triage:
		verdict := "orchestration attention needed"
		if landed.Kind == board.NeedsInput {
			verdict = "needs a human decision"
		}
		return id + " → triage (unblock loop detected — " + verdict + ")" + suffix(reason), true, nil
	case landed.Asked == board.Dependency:
		return "Blocked " + id + " as needs_input (no open parent to wait on)" + suffix(reason), true, nil
	}
	return "Blocked " + id + suffix(reason), true, nil
}

// Parks the task, and those --ids names, until a time or an unblock, the words after its id kept as why
func (v *Verbs) schedule(c *call) (string, error) {
	if len(c.Words) == 0 {
		return "", c.Wrong("Give the task to schedule, then the reason.")
	}
	until, err := c.until()
	if err != nil {
		return "", err
	}
	reason := c.Rest(1)
	return bulk(c.ctx, c.targets(c.Words[:1]), "schedule", func(id string) (string, bool, error) {
		return v.scheduled(c.ctx, c.store, c.actor(), id, 0, reason, until)
	})
}

// Parks the task until the time, none for an unblock alone, the reason kept as a comment, closing the run given, none for a task no worker
// holds: what became of it, false when it was refused
func (v *Verbs) scheduled(ctx context.Context, store *board.Store, actor, id string, run int64, reason string,
	until time.Time) (string, bool, error) {
	reason = strings.TrimSpace(reason)
	_, err := store.Schedule(ctx, id, board.Scheduling{Run: run, Reason: reason, Until: until, Actor: actor})
	if said, ok := v.refused(ctx, store, err, id, "cannot schedule "+id, "cannot schedule "+id, "cannot schedule "+id); ok {
		return said, false, nil
	}
	if err != nil {
		return "", false, err
	}
	remark(ctx, store, actor, id, "SCHEDULED", reason)
	said := "Scheduled " + id
	if !until.IsZero() {
		said += " until " + when(until)
	}
	return said + suffix(reason), true, nil
}

// Sends each blocked or scheduled task back to work
func (v *Verbs) unblock(c *call) (string, error) {
	targets := c.targets(c.Words)
	if len(targets) == 0 {
		return "", c.Wrong("Give one or more tasks to unblock.")
	}
	reason := c.Value("reason")
	return bulk(c.ctx, targets, "unblock", func(id string) (string, bool, error) {
		return v.unblocked(c.ctx, c.store, c.actor(), id, reason)
	})
}

// Sends the blocked or scheduled task back to work, the reason kept as a comment: what became of it, false when it was refused
func (v *Verbs) unblocked(ctx context.Context, store *board.Store, actor, id, reason string) (string, bool, error) {
	reason = strings.TrimSpace(reason)
	_, err := store.Unblock(ctx, id, reason, actor)
	failed := "cannot unblock " + id + " (not blocked/scheduled?)"
	if said, ok := v.refused(ctx, store, err, id, "no such task: "+id, failed, "cannot unblock "+id); ok {
		return said, false, nil
	}
	if err != nil {
		return "", false, err
	}
	remark(ctx, store, actor, id, "UNBLOCK", reason)
	return "Unblocked " + id + suffix(reason), true, nil
}

// Moves a todo or blocked task, and those --ids names, to ready by hand, or says whether each may with --dry-run
func (v *Verbs) promote(c *call) (string, error) {
	if len(c.Words) == 0 {
		return "", c.Wrong("Give the task to promote, then the reason.")
	}
	reason, dry := c.Rest(1), c.Has("dry-run")
	if c.Has("json") {
		return v.promotions(c, reason, dry)
	}
	return bulk(c.ctx, c.targets(c.Words[:1]), "promote", func(id string) (string, bool, error) {
		return v.promoted(c.ctx, c.store, c.actor(), id, reason, dry)
	})
}

// What promote answers with --json: an object of each task, whether it moved or would move to ready and why not, the object alone for
// one task and the list of them for several. An error holding that JSON when any was refused, so a refusal reads as one
func (v *Verbs) promotions(c *call, reason string, dry bool) (string, error) {
	var results []object
	failed := false
	for _, id := range c.targets(c.Words[:1]) {
		_, err := c.store.Promote(c.ctx, id, reason, c.actor(), dry)
		problem := ""
		refusal, refused := errors.AsType[*board.Refusal](err)
		switch {
		case refused:
			problem = refusal.Message
		case errors.Is(err, board.ErrNoTask):
			problem = fmt.Sprintf("task %s not found", id)
		case err != nil:
			problem = strs.Line(err.Error())
		}
		failed = failed || problem != ""
		results = append(results, object{{"task_id", id}, {"promoted", problem == ""}, {"dry_run", dry}, {"reason", strs.Nullable(reason)},
			{"error", strs.Nullable(problem)}})
	}
	text, err := jsonText(oneOrMany(results))
	switch {
	case err != nil:
		return "", err
	case failed:
		return "", errors.New(text)
	}
	return text, nil
}

// Moves the todo or blocked task to ready, a dry run only checking that it may: what became of it, false when it was refused
func (v *Verbs) promoted(ctx context.Context, store *board.Store, actor, id, reason string, dry bool) (string, bool, error) {
	reason = strings.TrimSpace(reason)
	_, err := store.Promote(ctx, id, reason, actor, dry)
	if said, ok := v.refused(ctx, store, err, id, "no such task: "+id, "", "cannot promote "+id); ok {
		return said, false, nil
	}
	if err != nil {
		return "", false, err
	}
	if dry {
		return "Would promote " + id + " -> ready (dry)" + suffix(reason), true, nil
	}
	return "Promoted " + id + " -> ready" + suffix(reason), true, nil
}

// Hands the task to review, the goal judge asked first of a goal-mode one
func (v *Verbs) requestReview(c *call) (string, error) {
	id, err := c.One("Give the task to send to review.")
	if err != nil {
		return "", err
	}
	metadata, err := c.metadata()
	if err != nil {
		return "", err
	}
	return answer(v.reviewing(c.ctx, c.from, c.store, id, board.ReviewRequest{Force: c.Has("force"), Summary: c.Value("summary"),
		Reviewer: nobody(c.Value("reviewer")), Metadata: metadata}))
}

// Hands the task to the reviewer the request names, otherwise to the one whose review last sent it back, the goal judge asked first of a
// goal-mode task: what became of it, false when it was refused
func (v *Verbs) reviewing(ctx context.Context, from From, store *board.Store, id string, request board.ReviewRequest) (string, bool, error) {
	head := "cannot request review for " + id
	task, err := store.Task(ctx, id)
	switch {
	case errors.Is(err, board.ErrNoTask):
		return v.missing(ctx, store, head+": not running/ready?", id), false, nil
	case err != nil:
		return "", false, err
	}
	if task.Goal {
		if said := v.judged(ctx, from, store, task, strings.TrimSpace(request.Summary), "review handoff",
			"Record the block with /kanban block instead of requesting review.", "Provide acceptance evidence matching the task."); said != "" {
			return said, false, nil
		}
	}
	request.Actor = cmp.Or(strings.TrimSpace(from.Profile), "user")
	landed, _, err := store.RequestReview(ctx, id, request)
	if said, ok := v.refused(ctx, store, err, id, head+": not running/ready?", "", head); ok {
		return said, false, nil
	}
	if err != nil {
		return "", false, err
	}
	said := "Requested review for " + id
	if landed.Run != 0 {
		if run, err := store.Run(ctx, landed.Run); err == nil && run.Summary != "" {
			said += ": " + run.Summary
		}
	}
	return said, true, nil
}

// Sends the task a review runs back to its implementer with the changes to make: the rest of the line after its id as typed
func (v *Verbs) requestChanges(c *call) (string, error) {
	if len(c.Words) < 2 {
		return "", c.Wrong("Give the task, then the requested changes.")
	}
	id := c.Words[0]
	head := "cannot request changes for " + id
	_, implementer, err := c.store.RequestChanges(c.ctx, id, 0, c.Text(1), c.actor())
	if said, ok := v.refused(c.ctx, c.store, err, id, head+": no such task", "", head); ok {
		return "", errors.New(said)
	}
	if err != nil {
		return "", err
	}
	said := "Requested changes for " + id
	if implementer != "" {
		said += ", routed to " + implementer
	}
	return said, nil
}

// Sends each task waiting for review back to its implementer for changes
func (v *Verbs) reopenReview(c *call) (string, error) {
	targets := c.targets(c.Words)
	if len(targets) == 0 {
		return "", c.Wrong("Give one or more tasks to send back from review.")
	}
	reason := c.Value("reason")
	return bulk(c.ctx, targets, "reopen", func(id string) (string, bool, error) {
		return v.sentBack(c.ctx, c.store, c.actor(), id, reason)
	})
}

// Sends the task waiting for review back to its implementer, the reason kept as a comment with what it holds of secrets masked: what
// became of it, false when it was refused
func (v *Verbs) sentBack(ctx context.Context, store *board.Store, actor, id, reason string) (string, bool, error) {
	reason = strings.TrimSpace(redact.Text("", strings.TrimSpace(reason), redact.Mode{Force: true, Read: true, Secret: true}))
	_, err := store.ReopenReview(ctx, id, reason, actor)
	failed := "cannot reopen " + id + " (not in review?)"
	if said, ok := v.refused(ctx, store, err, id, "no such task: "+id, failed, "cannot reopen "+id); ok {
		return said, false, nil
	}
	if err != nil {
		return "", false, err
	}
	remark(ctx, store, actor, id, "CHANGES REQUESTED", reason)
	return "Reopened " + id + suffix(reason), true, nil
}

// Brings each done or archived task back, with the tasks that build on it
func (v *Verbs) reopen(c *call) (string, error) {
	targets := c.targets(c.Words)
	if len(targets) == 0 {
		return "", c.Wrong("Give one or more tasks to reopen.")
	}
	reason := c.Value("reason")
	return bulk(c.ctx, targets, "reopen", func(id string) (string, bool, error) {
		return v.reopened(c.ctx, c.store, c.actor(), id, reason)
	})
}

// Brings the done or archived task back, the reason kept as a comment: what became of it, false when it was refused
func (v *Verbs) reopened(ctx context.Context, store *board.Store, actor, id, reason string) (string, bool, error) {
	reason = strings.TrimSpace(reason)
	_, err := store.Reopen(ctx, id, reason, actor)
	failed := "cannot reopen " + id + " (not done or archived?)"
	if said, ok := v.refused(ctx, store, err, id, "no such task: "+id, failed, "cannot reopen "+id); ok {
		return said, false, nil
	}
	if err != nil {
		return "", false, err
	}
	remark(ctx, store, actor, id, "REOPENED", reason)
	return "Reopened " + id + suffix(reason), true, nil
}

// Takes each task off the board
func (v *Verbs) archive(c *call) (string, error) {
	targets := c.targets(c.Words)
	if len(targets) == 0 {
		return "", c.Wrong("Give one or more tasks to archive.")
	}
	return bulk(c.ctx, targets, "archive", func(id string) (string, bool, error) {
		return v.archived(c.ctx, c.store, c.actor(), id)
	})
}

// Takes the task off the board: what became of it, false when it was refused
func (v *Verbs) archived(ctx context.Context, store *board.Store, actor, id string) (string, bool, error) {
	_, err := store.Archive(ctx, id, actor)
	if said, ok := v.refused(ctx, store, err, id, "no such task: "+id, "cannot archive "+id, "cannot archive "+id); ok {
		return said, false, nil
	}
	if err != nil {
		return "", false, err
	}
	return "Archived " + id, true, nil
}

// Deletes each archived task for good, its files with it
func (v *Verbs) drop(c *call) (string, error) {
	targets := c.targets(c.Words)
	if len(targets) == 0 {
		return "", c.Wrong("Give one or more archived tasks to delete.")
	}
	return bulk(c.ctx, targets, "delete", func(id string) (string, bool, error) {
		err := c.store.Delete(c.ctx, id, c.actor())
		if said, ok := v.refused(c.ctx, c.store, err, id, "no such task: "+id, "cannot delete "+id+" (it must be archived first)",
			"cannot delete "+id); ok {
			return said, false, nil
		}
		if err != nil {
			return "", false, err
		}
		return "Deleted " + id, true, nil
	})
}

// Makes the child wait on the parent
func (v *Verbs) link(c *call) (string, error) {
	if len(c.Words) != 2 {
		return "", c.Wrong("Give the parent, then the child that depends on it.")
	}
	parent, child := c.Words[0], c.Words[1]
	linked, err := c.store.Link(c.ctx, parent, child, 0, c.actor())
	if err != nil {
		return "", err
	}
	said := fmt.Sprintf("Linked %s -> %s", parent, child)
	if linked.Demoted {
		said += fmt.Sprintf("\nNote: %s was ready and is now todo because parent %s is not done yet. The ready -> running claim re-checks "+
			"parents, so the child only runs after the parent completes. Use `/kanban unlink %s %s` to run it now.", child, parent, parent,
			child)
	}
	return said, nil
}

// Lets the child stop waiting on the parent
func (v *Verbs) unlink(c *call) (string, error) {
	if len(c.Words) != 2 {
		return "", c.Wrong("Give the parent, then the child that depends on it.")
	}
	parent, child := c.Words[0], c.Words[1]
	removed, err := c.store.Unlink(c.ctx, parent, child, c.actor())
	switch {
	case err != nil:
		return "", err
	case !removed:
		return "", fmt.Errorf("No such link: %s -> %s", parent, child)
	}
	return fmt.Sprintf("Unlinked %s -> %s", parent, child), nil
}

// move applies one of the board's moves to the task when the screen requests it, after the user agrees to stop the task's running
// worker. A hand-off closes the worker's run, a block or a park closes that run the same way as the worker's own block or park and stops
// its turn, and an archive stops it as usual. Each move saves the reason in its usual way. A block waits on the given kind, or on any
// kind when kind is empty. A park lasts until the given time, and the zero time means an unblock. A user who marks a task done provides
// the completion evidence and passes a swarm verifier's gate. It returns a note only when there is more to report than the new column,
// which the screen already shows: a block that went to triage as a loop or was saved as needs_input with no parent task, or a warning
// about a ready task that can't start yet. It returns an error when the task did not move
func (v *Verbs) move(ctx context.Context, from From, store *board.Store, task board.Task, by, reason, kind string,
	until time.Time) (string, error) {
	actor, id := cmp.Or(strings.TrimSpace(from.Profile), "user"), task.ID
	live := task.Status == board.Running && store.Alive(id)
	run := int64(0)
	if live && (by == "block" || by == "schedule") {
		run = task.Run
	}
	var said string
	var ok bool
	var err error
	switch by {
	case "specify":
		v.start(from, store, "specify", []string{id}, actor)
		return "", nil
	case "promote":
		said, ok, err = v.promoted(ctx, store, actor, id, reason, false)
	case "unblock":
		said, ok, err = v.unblocked(ctx, store, actor, id, reason)
	case "request-review":
		said, ok, err = v.reviewing(ctx, from, store, id, board.ReviewRequest{Force: live, Summary: reason})
	case "reopen-review":
		said, ok, err = v.sentBack(ctx, store, actor, id, reason)
	case "block":
		said, ok, err = v.blocked(ctx, store, actor, id, run, kind, reason)
	case "schedule":
		said, ok, err = v.scheduled(ctx, store, actor, id, run, reason, until)
	case "complete":
		done := board.Completion{Force: live, Summary: reason, Actor: actor}
		if done.Summary == "" && task.Status != board.Review {
			done.Summary = fmt.Sprintf("Marked done by %s on the Kanban screen.", actor)
		}
		if task.Role == board.RoleVerifier {
			done.Metadata = map[string]any{"gate": "pass"}
		}
		said, ok, err = v.completed(ctx, from, store, id, done)
	case "reopen":
		said, ok, err = v.reopened(ctx, store, actor, id, reason)
	case "archive":
		said, ok, err = v.archived(ctx, store, actor, id)
	default:
		return "", fmt.Errorf("The board has no move %s.", by)
	}
	if _, err := answer(said, ok, err); err != nil {
		return "", err
	}
	// The run of the worker closed with the move, so the turn it still runs is stopped
	if run != 0 {
		v.host.CancelOf(task.Assignee, board.Source, board.Origin(store.Slug(), id, run),
			"The task was moved to another column on the Kanban screen.")
	}
	now, err := store.Task(ctx, id)
	if err != nil {
		return "", nil
	}
	switch {
	case by == "block" && (now.Status == board.Triage || kind == board.Dependency && now.Status == board.Blocked):
		return said, nil
	case now.Status == board.Ready:
		if why := v.dispatcher.Presence(now.Assignee); why != "" {
			return "⚠ " + why, nil
		}
	}
	return "", nil
}
