package triage

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/board"
	kanbanconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/config"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Maximum child tasks allowed per decomposition to prevent runaway fanout.
const childLimit = 20

// Decompose uses the helper model to split a triage task into a dependency DAG of child tasks (or tighten it into one task).
func (t *Triage) Decompose(ctx context.Context, store *board.Store, id, author string) Outcome {
	task, reason := t.waiting(ctx, store, id)
	if reason != "" {
		return Outcome{Task: id, Reason: reason}
	}
	roster, known := t.roster()
	planner := t.config.GetString(kanbanconfig.Planner)
	as := pick(known, profile.Default, planner)
	owner := pick(known, as, planner, task.Assignee)
	fallback := pick(known, as, t.config.GetString(kanbanconfig.DefaultAssignee), task.Assignee)
	reply, reason := t.ask(ctx, as, question{task: kanbanconfig.DecomposeTask, title: "Task splitting", board: store.Slug(), id: task.ID,
		display: "Splitting task " + task.ID, instructions: decomposePrompt, text: decomposeAsk(fieldsOf(task), rosterLines(roster), fallback),
		by: task.By})
	if reason != "" {
		log.Info().Str("board", store.Slug()).Str("task", task.ID).Str("reason", reason).Msg("Helper model failed to decompose triage task")
		return Outcome{Task: task.ID, Reason: reason}
	}
	parsed := object(reply, decomposeFence())
	if parsed == nil {
		return Outcome{Task: task.ID, Reason: "LLM returned malformed JSON"}
	}
	by := cmp.Or(strings.TrimSpace(author), as)
	if !truthy(parsed["fanout"]) {
		return t.single(ctx, store, task, parsed, known, fallback, by)
	}
	return t.fanout(ctx, store, task, parsed, known, fallback, owner, by)
}

// single handles a fanout=false decomposition by updating the task spec and assigning it if unassigned.
func (t *Triage) single(ctx context.Context, store *board.Store, task board.Task, reply map[string]any, known map[string]bool, fallback,
	by string) Outcome {
	title, body := written(reply)
	if title == "" && body == "" {
		return Outcome{Task: task.ID, Reason: "decomposer returned fanout=false with no title/body"}
	}
	if task.Assignee == "" {
		picked, _ := reply["assignee"].(string)
		// Only assign if the task is still unassigned in triage (a user may have assigned it concurrently).
		if now, err := store.Task(ctx, task.ID); err == nil && now.Status == board.Triage && now.Assignee == "" {
			if _, err := store.Assign(ctx, task.ID, pick(known, fallback, picked), by, kanbanconfig.DecomposeTask); err != nil {
				return Outcome{Task: task.ID, Reason: failed(err, "task moved out of triage before promotion")}
			}
		}
	}
	if _, err := store.Specified(ctx, task.ID, title, body, by); err != nil {
		return Outcome{Task: task.ID, Reason: failed(err, "task moved out of triage before promotion")}
	}
	return Outcome{Task: task.ID, OK: true, Reason: "single task (no fanout)", Title: title}
}

// fanout creates the child task graph from a fanout=true response and moves the parent task to todo under owner.
func (t *Triage) fanout(ctx context.Context, store *board.Store, task board.Task, reply map[string]any, known map[string]bool, fallback,
	owner, by string) Outcome {
	listed, _ := reply["tasks"].([]any)
	switch {
	case len(listed) == 0:
		return Outcome{Task: task.ID, Reason: "decomposer returned fanout=true with empty tasks list"}
	case len(listed) > childLimit:
		return Outcome{Task: task.ID, Reason: fmt.Sprintf("decomposer returned %d tasks, exceeding limit of %d", len(listed),
			childLimit)}
	}
	children := make([]board.Child, 0, len(listed))
	for i, entry := range listed {
		item, ok := entry.(map[string]any)
		if !ok {
			return Outcome{Task: task.ID, Reason: fmt.Sprintf("tasks[%d] is not an object", i)}
		}
		title, _ := item["title"].(string)
		if title = strings.TrimSpace(title); title == "" {
			return Outcome{Task: task.ID, Reason: fmt.Sprintf("tasks[%d].title is missing or empty", i)}
		}
		body, _ := item["body"].(string)
		picked, _ := item["assignee"].(string)
		chosen := pick(known, fallback, picked)
		if picked = strings.TrimSpace(picked); picked != "" && picked != chosen {
			log.Info().Str("board", store.Slug()).Str("task", task.ID).Int("child", i).Str("picked", picked).Str("profile", chosen).
				Msg("Decomposed child task assignee not found locally, falling back")
		}
		children = append(children, board.Child{Title: title, Body: strings.TrimSpace(body),
			Assignee: chosen, Parents: parents(item["parents"], i, len(listed))})
	}
	ids, err := store.Decomposed(ctx, task.ID, board.Plan{Children: children, Owner: owner}, t.config.GetBool(kanbanconfig.Promote), by)
	if err != nil {
		if cyclic(children) {
			log.Info().Str("board", store.Slug()).Str("task", task.ID).Err(err).
				Msg("Rejected task decomposition due to cyclic dependencies")
			return Outcome{Task: task.ID, Reason: "DB rejected graph: " + strs.Line(err.Error())}
		}
		reason := failed(err, "task already decomposed or moved out of triage")
		log.Warn().Str("board", store.Slug()).Str("task", task.ID).Str("reason", reason).
			Msg("Rejected task decomposition")
		return Outcome{Task: task.ID, Reason: reason}
	}
	return Outcome{Task: task.ID, OK: true, Reason: fmt.Sprintf("decomposed into %d children", len(ids)), Children: ids}
}

// parents extracts valid, deduplicated parent task indices from a child task's parents field.
func parents(value any, self, count int) []int {
	listed, _ := value.([]any)
	var out []int
	for _, item := range listed {
		n, ok := item.(float64)
		if !ok || n != math.Trunc(n) || n < 0 || n >= float64(count) || int(n) == self || slices.Contains(out, int(n)) {
			continue
		}
		out = append(out, int(n))
	}
	return out
}

// cyclic reports whether the child dependency graph contains a cycle.
func cyclic(children []board.Child) bool {
	waits := make([]int, len(children))
	next := make([][]int, len(children))
	for i, child := range children {
		for _, parent := range child.Parents {
			waits[i]++
			next[parent] = append(next[parent], i)
		}
	}
	var free []int
	for i, n := range waits {
		if n == 0 {
			free = append(free, i)
		}
	}
	seen := 0
	for len(free) > 0 {
		node := free[len(free)-1]
		free = free[:len(free)-1]
		seen++
		for _, after := range next[node] {
			if waits[after]--; waits[after] == 0 {
				free = append(free, after)
			}
		}
	}
	return seen < len(children)
}
