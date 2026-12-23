package board

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Prefix identifying structured JSON updates posted to the swarm root task.
const blackboardPrefix = "[swarm:blackboard] "

// Description prefix placed on swarm root tasks before the goal.
const swarmRoot = "Kanban Swarm v1 planning/root card. This card is completed immediately so parallel workers can start while it " +
	"remains the shared blackboard and audit anchor.\n\nGoal:\n"

// Default task descriptions for swarm verifier and synthesizer roles.
const (
	swarmVerify = "Review every worker handoff and blackboard update. Gate the swarm: complete only with metadata {\"gate\": \"pass\"} " +
		"when evidence is sufficient. Otherwise block with exact missing work."
	swarmSynthesize = "Synthesize the verified worker outputs into the final deliverable. Do not start until the verifier has passed " +
		"the gate."
)

// Completion summary recorded when a swarm root task finishes planning.
const swarmPlanned = "Swarm topology planned. Root remains the shared blackboard."

// SwarmSpec defines a swarm's goal, workers, verifier, synthesizer, and execution options.
type SwarmSpec struct {
	Goal, Title            string
	Workers                []SwarmWorker
	Verifier, Synthesizer  string
	Tenant, Key, CreatedBy string
	Priority               int
	Workspace              Workspace
	// Reasoning effort override for all swarm tasks. Empty uses profile defaults.
	Effort string
	// Optional project ID, slug, or name for all swarm tasks. Unlinked clears inheritance.
	Project  string
	Unlinked bool
	// Chat sender creating the swarm (zero when local, client, or icebath) and their optional guard reason.
	// Every swarm task inherits these fields.
	By    tools.Author
	Guard string
}

// SwarmWorker defines one parallel worker task in a swarm.
type SwarmWorker struct {
	Profile, Title, Body string
	Skills               []string
	Priority             int
	MaxRuntime           time.Duration
}

// Swarm stores the created task IDs for a swarm topology.
type Swarm struct {
	Root, Verifier, Synthesizer string
	Workers                     []string
}

// Swarm creates or idempotently retrieves a swarm topology (root, workers, verifier, synthesizer) and completes the root task.
func (s *Store) Swarm(ctx context.Context, spec SwarmSpec) (Swarm, error) {
	goal := strings.TrimSpace(spec.Goal)
	// Normalize profile names to lowercase.
	spec.Verifier, spec.Synthesizer = strings.ToLower(strings.TrimSpace(spec.Verifier)), strings.ToLower(strings.TrimSpace(spec.Synthesizer))
	switch {
	case goal == "":
		return Swarm{}, errors.New("Swarm requires a goal.")
	case spec.Verifier == "":
		return Swarm{}, errors.New("Swarm requires a verifier profile.")
	case spec.Synthesizer == "":
		return Swarm{}, errors.New("Swarm requires a synthesizer profile.")
	case len(spec.Workers) == 0:
		return Swarm{}, errors.New("Swarm requires at least one worker.")
	}
	profiles := s.boards.Profiles()
	spec.Workers = slices.Clone(spec.Workers)
	for i := range spec.Workers {
		spec.Workers[i].Profile = strings.ToLower(strings.TrimSpace(spec.Workers[i].Profile))
		switch who := spec.Workers[i].Profile; {
		case who == "":
			return Swarm{}, fmt.Errorf("Swarm worker %d requires a profile.", i+1)
		case strings.TrimSpace(spec.Workers[i].Title) == "":
			return Swarm{}, fmt.Errorf("Swarm worker %d requires a title.", i+1)
		case !slices.Contains(profiles, who):
			return Swarm{}, fmt.Errorf("Profile %s does not exist. Available profiles: %s.", who, strs.And(profiles))
		}
	}
	for _, who := range []string{spec.Verifier, spec.Synthesizer} {
		if !slices.Contains(profiles, who) {
			return Swarm{}, fmt.Errorf("Profile %s does not exist. Available profiles: %s.", who, strs.And(profiles))
		}
	}
	createdBy := cmp.Or(strings.TrimSpace(spec.CreatedBy), "swarm-orchestrator")
	// Resolve project defaults once before writing, falling back to an existing keyed root on error.
	place, err := s.projectFor(ctx, Spec{Workspace: spec.Workspace, Assignee: createdBy, Project: spec.Project, Unlinked: spec.Unlinked})
	if err != nil {
		root, ok := s.keyed(ctx, spec.Key)
		if !ok {
			return Swarm{}, err
		}
		place = Spec{Workspace: root.Workspace, Project: root.Project}
	}
	var swarm Swarm
	waits := false
	err = s.write(ctx, func(t *tx) error {
		var err error
		swarm, waits, err = t.layOut(ctx, spec, place, goal, createdBy)
		return err
	})
	if err != nil {
		return Swarm{}, err
	}
	if waits {
		metadata := map[string]any{"kind": "kanban_swarm_v1", "goal": goal, "worker_count": len(swarm.Workers)}
		landed, _, err := s.Complete(ctx, swarm.Root, Completion{Summary: swarmPlanned, Metadata: metadata, Actor: createdBy})
		if err == nil && landed.Status != Done {
			err = fmt.Errorf("status is %s", landed.Status)
		}
		if err != nil {
			return Swarm{}, fmt.Errorf("Swarm root %s could not be completed (%s), so workers remain waiting. Run "+
				"/kanban complete %s to start them.", swarm.Root, strings.TrimSuffix(err.Error(), "."), swarm.Root)
		}
	}
	return swarm, nil
}

// layOut creates the swarm tasks and topology comment in tx, or returns an existing keyed topology.
func (t *tx) layOut(ctx context.Context, spec SwarmSpec, place Spec, goal, createdBy string) (Swarm, bool, error) {
	root, err := t.create(Spec{Title: cmp.Or(strings.TrimSpace(spec.Title), "Swarm: "+strs.Line(goal)), Body: swarmRoot + goal,
		Assignee: createdBy, Priority: spec.Priority, Key: spec.Key, Blocked: true, Tenant: spec.Tenant, Workspace: place.Workspace,
		CreatedBy: createdBy, Role: RoleRoot, Project: place.Project, By: spec.By, Guard: spec.Guard, repo: place.repo,
		slug: place.slug})
	if err != nil {
		return Swarm{}, false, err
	}
	id, waits := root.Task.ID, root.Task.Status == Blocked
	if root.Existing {
		if root.Task.Role != RoleRoot {
			return Swarm{}, false, fmt.Errorf("Key %s belongs to task %s, which is not a swarm root. Use a different key.",
				spec.Key, id)
		}
		comments, err := rowsOf(ctx, t, scanComment, `SELECT `+commentColumns+` FROM task_comments WHERE task_id = ? ORDER BY id`, id)
		if err != nil {
			return Swarm{}, false, err
		}
		if topology, ok := blackboardOf(comments)[blackboardTopology].(map[string]any); ok {
			if swarm, whole := laidOut(id, topology); whole {
				return swarm, waits, nil
			}
		}
	}
	protocol := fmt.Sprintf("\n\n## Swarm protocol\n- Swarm root / shared blackboard: `%s`.\n- Read sibling/parent handoffs from Kanban "+
		"context before working.\n- Put machine-readable facts in completion metadata.\n- Share facts other swarm tasks need with "+
		"kanban_post, which writes them on the root's blackboard, and read it with kanban_blackboard.\n- Goal: %s\n", id, goal)
	add := func(task Spec) (string, error) {
		task.Tenant, task.Workspace, task.CreatedBy, task.Effort = spec.Tenant, place.Workspace, createdBy, spec.Effort
		task.Project, task.repo, task.slug, task.By, task.Guard = place.Project, place.repo, place.slug, spec.By, spec.Guard
		created, err := t.create(task)
		return created.Task.ID, err
	}
	swarm := Swarm{Root: id}
	for _, worker := range spec.Workers {
		// Default empty worker descriptions to the task title.
		title := strings.TrimSpace(worker.Title)
		body := cmp.Or(strings.TrimSpace(worker.Body), title) + protocol
		made, err := add(Spec{Title: title, Body: body, Assignee: strings.TrimSpace(worker.Profile), Parents: []string{id},
			Priority: cmp.Or(worker.Priority, spec.Priority), Skills: worker.Skills, MaxRuntime: worker.MaxRuntime, Role: RoleWorker})
		if err != nil {
			return Swarm{}, false, err
		}
		swarm.Workers = append(swarm.Workers, made)
	}
	swarm.Verifier, err = add(Spec{Title: "Verify swarm outputs", Body: swarmVerify + protocol, Assignee: strings.TrimSpace(spec.Verifier),
		Parents: swarm.Workers, Priority: spec.Priority, Skills: []string{"requesting-code-review"}, Role: RoleVerifier})
	if err != nil {
		return Swarm{}, false, err
	}
	swarm.Synthesizer, err = add(Spec{Title: "Synthesize swarm outputs", Body: swarmSynthesize + protocol,
		Assignee: strings.TrimSpace(spec.Synthesizer), Parents: []string{swarm.Verifier}, Priority: spec.Priority,
		Skills: []string{"humanizer"}, Role: RoleSynthesizer})
	if err != nil {
		return Swarm{}, false, err
	}
	topology := map[string]any{"root_id": id, "worker_ids": swarm.Workers, "verifier_id": swarm.Verifier,
		"synthesizer_id": swarm.Synthesizer, "goal": goal}
	update, err := blackboardUpdate(blackboardTopology, topology)
	if err != nil {
		return Swarm{}, false, err
	}
	if _, err := t.comment(id, createdBy, update); err != nil {
		return Swarm{}, false, err
	}
	return swarm, waits, nil
}

// laidOut extracts worker, verifier, and synthesizer IDs from a topology map.
func laidOut(root string, topology map[string]any) (Swarm, bool) {
	swarm := Swarm{Root: root}
	ids, _ := topology["worker_ids"].([]any)
	for _, id := range ids {
		if text, ok := id.(string); ok && text != "" {
			swarm.Workers = append(swarm.Workers, text)
		}
	}
	swarm.Verifier, _ = topology["verifier_id"].(string)
	swarm.Synthesizer, _ = topology["synthesizer_id"].(string)
	return swarm, len(swarm.Workers) > 0 && swarm.Verifier != "" && swarm.Synthesizer != ""
}

// ParseWorker parses a "profile:title[:skill,skill]" worker specification.
func ParseWorker(text string) (SwarmWorker, error) {
	parts := strings.SplitN(text, ":", 3)
	for i := range parts {
		parts[i] = strings.TrimSpace(parts[i])
	}
	if len(parts) < 2 {
		return SwarmWorker{}, errors.New("Worker spec must be profile:title or profile:title:skill,skill.")
	}
	worker := SwarmWorker{Profile: parts[0], Title: parts[1], Body: parts[1], Skills: []string{}}
	if len(parts) == 3 {
		for skill := range strings.SplitSeq(parts[2], ",") {
			if skill = strings.TrimSpace(skill); skill != "" {
				worker.Skills = append(worker.Skills, skill)
			}
		}
	}
	return worker, nil
}

// Keys the board keeps on a swarm blackboard for itself: the task IDs it laid out, and who posted each key.
const (
	blackboardTopology = "topology"
	blackboardAuthors  = "_authors"
)

// Post appends a structured key/value JSON update comment to the root task of a swarm, from the chat sender by (guarded by guard) or
// the local user when by is zero. A task that is not a swarm root and a key the board keeps for itself are refused.
func (s *Store) Post(ctx context.Context, root, author string, by tools.Author, guard, key string, value any) error {
	root, author, key = strings.TrimSpace(root), strings.TrimSpace(author), strings.TrimSpace(key)
	switch {
	case root == "":
		return errors.New("A blackboard update needs the root task of its swarm.")
	case author == "":
		return errors.New("A blackboard update needs the name of who posts it.")
	case key == "":
		return errors.New("A blackboard update needs a key.")
	case key == blackboardTopology || key == blackboardAuthors:
		return fmt.Errorf("The board keeps the blackboard key %s for itself. Post under another key.", key)
	}
	if err := s.swarmRoot(ctx, root); err != nil {
		return err
	}
	update, err := blackboardUpdate(key, value)
	if err != nil {
		return err
	}
	_, err = s.Comment(ctx, root, author, by, guard, update)
	return err
}

// swarmRoot refuses task id when it is not the root task of a swarm, which alone holds a blackboard.
func (s *Store) swarmRoot(ctx context.Context, id string) error {
	task, err := s.Task(ctx, id)
	if err != nil {
		return err
	}
	if task.Role != RoleRoot {
		return &Refusal{Kind: RefusedState, Message: fmt.Sprintf("task %s is not the root of a swarm, so it has no blackboard", id)}
	}
	return nil
}

// blackboardUpdate formats a structured blackboard comment.
func blackboardUpdate(key string, value any) (string, error) {
	body, err := spacedJSON(map[string]any{"key": key, "value": value})
	if err != nil {
		return "", err
	}
	return blackboardPrefix + body, nil
}

// Blackboard reads the comments on the root task of a swarm and returns the latest value per key, with the author of each key under
// _authors. A task that is not a swarm root is refused.
func (s *Store) Blackboard(ctx context.Context, root string) (map[string]any, error) {
	root = strings.TrimSpace(root)
	if err := s.swarmRoot(ctx, root); err != nil {
		return nil, err
	}
	comments, err := s.Comments(ctx, root)
	if err != nil {
		return nil, err
	}
	return blackboardOf(comments), nil
}

// blackboardOf reduces structured blackboard comments chronologically into a key/value map.
func blackboardOf(comments []Comment) map[string]any {
	board, authors := map[string]any{}, map[string]any{}
	for _, comment := range comments {
		update, ok := strings.CutPrefix(comment.Body, blackboardPrefix)
		if !ok {
			continue
		}
		var entry map[string]any
		if json.Unmarshal([]byte(update), &entry) != nil {
			continue
		}
		if key, _ := entry["key"].(string); key != "" {
			board[key], authors[key] = entry["value"], comment.Author
		}
	}
	if len(authors) > 0 {
		board[blackboardAuthors] = authors
	}
	return board
}
