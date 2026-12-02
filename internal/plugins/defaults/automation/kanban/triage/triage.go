package triage

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/auxiliary"
	auxiliaryconfig "github.com/nickheyer/icebath/v2/internal/auxiliary/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/board"
	kanbanconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// The helper sessions that write up and split the tasks people drop into triage
type Triage struct {
	// Settings every profile shares, which hold those of the board
	config    *config.Config
	boards    *board.Boards
	host      *runner.Runner
	providers *provider.Registry

	mu sync.Mutex
	// Tasks a helper model is asked of in this icebath now, by board and id, which no second question goes to meanwhile
	asking map[string]bool
}

func New(cfg *config.Config, boards *board.Boards, host *runner.Runner, providers *provider.Registry) *Triage {
	return &Triage{config: cfg, boards: boards, host: host, providers: providers, asking: map[string]bool{}}
}

// How writing up or splitting one task went, with alpha's words for the reasons
type Outcome struct {
	Task     string
	OK       bool
	Reason   string
	Title    string
	Children []string
}

// Most triage tasks Pending gives
const pendingLimit = 1000

// Ids of the triage tasks of the board, of the tenant when given, at most 1000
func (t *Triage) Pending(ctx context.Context, store *board.Store, tenant string) ([]string, error) {
	tasks, err := store.Tasks(ctx, board.Filter{Status: board.Triage, Tenant: tenant, Limit: pendingLimit})
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(tasks))
	for _, task := range tasks {
		ids = append(ids, task.ID)
	}
	return ids, nil
}

// Whether the helper task of the name has a model to run on for the profile
func (t *Triage) Ready(cfg *config.Config, task string) bool {
	// A helper session runs on the provider its settings name, else on one of the profile's own with the profile's model, so it has a
	// model wherever the profile has a provider
	held := auxiliary.Held(cfg, t.providers, task)
	return held.Provider != "" || len(t.providers.Instances(cfg)) > 0
}

// Limits of the board's warnings as the shared settings give them, and whether the helper models that write up and split triage tasks have
// a model to run on for the planner profile: the one the settings name while it is a profile of this computer, else the default, as the
// splits run. The one reading of them that /kanban, the screen and the workers' kanban_show share
func (t *Triage) Health() board.Health {
	cfg := t.config
	planner := strings.TrimSpace(cfg.GetString(kanbanconfig.Planner))
	if planner == "" || !cfg.Exists(planner) {
		planner = profile.Default
	}
	owner := t.boards.Settings(planner)
	return board.Health{FailureThreshold: cfg.GetInt(kanbanconfig.Failures), FailureLimit: cfg.GetInt(kanbanconfig.FailureLimit),
		CrashThreshold: cfg.GetInt(kanbanconfig.Crashes), CycleThreshold: cfg.GetInt(kanbanconfig.Cycles),
		Blocked: cfg.GetDuration(kanbanconfig.BlockedFor), CycleWindow: cfg.GetDuration(kanbanconfig.CycleWindow),
		Stranded: cfg.GetDuration(kanbanconfig.Stranded), Lost: cfg.GetDuration(kanbanconfig.Lost),
		Decompose: cfg.GetBool(kanbanconfig.Decompose), Specifier: t.Ready(owner, kanbanconfig.SpecifyTask),
		Decomposer: t.Ready(owner, kanbanconfig.DecomposeTask)}
}

// The task when it waits in triage, else why it is neither written up nor split
func (t *Triage) waiting(ctx context.Context, store *board.Store, id string) (board.Task, string) {
	task, err := store.Task(ctx, id)
	switch {
	case errors.Is(err, board.ErrNoTask):
		return board.Task{}, "unknown task id"
	case err != nil:
		return board.Task{}, "DB error: " + strs.Line(err.Error())
	case task.Status != board.Triage:
		return board.Task{}, fmt.Sprintf("task is not in triage (status='%s')", task.Status)
	}
	return task, ""
}

// Profiles of this computer, the default first, each with what it is described as; and their names
func (t *Triage) roster() ([]member, map[string]bool) {
	names := t.boards.Profiles()
	roster, known := make([]member, 0, len(names)), make(map[string]bool, len(names))
	for _, name := range names {
		roster = append(roster, member{name: name, description: profile.ReadMeta(t.config.ProfileDir(name)).Description})
		known[name] = true
	}
	return roster, known
}

// First of the names that is a profile of this computer, else the fallback
func pick(known map[string]bool, fallback string, names ...string) string {
	for _, name := range names {
		if name = strings.TrimSpace(name); known[name] {
			return name
		}
	}
	return fallback
}

// How long a helper session may run when the time limit of its helper task holds none
const ceiling = 10 * time.Minute

// Most characters the title and the body of a task a helper model writes keep, a title as long as one of a split and a body about as
// long as six thousand tokens of text, so a reply that runs on fills no task with all of it
const (
	titleLimit = 200
	bodyLimit  = 24000
)

// One question a helper model is asked of a task
type question struct {
	// Helper task that answers it, and what a person calls that task
	task, title string
	// Board and task it is about
	board, id string
	// What the transcript shows in place of the text, what the model is told on top of what every session is told, and the text it is
	// sent
	display, instructions, text string
}

// Asks the helper model in a session of the profile of its own that calls no tool, nobody answers and no list of sessions shows, on the
// provider, model and reasoning effort the helper task is held to, the profile's own for each it leaves empty, for as long as the time
// limit of the helper task: the text the model answered, or why it answered none. One question about a task goes at a time in this
// icebath. The session is deleted once it ended, and stopped when the context ends first
func (t *Triage) ask(ctx context.Context, as string, q question) (string, string) {
	asked := q.board + "/" + q.id
	t.mu.Lock()
	busy := t.asking[asked]
	t.asking[asked] = true
	t.mu.Unlock()
	if busy {
		return "", "task is already being written up or split"
	}
	defer func() {
		t.mu.Lock()
		delete(t.asking, asked)
		t.mu.Unlock()
	}()
	cfg := t.config.In(as)
	held := auxiliary.Held(cfg, t.providers, q.task)
	if held.Missing != "" {
		log.Warn().Str("task", q.task).Str("profile", as).Str("provider", held.Missing).
			Msg("A helper model of the task board names a provider the profile no longer has, so it runs on the profile's own model")
	}
	limit := cfg.GetDuration(auxiliary.Task{Name: q.task}.Key(auxiliaryconfig.Timeout))
	if limit <= 0 {
		limit = ceiling
	}
	origin := q.task + "/" + q.board + "/" + q.id
	ended := make(chan *runner.Run, 1)
	_, err := t.host.Dispatch(ctx, runner.Request{Profile: as, Source: board.Source, Origin: origin, Title: q.title, Text: q.text,
		Display: q.display, Instructions: q.instructions, Provider: held.Provider, Model: held.Model, Effort: held.Effort, Speed: held.Speed,
		Restricted: true, Unattended: true, Finite: true, Hidden: true, Limit: limit,
		Scope: func(ctx context.Context) context.Context { return provider.WithAffinity(ctx, board.Affinity(q.id)) }},
		func(finished *runner.Run) { ended <- finished })
	if err != nil {
		return "", "LLM error: " + strs.Line(err.Error())
	}
	var finished *runner.Run
	select {
	case finished = <-ended:
	case <-ctx.Done():
		t.host.CancelOf(as, board.Source, origin, "icebath stopped, so the helper model was stopped.")
		finished = <-ended
	}
	t.forget(ctx, cfg, cmp.Or(finished.Reply.Session, finished.Current()))
	if failure := strings.TrimSpace(finished.Reply.Failure); failure != "" {
		return "", "LLM error: " + strs.Line(failure)
	}
	return strings.TrimSpace(finished.Reply.Text), ""
}

// Deletes the session a helper model answered in, with the sessions it went on in, which nobody reads again
func (t *Triage) forget(ctx context.Context, cfg *config.Config, session string) {
	if session == "" {
		return
	}
	store, err := t.host.Store(cfg)
	if err != nil {
		log.Debug().Str("session", session).Err(err).Msg("The session of a helper model of the task board was not deleted")
		return
	}
	if _, err := store.Delete(context.WithoutCancel(ctx), session); err != nil {
		log.Debug().Str("session", session).Err(err).Msg("The session of a helper model of the task board was not deleted")
	}
}

// The JSON object a reply holds: its text from the first { to the last } once the fences are taken off, nil when that is no object
func object(reply string, fence *regexp.Regexp) map[string]any {
	if reply == "" {
		return nil
	}
	stripped := fence.ReplaceAllString(strings.TrimSpace(reply), "")
	first, last := strings.Index(stripped, "{"), strings.LastIndex(stripped, "}")
	if first < 0 || last <= first {
		return nil
	}
	var out map[string]any
	if json.Unmarshal([]byte(stripped[first:last+1]), &out) != nil {
		return nil
	}
	return out
}

// Title and body of a reply, each empty when it is missing or blank: the title trimmed, the body as the model wrote it
func written(reply map[string]any) (string, string) {
	title, _ := reply["title"].(string)
	body, _ := reply["body"].(string)
	if strings.TrimSpace(body) == "" {
		body = ""
	}
	return strings.TrimSpace(title), body
}

// Whether a value of a reply counts as given, as the helper model means it: true, a number other than zero, or text, a list or an object
// that is not empty
func truthy(value any) bool {
	switch v := value.(type) {
	case bool:
		return v
	case float64:
		return v != 0
	case string:
		return v != ""
	case []any:
		return len(v) > 0
	case map[string]any:
		return len(v) > 0
	}
	return false
}

// Why a change of the board did not land: the task gone, the words given for a task that moved on meanwhile, or what the board failed for
func failed(err error, moved string) string {
	if errors.Is(err, board.ErrNoTask) {
		return "unknown task id"
	}
	if _, refused := errors.AsType[*board.Refusal](err); refused {
		return moved
	}
	return "DB error: " + strs.Line(err.Error())
}
