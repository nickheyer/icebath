package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/auxiliary"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/board"
	kanbanconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/transport"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Helpers holds the core services behind the board's estimate and home channel verbs. Any of them may be nil, which turns the matching
// verb into a refusal that says what is missing.
type Helpers struct {
	Tasks       *auxiliary.Registry
	Providers   *provider.Registry
	Transports  *transport.Registry
	Credentials *credentials.Registry
	// Places lists the chats a profile's chat apps can reach, including each app's home channel.
	Places places
}

// places is the gateway directory the home channel verbs read.
type places interface {
	Places(ctx context.Context, profile string) []gateway.Place
}

// estimatePrompt asks the helper model for a rough read of a task's size. It is not a cost.
const estimatePrompt = "You estimate how much work an autonomous coding agent will spend on a kanban task. Given the task title and " +
	"description, respond with STRICT JSON only (no prose, no code fence):\n" +
	`{"est_tokens": <integer total tokens across the whole run>, "complexity": "S"|"M"|"L", "rationale": "<one short sentence>"}` + "\n" +
	"Base the token figure on a realistic multi-turn agent run (reading files, tool calls, edits, retries), not a single reply. " +
	"S means small and localized, M means multi-file, L means broad or ambiguous. Be honest that this is a rough guess."

// clip shortens s to at most n runes, marking the cut.
func clip(s string, n int) string {
	return strs.Fit(strings.TrimSpace(s), n, "...")
}

// braced returns the span of text from its first '{' through its last '}', which holds the JSON object when a model answer wraps it in
// prose or a code fence. It returns "" when no '}' follows the first '{'.
func braced(text string) string {
	first, last := strings.IndexByte(text, '{'), strings.LastIndexByte(text, '}')
	if first < 0 || last < first {
		return ""
	}
	return text[first : last+1]
}

// estimate asks the helper model for a rough token count and size of a task, by ID or from --title and --body before it exists. A
// failure is reported as a result with ok false and a reason, so screens can show it inline.
func (v *Verbs) estimate(c *call) (string, error) {
	title, body, id := c.Value("title"), c.Value("body"), ""
	if len(c.Words) > 0 {
		id = c.Words[0]
		task, err := c.store.Task(c.ctx, id)
		if errors.Is(err, board.ErrNoTask) {
			return "", errors.New(v.missing(c.ctx, c.store, "no such task: "+id, id))
		}
		if err != nil {
			return "", err
		}
		title, body = task.Title, task.Body
	}
	report := func(fields object) (string, error) {
		if c.Has("json") {
			return jsonText(fields)
		}
		values := map[string]any{}
		for _, field := range fields {
			values[field.key] = field.value
		}
		if ok, _ := values["ok"].(bool); !ok {
			return "", errors.New("Estimate failed: " + fmt.Sprint(values["reason"]) + ".")
		}
		line := fmt.Sprintf("Estimate: about %v tokens", values["est_tokens"])
		if size, _ := values["complexity"].(string); size != "" {
			line += ", size " + size
		}
		if why, _ := values["rationale"].(string); why != "" {
			line += ". " + why
		}
		return line, nil
	}
	if strings.TrimSpace(title) == "" {
		return report(object{{"ok", false}, {"reason", "a title is required to estimate"}})
	}
	if v.helpers.Tasks == nil {
		return report(object{{"ok", false}, {"reason", "no helper models are available"}})
	}
	client := &auxiliary.Client{Tasks: v.helpers.Tasks, Config: v.boards.Settings(c.from.Profile), Providers: v.helpers.Providers,
		Transports: v.helpers.Transports, Credentials: v.helpers.Credentials}
	temperature := 0.0
	asked := "Title: " + clip(title, 400) + "\n\nDescription:\n" + cmp.Or(clip(body, 4000), "(none)")
	reply, err := client.Complete(c.ctx, auxiliary.Request{Task: kanbanconfig.EstimateTask, Temperature: &temperature, MaxTokens: 300,
		Messages: []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_SYSTEM, Text: estimatePrompt}, {Role: sessionsv1.Role_ROLE_USER, Text: asked}}})
	if err != nil {
		return report(object{{"ok", false}, {"reason", "the helper model failed: " + strs.Line(err.Error())}})
	}
	text := strings.TrimSpace(reply)
	if !strings.HasPrefix(text, "{") {
		text = braced(text)
	}
	var parsed struct {
		Tokens     any    `json:"est_tokens"`
		Complexity string `json:"complexity"`
		Rationale  string `json:"rationale"`
	}
	if json.Unmarshal([]byte(text), &parsed) != nil {
		return report(object{{"ok", false}, {"reason", "could not parse an estimate from the model"}})
	}
	tokens := 0
	switch held := parsed.Tokens.(type) {
	case float64:
		tokens = int(held)
	case string:
		tokens, _ = strconv.Atoi(strings.TrimSpace(held))
	}
	size := strings.ToUpper(strings.TrimSpace(parsed.Complexity))
	if !slices.Contains([]string{"S", "M", "L"}, size) {
		size = ""
	}
	return report(object{{"ok", true}, {"task_id", strs.Nullable(id)}, {"est_tokens", tokens}, {"complexity", strs.Nullable(size)},
		{"rationale", strs.Nullable(strings.TrimSpace(parsed.Rationale))}})
}

// workerRow describes one busy worker: its open run and the task it works on.
func (v *Verbs) workerRow(c *call, run board.Run) object {
	task, _ := c.store.Task(c.ctx, run.Task)
	return object{{"run_id", run.ID}, {"task_id", run.Task}, {"task_title", task.Title}, {"task_status", task.Status},
		{"task_assignee", strs.Nullable(task.Assignee)}, {"profile", strs.Nullable(run.Profile)}, {"session", strs.Nullable(run.Session)},
		{"started_at", seconds(run.Started)}, {"claim_lock", strs.Nullable(run.Claim)}, {"last_heartbeat_at", seconds(run.Heartbeat)},
		{"max_runtime_seconds", int64(run.MaxRuntime / time.Second)}, {"live", v.dispatcher.Running(c.slug, run.Task)}}
}

// workers lists the workers busy right now: open runs of running tasks.
func (v *Verbs) workers(c *call) (string, error) {
	if err := c.bare(); err != nil {
		return "", err
	}
	runs, err := c.store.Working(c.ctx)
	if err != nil {
		return "", err
	}
	if c.Has("json") {
		rows := make([]object, len(runs))
		for i, run := range runs {
			rows[i] = v.workerRow(c, run)
		}
		return jsonText(object{{"workers", rows}, {"count", len(rows)}, {"checked_at", time.Now().Unix()}})
	}
	if len(runs) == 0 {
		return "No workers are running.", nil
	}
	lines := []string{fmt.Sprintf("Running workers (%d):", len(runs))}
	for _, run := range runs {
		lines = append(lines, fmt.Sprintf("  run %d  %s  %s  started %s ago", run.ID, run.Task, cmp.Or(run.Profile, "-"),
			strs.Span(time.Since(run.Started).Truncate(time.Second))))
	}
	return strings.Join(lines, "\n"), nil
}

// runOf reads the run named by the first word.
func (v *Verbs) runOf(c *call) (board.Run, error) {
	word, err := c.One("Specify the run ID.")
	if err != nil {
		return board.Run{}, err
	}
	number, err := strconv.ParseInt(word, 10, 64)
	if err != nil || number < 1 {
		return board.Run{}, c.Wrong(fmt.Sprintf("%s is not a run ID. Run IDs are positive numbers.", strs.Typed(word)))
	}
	return c.store.Run(c.ctx, number)
}

// run shows one run.
func (v *Verbs) run(c *call) (string, error) {
	found, err := v.runOf(c)
	if err != nil {
		return "", err
	}
	if c.Has("json") {
		return jsonText(object{{"run", runDict(found, true)}})
	}
	state := "running"
	if !found.Ended.IsZero() {
		state = cmp.Or(found.Outcome, "ended")
	}
	return fmt.Sprintf("Run %d of %s by %s: %s, started %s.", found.ID, found.Task, cmp.Or(found.Profile, "-"), state,
		found.Started.Format(time.RFC3339)), nil
}

// inspect reports whether a run's worker is alive and what it is doing. Workers run in this process as agent sessions, so the report
// covers the worker session: whether the dispatcher still drives it, its heartbeat, completed turns, resumes and runtime.
func (v *Verbs) inspect(c *call) (string, error) {
	found, err := v.runOf(c)
	if err != nil {
		return "", err
	}
	fields := object{{"run_id", found.ID}, {"task_id", found.Task}}
	alive := found.Ended.IsZero() && v.dispatcher.Running(c.slug, found.Task)
	switch {
	case !found.Ended.IsZero():
		fields = append(fields, pair{"alive", false}, pair{"reason", "run already ended"})
	case !alive:
		fields = append(fields, pair{"alive", false}, pair{"reason", "no worker is driving this run in this icebath"})
	default:
		fields = append(fields, pair{"alive", true}, pair{"session", strs.Nullable(found.Session)},
			pair{"profile", strs.Nullable(found.Profile)}, pair{"turns", found.Turns}, pair{"resumes", found.Resumes},
			pair{"runtime_seconds", int64(time.Since(found.Started) / time.Second)},
			pair{"max_runtime_seconds", int64(found.MaxRuntime / time.Second)}, pair{"last_heartbeat_at", seconds(found.Heartbeat)})
		if !found.Heartbeat.IsZero() {
			fields = append(fields, pair{"heartbeat_age_seconds", int64(time.Since(found.Heartbeat) / time.Second)})
		}
	}
	if c.Has("json") {
		return jsonText(fields)
	}
	if !alive {
		reason := "run already ended"
		if found.Ended.IsZero() {
			reason = "no worker is driving this run in this icebath"
		}
		return fmt.Sprintf("Run %d is not alive: %s.", found.ID, reason), nil
	}
	return fmt.Sprintf("Run %d is alive: session %s, %d turns, %d resumes, running for %s.", found.ID, cmp.Or(found.Session, "-"), found.Turns,
		found.Resumes, strs.Span(time.Since(found.Started).Truncate(time.Second))), nil
}

// terminate stops an in-flight run by reclaiming its task, with the same bookkeeping and events as reclaim.
func (v *Verbs) terminate(c *call) (string, error) {
	found, err := v.runOf(c)
	if err != nil {
		return "", err
	}
	if !found.Ended.IsZero() {
		return "", fmt.Errorf("Run %d already ended.", found.ID)
	}
	if _, err := c.store.Reclaim(c.ctx, found.Task, c.Value("reason"), c.actor()); err != nil {
		return "", fmt.Errorf("Run %d cannot be terminated: task %s is no longer in a state that can be reclaimed.", found.ID, found.Task)
	}
	if c.Has("json") {
		return jsonText(object{{"ok", true}, {"run_id", found.ID}, {"task_id", found.Task}})
	}
	return fmt.Sprintf("Terminated run %d of %s.", found.ID, found.Task), nil
}

// moveTo returns the board move that takes a task from its status to the target status, or false when the workflow has none.
func moveTo(from, to string) (board.Move, bool) {
	for _, move := range board.MovesFrom(from) {
		if move.To == to {
			return move, true
		}
	}
	return board.Move{}, false
}

// bulk applies the same change to many tasks: a status move, archiving, an assignee, a priority, and model or effort overrides. Each
// task is changed on its own through the matching verb, so one refusal does not stop the others, and the result lists each outcome.
func (v *Verbs) bulk(c *call) (string, error) {
	ids := c.targets(c.Words)
	if len(ids) == 0 {
		return "", c.Wrong("Specify the tasks to change.")
	}
	status := strings.ToLower(c.Value("status"))
	if status == board.Running {
		return "", errors.New("Tasks cannot be set to running directly. Run /kanban dispatch to start eligible tasks.")
	}
	if status != "" && !slices.ContainsFunc(board.Moves, func(move board.Move) bool { return move.To == status }) {
		return "", c.Wrong(fmt.Sprintf("%s is not a status a bulk change can set.", strs.Typed(status)))
	}
	type outcome struct {
		ID    string `json:"id"`
		OK    bool   `json:"ok"`
		Error string `json:"error,omitempty"`
	}
	var results []outcome
	for _, id := range ids {
		entry := outcome{ID: id, OK: true}
		fail := func(err error) {
			if err != nil && entry.OK {
				entry.OK, entry.Error = false, strs.Line(err.Error())
			}
		}
		task, err := c.store.Task(c.ctx, id)
		if err != nil {
			entry.OK, entry.Error = false, "not found"
			results = append(results, entry)
			continue
		}
		do := func(words ...string) {
			_, err := v.answered(c.ctx, c.from, c.slug, strs.Quote(words...))
			fail(err)
		}
		move, movable := moveTo(task.Status, status)
		switch {
		case c.Has("archive"):
			do("archive", id)
		case status != "" && status == task.Status:
		case status != "" && !movable:
			fail(fmt.Errorf("A %s task cannot move to %s.", task.Status, status))
		case status != "":
			words := []string{move.Verb, id}
			switch status {
			case board.Done:
				words = append(words, "--force")
				for _, field := range []string{"result", "summary", "metadata"} {
					if c.Has(field) {
						words = append(words, "--"+field+"="+c.Value(field))
					}
				}
			case board.Review:
				words = append(words, "--force")
				if c.Has("summary") {
					words = append(words, "--summary="+c.Value("summary"))
				}
			}
			do(words...)
		}
		if c.Has("assignee") {
			assignee := cmp.Or(c.Value("assignee"), "none")
			if c.Has("reclaim") && assignee != "none" {
				do("reassign", id, assignee, "--reclaim")
			} else {
				do("assign", id, assignee)
			}
		}
		if c.Has("priority") {
			do("edit", id, "--priority="+c.Value("priority"))
		}
		if c.Has("model") || c.Has("effort") {
			words := []string{"set-model", id}
			if c.Has("model") {
				words = append(words, cmp.Or(c.Value("model"), "none"))
				if c.Has("provider") {
					words = append(words, "--provider="+c.Value("provider"))
				}
			}
			if c.Has("effort") {
				words = append(words, "--effort="+cmp.Or(c.Value("effort"), "none"))
			}
			do(words...)
		}
		results = append(results, entry)
	}
	if c.Has("json") {
		return jsonText(object{{"results", results}})
	}
	lines := []string{fmt.Sprintf("Changed %d tasks:", len(results))}
	for _, result := range results {
		if result.OK {
			lines = append(lines, "  "+result.ID+": ok")
		} else {
			lines = append(lines, "  "+result.ID+": "+result.Error)
		}
	}
	return strings.Join(lines, "\n"), nil
}

// workflow lists the board columns in display order and the manual moves between them.
func (v *Verbs) workflow(c *call) (string, error) {
	if err := c.bare(); err != nil {
		return "", err
	}
	if c.Has("json") {
		columns := make([]object, len(board.Columns))
		for i, column := range board.Columns {
			columns[i] = object{{"key", column.Key}, {"label", column.Label}, {"order", i}}
		}
		moves := make([]object, len(board.Moves))
		for i, move := range board.Moves {
			moves[i] = object{{"verb", move.Verb}, {"to", move.To}, {"from", move.From}, {"about", move.About}, {"asks", move.Asks}}
		}
		return jsonText(object{{"columns", columns}, {"moves", moves}})
	}
	var labels []string
	for _, column := range board.Columns {
		labels = append(labels, column.Label)
	}
	lines := []string{"Columns: " + strings.Join(labels, ", "), "Moves:"}
	for _, move := range board.Moves {
		lines = append(lines, fmt.Sprintf("  %s: %s to %s", move.Verb, strings.Join(move.From, "/"), move.To))
	}
	return strings.Join(lines, "\n"), nil
}

// orchestration shows or changes how the board plans work: the planner profile that splits tasks, the default assignee, and whether
// rough tasks are split and finished children promoted automatically. An unset or unknown profile resolves to the active profile.
func (v *Verbs) orchestration(c *call) (string, error) {
	if err := c.bare(); err != nil {
		return "", err
	}
	cfg := v.boards.Settings(c.from.Profile)
	known := func(name string) bool { return name != "" && slices.Contains(cfg.Profiles(), name) }
	for _, field := range []struct{ flag, key string }{{"planner", kanbanconfig.Planner}, {"default-assignee", kanbanconfig.DefaultAssignee}} {
		if !c.Has(field.flag) {
			continue
		}
		name := strings.TrimSpace(c.Value(field.flag))
		if name != "" && !known(name) {
			return "", fmt.Errorf("Profile %s does not exist.", strs.Typed(name))
		}
		if err := cfg.Set(field.key, name); err != nil {
			return "", err
		}
	}
	for _, field := range []struct{ flag, key string }{{"auto-decompose", kanbanconfig.Decompose}, {"auto-promote", kanbanconfig.Promote}} {
		if !c.Has(field.flag) {
			continue
		}
		on, err := strconv.ParseBool(strings.TrimSpace(c.Value(field.flag)))
		if err != nil {
			return "", c.Wrong(fmt.Sprintf("--%s takes true or false.", field.flag))
		}
		if err := cfg.Set(field.key, on); err != nil {
			return "", err
		}
	}
	active := cfg.Profile()
	resolve := func(name string) string {
		if known(name) {
			return name
		}
		return active
	}
	planner, assignee := strings.TrimSpace(cfg.GetString(kanbanconfig.Planner)), strings.TrimSpace(cfg.GetString(kanbanconfig.DefaultAssignee))
	if c.Has("json") {
		return jsonText(object{{"orchestrator_profile", planner}, {"default_assignee", assignee},
			{"auto_decompose", cfg.GetBool(kanbanconfig.Decompose)}, {"auto_promote_children", cfg.GetBool(kanbanconfig.Promote)},
			{"resolved_orchestrator_profile", resolve(planner)}, {"resolved_default_assignee", resolve(assignee)}, {"active_profile", active}})
	}
	return fmt.Sprintf("Planner: %s\nDefault assignee: %s\nSplit rough tasks automatically: %t\nPromote finished children automatically: %t",
		resolve(planner), resolve(assignee), cfg.GetBool(kanbanconfig.Decompose), cfg.GetBool(kanbanconfig.Promote)), nil
}

// homes returns the home channels of the profile's chat apps, sorted by app.
func (v *Verbs) homes(c *call) []gateway.Place {
	if v.helpers.Places == nil {
		return nil
	}
	var out []gateway.Place
	for _, place := range v.helpers.Places.Places(c.ctx, c.from.Profile) {
		if place.Home {
			out = append(out, place)
		}
	}
	slices.SortFunc(out, func(a, b gateway.Place) int { return strings.Compare(a.App, b.App) })
	return out
}

// homeChannels lists every chat app home channel and, for a task, whether the task notifies it.
func (v *Verbs) homeChannels(c *call) (string, error) {
	var subs []board.Subscription
	if len(c.Words) > 0 {
		var err error
		if subs, err = c.store.Subscriptions(c.ctx, c.Words[0], nil); err != nil {
			return "", err
		}
	}
	subscribed := func(place gateway.Place) bool {
		return slices.ContainsFunc(subs, func(sub board.Subscription) bool {
			return sub.Place == place.App && sub.Chat == place.Chat.ID && sub.Thread == place.Chat.Thread
		})
	}
	homes := v.homes(c)
	if c.Has("json") {
		rows := make([]object, len(homes))
		for i, home := range homes {
			rows[i] = object{{"platform", home.App}, {"chat_id", home.Chat.ID}, {"thread_id", home.Chat.Thread},
				{"name", cmp.Or(home.Chat.Title, "Home")}, {"subscribed", subscribed(home)}}
		}
		return jsonText(object{{"home_channels", rows}})
	}
	if len(homes) == 0 {
		return "No chat app has a home channel. Send /sethome in a chat to set one.", nil
	}
	lines := []string{"Home channels:"}
	for _, home := range homes {
		mark := ""
		if subscribed(home) {
			mark = "  (subscribed)"
		}
		lines = append(lines, fmt.Sprintf("  %s: %s%s", home.AppTitle, cmp.Or(home.Chat.Title, home.Target), mark))
	}
	return strings.Join(lines, "\n"), nil
}

// homeSubscribe subscribes or unsubscribes a task to a chat app's home channel.
func (v *Verbs) homeSubscribe(c *call) (string, error) {
	if len(c.Words) != 2 {
		return "", c.Wrong("Specify the task, then the chat app.")
	}
	id, app := c.Words[0], strings.ToLower(c.Words[1])
	at := slices.IndexFunc(v.homes(c), func(place gateway.Place) bool { return place.App == app })
	if at < 0 {
		return "", fmt.Errorf("No home channel is set for %s. Send /sethome in the chat that should receive notifications.", app)
	}
	home := v.homes(c)[at]
	words := []string{"subscribe", id, "--app=" + home.App, "--chat=" + home.Chat.ID}
	if c.verb.name == "home-unsubscribe" {
		words[0] = "unsubscribe"
	}
	if home.Chat.Thread != "" {
		words = append(words, "--thread="+home.Chat.Thread)
	}
	said, err := v.answered(c.ctx, c.from, c.slug, strs.Quote(words...))
	if err != nil {
		return "", err
	}
	if c.Has("json") {
		return jsonText(object{{"ok", true}, {"task_id", id}, {"home_channel", object{{"platform", home.App}, {"chat_id", home.Chat.ID},
			{"thread_id", home.Chat.Thread}, {"name", cmp.Or(home.Chat.Title, "Home")}}}})
	}
	return said, nil
}

// Upload stores uploaded file bytes as an attachment of a task on the board slug (the current board when blank).
func (v *Verbs) Upload(ctx context.Context, from From, slug, task, name, kind string, data io.Reader) (board.Attachment, error) {
	if from.Limited {
		return board.Attachment{}, errors.New("You are not allowed to change the board.")
	}
	store, err := v.storeFor(slug)
	if err != nil {
		return board.Attachment{}, err
	}
	name = strings.TrimSpace(filepath.Base(strings.ReplaceAll(name, "\\", "/")))
	if name == "" || name == "." || name == "/" {
		return board.Attachment{}, errors.New("The upload needs a file name.")
	}
	kept, err := store.Attach(ctx, task, name, kind, data, cmp.Or(strings.TrimSpace(from.Profile), "user"))
	if errors.Is(err, board.ErrNoTask) {
		return board.Attachment{}, errors.New(v.missing(ctx, store, "no such task: "+task, task))
	}
	return kept, err
}

// Download returns an attachment on the board slug (the current board when blank) for reading, its Path set to the resolved stored file,
// which must lie inside the board's attachments folder.
func (v *Verbs) Download(ctx context.Context, slug string, id int64) (board.Attachment, error) {
	store, err := v.storeFor(slug)
	if err != nil {
		return board.Attachment{}, err
	}
	kept, err := store.Attachment(ctx, id)
	if err != nil {
		return board.Attachment{}, err
	}
	if kept.Path, err = store.Stored(kept); err != nil {
		return board.Attachment{}, err
	}
	return kept, nil
}

// storeFor opens the board slug, or the current board when slug is blank.
func (v *Verbs) storeFor(slug string) (*board.Store, error) {
	picked, err := v.pick(strings.TrimSpace(slug))
	if err != nil {
		return nil, err
	}
	return v.open(picked)
}
