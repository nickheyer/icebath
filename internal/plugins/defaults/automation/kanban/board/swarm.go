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

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// What opens every structured update on the blackboard of a swarm, a comment on its root
const blackboardPrefix = "[swarm:blackboard] "

// What the root of a swarm says of itself, its goal after it
const swarmRoot = "Kanban Swarm v1 planning/root card. This card is completed immediately so parallel workers can start while it " +
	"remains the shared blackboard and audit anchor.\n\nGoal:\n"

// What the verifier and the synthesizer of a swarm are told to do
const (
	swarmVerify = "Review every worker handoff and blackboard update. Gate the swarm: complete only with metadata {\"gate\": \"pass\"} " +
		"when evidence is sufficient; otherwise block with exact missing work."
	swarmSynthesize = "Synthesize the verified worker outputs into the final deliverable. Do not start until the verifier has passed " +
		"the gate."
)

// Summary the root of a swarm is completed with, once the tasks under it are laid out
const swarmPlanned = "Swarm topology planned; root remains the shared blackboard."

// What a swarm is made of
type SwarmSpec struct {
	Goal, Title            string
	Workers                []SwarmWorker
	Verifier, Synthesizer  string
	Tenant, Key, CreatedBy string
	Priority               int
	Workspace              Workspace
	// Reasoning effort the workers, the verifier and the synthesizer run at, the profile's own when empty
	Effort string
	// Project every task of the swarm is linked to, by its id, slug or name, and whether they are linked to none
	Project  string
	Unlinked bool
}

// One worker of a swarm: the profile that runs it, the title and body of its task, the skills it loads, its priority, the swarm's for
// zero, and the longest one run of it may take, none for zero
type SwarmWorker struct {
	Profile, Title, Body string
	Skills               []string
	Priority             int
	MaxRuntime           time.Duration
}

// Ids a swarm laid out
type Swarm struct {
	Root, Verifier, Synthesizer string
	Workers                     []string
}

// Lays out a swarm in one write: a root that is the swarm's blackboard, a task of each worker under it, a verifier that waits on every
// worker and gates their work, a synthesizer that waits on the verifier, and how they are laid out posted on the root; then completes the
// root so the workers start. A key that laid out a swarm before gives that swarm back as its root's blackboard says it was laid out, its
// root completed when it still waits
func (s *Store) Swarm(ctx context.Context, spec SwarmSpec) (Swarm, error) {
	goal := strings.TrimSpace(spec.Goal)
	// Profiles are named in lower case, as every task keeps its assignee
	spec.Verifier, spec.Synthesizer = strings.ToLower(strings.TrimSpace(spec.Verifier)), strings.ToLower(strings.TrimSpace(spec.Synthesizer))
	switch {
	case goal == "":
		return Swarm{}, errors.New("A swarm needs a goal.")
	case spec.Verifier == "":
		return Swarm{}, errors.New("A swarm needs the profile of its verifier.")
	case spec.Synthesizer == "":
		return Swarm{}, errors.New("A swarm needs the profile of its synthesizer.")
	case len(spec.Workers) == 0:
		return Swarm{}, errors.New("A swarm needs at least one worker.")
	}
	profiles := s.boards.Profiles()
	spec.Workers = slices.Clone(spec.Workers)
	for i := range spec.Workers {
		spec.Workers[i].Profile = strings.ToLower(strings.TrimSpace(spec.Workers[i].Profile))
		switch who := spec.Workers[i].Profile; {
		case who == "":
			return Swarm{}, fmt.Errorf("Worker %d of the swarm names no profile.", i+1)
		case strings.TrimSpace(spec.Workers[i].Title) == "":
			return Swarm{}, fmt.Errorf("Worker %d of the swarm has no title.", i+1)
		case !slices.Contains(profiles, who):
			return Swarm{}, fmt.Errorf("There is no profile named %s. The profiles are %s.", who, strs.And(profiles))
		}
	}
	for _, who := range []string{spec.Verifier, spec.Synthesizer} {
		if !slices.Contains(profiles, who) {
			return Swarm{}, fmt.Errorf("There is no profile named %s. The profiles are %s.", who, strs.And(profiles))
		}
	}
	createdBy := cmp.Or(strings.TrimSpace(spec.CreatedBy), "swarm-orchestrator")
	// The project of the swarm is found once, before the write, and every task of the swarm is linked to it; a key that laid out a swarm
	// before finds that swarm whatever its project would be now, its root's workspace and project taken as they are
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
			err = fmt.Errorf("it is %s", landed.Status)
		}
		if err != nil {
			return Swarm{}, fmt.Errorf("The root %s of the swarm was not completed (%s), so its workers wait. /kanban complete %s "+
				"starts them.", swarm.Root, strings.TrimSuffix(err.Error(), "."), swarm.Root)
		}
	}
	return swarm, nil
}

// Makes the root of a swarm, its workers, its verifier and its synthesizer in the transaction, each linked to the project of the place and
// in a workspace of it, and posts how they are laid out on the root's blackboard, or finds the swarm the key laid out before: its ids, and
// whether its root still waits to be completed
func (t *tx) layOut(ctx context.Context, spec SwarmSpec, place Spec, goal, createdBy string) (Swarm, bool, error) {
	root, err := t.create(Spec{Title: cmp.Or(strings.TrimSpace(spec.Title), "Swarm: "+headline(goal, 80)), Body: swarmRoot + goal,
		Assignee: createdBy, Priority: spec.Priority, Key: spec.Key, Blocked: true, Tenant: spec.Tenant, Workspace: place.Workspace,
		CreatedBy: createdBy, Role: RoleRoot, Project: place.Project, repo: place.repo, slug: place.slug})
	if err != nil {
		return Swarm{}, false, err
	}
	id, waits := root.Task.ID, root.Task.Status == Blocked
	if root.Existing {
		if root.Task.Role != RoleRoot {
			return Swarm{}, false, fmt.Errorf("The key %s names the task %s, which is no swarm's root. Give the swarm another key.",
				spec.Key, id)
		}
		comments, err := rowsOf(ctx, t, scanComment, `SELECT `+commentColumns+` FROM task_comments WHERE task_id = ? ORDER BY id`, id)
		if err != nil {
			return Swarm{}, false, err
		}
		if topology, ok := blackboardOf(comments)["topology"].(map[string]any); ok {
			if swarm, whole := laidOut(id, topology); whole {
				return swarm, waits, nil
			}
		}
	}
	protocol := fmt.Sprintf("\n\n## Swarm protocol\n- Swarm root / shared blackboard: `%s`.\n- Read sibling/parent handoffs from Kanban "+
		"context before working.\n- Put machine-readable facts in completion metadata.\n- Put cross-worker notes on the root task using "+
		"structured comments.\n- Goal: %s\n", id, goal)
	add := func(task Spec) (string, error) {
		task.Tenant, task.Workspace, task.CreatedBy, task.Effort = spec.Tenant, place.Workspace, createdBy, spec.Effort
		task.Project, task.repo, task.slug = place.Project, place.repo, place.slug
		created, err := t.create(task)
		return created.Task.ID, err
	}
	swarm := Swarm{Root: id}
	for _, worker := range spec.Workers {
		// A worker given no body of its own is told its title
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
	update, err := blackboardUpdate("topology", topology)
	if err != nil {
		return Swarm{}, false, err
	}
	if _, err := t.comment(id, createdBy, update); err != nil {
		return Swarm{}, false, err
	}
	return swarm, waits, nil
}

// Ids of a swarm as the topology on its root's blackboard keeps them, and whether it names every one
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

// Reads profile:title[:skill,skill]
func ParseWorker(text string) (SwarmWorker, error) {
	parts := strings.SplitN(text, ":", 3)
	for i := range parts {
		parts[i] = strings.TrimSpace(parts[i])
	}
	if len(parts) < 2 {
		return SwarmWorker{}, errors.New("A worker is written profile:title or profile:title:skill,skill.")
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

// Adds an update of the key to the blackboard of the swarm's root, a comment of the author that holds the key and its value as JSON
func (s *Store) Post(ctx context.Context, root, author, key string, value any) error {
	root, author, key = strings.TrimSpace(root), strings.TrimSpace(author), strings.TrimSpace(key)
	switch {
	case root == "":
		return errors.New("A blackboard update needs the root task of its swarm.")
	case author == "":
		return errors.New("A blackboard update needs the name of who posts it.")
	case key == "":
		return errors.New("A blackboard update needs a key.")
	}
	update, err := blackboardUpdate(key, value)
	if err != nil {
		return err
	}
	_, err = s.Comment(ctx, root, author, update)
	return err
}

// Comment that posts the value of the key on a blackboard: the prefix, then the key and the value as JSON with sorted keys
func blackboardUpdate(key string, value any) (string, error) {
	body, err := spacedJSON(map[string]any{"key": key, "value": value})
	if err != nil {
		return "", err
	}
	return blackboardPrefix + body, nil
}

// What the blackboard of the swarm's root holds: the newest value of every key its updates posted, read oldest first so a later one wins,
// and under _authors who posted each; comments that are no update, or no update that reads, are left out
func (s *Store) Blackboard(ctx context.Context, root string) (map[string]any, error) {
	if _, err := s.Task(ctx, root); err != nil {
		return nil, err
	}
	comments, err := s.Comments(ctx, root)
	if err != nil {
		return nil, err
	}
	return blackboardOf(comments), nil
}

// What the updates among the comments, oldest first, post on a blackboard: the newest value of each key, and under _authors who posted it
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
		board["_authors"] = authors
	}
	return board
}
