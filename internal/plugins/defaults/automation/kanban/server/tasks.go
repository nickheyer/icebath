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
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Limit for querying all events of a task.
const everything = 1 << 30

// refused translates board.ErrNoTask and *board.Refusal errors into user-facing failure text.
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

// missing appends the actual board slug if task id exists on another initialized board.
func (v *Verbs) missing(ctx context.Context, store *board.Store, text, id string) string {
	boards, err := v.boards.List(false)
	if err != nil || strings.TrimSpace(id) == "" {
		return text
	}
	for _, other := range boards {
		// Skip uninitialized boards so searching does not create the default board.
		if other.Slug == store.Slug() || !v.boards.Made(other.Slug) {
			continue
		}
		opened, err := v.boards.Open(other.Slug)
		if err != nil {
			continue
		}
		if _, err := opened.Task(ctx, id); err == nil {
			return fmt.Sprintf("%s (it is on board %s; pass --board %s)", text, other.Slug, other.Slug)
		}
	}
	return text
}

// answer returns said, or an error if err is non-nil or ok is false.
func answer(said string, ok bool, err error) (string, error) {
	switch {
	case err != nil:
		return "", err
	case !ok:
		return "", errors.New(said)
	}
	return said, nil
}

// bulk applies change to each target task in order, reporting per-task results and returning an error if any failed or ctx canceled.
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

// remark records a non-empty transition reason as a task comment prefixed with mark.
func remark(ctx context.Context, store *board.Store, actor, id, mark, reason string) {
	if reason == "" {
		return
	}
	if _, err := store.Comment(ctx, id, actor, tools.AuthorOf(ctx), tools.GuardOf(ctx), mark+": "+reason); err != nil {
		log.Warn().Str("board", store.Slug()).Str("task", id).Err(err).Msg("Failed to save transition reason as task comment")
	}
}

// effortOf normalizes and validates a reasoning effort level.
func effortOf(text string) (string, error) {
	effort := strings.ToLower(strings.TrimSpace(text))
	if effort != "" && !slices.Contains(provider.Efforts, effort) {
		return "", fmt.Errorf("Reasoning effort must be %s.", strs.Or(provider.Efforts))
	}
	return effort, nil
}

// cleared trims word and maps "none", "-", or "null" to an empty string.
func cleared(word string) string {
	switch strings.ToLower(strings.TrimSpace(word)) {
	case "none", "-", "null":
		return ""
	}
	return strings.TrimSpace(word)
}

// nobody normalizes a profile name to lowercase, mapping "none", "-", or "null" to empty.
func nobody(word string) string {
	return strings.ToLower(cleared(word))
}

// effort parses and validates the --effort flag.
func (c *call) effort() (string, error) {
	effort, err := effortOf(c.Value("effort"))
	if err != nil {
		return "", c.Wrong(err.Error())
	}
	return effort, nil
}

// metadata parses the --metadata flag as a JSON object.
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

// length parses a duration flag as seconds or a duration string (e.g., 30s, 5m, 2h, 1d).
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

// until parses the --until flag as an RFC 3339 timestamp, local date/time, or relative duration in the future.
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
			return time.Time{}, c.Wrong(fmt.Sprintf("--until is %s, which is in the past. Specify a future time.", text))
		}
		return at, nil
	}
	if length, ok := runner.Interval(text); ok {
		return time.Now().Add(length), nil
	}
	return time.Time{}, c.Wrong(fmt.Sprintf("--until expects a timestamp like 2026-12-01 09:00, a date like 2026-12-01, or a duration "+
		"like 2h or 3d, not %s.", text))
}

// workspace parses a workspace spec (scratch, worktree[:path], dir[:path]) and optional --branch flag.
func (v *Verbs) workspace(c *call, text, named string) (board.Workspace, error) {
	var out board.Workspace
	kind, path, pathed := strings.Cut(text, ":")
	kind = strings.ToLower(strings.TrimSpace(kind))
	switch {
	case text == "":
	case kind != board.Scratch && kind != board.Worktree && kind != board.Dir, pathed && kind == board.Scratch:
		return board.Workspace{}, c.Wrong(fmt.Sprintf("Unknown %s value '%s': use scratch, worktree, worktree:<path>, dir, or "+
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
	// Project tasks default to worktree, so the store validates branch compatibility against the resolved kind.
	branch := c.Value("branch")
	if branch == "" {
		return board.Workspace{}, c.Wrong("--branch requires a non-empty name.")
	}
	out.Branch = branch
	return out, nil
}

// project returns the --project flag value and whether "none" or "-" was specified to unlink from the board project.
func (c *call) project() (string, bool) {
	text := c.Value("project")
	if board.NoProject(text) {
		return "", true
	}
	return text, false
}

// read loads task body text from a local file, enforcing profile readability and attachment size limits.
func (v *Verbs) read(c *call, typed string) (string, error) {
	if strings.TrimSpace(typed) == "" {
		return "", c.Wrong("--body-file requires a file path.")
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
		return "", fmt.Errorf("File %s does not exist locally.", path)
	case info.Size() > board.AttachmentLimit:
		return "", fmt.Errorf("File %s exceeds the %s limit for --body-file.", path,
			strs.Size(board.AttachmentLimit))
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return strings.ToValidUTF8(strings.TrimPrefix(string(data), string(rune(0xfeff))), string(utf8.RuneError)), nil
}

// outcomes filters runs by the --outcome flag, supporting "running" for active runs.
func (c *call) outcomes(runs []board.Run) ([]board.Run, error) {
	want := strings.ToLower(c.Value("outcome"))
	switch {
	case want == "":
		return runs, nil
	case !slices.Contains(endings, want):
		return nil, c.Wrong(fmt.Sprintf("--outcome must be %s, not %s.", strs.Or(endings), strs.Typed(want)))
	}
	return slices.DeleteFunc(slices.Clone(runs), func(run board.Run) bool {
		if want == "running" {
			return !run.Ended.IsZero()
		}
		return run.Outcome != want
	}), nil
}

// list prints filtered tasks on the target board after recomputing ready transitions.
func (v *Verbs) list(c *call) (string, error) {
	if err := c.bare(); err != nil {
		return "", err
	}
	assignee := c.Value("assignee")
	if c.Has("mine") && assignee == "" {
		assignee = c.actor()
	}
	// Resolve project ID/slug/name, or unlink filter when "none" or "-" is passed.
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
		// Exclude an uninitialized default board from the count of other boards.
		others := len(boards) - 1
		if !v.boards.Made(board.Default) && c.slug != board.Default {
			others--
		}
		if others > 0 {
			lines = append(lines, fmt.Sprintf("Board: %s (%d other board%s, see `/kanban boards`)", c.slug, others, plural(others)), "")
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

// retries formats the task's effective failure limit and its source.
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

// show prints full task details, relations, comments, events, runs, and diagnostics.
func (v *Verbs) show(c *call) (string, error) {
	id, err := c.One("Specify the task to show.")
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
		// Place diagnostics last under the "warnings" key used by KanbanService.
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
		// Format project ID as title and slug (or archived/missing status).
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

// create adds a task, subscribes the originating target if enabled, and reports ready-state wait reasons.
func (v *Verbs) create(c *call) (string, error) {
	title := joined(c.Words)
	if title == "" {
		return "", c.Wrong("Specify a task title.")
	}
	body := c.Value("body")
	if c.Has("body-file") {
		if c.Has("body") {
			return "", c.Wrong("Specify --body or --body-file, not both.")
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
		Blocked: c.Has("blocked"), Session: c.from.Session, CreatedBy: c.actor(), Project: project, Unlinked: unlinked,
		By: tools.AuthorOf(c.ctx), Guard: tools.GuardOf(c.ctx)})
	if err != nil {
		return "", err
	}
	task := created.Task
	if c.Has("json") {
		// Subscribe the originating session on JSON calls too.
		v.follow(c.ctx, c.from, c.store, task.ID)
		return jsonText(v.taskDict(c.store, task))
	}
	lines := []string{fmt.Sprintf("Created %s  (%s, assignee=%s)", task.ID, task.Status, cmp.Or(task.Assignee, "-"))}
	if created.Existing {
		lines = append(lines, fmt.Sprintf("(reused existing task for idempotency key %s)", task.Key))
	}
	if task.Project != "" {
		lines = append(lines, v.linked(task))
	}
	return strings.Join(append(lines, v.after(c.ctx, c.from, c.store, task)...), "\n"), nil
}

// linked formats a task's project and workspace binding summary.
func (v *Verbs) linked(task board.Task) string {
	project := v.boards.ProjectName(task.Project)
	switch {
	case task.Workspace.Kind == board.Worktree && task.Workspace.Path != "" && task.Workspace.Branch != "":
		return fmt.Sprintf("(project %s: worktree at %s on branch %s, preserved after completion)", project,
			task.Workspace.Path, task.Workspace.Branch)
	case task.Workspace.Kind == board.Dir && task.Workspace.Path != "":
		return fmt.Sprintf("(project %s: directory %s)", project, task.Workspace.Path)
	}
	return fmt.Sprintf("(project %s)", project)
}

// after subscribes the caller to task updates and reports any ready-state wait reasons.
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

// swarm creates a multi-worker task graph with a root, worker tasks, verifier gate, and synthesizer.
func (v *Verbs) swarm(c *call) (string, error) {
	goal := c.Rest(0)
	if goal == "" {
		return "", c.Wrong("Specify the swarm goal.")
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
		CreatedBy: c.actor(), Priority: priority, Workspace: workspace, Effort: effort, Project: project, Unlinked: unlinked,
		By: tools.AuthorOf(c.ctx), Guard: tools.GuardOf(c.ctx)})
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

// waits returns a formatted warning if a ready task's assignee cannot start immediately.
func (v *Verbs) waits(status, profile string) string {
	if status != board.Ready {
		return ""
	}
	if why := v.dispatcher.Presence(profile); why != "" {
		return "\n\n⚠ " + why
	}
	return ""
}

// assign sets or clears a task's assignee profile.
func (v *Verbs) assign(c *call) (string, error) {
	if len(c.Words) != 2 {
		return "", c.Wrong("Specify the task, then the profile to assign (pass \"none\" to unassign).")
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

// reassign moves a task to another profile, reclaiming an active run when --reclaim is passed.
func (v *Verbs) reassign(c *call) (string, error) {
	if len(c.Words) != 2 {
		return "", c.Wrong("Specify the task, then the profile to assign.")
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

// setModel updates or clears a task's model, provider, and reasoning effort overrides for future runs.
func (v *Verbs) setModel(c *call) (string, error) {
	if len(c.Words) == 0 || len(c.Words) > 2 {
		return "", c.Wrong("Specify the task, then the model (pass \"none\" to revert to the profile default).")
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

// rehome updates a task's workspace configuration for future runs, unparking imported tasks.
func (v *Verbs) rehome(c *call) (string, error) {
	if len(c.Words) != 2 {
		return "", c.Wrong("Specify the task, then its workspace: scratch, worktree, worktree:<path>, dir, or dir:<path>.")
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
		where += ", a private directory created by the board"
	case task.Workspace.Kind == board.Worktree:
		where += ", created on start under .worktrees in the board's default repository"
	}
	if task.Workspace.Branch != "" {
		where += " on branch " + task.Workspace.Branch
	}
	lines := []string{fmt.Sprintf("Workspace for %s: %s (applies on next dispatch)", id, where)}
	if landed.Note != "" {
		lines = append(lines, landed.Note)
	}
	if task.Status == board.Triage {
		lines = append(lines, fmt.Sprintf("Still in triage; run /kanban specify %s to specify and promote it.", id))
	}
	return strings.Join(lines, "\n"), nil
}

// reclaim stops the running worker and returns the task to its pre-claim status.
func (v *Verbs) reclaim(c *call) (string, error) {
	id, err := c.One("Specify the task to reclaim.")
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

// claim takes a ready or review task by hand for work done outside icebath, prepares its workspace, and reports where it is. The
// claim holds while heartbeats renew its lease; once the lease runs out the dispatcher releases the task as a failed attempt.
func (v *Verbs) claim(c *call) (string, error) {
	id, err := c.One("Specify the task to claim.")
	if err != nil {
		return "", err
	}
	lease, err := c.length("ttl")
	switch {
	case err != nil:
		return "", err
	case c.Has("ttl") && lease <= 0:
		return "", c.Wrong("--ttl requires a positive lease, such as 900 or 30m.")
	case lease > board.HoldLeaseMax:
		return "", c.Wrong(fmt.Sprintf("--ttl can be at most %s; heartbeats renew a claim for longer work.", took(board.HoldLeaseMax)))
	}
	run, err := c.store.Hold(c.ctx, id, c.actor(), lease)
	switch {
	case errors.Is(err, board.ErrNoTask):
		return "", errors.New(v.missing(c.ctx, c.store, "no such task: "+id, id))
	case errors.Is(err, board.ErrClaimed):
		task, found := c.store.Task(c.ctx, id)
		if found != nil {
			return "", found
		}
		return "", fmt.Errorf("cannot claim %s: status=%s lock=%s", id, task.Status, cmp.Or(task.Claim, "(none)"))
	}
	if said, ok := v.refused(c.ctx, c.store, err, id, "no such task: "+id, "", "cannot claim "+id); ok {
		return "", errors.New(said)
	}
	if err != nil {
		return "", err
	}
	task, err := c.store.Task(c.ctx, id)
	if err != nil {
		return "", err
	}
	workspace, err := c.store.Prepare(c.ctx, task)
	if err != nil {
		// Hand the task back rather than leave it held with no workspace.
		why := "The workspace for " + id + " could not be prepared: " + strings.TrimSuffix(strs.Line(err.Error()), ".") + "."
		if _, failed := c.store.Settle(c.ctx, id, board.Ending{Run: run.ID, Outcome: board.OutcomeReclaimed, Error: why}); failed != nil {
			log.Warn().Str("board", c.slug).Str("task", id).Err(failed).Msg("Failed to release a hand claim whose workspace was not prepared")
		}
		return "", errors.New(why)
	}
	return fmt.Sprintf("Claimed %s (run %d, held until %s unless a heartbeat renews it)\nWorkspace: %s", id, run.ID, when(run.Expires),
		cmp.Or(workspace.Path, "-")), nil
}

// heartbeat records a liveness heartbeat on a running task, renewing the lease of a hand claim.
func (v *Verbs) heartbeat(c *call) (string, error) {
	id, err := c.One("Specify the task to record a heartbeat for.")
	if err != nil {
		return "", err
	}
	err = c.store.Beat(c.ctx, id, 0, strings.TrimSpace(c.Value("note")), true)
	failed := "cannot heartbeat " + id + " (not running?)"
	if said, ok := v.refused(c.ctx, c.store, err, id, "no such task: "+id, failed, "cannot heartbeat "+id); ok {
		return "", errors.New(said)
	}
	if err != nil {
		return "", err
	}
	return "Heartbeat recorded for " + id, nil
}

// comment adds a comment to a task, optionally truncating at --max-len runes.
func (v *Verbs) comment(c *call) (string, error) {
	if len(c.Words) < 2 {
		return "", c.Wrong("Specify the task, then the comment.")
	}
	id, body := c.Words[0], c.Text(1)
	most, given, err := c.number("max-len")
	switch {
	case err != nil:
		return "", err
	case given && most < 1:
		return "", c.Wrong("--max-len requires a positive character count.")
	case given && utf8.RuneCountInString(body) > most:
		mark := fmt.Sprintf("\n\n[trimmed to %d chars by --max-len]", most)
		body = strings.TrimRightFunc(strs.Head(body, max(most-utf8.RuneCountInString(mark), 0)), unicode.IsSpace) + mark
	}
	_, err = c.store.Comment(c.ctx, id, c.actor(), tools.AuthorOf(c.ctx), tools.GuardOf(c.ctx), body)
	switch {
	case errors.Is(err, board.ErrNoTask):
		return "", errors.New(v.missing(c.ctx, c.store, "no such task: "+id, id))
	case err != nil:
		return "", err
	}
	return "Comment added to " + id, nil
}

// attach stores a local file as a task attachment, enforcing profile readability and session path confinement.
func (v *Verbs) attach(c *call) (string, error) {
	if len(c.Words) != 2 {
		return "", c.Wrong("Specify the task, then the file to attach.")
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

// attachments lists stored attachments for a task.
func (v *Verbs) attachments(c *call) (string, error) {
	id, err := c.One("Specify the task to list attachments for.")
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

// detach deletes an attachment by its numeric ID.
func (v *Verbs) detach(c *call) (string, error) {
	word, err := c.One("Specify the attachment ID. Run /kanban attachments <id> to list attachments.")
	if err != nil {
		return "", err
	}
	number, err := strconv.ParseInt(word, 10, 64)
	if err != nil {
		return "", c.Wrong(fmt.Sprintf("Attachment ID must be a number such as 3, not %s.", strs.Typed(word)))
	}
	kept, err := c.store.Detach(c.ctx, number)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("Deleted attachment %d (%s) from %s", number, kept.Name, kept.Task), nil
}

// complete marks one or more tasks done after running the goal judge if applicable.
func (v *Verbs) complete(c *call) (string, error) {
	targets := c.targets(c.Words)
	if len(targets) == 0 {
		return "", c.Wrong("Specify one or more tasks to complete.")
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

// completed completes one task after consulting the goal judge for goal-mode tasks.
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
			return fmt.Sprintf("cannot complete %s: a worker is running it. Wait for it, run /kanban reclaim %s to stop it, or pass --force.",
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

// judged evaluates goal-mode handoff evidence with the goal judge on the caller session or last worker session.
// Returns an empty string if the handoff is accepted, or if no session or judge is available.
func (v *Verbs) judged(ctx context.Context, from From, store *board.Store, task board.Task, evidence, handoff, blocked, more string) string {
	session := from.Session
	if session == "" {
		runs, err := store.Runs(ctx, task.ID)
		if err != nil {
			log.Warn().Str("task", task.ID).Err(err).
				Msg("Failed to read runs for goal judge; accepting handoff")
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
			Msg("No session available for goal judge; accepting handoff")
		return ""
	}
	verdict, err := v.host.Judge(ctx, v.boards.Settings(from.Profile), session, strings.TrimSpace(task.Title+"\n\n"+task.Body), evidence)
	if err != nil {
		log.Warn().Str("task", task.ID).Err(err).
			Msg("Goal judge unavailable; accepting handoff")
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

// edit updates a task's title, body, priority, or a completed task's result, summary, and metadata.
func (v *Verbs) edit(c *call) (string, error) {
	id, err := c.One("Specify the task to edit.")
	if err != nil {
		return "", err
	}
	if !c.Has("result") && (c.Has("summary") || c.Has("metadata")) {
		return "", c.Wrong("--summary and --metadata require --result.")
	}
	change := board.Edit{Title: c.Pointer("title"), Body: c.Pointer("body"), Result: c.Pointer("result"), Summary: c.Pointer("summary"),
		By: tools.AuthorOf(c.ctx), Guard: tools.GuardOf(c.ctx)}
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

// block blocks one or more tasks with an optional reason and block kind.
func (v *Verbs) block(c *call) (string, error) {
	if len(c.Words) == 0 {
		return "", c.Wrong("Specify the task to block, then the reason.")
	}
	reason, kind := c.Rest(1), c.Value("kind")
	return bulk(c.ctx, c.targets(c.Words[:1]), "block", func(id string) (string, bool, error) {
		return v.blocked(c.ctx, c.store, c.actor(), id, 0, kind, reason)
	})
}

// blocked blocks a single task, saves the reason as a comment, and formats the landing status.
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
		return id + " → triage (unblock loop detected: " + verdict + ")" + suffix(reason), true, nil
	case landed.Asked == board.Dependency:
		return "Blocked " + id + " as needs_input (no open parent to wait on)" + suffix(reason), true, nil
	}
	return "Blocked " + id + suffix(reason), true, nil
}

// schedule moves one or more tasks to scheduled until --until or manual unblock.
func (v *Verbs) schedule(c *call) (string, error) {
	if len(c.Words) == 0 {
		return "", c.Wrong("Specify the task to schedule, then the reason.")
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

// scheduled moves a single task to scheduled and records any reason as a comment.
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

// unblock returns one or more blocked or scheduled tasks to todo or ready.
func (v *Verbs) unblock(c *call) (string, error) {
	targets := c.targets(c.Words)
	if len(targets) == 0 {
		return "", c.Wrong("Specify one or more tasks to unblock.")
	}
	reason := c.Value("reason")
	return bulk(c.ctx, targets, "unblock", func(id string) (string, bool, error) {
		return v.unblocked(c.ctx, c.store, c.actor(), id, reason)
	})
}

// unblocked unblocks a single task and records any reason as a comment.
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

// promote manually moves todo or blocked tasks to ready, or checks eligibility with --dry-run.
func (v *Verbs) promote(c *call) (string, error) {
	if len(c.Words) == 0 {
		return "", c.Wrong("Specify the task to promote, then the reason.")
	}
	reason, dry := c.Rest(1), c.Has("dry-run")
	if c.Has("json") {
		return v.promotions(c, reason, dry)
	}
	return bulk(c.ctx, c.targets(c.Words[:1]), "promote", func(id string) (string, bool, error) {
		return v.promoted(c.ctx, c.store, c.actor(), id, reason, dry)
	})
}

// promotions formats promote results as JSON, returning an error carrying the JSON payload if any task is refused.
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

// promoted promotes a single task (or simulates promotion when dry is true).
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

// requestReview submits a task to the review lane after consulting the goal judge if applicable.
func (v *Verbs) requestReview(c *call) (string, error) {
	id, err := c.One("Specify the task to send to review.")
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

// reviewing transitions a task to review after goal-judge validation on goal-mode tasks.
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

// requestChanges returns a task under review to its implementer with required changes.
func (v *Verbs) requestChanges(c *call) (string, error) {
	if len(c.Words) < 2 {
		return "", c.Wrong("Specify the task, then the requested changes.")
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

// reopenReview returns one or more tasks from review back to their implementers.
func (v *Verbs) reopenReview(c *call) (string, error) {
	targets := c.targets(c.Words)
	if len(targets) == 0 {
		return "", c.Wrong("Specify one or more tasks to send back from review.")
	}
	reason := c.Value("reason")
	return bulk(c.ctx, targets, "reopen", func(id string) (string, bool, error) {
		return v.sentBack(c.ctx, c.store, c.actor(), id, reason)
	})
}

// sentBack returns a single review task to its implementer and records the redacted reason as a comment.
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

// reopen restores done or archived tasks and their dependents to active lanes.
func (v *Verbs) reopen(c *call) (string, error) {
	targets := c.targets(c.Words)
	if len(targets) == 0 {
		return "", c.Wrong("Specify one or more tasks to reopen.")
	}
	reason := c.Value("reason")
	return bulk(c.ctx, targets, "reopen", func(id string) (string, bool, error) {
		return v.reopened(c.ctx, c.store, c.actor(), id, reason)
	})
}

// reopened restores a single done or archived task and saves any reason as a comment.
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

// archive moves one or more tasks to the archived state.
func (v *Verbs) archive(c *call) (string, error) {
	targets := c.targets(c.Words)
	if len(targets) == 0 {
		return "", c.Wrong("Specify one or more tasks to archive.")
	}
	return bulk(c.ctx, targets, "archive", func(id string) (string, bool, error) {
		return v.archived(c.ctx, c.store, c.actor(), id)
	})
}

// archived moves a single task to archived.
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

// drop permanently deletes one or more archived tasks and their stored files.
func (v *Verbs) drop(c *call) (string, error) {
	targets := c.targets(c.Words)
	if len(targets) == 0 {
		return "", c.Wrong("Specify one or more archived tasks to delete.")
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

// link adds a parent-to-child dependency edge.
func (v *Verbs) link(c *call) (string, error) {
	if len(c.Words) != 2 {
		return "", c.Wrong("Specify the parent, then the dependent child task.")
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

// unlink removes a parent-to-child dependency edge.
func (v *Verbs) unlink(c *call) (string, error) {
	if len(c.Words) != 2 {
		return "", c.Wrong("Specify the parent, then the dependent child task.")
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

// move executes a UI column transition, closing any live worker run and returning follow-up notes or ready-wait warnings.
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
		return "", fmt.Errorf("Unknown board transition: %s.", by)
	}
	if _, err := answer(said, ok, err); err != nil {
		return "", err
	}
	// Stop the active turn after closing its run via block or schedule.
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
