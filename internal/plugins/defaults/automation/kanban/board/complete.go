package board

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// A completion: the run it closes, zero for a person. And the handoff
type Completion struct {
	Run             int64
	Force           bool
	Summary, Result string
	Metadata        map[string]any
	// Ids the worker says it made, nil for no check
	Cards     []string
	Artifacts []string
	// Session of the worker, kept on the run as worker_session_id
	Session string
	Actor   string
}

// Summary a review approved with no words of its own closes with
const completedNote = "Review approved without additional evidence."

// Id of a task as a summary or a result names one
var taskRef = regexp.MustCompile(`\bt_[a-f0-9]{8,}\b`)

// Marks a running, ready, blocked or review task done with its handoff, the attachments it kept of the files it declares given back. It is
// refused, the task left as it was, while a parent is open, when cards the worker says it made are not its own, outside review when no
// words say what was done, when a verifier did not pass the gate, when a declared file can't be kept, or when the pull request its contract
// names fails acceptance. The tasks that waited on it move on, and its workspace goes once nothing needs it
func (s *Store) Complete(ctx context.Context, id string, done Completion) (Landed, []Attachment, error) {
	summary, result := strings.TrimSpace(redact.File(done.Summary, false)), strings.TrimSpace(redact.File(done.Result, false))
	metadata := scrubbed(done.Metadata)
	if session := strings.TrimSpace(done.Session); session != "" {
		metadata["worker_session_id"] = session
	}
	task, err := s.Task(ctx, id)
	if err != nil {
		return Landed{}, nil, err
	}
	if !slices.Contains([]string{Running, Ready, Blocked, Review}, task.Status) || done.Run != 0 && task.Run != done.Run {
		return Landed{}, nil, moved(task, done.Run, "be completed")
	}
	if err := s.busy(task, done.Run, done.Force); err != nil {
		return Landed{}, nil, err
	}
	verified, err := s.gate(ctx, task, done.Cards, summary, result, metadata)
	if err != nil {
		return Landed{}, nil, err
	}
	artifacts := s.declared(task, done.Artifacts, metadata, summary, result)
	accepted, err := s.acceptance(ctx, task, metadata)
	if err != nil {
		return Landed{}, nil, err
	}
	if accepted != nil && !accepted.OK {
		recovery, _ := accepted.Payload["recovery"].(string)
		words := strs.Line("PR acceptance " + accepted.Classification + ": " + accepted.Detail + " " + recovery)
		var refused error
		err := s.write(ctx, func(t *tx) error {
			refused = &Refusal{Kind: RefusedAcceptance, Message: words}
			// The receipt is kept only on the task as it was read, so a task that moved on meanwhile is refused as moved
			marked, err := t.Exec(`UPDATE tasks SET last_failure = ? WHERE id = ? AND status = ? AND current_run IS ?`, words, id, task.Status,
				orNull(task.Run))
			if err != nil {
				return err
			}
			if n, _ := marked.RowsAffected(); n == 0 {
				now, err := t.task(id)
				if err != nil {
					return err
				}
				refused = moved(now, done.Run, "be completed")
				return nil
			}
			if accepted.Contract != "" && accepted.Contract != task.Contract {
				if _, err := t.Exec(`UPDATE tasks SET contract = ? WHERE id = ? AND contract = ?`, accepted.Contract, id, task.Contract); err != nil {
					return err
				}
			}
			return t.event(id, task.Run, EventAcceptance, accepted.Payload)
		})
		if err == nil {
			err = refused
		}
		return Landed{}, nil, err
	}
	kept, err := s.preserve(ctx, task, artifacts, "kanban_complete")
	if err != nil {
		return Landed{}, nil, err
	}
	if len(artifacts) > 0 {
		metadata["artifacts"] = s.swapped(task, artifacts, kept)
	}
	var landed Landed
	var refused error
	err = s.write(ctx, func(t *tx) error {
		landed, refused = Landed{}, nil
		now, err := t.task(id)
		if err != nil {
			return err
		}
		if !slices.Contains([]string{Running, Ready, Blocked, Review}, now.Status) || done.Run != 0 && now.Run != done.Run {
			return moved(now, done.Run, "be completed")
		}
		if err := s.busy(now, done.Run, done.Force); err != nil {
			return err
		}
		open, err := t.open(id)
		if err != nil {
			return err
		}
		if len(open) > 0 {
			return waiting(id, open)
		}
		// A task that left review since the gates read it needs the words a completion outside review needs
		if now.Status != Review && summary == "" && result == "" && strings.TrimSpace(now.Result) == "" {
			refused = &Refusal{Kind: RefusedEvidence, Message: fmt.Sprintf("completion blocked: %s has no result or summary evidence", id)}
			return t.event(id, 0, EventEmptyResult, map[string]any{"result_preview": nil, "summary_preview": nil})
		}
		if accepted != nil {
			if accepted.Contract != "" && accepted.Contract != now.Contract {
				if _, err := t.Exec(`UPDATE tasks SET contract = ? WHERE id = ? AND contract = ?`, accepted.Contract, id, now.Contract); err != nil {
					return err
				}
			}
			if err := t.event(id, now.Run, EventAcceptance, accepted.Payload); err != nil {
				return err
			}
		}
		updated, err := t.Exec(`UPDATE tasks SET status = ?, result = ?, completed_at = ?, claim = '', current_run = NULL, block_kind = '', `+
			`block_recurrences = 0, failures = 0, last_failure = '' WHERE id = ? AND status = ? AND current_run IS ?`, Done, result,
			epoch(t.now), id, now.Status, orNull(now.Run))
		if err != nil {
			return err
		}
		if n, _ := updated.RowsAffected(); n == 0 {
			return moved(now, done.Run, "be completed")
		}
		handoff, review := cmp.Or(summary, result), now.Status == Review
		closed := now.Run
		ended, err := t.end(now.Run, OutcomeCompleted, handoff, "", metadata)
		if err != nil {
			return err
		}
		if !ended {
			closed = 0
			switch {
			case review && handoff == "" && len(metadata) == 0:
				closed, err = t.synthesize(now, Review, OutcomeCompleted, completedNote, map[string]any{"source_status": Review, "approval": "manual"})
			case review:
				closed, err = t.synthesize(now, Review, OutcomeCompleted, handoff, metadata)
			case handoff != "" || len(metadata) > 0:
				closed, err = t.synthesize(now, Ready, OutcomeCompleted, handoff, metadata)
			}
			if err != nil {
				return err
			}
		}
		note := handoff
		if review && handoff == "" {
			note = completedNote
		}
		payload := map[string]any{"result_len": len([]rune(result)), "summary": strs.Nullable(headline(note, 400)), "actor": done.Actor}
		if len(verified) > 0 {
			payload["verified_cards"] = verified
		}
		if paths, ok := metadata["artifacts"].([]string); ok && len(paths) > 0 {
			payload["artifacts"] = paths
		}
		if err := t.event(id, closed, EventCompleted, payload); err != nil {
			return err
		}
		phantoms, err := t.phantoms(summary+" "+result, verified)
		if err != nil {
			return err
		}
		if len(phantoms) > 0 {
			if err := t.event(id, closed, EventPhantomRefs, map[string]any{"phantom_refs": phantoms, "source": "completion_summary"}); err != nil {
				return err
			}
		}
		if _, err := t.recompute(0); err != nil {
			return err
		}
		t.fire(now.Assignee, id, hooks.BoardTaskCompleted{Board: t.about(now), Assignee: now.Assignee, Run: closed, Summary: handoff})
		if done.Run == 0 && now.Status == Running {
			t.later(func() { s.stop(now, now.Run, "The task was completed on the task board.") })
		}
		// The workspace goes even when the caller stops waiting once the task is done
		t.later(func() { s.cleanup(context.WithoutCancel(ctx), id) })
		landed = Landed{Task: id, Run: closed, Status: Done}
		return nil
	})
	if err == nil {
		err = refused
	}
	if err != nil {
		s.discard(ctx, kept)
		return Landed{}, nil, err
	}
	return landed, kept, nil
}

// Checks a completion before anything of it is kept: no parent open, the cards the worker says it made its own, words of what was done
// outside review, and a verifier's pass of the gate, each refusal recording its event. The cards that are the worker's
func (s *Store) gate(ctx context.Context, task Task, cards []string, summary, result string, metadata map[string]any) ([]string, error) {
	var verified []string
	var refused error
	err := s.write(ctx, func(t *tx) error {
		verified, refused = nil, nil
		open, err := t.open(task.ID)
		if err != nil {
			return err
		}
		if len(open) > 0 {
			refused = waiting(task.ID, open)
			return nil
		}
		preview := strs.Nullable(headline(cmp.Or(summary, result), 200))
		if cards != nil {
			own, phantom, err := t.verify(task, cards)
			if err != nil {
				return err
			}
			if len(phantom) > 0 {
				refused = &Refusal{Kind: RefusedPhantom, Cards: phantom, Message: "completion blocked: claimed created_cards that do not exist or " +
					"were not created by this worker: " + strings.Join(phantom, ", ")}
				return t.event(task.ID, 0, EventPhantomCards, map[string]any{"phantom_cards": phantom, "verified_cards": own,
					"summary_preview": preview})
			}
			verified = own
		}
		if task.Status != Review && summary == "" && result == "" && strings.TrimSpace(task.Result) == "" {
			refused = &Refusal{Kind: RefusedEvidence, Message: fmt.Sprintf("completion blocked: %s has no result or summary evidence", task.ID)}
			return t.event(task.ID, 0, EventEmptyResult, map[string]any{"result_preview": strs.Nullable(headline(result, 200)),
				"summary_preview": strs.Nullable(headline(summary, 200))})
		}
		if task.Role == RoleVerifier && metadata["gate"] != "pass" {
			refused = &Refusal{Kind: RefusedGate, Message: `a verifier passes the gate with metadata {"gate": "pass"}. Otherwise block and list the ` +
				`missing work`}
			return t.event(task.ID, 0, EventGateRefused, map[string]any{"gate": metadata["gate"], "summary_preview": preview})
		}
		return nil
	})
	if err == nil {
		err = refused
	}
	return verified, err
}

// The cards a worker says it made, split into those that are its own, made by its profile or its task or linked as children of its task,
// and the rest
func (t *tx) verify(task Task, cards []string) ([]string, []string, error) {
	own, phantom := []string{}, []string{}
	for _, card := range trimmed(cards) {
		var by string
		err := t.QueryRow(`SELECT created_by FROM tasks WHERE id = ?`, card).Scan(&by)
		if errors.Is(err, sql.ErrNoRows) {
			phantom = append(phantom, card)
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		var child int
		err = t.QueryRow(`SELECT 1 FROM task_links WHERE parent_id = ? AND child_id = ?`, task.ID, card).Scan(&child)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, nil, err
		}
		if task.Assignee != "" && by == task.Assignee || by == task.ID || err == nil {
			own = append(own, card)
		} else {
			phantom = append(phantom, card)
		}
	}
	return own, phantom, nil
}

// Ids of tasks the words name that no task of the board has, the cards the worker made left out
func (t *tx) phantoms(text string, verified []string) ([]string, error) {
	var found []string
	for _, ref := range strs.Unique(taskRef.FindAllString(text, -1)) {
		if slices.Contains(verified, ref) {
			continue
		}
		var one int
		err := t.QueryRow(`SELECT 1 FROM tasks WHERE id = ?`, ref).Scan(&one)
		if errors.Is(err, sql.ErrNoRows) {
			found = append(found, ref)
			continue
		}
		if err != nil {
			return nil, err
		}
	}
	return found, nil
}

// The files a hand-off declares, each once: those it names, those its metadata names, and the files inside the task's scratch workspace its
// words name, which the workspace's cleanup would erase
func (s *Store) declared(task Task, given []string, metadata map[string]any, texts ...string) []string {
	artifacts := slices.Clone(given)
	switch paths := metadata["artifacts"].(type) {
	case []any:
		for _, item := range paths {
			if text, ok := item.(string); ok {
				artifacts = append(artifacts, text)
			}
		}
	case []string:
		artifacts = append(artifacts, paths...)
	case string:
		artifacts = append(artifacts, paths)
	}
	artifacts = trimmed(artifacts)
	folder := strings.TrimSpace(task.Workspace.Path)
	if cmp.Or(task.Workspace.Kind, Scratch) != Scratch || folder == "" {
		return artifacts
	}
	workspace := filepath.Clean(fsx.ExpandHome(folder))
	if !s.managed(workspace) {
		return artifacts
	}
	inside := regexp.MustCompile(regexp.QuoteMeta(workspace) + "[/\\\\][^\\s`\"'<>]+")
	for _, text := range texts {
		for _, found := range inside.FindAllString(text, -1) {
			path := filepath.Clean(strings.TrimRight(found, ".,;:!?)]}"))
			if fsx.IsFile(path) && !slices.Contains(artifacts, path) {
				artifacts = append(artifacts, path)
			}
		}
	}
	return artifacts
}

// The artifacts with each one inside the scratch workspace swapped, in turn, for the attachment preserve kept of it
func (s *Store) swapped(task Task, artifacts []string, kept []Attachment) []string {
	out := slices.Clone(artifacts)
	if len(kept) == 0 {
		return out
	}
	workspace := filepath.Clean(fsx.ExpandHome(strings.TrimSpace(task.Workspace.Path)))
	root := fsx.Resolved(workspace)
	next := 0
	for i, artifact := range artifacts {
		path := fsx.ExpandHome(artifact)
		if !filepath.IsAbs(path) {
			path = filepath.Join(workspace, path)
		}
		if next < len(kept) && fsx.Within(fsx.Resolved(path), root) {
			out[i] = kept[next].Path
			next++
		}
	}
	return out
}

// Removes the attachments a hand-off kept once its change was refused, even when the caller stopped waiting
func (s *Store) discard(ctx context.Context, kept []Attachment) {
	ctx = context.WithoutCancel(ctx)
	for _, attachment := range kept {
		if _, err := s.Detach(ctx, attachment.ID); err != nil {
			log.Debug().Str("task", attachment.Task).Int64("attachment", attachment.ID).Err(err).
				Msg("A stored artifact from a refused handoff was not removed")
		}
	}
}

// Copy of the metadata with the secrets in its words masked, nested ones too. Never nil
func scrubbed(metadata map[string]any) map[string]any {
	out := make(map[string]any, len(metadata))
	for key, value := range metadata {
		out[key] = masked(value)
	}
	return out
}

// The value with the secrets in its words masked
func masked(value any) any {
	switch v := value.(type) {
	case string:
		return redact.File(v, false)
	case map[string]any:
		return scrubbed(v)
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = masked(item)
		}
		return out
	case []string:
		out := make([]string, len(v))
		for i, item := range v {
			out[i] = redact.File(item, false)
		}
		return out
	}
	return value
}
