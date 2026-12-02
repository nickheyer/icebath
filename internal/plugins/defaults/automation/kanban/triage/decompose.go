package triage

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/board"
	kanbanconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Most tasks one split makes, so a reply that runs on fills no board with them: the prompt asks for two to six
const childLimit = 20

// Has the helper model of task splitting break the triage task into a small graph of tasks, each given to the profile whose description
// fits it, the task itself waiting on them in todo as the plan its owner wakes to once they are done; a task that is one piece of work is
// written up as Specify does, and given to the profile the model picks when it has none. The helper session runs as the planner profile
// of the settings, else the default, which is also the author when none is given. The owner is that planner when the settings name one,
// else the task's own profile, else the profile the session ran as; a task of the split the model routes to no profile of this computer
// goes to the default profile of the settings, else the task's own profile, else that same profile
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
		display: "Splitting task " + task.ID, instructions: decomposePrompt, text: decomposeAsk(fieldsOf(task), rosterLines(roster), fallback)})
	if reason != "" {
		log.Info().Str("board", store.Slug()).Str("task", task.ID).Str("reason", reason).Msg("The helper model did not split a triage task")
		return Outcome{Task: task.ID, Reason: reason}
	}
	parsed := object(reply, decomposeFence)
	if parsed == nil {
		return Outcome{Task: task.ID, Reason: "LLM returned malformed JSON"}
	}
	by := cmp.Or(strings.TrimSpace(author), as)
	if !truthy(parsed["fanout"]) {
		return t.single(ctx, store, task, parsed, known, fallback, by)
	}
	return t.fanout(ctx, store, task, parsed, known, fallback, owner, by)
}

// Writes up the task as the one piece of work the reply makes of it, given to the profile the reply picks when it has none
func (t *Triage) single(ctx context.Context, store *board.Store, task board.Task, reply map[string]any, known map[string]bool, fallback,
	by string) Outcome {
	title, body := written(reply)
	if title == "" && body == "" {
		return Outcome{Task: task.ID, Reason: "decomposer returned fanout=false with no title/body"}
	}
	title, body = strs.Head(title, titleLimit), clamp(body, bodyLimit)
	if task.Assignee == "" {
		picked, _ := reply["assignee"].(string)
		// Given only while it still waits in triage for nobody, as a person may have taken it on while the helper model wrote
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

// Makes the tasks of the split the reply lays out, each given to the profile it picks when that is one of this computer and to the
// fallback else, the task waiting on them in todo under its owner; they move on at once when the settings start the subtasks of a split
func (t *Triage) fanout(ctx context.Context, store *board.Store, task board.Task, reply map[string]any, known map[string]bool, fallback,
	owner, by string) Outcome {
	listed, _ := reply["tasks"].([]any)
	switch {
	case len(listed) == 0:
		return Outcome{Task: task.ID, Reason: "decomposer returned fanout=true with empty tasks list"}
	case len(listed) > childLimit:
		return Outcome{Task: task.ID, Reason: fmt.Sprintf("decomposer returned %d tasks, more than the %d one split makes", len(listed),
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
				Msg("A task of a split names no profile of this computer, so it goes to the fallback profile")
		}
		children = append(children, board.Child{Title: strs.Head(title, titleLimit), Body: clamp(strings.TrimSpace(body), bodyLimit),
			Assignee: chosen, Parents: parents(item["parents"], i, len(listed))})
	}
	ids, err := store.Decomposed(ctx, task.ID, board.Plan{Children: children, Owner: owner}, t.config.GetBool(kanbanconfig.Promote), by)
	if err != nil {
		if cyclic(children) {
			log.Info().Str("board", store.Slug()).Str("task", task.ID).Err(err).
				Msg("The board did not take the split of a triage task, whose tasks wait on each other in a loop")
			return Outcome{Task: task.ID, Reason: "DB rejected graph: " + strs.Line(err.Error())}
		}
		reason := failed(err, "task already decomposed or moved out of triage")
		log.Warn().Str("board", store.Slug()).Str("task", task.ID).Str("reason", reason).
			Msg("The board did not take the split of a triage task")
		return Outcome{Task: task.ID, Reason: reason}
	}
	return Outcome{Task: task.ID, OK: true, Reason: fmt.Sprintf("decomposed into %d children", len(ids)), Children: ids}
}

// Indexes of the other tasks of the split one waits on, as the reply lists them, each once; any that is no whole number naming another
// task of the split is left out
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

// Whether the tasks of a split wait on each other in a loop, which the board refuses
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
