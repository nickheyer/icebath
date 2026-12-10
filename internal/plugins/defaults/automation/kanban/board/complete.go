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

// Completion describes a task completion handoff and optional active run ID.
type Completion struct {
	Run             int64
	Force           bool
	Summary, Result string
	Metadata        map[string]any
	// Task IDs the worker claims to have created; nil skips verification.
	Cards     []string
	Artifacts []string
	// Worker session ID stored in run metadata as worker_session_id.
	Session string
	Actor   string
}

// Default summary recorded when approving a review without an explicit note.
const completedNote = "Review approved without additional evidence."

// Pattern matching task IDs referenced in completion text.
var taskRef = regexp.MustCompile(`\bt_[a-f0-9]{8,}\b`)

// Complete marks a task done after verifying dependencies, card creation, evidence, gate metadata, artifacts, and PR acceptance.
func (s *Store) Complete(ctx context.Context, id string, done Completion) (Landed, []Attachment, error) {
	summary := strings.TrimSpace(redact.Text("", done.Summary, redact.Mode{Force: true, Read: true, Secret: true}))
	result := strings.TrimSpace(redact.Text("", done.Result, redact.Mode{Force: true, Read: true, Secret: true}))
	metadata := scrubbed(done.Metadata)
	if session := strings.TrimSpace(done.Session); session != "" {
		metadata["worker_session_id"] = session
	}
	task, err := s.Task(ctx, id)
	if err != nil {
		return Landed{}, nil, err
	}
	if !slices.Contains([]string{Running, Ready, Blocked, Review}, task.Status) || done.Run != 0 && task.Run != done.Run {
		return Landed{}, nil, moved(task, done.Run, "complete")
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
			// Guard the failure update against concurrent status or run changes.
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
				refused = moved(now, done.Run, "complete")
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
			return moved(now, done.Run, "complete")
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
		// Re-check evidence if the task moved out of review since gate validation.
		if now.Status != Review && summary == "" && result == "" && strings.TrimSpace(now.Result) == "" {
			refused = &Refusal{Kind: RefusedEvidence, Message: fmt.Sprintf("completion blocked: %s has no result or summary evidence", id)}
			return t.event(id, 0, EventEmptyResult, map[string]any{"result": nil, "summary": nil})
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
			return moved(now, done.Run, "complete")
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
		payload := map[string]any{"result_len": len([]rune(result)), "summary": strs.Nullable(strings.TrimSpace(note)), "actor": done.Actor}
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
		t.fire(now.Assignee, id, hooks.BoardTaskCompleted{Board: t.about(now), Assignee: now.Assignee, Run: closed, Summary: handoff,
			DataUse: hooks.TurnOf(ctx).DataUse})
		if done.Run == 0 && now.Status == Running {
			t.later(func() { s.stop(now, now.Run, "Task completed on the board.") })
		}
		// Clean up the workspace even if the caller cancels after commit.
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

// gate validates parent completion, created cards, result/summary evidence, and verifier gate metadata before preserving artifacts.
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
		said := strs.Nullable(strings.TrimSpace(cmp.Or(summary, result)))
		if cards != nil {
			own, phantom, err := t.verify(task, cards)
			if err != nil {
				return err
			}
			if len(phantom) > 0 {
				refused = &Refusal{Kind: RefusedPhantom, Cards: phantom, Message: "completion blocked: claimed created_cards that do not exist or " +
					"were not created by this worker: " + strings.Join(phantom, ", ")}
				return t.event(task.ID, 0, EventPhantomCards, map[string]any{"phantom_cards": phantom, "verified_cards": own,
					"summary": said})
			}
			verified = own
		}
		if task.Status != Review && summary == "" && result == "" && strings.TrimSpace(task.Result) == "" {
			refused = &Refusal{Kind: RefusedEvidence, Message: fmt.Sprintf("completion blocked: %s has no result or summary evidence", task.ID)}
			return t.event(task.ID, 0, EventEmptyResult, map[string]any{"result": strs.Nullable(strings.TrimSpace(result)),
				"summary": strs.Nullable(strings.TrimSpace(summary))})
		}
		if task.Role == RoleVerifier && metadata["gate"] != "pass" {
			refused = &Refusal{Kind: RefusedGate, Message: `a verifier passes the gate with metadata {"gate": "pass"}. Otherwise block and list the ` +
				`missing work`}
			return t.event(task.ID, 0, EventGateRefused, map[string]any{"gate": metadata["gate"], "summary": said})
		}
		return nil
	})
	if err == nil {
		err = refused
	}
	return verified, err
}

// verify partitions cards into verified task IDs created by this worker/task and unverified phantom IDs.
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

// phantoms returns task IDs referenced in text that do not exist on the board.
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

// declared collects unique artifact paths from parameters, metadata, and scratch workspace references in handoff text.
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

// swapped replaces scratch workspace artifact paths with their preserved attachment paths.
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

// discard removes preserved attachments if the completion transaction fails.
func (s *Store) discard(ctx context.Context, kept []Attachment) {
	ctx = context.WithoutCancel(ctx)
	for _, attachment := range kept {
		if _, err := s.Detach(ctx, attachment.ID); err != nil {
			log.Debug().Str("task", attachment.Task).Int64("attachment", attachment.ID).Err(err).
				Msg("Failed to remove preserved artifact from rejected handoff")
		}
	}
}

// scrubbed returns a copy of metadata with credentials redacted, never nil.
func scrubbed(metadata map[string]any) map[string]any {
	if masked, ok := redact.Structured("", metadata).(map[string]any); ok && masked != nil {
		return masked
	}
	return map[string]any{}
}
