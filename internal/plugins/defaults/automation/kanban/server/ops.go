package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/gateway/access"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/board"
	kanbanconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/triage"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Default log tail byte limit when invoked from a chat or session.
const chatTail = 3000

// Maximum wait when reporting background specify/decompose outcomes back to the originating session.
const telling = time.Minute

// Supported chat kind values for subscription targets.
var chatKinds = []string{"dm", "group", "channel", "thread"}

// planner returns the configured planner profile if present locally, or profile.Default otherwise.
func (v *Verbs) planner() string {
	if name := strings.TrimSpace(v.config.GetString(kanbanconfig.Planner)); name != "" && v.config.Exists(name) {
		return name
	}
	return profile.Default
}

// allowed formats the sorted raw allowed-profile names (preserving ${VAR} references), or "any" when unrestricted.
func (v *Verbs) allowed() string {
	names := strs.Unique(cast.ToStringSlice(v.config.Written(kanbanconfig.Profiles)))
	if len(names) == 0 {
		return "any"
	}
	slices.Sort(names)
	return strings.Join(names, ", ")
}

// said formats a setting's raw configured value without expanding environment variable references.
func (v *Verbs) said(key string) string {
	_, setting, _ := v.config.Setting(key)
	return setting.Say(v.config.Written(key))
}

// session loads the session referenced by from, returning nil if unset or deleted.
func (v *Verbs) session(ctx context.Context, from From) (*sessionsv1.Session, error) {
	if from.Session == "" {
		return nil, nil
	}
	store, err := v.host.Store(v.boards.Settings(from.Profile))
	if err != nil {
		return nil, err
	}
	session, err := store.Get(ctx, from.Session)
	if errors.Is(err, sessions.ErrNotFound) {
		return nil, nil
	}
	return session, err
}

// place resolves the notification target (gateway chat or local session) for a command origin.
func (v *Verbs) place(ctx context.Context, from From) (board.Subscription, bool, error) {
	session, err := v.session(ctx, from)
	if err != nil || session == nil {
		return board.Subscription{}, false, err
	}
	sub := board.Subscription{Profile: cmp.Or(session.GetProfile(), from.Profile)}
	// Follow gateway chat sessions in their chat, and local sessions in the session itself.
	if peer, surface := session.GetPeer(), sessions.Surface(session); peer.GetChatId() != "" && !access.Local(surface) {
		// Extract the workspace or guild scope ID from the serialized peer origin JSON when available.
		var origin struct {
			Scope string `json:"scope_id"`
		}
		json.Unmarshal([]byte(peer.GetOrigin()), &origin)
		sub.Place, sub.Chat, sub.Thread, sub.Kind, sub.Person, sub.Scope, sub.Mode = surface, peer.GetChatId(),
			peer.GetThreadId(), peer.GetChatType(), peer.GetUserId(), origin.Scope, board.ModeBoth
		return sub, true, nil
	}
	sub.Place, sub.Chat, sub.Mode = board.PlaceSession, from.Session, board.ModeNotify
	return sub, true, nil
}

// follow subscribes the originating chat or session to task updates if enabled in profile settings.
func (v *Verbs) follow(ctx context.Context, from From, store *board.Store, task string) bool {
	if !v.boards.Settings(from.Profile).GetBool(kanbanconfig.Follow) {
		return false
	}
	sub, ok, err := v.place(ctx, from)
	if err == nil && ok {
		sub.Task, sub.By = task, tools.AuthorOf(ctx)
		_, err = store.Subscribe(ctx, sub)
	}
	if err != nil {
		log.Warn().Str("board", store.Slug()).Str("task", task).Err(err).Msg("Failed to subscribe originating chat or session to task")
		return false
	}
	return ok
}

// tell reports asynchronous command output back to the originating chat, session, or profile UI.
func (v *Verbs) tell(ctx context.Context, from From, text string) {
	sub, ok, err := v.place(ctx, from)
	switch {
	case err != nil:
		log.Debug().Str("session", from.Session).Err(err).
			Msg("Failed to resolve origin for /kanban command result")
	case ok && sub.Place != board.PlaceSession:
		address := sub.Place + ":" + sub.Chat
		if sub.Thread != "" {
			address += ":" + sub.Thread
		}
		settled := func(problems string) {
			if problems != "" {
				log.Warn().Str("address", address).Str("problems", problems).
					Msg("Failed to deliver /kanban command result to chat")
			}
		}
		v.host.Deliver(nil, v.boards.Settings(sub.Profile), address, runner.Delivery{Title: "Task board", Text: text, Source: board.Source,
			Bare: true}, settled)
		return
	case ok:
		err := v.host.Note(ctx, from.Session, text)
		if err == nil {
			return
		}
		log.Debug().Str("session", from.Session).Err(err).
			Msg("Failed to record /kanban command result in session")
	}
	v.host.Tell(v.boards.Settings(from.Profile), text)
}

// prepare initializes the board database if needed and reports available assignee profiles and dispatch status.
func (v *Verbs) prepare(c *call) (string, error) {
	if err := c.bare(); err != nil {
		return "", err
	}
	names := v.boards.Profiles()
	lines := []string{"Kanban DB initialized at " + v.file(c.slug), "",
		fmt.Sprintf("Discovered %d profile(s) on disk. Any of these can be an --assignee:", len(names))}
	for _, name := range names {
		lines = append(lines, "  "+name)
	}
	if v.config.GetBool(kanbanconfig.Enabled) {
		lines = append(lines, "", fmt.Sprintf("Every icebath instance starts ready tasks for its profiles every %s. "+
			"Run /kanban dispatch to check now.", v.said(kanbanconfig.Interval)))
	}
	var waits []string
	for _, name := range names {
		if why := v.dispatcher.Presence(name); why != "" && !slices.Contains(waits, why) {
			waits = append(waits, why)
		}
	}
	for _, why := range waits {
		lines = append(lines, "", "⚠ "+why)
	}
	return strings.Join(lines, "\n"), nil
}

// specify runs helper specification on one or all eligible triage tasks.
func (v *Verbs) specify(c *call) (string, error) {
	return v.sweep(c, "specify")
}

// decompose runs helper decomposition on one or all eligible triage tasks.
func (v *Verbs) decompose(c *call) (string, error) {
	return v.sweep(c, "decompose")
}

// sweep runs specify or decompose on a single triage task or all non-parked triage tasks, synchronously for --json or asynchronously otherwise.
func (v *Verbs) sweep(c *call, work string) (string, error) {
	all, tenant := c.Has("all"), c.Value("tenant")
	switch {
	case all && len(c.Words) > 0:
		return "", c.Wrong("Pass either a task id OR --all, not both.")
	case !all && len(c.Words) != 1:
		return "", c.Wrong(fmt.Sprintf("/kanban %s takes a task id or --all.", work))
	}
	pending := c.Words
	// Imported tasks with unmapped remote paths wait for a local workspace assignment.
	var parked []string
	if all {
		triaged, err := v.plans.Pending(c.ctx, c.store, tenant)
		if err != nil {
			return "", err
		}
		pending = nil
		for _, id := range triaged {
			if held, err := c.store.Parked(c.ctx, id); err == nil && held {
				parked = append(parked, id)
				continue
			}
			pending = append(pending, id)
		}
		switch {
		case len(pending) == 0 && c.Has("json"):
			counted := "specified"
			if work == "decompose" {
				counted = "decomposed"
			}
			return jsonText(object{{counted, 0}, {"total", 0}})
		case len(pending) == 0 && len(parked) > 0:
			return parkedText(parked), nil
		case len(pending) == 0 && tenant != "":
			return fmt.Sprintf("No triage tasks for tenant '%s'.", tenant), nil
		case len(pending) == 0:
			return "No triage tasks.", nil
		}
	}
	if c.Has("json") {
		return v.planning(c, work, pending, all)
	}
	if !all {
		task, err := c.store.Task(c.ctx, pending[0])
		switch {
		case errors.Is(err, board.ErrNoTask):
			return "", errors.New(v.missing(c.ctx, c.store, "no such task: "+pending[0], pending[0]))
		case err != nil:
			return "", err
		case task.Status != board.Triage:
			return "", fmt.Errorf("kanban: %s %s: task is %s; only triage tasks can be specified or decomposed.", work, task.ID,
				task.Status)
		}
	}
	v.start(c.from, c.store, work, pending, c.actor())
	more := ""
	if len(parked) > 0 {
		more = "\n" + parkedText(parked)
	}
	switch {
	case work == "specify" && all:
		return fmt.Sprintf("Specifying %d task(s)...", len(pending)) + more, nil
	case work == "specify":
		return fmt.Sprintf("Specifying %s. It moves automatically when done.", pending[0]), nil
	case all:
		return fmt.Sprintf("Decomposing %d task(s)...", len(pending)) + more, nil
	}
	return fmt.Sprintf("Decomposing %s. Its subtasks appear on the board when created.", pending[0]), nil
}

// parkedText formats the operator message for imported tasks skipped because their workspace paths belong to another host.
func parkedText(ids []string) string {
	return fmt.Sprintf("Left in triage because import parked them with a remote workspace path: %s. Point each at "+
		"a local directory with /kanban workspace <id> dir:<path> or worktree:<path> first.", strs.And(ids))
}

// start runs specify or decompose sequentially in the background under the triage lock and reports results back to the caller.
func (v *Verbs) start(from From, store *board.Store, work string, pending []string, author string) {
	v.host.Go(v.planner(), func(ctx context.Context) {
		var lines []string
		for i, id := range pending {
			outcome, title, err := v.plan(ctx, store, work, id, author)
			if err != nil {
				lines = append(lines, left(work, pending[i:], unlocked(ctx, err, "icebath stopped first")))
				break
			}
			lines = append(lines, outcomeOf(work, id, title, outcome))
		}
		told, cancel := context.WithTimeout(context.WithoutCancel(ctx), telling)
		defer cancel()
		v.tell(told, from, strings.Join(lines, "\n"))
	})
}

// planning executes specify or decompose synchronously for --json output, returning an error with JSON if all tasks (or the single target) fail.
func (v *Verbs) planning(c *call, work string, pending []string, all bool) (string, error) {
	var results []object
	done := 0
	for i, id := range pending {
		outcome, _, err := v.plan(c.ctx, c.store, work, id, c.actor())
		if err != nil {
			return "", errors.New(left(work, pending[i:], unlocked(c.ctx, err, "the request ended first")))
		}
		if outcome.OK {
			done++
		}
		result := object{{"task_id", id}, {"ok", outcome.OK}, {"reason", outcome.Reason}}
		if work == "decompose" {
			var children any
			if len(outcome.Children) > 0 {
				children = outcome.Children
			}
			result = append(result, pair{"fanout", outcome.OK && len(outcome.Children) > 0}, pair{"child_ids", children})
		}
		results = append(results, append(result, pair{"new_title", strs.Nullable(outcome.Title)}))
	}
	text, err := jsonText(oneOrMany(results))
	switch {
	case err != nil:
		return "", err
	case done == 0 || !all && done < len(pending):
		return "", errors.New(text)
	}
	return text, nil
}

// plan runs specify or decompose for one task under the board's triage lock and returns the outcome and initial title.
func (v *Verbs) plan(ctx context.Context, store *board.Store, work, id, author string) (triage.Outcome, string, error) {
	release, err := fsx.Lock(ctx, filepath.Join(store.Folder(), "triage.lock"), -1)
	if err != nil {
		return triage.Outcome{}, "", err
	}
	defer release()
	// Best-effort read of the original title for retitle reporting; the helper validates the task itself.
	before, _ := store.Task(ctx, id)
	if work == "decompose" {
		return v.plans.Decompose(ctx, store, id, author), before.Title, nil
	}
	return v.plans.Specify(ctx, store, id, author), before.Title, nil
}

// unlocked formats a triage lock acquisition failure, distinguishing context cancellation from other errors.
func unlocked(ctx context.Context, err error, ended string) string {
	if ctx.Err() != nil {
		return ended
	}
	return "the board's triage lock could not be acquired: " + strings.TrimSuffix(strs.Line(err.Error()), ".")
}

// left formats the summary line for triage tasks skipped after a triage lock failure.
func left(work string, ids []string, why string) string {
	done := "specified"
	if work == "decompose" {
		done = "decomposed"
	}
	if len(ids) > 1 {
		return fmt.Sprintf("%s were not %s because %s. They remain in triage.", strs.And(ids), done, why)
	}
	return fmt.Sprintf("%s was not %s because %s. It remains in triage.", strs.And(ids), done, why)
}

// outcomeOf formats a single triage outcome line for user output.
func outcomeOf(work, id, title string, outcome triage.Outcome) string {
	retitled := ""
	if outcome.Title != "" && outcome.Title != title {
		retitled = ", retitled: '" + outcome.Title + "'"
	}
	switch {
	case !outcome.OK:
		return fmt.Sprintf("kanban: %s %s: %s", work, id, outcome.Reason)
	case work == "decompose" && len(outcome.Children) > 0:
		return fmt.Sprintf("Decomposed %s → %d children (%s), root promoted to todo", id, len(outcome.Children),
			strings.Join(outcome.Children, ", "))
	case work == "decompose":
		return "Specified " + id + " → todo (no fanout)" + retitled
	}
	return "Specified " + id + " → todo" + retitled
}

// stats returns board task counts by status and assignee plus oldest ready task age.
func (v *Verbs) stats(c *call) (string, error) {
	if err := c.bare(); err != nil {
		return "", err
	}
	counted, err := c.store.Stats(c.ctx)
	if err != nil {
		return "", err
	}
	if c.Has("json") {
		var oldest any
		if counted.ByStatus[board.Ready] > 0 {
			oldest = int64(counted.OldestReady / time.Second)
		}
		return jsonText(object{{"by_status", counted.ByStatus}, {"by_assignee", counted.ByAssignee}, {"oldest_ready_age_seconds", oldest},
			{"now", time.Now().Unix()}})
	}
	lines := []string{"By status:"}
	for _, column := range board.Columns {
		lines = append(lines, fmt.Sprintf("  %-8s  %d", column.Key, counted.ByStatus[column.Key]))
	}
	if len(counted.ByAssignee) > 0 {
		lines = append(lines, "", "By assignee:")
		for _, who := range slices.Sorted(maps.Keys(counted.ByAssignee)) {
			lines = append(lines, fmt.Sprintf("  %-20s  %s", who, tally(counted.ByAssignee[who], "")))
		}
	}
	if counted.ByStatus[board.Ready] > 0 {
		lines = append(lines, "", fmt.Sprintf("Oldest ready task age: %ds", int64(counted.OldestReady/time.Second)))
	}
	return strings.Join(lines, "\n"), nil
}

// assignees lists local profiles and task assignees with their status counts.
func (v *Verbs) assignees(c *call) (string, error) {
	if err := c.bare(); err != nil {
		return "", err
	}
	found, err := c.store.Assignees(c.ctx)
	if err != nil {
		return "", err
	}
	if c.Has("json") {
		out := make([]object, len(found))
		for i, assignee := range found {
			out[i] = object{{"name", assignee.Name}, {"on_disk", assignee.OnDisk}, {"counts", assignee.Counts}}
		}
		return jsonText(out)
	}
	if len(found) == 0 {
		return "(no profiles yet)", nil
	}
	lines := []string{fmt.Sprintf("%-20s  %-8s  COUNTS", "NAME", "ON DISK")}
	for _, assignee := range found {
		here := "no"
		if assignee.OnDisk {
			here = "yes"
		}
		lines = append(lines, fmt.Sprintf("%-20s  %-8s  %s", assignee.Name, here, tally(assignee.Counts, "(idle)")))
	}
	return strings.Join(lines, "\n"), nil
}

// diagnostics lists board task diagnostics filtered by optional severity and task ID.
func (v *Verbs) diagnostics(c *call) (string, error) {
	if err := c.bare(); err != nil {
		return "", err
	}
	severity := strings.ToLower(c.Value("severity"))
	floor := slices.Index(severities, severity)
	if severity != "" && floor < 0 {
		return "", c.Wrong(fmt.Sprintf("--severity must be %s, not %s.", strs.Or(severities), strs.Typed(severity)))
	}
	task := c.Value("task")
	diagnoses, err := c.store.Diagnose(c.ctx, task, v.plans.Health())
	switch {
	case errors.Is(err, board.ErrNoTask):
		return "", errors.New(v.missing(c.ctx, c.store, "no such task: "+task, task))
	case err != nil:
		return "", err
	}
	var order []string
	grouped := map[string][]board.Diagnosis{}
	count := 0
	for _, diagnosis := range diagnoses {
		if slices.Index(severities, diagnosis.Severity) < floor {
			continue
		}
		if _, seen := grouped[diagnosis.Task]; !seen {
			order = append(order, diagnosis.Task)
		}
		grouped[diagnosis.Task] = append(grouped[diagnosis.Task], diagnosis)
		count++
	}
	if c.Has("json") {
		// Include the queried task even when it has no diagnostics (unless filtered by severity), followed by dispatch_profiles.
		if task != "" && severity == "" && len(order) == 0 {
			order = []string{task}
		}
		rows := make([]object, 0, len(order)+1)
		for _, id := range order {
			row := object{{"task_id", id}}
			if found, err := c.store.Task(c.ctx, id); err == nil {
				row = append(row, pair{"title", found.Title}, pair{"status", found.Status}, pair{"assignee", strs.Nullable(found.Assignee)})
			}
			warnings := make([]object, len(grouped[id]))
			for i, diagnosis := range grouped[id] {
				warnings[i] = diagnosisDict(diagnosis)
			}
			rows = append(rows, append(row, pair{"diagnostics", warnings}))
		}
		return jsonText(append(rows, object{{"task_id", nil}, {"dispatch_profiles", v.allowed()}, {"diagnostics", []object{}}}))
	}
	lines := []string{"Allowed profiles: " + v.allowed()}
	if len(order) == 0 {
		return strings.Join(append(lines, "No active diagnostics on this board."), "\n"), nil
	}
	lines = append(lines, fmt.Sprintf("%d active diagnostic(s) across %d task(s):", count, len(order)))
	for _, id := range order {
		status, assignee, title := "?", "(unassigned)", "(untitled)"
		if found, err := c.store.Task(c.ctx, id); err == nil {
			status, assignee, title = cmp.Or(found.Status, status), cmp.Or(found.Assignee, assignee), cmp.Or(found.Title, title)
		}
		lines = append(lines, "", fmt.Sprintf("  %s  %-8s  @%-18s  %s", id, status, assignee, title))
		lines = append(lines, warned(grouped[id], "    ", true)...)
	}
	return strings.Join(lines, "\n"), nil
}

// runs lists attempt runs for a task, optionally filtered by outcome.
func (v *Verbs) runs(c *call) (string, error) {
	id, err := c.One("Specify the task to list runs for.")
	if err != nil {
		return "", err
	}
	if _, err := c.store.Task(c.ctx, id); errors.Is(err, board.ErrNoTask) {
		return "", errors.New(v.missing(c.ctx, c.store, "no such task: "+id, id))
	} else if err != nil {
		return "", err
	}
	every, err := c.store.Runs(c.ctx, id)
	if err != nil {
		return "", err
	}
	attempts, err := c.outcomes(every)
	if err != nil {
		return "", err
	}
	if c.Has("json") {
		out := make([]object, len(attempts))
		for i, run := range attempts {
			out[i] = runDict(run, true)
		}
		return jsonText(out)
	}
	if len(attempts) == 0 {
		return fmt.Sprintf("(no runs yet for %s)", id), nil
	}
	lines := []string{fmt.Sprintf("%-3s  %-12s  %-16s  %8s  STARTED", "#", "OUTCOME", "PROFILE", "ELAPSED")}
	for _, run := range attempts {
		ended, outcome := run.Ended, run.Outcome
		if ended.IsZero() {
			ended, outcome = time.Now(), cmp.Or(outcome, "(running)")
		}
		number := slices.IndexFunc(every, func(one board.Run) bool { return one.ID == run.ID }) + 1
		lines = append(lines, fmt.Sprintf("%3d  %-12s  %-16s  %8s  %s", number, outcome, cmp.Or(run.Profile, "-"), took(ended.Sub(run.Started)),
			when(run.Started)))
		if run.Summary != "" {
			lines = append(lines, indented("     → ", run.Summary))
		}
		if run.Error != "" {
			lines = append(lines, indented("     ✖ ", run.Error))
		}
	}
	return strings.Join(lines, "\n"), nil
}

// log returns the worker log for a task, defaulting to the last chatTail bytes in chat or session contexts.
func (v *Verbs) log(c *call) (string, error) {
	id, err := c.One("Specify the task to read the log for.")
	if err != nil {
		return "", err
	}
	tail, given, err := c.number("tail")
	switch {
	case err != nil:
		return "", err
	case tail < 0:
		return "", c.Wrong("--tail requires a non-negative byte count.")
	case !given && c.from.Chat:
		tail = chatTail
	}
	if _, err := c.store.Task(c.ctx, id); errors.Is(err, board.ErrNoTask) {
		return "", errors.New(v.missing(c.ctx, c.store, "no such task: "+id, id))
	} else if err != nil {
		return "", err
	}
	text, err := c.store.Log(id, tail)
	switch {
	case err != nil:
		return "", err
	case text == "":
		return "", fmt.Errorf("(no log for %s; it has not started yet)", id)
	}
	if info, err := os.Stat(c.store.LogPath(id)); err == nil && !given && c.from.Chat && info.Size() > chatTail {
		return fmt.Sprintf("(log tail for %s; run /kanban log %s --tail N to show the last N bytes)\n%s", id, id,
			strings.TrimRight(text, "\n")), nil
	}
	return strings.TrimRight(text, "\n"), nil
}

// context prints the pre-rendered worker context for a task.
func (v *Verbs) context(c *call) (string, error) {
	id, err := c.One("Specify the task to show the worker context for.")
	if err != nil {
		return "", err
	}
	text, err := c.store.Context(c.ctx, id)
	switch {
	case errors.Is(err, board.ErrNoTask):
		return "", errors.New(v.missing(c.ctx, c.store, "no such task: "+id, id))
	case err != nil:
		return "", err
	}
	return text, nil
}

// events lists board or task events filtered by kind, assignee, tenant, cursor, and limit.
func (v *Verbs) events(c *call) (string, error) {
	if len(c.Words) > 1 {
		return "", c.Wrong("Specify one task, or omit it for all board events.")
	}
	query := board.EventQuery{Assignee: c.Value("assignee"), Tenant: c.Value("tenant")}
	if len(c.Words) == 1 {
		query.Task = c.Words[0]
		if _, err := c.store.Task(c.ctx, query.Task); errors.Is(err, board.ErrNoTask) {
			return "", errors.New(v.missing(c.ctx, c.store, "no such task: "+query.Task, query.Task))
		} else if err != nil {
			return "", err
		}
	}
	for kind := range strings.SplitSeq(c.Value("kinds"), ",") {
		if kind = strings.TrimSpace(kind); kind != "" && !slices.Contains(query.Kinds, kind) {
			query.Kinds = append(query.Kinds, kind)
		}
	}
	after, since, err := c.number("after")
	switch {
	case err != nil:
		return "", err
	case since && after < 0:
		return "", c.Wrong("--after requires a non-negative event ID.")
	}
	limit, given, err := c.number("limit")
	switch {
	case err != nil:
		return "", err
	case given && limit < 1:
		return "", c.Wrong("--limit requires a positive event count.")
	}
	query.After, query.Limit = int64(after), limit
	happened, _, err := c.store.Events(c.ctx, query)
	if err != nil {
		return "", err
	}
	if len(happened) == 0 {
		if since {
			return fmt.Sprintf("(no events after %d)", after), nil
		}
		return "(no events yet)", nil
	}
	lines := make([]string, len(happened))
	for i, event := range happened {
		lines[i] = fmt.Sprintf("[%s] %-10s %-18s (@%s)%s", when(event.At), event.Task, event.Kind, cmp.Or(event.Assignee, "-"),
			carried(event.Payload))
	}
	return strings.Join(lines, "\n"), nil
}

// target resolves the chat or session subscription target from command flags or the caller's current origin.
func (v *Verbs) target(c *call) (board.Subscription, string, error) {
	app, chat, session, thread := strings.ToLower(c.Value("app")), c.Value("chat"), c.Value("session"), c.Value("thread")
	person, scope := strings.TrimSpace(c.Value("user")), strings.TrimSpace(c.Value("scope"))
	as := cmp.Or(strings.TrimSpace(c.Value("owner")), strings.TrimSpace(c.from.Profile), profile.Default)
	switch {
	case c.Has("owner") && !v.config.Exists(as):
		return board.Subscription{}, "", c.Wrong(fmt.Sprintf("--owner names profile %s, which does not exist. Manage profiles in /profiles.", as))
	case app == "" && chat == "" && session == "" && thread == "" && !c.Has("kind") && person == "" && scope == "" && !c.Has("owner"):
		sub, ok, err := v.place(c.ctx, c.from)
		switch {
		case err != nil:
			return board.Subscription{}, "", err
		case !ok:
			return board.Subscription{}, "", nil
		}
		return sub, "here", nil
	case c.from.Chat:
		return board.Subscription{}, "", errors.New("In a session or chat, /kanban can only subscribe the current target and rejects " +
			"--app, --chat, --thread, --kind, --user, --scope, --owner, and --session.")
	case session != "" && (app != "" || chat != "" || thread != "" || c.Has("kind") || person != "" || scope != ""):
		return board.Subscription{}, "", c.Wrong("Specify either --app and --chat, or --session, not both. --user and --scope apply to " +
			"chat targets only.")
	case session != "":
		if err := v.host.Check(v.boards.Settings(as), "session:"+session); err != nil {
			return board.Subscription{}, "", err
		}
		sub := board.Subscription{Place: board.PlaceSession, Chat: session, Profile: as, Mode: board.ModeNotify}
		return sub, "in session " + session, nil
	case app == "" || chat == "":
		return board.Subscription{}, "", c.Wrong("Specify --app and --chat, such as --app telegram --chat 123456.")
	case app == board.PlaceSession:
		return board.Subscription{}, "", c.Wrong("Use --session instead of --app session.")
	case c.Has("kind") && !slices.Contains(chatKinds, strings.ToLower(c.Value("kind"))):
		return board.Subscription{}, "", c.Wrong(fmt.Sprintf("--kind must be %s, not %s.", strs.Or(chatKinds), strs.Typed(c.Value("kind"))))
	}
	address := app + ":" + chat
	if thread != "" {
		address += ":" + thread
	}
	if err := v.host.Check(v.boards.Settings(as), address); err != nil {
		return board.Subscription{}, "", err
	}
	return board.Subscription{Place: app, Chat: chat, Thread: thread, Kind: strings.ToLower(c.Value("kind")), Person: person, Scope: scope,
		Profile: as, Mode: board.ModeNotify}, fmt.Sprintf("in %s chat %s", app, chat), nil
}

// subscribe subscribes a chat or session to updates for a task.
func (v *Verbs) subscribe(c *call) (string, error) {
	id, err := c.One("Specify the task to subscribe to.")
	if err != nil {
		return "", err
	}
	sub, where, err := v.target(c)
	switch {
	case err != nil:
		return "", err
	case where == "":
		return "", errors.New("No active chat or session to subscribe. Run /kanban subscribe in the target chat/session, or " +
			"pass --app and --chat, or --session.")
	}
	sub.Task, sub.By = id, tools.AuthorOf(c.ctx)
	if mode := c.Value("mode"); mode != "" {
		sub.Mode = mode
	}
	_, err = c.store.Subscribe(c.ctx, sub)
	switch {
	case errors.Is(err, board.ErrNoTask):
		return "", errors.New(v.missing(c.ctx, c.store, "no such task: "+id, id))
	case err != nil:
		return "", err
	}
	return fmt.Sprintf("Subscribed to %s %s.", id, where), nil
}

// subscriptions lists task subscriptions, restricting gateway-limited callers to their own chat.
func (v *Verbs) subscriptions(c *call) (string, error) {
	if len(c.Words) > 1 {
		return "", c.Wrong("Specify one task, or omit it for all subscriptions.")
	}
	task := ""
	if len(c.Words) == 1 {
		task = c.Words[0]
	}
	follows, err := c.store.Subscriptions(c.ctx, task, nil)
	if err != nil {
		return "", err
	}
	if c.from.Limited {
		here, ok, err := v.place(c.ctx, c.from)
		if err != nil {
			return "", err
		}
		follows = slices.DeleteFunc(follows, func(sub board.Subscription) bool {
			return !ok || sub.Place != here.Place || sub.Chat != here.Chat || sub.Thread != here.Thread
		})
	}
	if c.Has("json") {
		out := make([]object, len(follows))
		for i, sub := range follows {
			out[i] = object{{"task_id", sub.Task}, {"platform", sub.Place}, {"chat_id", sub.Chat}, {"thread_id", sub.Thread},
				{"user_id", strs.Nullable(sub.Person)}, {"chat_type", strs.Nullable(sub.Kind)}, {"notifier_profile", strs.Nullable(sub.Profile)},
				{"delivery_mode", sub.Mode}, {"created_at", seconds(sub.Created)}, {"last_event_id", sub.Seen},
				{"last_ping_event_id", sub.Pinged}, {"scope", strs.Nullable(sub.Scope)}, {"failures", sub.Failures}}
		}
		return jsonText(out)
	}
	if len(follows) == 0 {
		return "(no subscriptions)", nil
	}
	lines := make([]string, len(follows))
	for i, sub := range follows {
		thread, extras := "", ""
		if sub.Thread != "" {
			thread = ":" + sub.Thread
		}
		if sub.Profile != "" {
			extras += "  owner=" + sub.Profile
		}
		if sub.Kind != "" && sub.Kind != "dm" {
			extras += "  chat_type=" + sub.Kind
		}
		if sub.Mode != "" && sub.Mode != board.ModeNotify {
			extras += "  mode=" + sub.Mode
		}
		lines[i] = fmt.Sprintf("  %-10s  %s:%s%s  (since event %d)%s", sub.Task, sub.Place, sub.Chat, thread, sub.Seen, extras)
	}
	return strings.Join(lines, "\n"), nil
}

// unsubscribe removes a task subscription for the current or specified chat or session.
func (v *Verbs) unsubscribe(c *call) (string, error) {
	id, err := c.One("Specify the task to unsubscribe from.")
	if err != nil {
		return "", err
	}
	sub, where, err := v.target(c)
	switch {
	case err != nil:
		return "", err
	case where == "":
		return "", fmt.Errorf("(this target is not subscribed to %s)", id)
	}
	removed, err := c.store.Unsubscribe(c.ctx, id, sub.Place, sub.Chat, sub.Thread)
	switch {
	case err != nil:
		return "", err
	case !removed && where == "here":
		return "", fmt.Errorf("(this target is not subscribed to %s)", id)
	case !removed:
		return "", fmt.Errorf("(no subscription for %s %s)", id, where)
	}
	return fmt.Sprintf("Unsubscribed from %s %s.", id, where), nil
}

// dispatch runs an immediate dispatch pass (or dry run) on the board and reports counts and wait reasons.
func (v *Verbs) dispatch(c *call) (string, error) {
	if err := c.bare(); err != nil {
		return "", err
	}
	most, given, err := c.number("max")
	switch {
	case err != nil:
		return "", err
	case given && most < 1:
		return "", c.Wrong("--max requires a positive task count.")
	}
	limit, limited, err := c.number("failure-limit")
	switch {
	case err != nil:
		return "", err
	case limited && limit < 1:
		return "", c.Wrong("--failure-limit requires a positive attempt count; 1 blocks a task on its first failure.")
	}
	dry := c.Has("dry-run")
	result, err := v.dispatcher.Pass(c.ctx, c.slug, dry, most, limit)
	if err != nil {
		return "", err
	}
	stuck := v.dispatcher.Stuck(c.slug)
	if c.Has("json") {
		started := make([]object, len(result.Started))
		for i, task := range result.Started {
			started[i] = object{{"task_id", task.Task}, {"assignee", task.Assignee}, {"workspace", task.Workspace}}
		}
		capped := make([]object, len(result.Capped))
		for i, task := range result.Capped {
			capped[i] = object{{"task_id", task.Task}, {"assignee", task.Assignee}, {"current", task.Running}}
		}
		guarded := make([]object, len(result.Guarded))
		for i, task := range result.Guarded {
			guarded[i] = object{{"task_id", task.Task}, {"reason", task.Reason}}
		}
		return jsonText(object{{"reclaimed", result.Reclaimed}, {"crashed", strs.List(result.Ended[board.OutcomeCrashed])},
			{"timed_out", strs.List(result.Ended[board.OutcomeTimedOut])}, {"stale", strs.List(result.Ended[board.OutcomeStale])},
			{"auto_blocked", strs.List(result.Ended[board.OutcomeGaveUp])}, {"promoted", result.Promoted}, {"spawned", started},
			{"skipped_unassigned", strs.List(result.Unassigned)}, {"skipped_nonspawnable", strs.List(result.Nonspawnable)},
			{"skipped_per_profile_capped", capped}, {"auto_assigned_default", strs.List(result.Defaulted)}, {"respawn_guarded", guarded},
			{"rate_limited", strs.List(result.Ended[board.OutcomeRateLimited])}, {"skipped_locked", result.Waited},
			{"memory_pressure", strs.Nullable(result.Pressure)}, {"woke", result.Woke}, {"reconciled", result.Reconciled},
			{"interrupted", result.Interrupted}, {"stuck", strs.Nullable(stuck)}})
	}
	var lines []string
	count := func(label string, n int) {
		lines = append(lines, fmt.Sprintf("%-13s %d", label, n))
	}
	// Format a count row followed by the affected task IDs if non-empty.
	listed := func(label, outcome string, n int) {
		count(label, n)
		if ended := result.Ended[outcome]; len(ended) > 0 {
			lines = append(lines, "  "+strings.Join(ended, ", "))
		}
	}
	count("Reclaimed:", result.Reclaimed)
	listed("Crashed:", board.OutcomeCrashed, result.Crashed)
	listed("Timed out:", board.OutcomeTimedOut, result.TimedOut)
	listed("Stale:", board.OutcomeStale, result.Stale)
	listed("Auto-blocked:", board.OutcomeGaveUp, result.GaveUp)
	count("Promoted:", result.Promoted)
	for _, also := range []struct {
		label string
		n     int
	}{{"Woke:", result.Woke}, {"Reconciled:", result.Reconciled}, {"Interrupted:", result.Interrupted}} {
		if also.n > 0 {
			count(also.label, also.n)
		}
	}
	count("Spawned:", len(result.Started))
	tag := ""
	if dry {
		tag = " (dry)"
	}
	for _, started := range result.Started {
		lines = append(lines, fmt.Sprintf("  - %s  ->  %s  @ %s%s", started.Task, started.Assignee, cmp.Or(started.Workspace, "-"), tag))
	}
	if len(result.Defaulted) > 0 {
		lines = append(lines, fmt.Sprintf("Auto-assigned to %s (setting Fallback profile): %s",
			strings.TrimSpace(cast.ToString(v.config.Written(kanbanconfig.DefaultAssignee))),
			strings.Join(result.Defaulted, ", ")))
	}
	if len(result.Unassigned) > 0 {
		lines = append(lines, "Skipped (unassigned): "+strings.Join(result.Unassigned, ", "))
	}
	for _, capped := range result.Capped {
		lines = append(lines, fmt.Sprintf("Deferred (%s at per-profile cap, %d running): %s", capped.Assignee, capped.Running, capped.Task))
	}
	if len(result.Nonspawnable) > 0 {
		lines = append(lines, "Skipped (non-spawnable assignee, terminal lane, OK): "+strings.Join(result.Nonspawnable, ", "))
	}
	for _, guarded := range result.Guarded {
		lines = append(lines, fmt.Sprintf("Guarded (%s): %s", guarded.Reason, guarded.Task))
	}
	if ended := result.Ended[board.OutcomeRateLimited]; len(ended) > 0 {
		lines = append(lines, "Rate-limited (released to ready, no failure counted): "+strings.Join(ended, ", "))
	}
	if result.Waited {
		lines = append(lines, "Skipped: another icebath instance is dispatching this board")
	}
	if result.Pressure != "" {
		lines = append(lines, fmt.Sprintf("Memory pressure %s: new workers restricted this tick", result.Pressure))
	}
	if stuck != "" {
		lines = append(lines, "", "⚠ "+stuck)
	}
	return strings.Join(lines, "\n"), nil
}

// gc removes workspaces of archived tasks, plus events and logs older than the specified retention days (default 30, 0 disables).
func (v *Verbs) gc(c *call) (string, error) {
	if err := c.bare(); err != nil {
		return "", err
	}
	days := map[string]int{"events": 30, "logs": 30}
	for _, name := range []string{"events", "logs"} {
		n, given, err := c.number(name)
		switch {
		case err != nil:
			return "", err
		case given && n < 0:
			return "", c.Wrong("Retention days must be >= 0 (0 disables that sweep).")
		case given:
			days[name] = n
		}
	}
	swept, err := c.store.GC(c.ctx, time.Duration(days["events"])*24*time.Hour, time.Duration(days["logs"])*24*time.Hour)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("GC complete: %d workspace(s), %d event row(s), %d log file(s) removed", swept.Workspaces, swept.Events, swept.Logs), nil
}

// repair checks the board database and reindexes index-only corruption after creating a backup.
func (v *Verbs) repair(c *call) (string, error) {
	if err := c.bare(); err != nil {
		return "", err
	}
	report, err := v.boards.Repair(c.ctx, c.slug)
	if err != nil {
		return "", err
	}
	if c.Has("json") {
		text, err := jsonText(object{{"status", report.Status}, {"db_path", report.File}, {"messages", strs.List(report.Messages)},
			{"post_repair_messages", strs.List(report.After)}, {"backup_path", strs.Nullable(report.Backup)},
			{"reindexed", strs.List(report.Reindexed)}})
		switch {
		case err != nil:
			return "", err
		case report.Status == "ok" || report.Status == "repaired" || report.Status == "missing":
			return text, nil
		}
		return "", errors.New(text)
	}
	switch report.Status {
	case "missing":
		return fmt.Sprintf("No kanban DB at %s, nothing to repair.", report.File), nil
	case "ok":
		return fmt.Sprintf("%s: integrity_check ok, no repair needed.", report.File), nil
	case "repaired":
		lines := []string{report.File + ": repaired.", "  reindexed: " + strings.Join(report.Reindexed, ", ")}
		if report.Backup != "" {
			lines = append(lines, "  pre-repair backup: "+report.Backup)
		}
		return strings.Join(append(lines, "  integrity_check now ok."), "\n"), nil
	}
	lines := []string{report.File + ": CORRUPT."}
	for _, message := range report.Messages {
		lines = append(lines, "  "+message)
	}
	if len(report.Reindexed) > 0 {
		lines = append(lines, "  REINDEX ("+strings.Join(report.Reindexed, ", ")+") attempted but integrity_check is still failing:")
		for _, message := range report.After {
			lines = append(lines, "    "+message)
		}
	} else {
		lines = append(lines, "  Not an index-only failure, so automatic REINDEX repair does not apply (fail-closed).")
	}
	if report.Backup != "" {
		lines = append(lines, "  corrupt copy quarantined at: "+report.Backup)
	}
	lines = append(lines, "  Recover manually (copy kanban.db aside FIRST, then run `sqlite3 <copy> \".recover\"` into a fresh file, never "+
		"against the live path, a WAL-reset-vulnerable sqlite3 CLI can corrupt it further) or move the file aside to start a new board.")
	return "", errors.New(strings.Join(lines, "\n"))
}
