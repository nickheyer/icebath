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

	"github.com/lotekrelay/icebath/v2/internal/auxiliary"
	auxiliaryconfig "github.com/lotekrelay/icebath/v2/internal/auxiliary/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/board"
	kanbanconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/config"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Triage runs helper-model specification and decomposition on triage tasks.
type Triage struct {
	// Shared settings across all profiles, including kanban config.
	config    *config.Config
	boards    *board.Boards
	host      *runner.Runner
	providers *provider.Registry

	mu sync.Mutex
	// Active helper requests keyed by board/task to prevent concurrent calls for the same task.
	asking map[string]bool
}

func New(cfg *config.Config, boards *board.Boards, host *runner.Runner, providers *provider.Registry) *Triage {
	return &Triage{config: cfg, boards: boards, host: host, providers: providers, asking: map[string]bool{}}
}

// Outcome describes the result of specifying or decomposing a single triage task.
type Outcome struct {
	Task     string
	OK       bool
	Reason   string
	Title    string
	Children []string
}

// Maximum number of triage tasks returned by Pending.
const pendingLimit = 1000

// Pending lists up to pendingLimit triage task IDs on the board, optionally filtered by tenant.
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

// Ready reports whether the auxiliary helper task has a configured or fallback provider for cfg.
func (t *Triage) Ready(cfg *config.Config, task string) bool {
	// Fall back to any configured profile provider when no task-specific auxiliary provider is set.
	held := auxiliary.Held(cfg, t.providers, task)
	return held.Provider != "" || len(t.providers.Instances(cfg)) > 0
}

// Health returns board diagnostic thresholds and helper-model readiness for the effective planner profile.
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

// waiting loads task id and verifies it is in triage, returning an error reason otherwise.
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

// roster returns all local profiles with their display names and descriptions, plus a lookup set of valid profile names. The
// descriptions say what each profile is good at, so the decomposer routes tasks by capability rather than by name alone.
func (t *Triage) roster() ([]member, map[string]bool) {
	names := t.boards.Profiles()
	roster, known := make([]member, 0, len(names)), make(map[string]bool, len(names))
	for _, name := range names {
		meta := profile.ReadMeta(t.config.ProfileDir(name))
		roster = append(roster, member{name: name, display: meta.DisplayName, description: strings.TrimSpace(meta.Description)})
		known[name] = true
	}
	return roster, known
}

// pick returns the first name present in known, or fallback if none match.
func pick(known map[string]bool, fallback string, names ...string) string {
	for _, name := range names {
		if name = strings.TrimSpace(name); known[name] {
			return name
		}
	}
	return fallback
}

// Default helper session timeout when the auxiliary task config leaves it unset.
const ceiling = 10 * time.Minute

// question defines a single-shot prompt request sent to a triage helper model.
type question struct {
	// Auxiliary task key and display title.
	task, title string
	// Target board slug and task ID.
	board, id string
	// Transcript display label, system instructions, and user prompt text.
	display, instructions, text string
	// Chat sender attributed to the task text being triaged, or zero for local tasks.
	by tools.Author
}

// ask dispatches a hidden, restricted helper session for one triage task, enforces single-flight per task, and deletes the ephemeral session afterward.
func (t *Triage) ask(ctx context.Context, as string, q question) (string, string) {
	asked := q.board + "/" + q.id
	t.mu.Lock()
	busy := t.asking[asked]
	t.asking[asked] = true
	t.mu.Unlock()
	if busy {
		return "", "task is already being specified or decomposed"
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
			Msg("Configured auxiliary provider missing on profile, falling back to profile default model")
	}
	limit := cfg.GetDuration(auxiliary.Task{Name: q.task}.Key(auxiliaryconfig.Timeout))
	if limit <= 0 {
		limit = ceiling
	}
	origin := q.task + "/" + q.board + "/" + q.id
	ended := make(chan *runner.Run, 1)
	_, err := t.host.Dispatch(ctx, runner.Request{Profile: as, Source: board.Source, Origin: origin, Title: q.title, Text: q.text,
		Display: q.display, Instructions: q.instructions, Author: q.by, Provider: held.Provider, Model: held.Model, Effort: held.Effort,
		Speed: held.Speed, Restricted: true, Unattended: true, Finite: true, Hidden: true, Limit: limit,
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

// forget deletes an ephemeral helper session and its continuations from the session store.
func (t *Triage) forget(ctx context.Context, cfg *config.Config, session string) {
	if session == "" {
		return
	}
	store, err := t.host.Store(cfg)
	if err != nil {
		log.Debug().Str("session", session).Err(err).Msg("Failed to open store to delete helper session")
		return
	}
	if _, err := store.Delete(context.WithoutCancel(ctx), session); err != nil {
		log.Debug().Str("session", session).Err(err).Msg("Failed to delete helper session")
	}
}

// object strips fence regex matches and parses the outermost JSON object from reply, or returns nil.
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

// written extracts trimmed title and raw body from a parsed helper JSON object.
func written(reply map[string]any) (string, string) {
	title, _ := reply["title"].(string)
	body, _ := reply["body"].(string)
	if strings.TrimSpace(body) == "" {
		body = ""
	}
	return strings.TrimSpace(title), body
}

// truthy reports whether a JSON value is non-empty and non-zero.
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

// failed formats a board store error for triage outcomes, returning moved when a Board Refusal indicates concurrent state change.
func failed(err error, moved string) string {
	if errors.Is(err, board.ErrNoTask) {
		return "unknown task id"
	}
	if _, refused := errors.AsType[*board.Refusal](err); refused {
		return moved
	}
	return "DB error: " + strs.Line(err.Error())
}
