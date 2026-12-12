package memory

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	memoryconfig "github.com/nickheyer/icebath/v2/internal/memory/config"
	"github.com/nickheyer/icebath/v2/internal/skills"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Gated represents the outcome of an approval check: Held for staged changes, Refused with an error for the model,
// or empty when approved to proceed. Message is shown to the model (when Held) or the user (when Refused).
type Gated struct {
	Held    *Staged
	Refused string
	Message string
}

// askKey identifies memory write approval requests; strict gating prevents session-wide auto-approval under this key.
const askKey = "memory write"

// Reasons shown to the model when a write is staged for approval.
const (
	heldForApproval = "memory.write_approval is on."
	heldFromReview  = "an unrequested review cannot modify or remove entries."
)

// Gate checks memory.write_approval and review constraints before applying ops to target.
// Ops are validated and pinned against the current file under lock before prompting or staging.
func (m *Memory) Gate(ctx context.Context, cfg *config.Config, env *tools.Env, session, target string, ops []Op) (Gated, error) {
	if len(ops) == 0 {
		return Gated{}, nil
	}
	store := m.StoreOf(cfg)
	if !store.Enabled(target) {
		return Gated{Refused: "Writes to " + fileOf(store, target) + " are disabled in memory settings. Nothing was written.",
			Message: "Not saved because " + Title(target) + " is disabled in memory settings."}, nil
	}
	unattended := skills.Unattended(ctx) && slices.ContainsFunc(ops, Op.Destructive)
	if !unattended && !memoryconfig.Approval(cfg) {
		return Gated{}, nil
	}
	resolved, err := store.Resolve(ctx, target, ops)
	if err != nil {
		return Gated{}, err
	}
	if !resolved.OK() {
		return Gated{Refused: store.Refused(target, resolved), Message: resolved.Shown()}, nil
	}
	pinned := slices.Clone(ops)
	for i := range pinned {
		pinned[i].Pinned = resolved.Picked[i]
	}
	write := Staged{Target: target, Ops: pinned, Session: session, Origin: skills.Origin(ctx)}
	asking := env != nil && env.Gate != nil
	if env != nil {
		write.Source = env.Platform
	}
	// Include the staging directory path when no interactive approval prompt is available.
	unanswered := !asking || tools.Scheduled(write.Source) || tools.Unattended(write.Source)
	switch {
	case unattended:
		return m.held(ctx, cfg, write, "An unrequested review cannot modify or remove entries.", heldFromReview, unanswered)
	case skills.Reviewing(ctx):
		return m.held(ctx, cfg, write, "Created during a background review; review writes require approval.", heldForApproval, unanswered)
	case !asking:
		return m.held(ctx, cfg, write, "No interactive approval prompt is available here.", heldForApproval, true)
	}
	asked := env.Gate(ctx, tools.Gate{Key: askKey, Description: "save to " + Title(target), Target: changes(target, pinned), Strict: true,
		Unanswered: "No approval prompt is available here, so the write is staged for review.",
		Edits:      []tools.Edit{edit(store, target, resolved.Entries, pinned)}})
	if asked == nil {
		return Gated{}, nil
	}
	refusal, isRefusal := errors.AsType[*tools.Refusal](asked)
	if !isRefusal {
		return m.held(ctx, cfg, write, "Approval prompt failed: "+strings.TrimSuffix(asked.Error(), ".")+".", heldForApproval, unanswered)
	}
	switch refusal.Outcome {
	case "denied":
		return Gated{Refused: cmp.Or(strings.TrimSpace(refusal.Message), "The user denied this memory write.") + " Nothing was written.",
			Message: "Not saved because you denied it."}, nil
	case "blocked":
		return m.held(ctx, cfg, write, "No user was available to approve it.", heldForApproval, true)
	case "timeout":
		return m.held(ctx, cfg, write, "Approval prompt timed out.", heldForApproval, unanswered)
	case "cancelled":
		return m.held(ctx, cfg, write, "Approval prompt was cancelled.", heldForApproval, unanswered)
	}
	// Only an explicit user denial rejects the write; other non-approval outcomes stage it for review.
	return m.held(ctx, cfg, write, "Approval prompt did not complete ("+refusal.Outcome+").", heldForApproval, unanswered)
}

// held stages write for user review and builds the model response indicating why it is waiting.
func (m *Memory) held(ctx context.Context, cfg *config.Config, write Staged, reason, why string, unanswered bool) (Gated, error) {
	staged, err := m.Hold(ctx, cfg, write, reason)
	if err != nil {
		return Gated{}, fmt.Errorf("failed to stage memory write for approval: %w", err)
	}
	message := "Staged for approval because " + why + " It is not saved yet: review it with /memory pending or on the Memory screen."
	if unanswered {
		message += " Staged write location: " + PendingOf(cfg).Dir() + "."
	}
	return Gated{Held: &staged, Message: message}, nil
}

// fileOf returns the base filename for target.
func fileOf(store *Store, target string) string {
	return filepath.Base(store.Path(target))
}

// changes formats the staged operations into a human-readable summary for approval prompts.
func changes(target string, ops []Op) string {
	lines := []string{Title(target) + ":"}
	for _, op := range ops {
		before, after := op.Change()
		switch {
		case before == "":
			lines = append(lines, "Add “"+after+"”")
		case after == "":
			lines = append(lines, "Remove “"+before+"”")
		default:
			lines = append(lines, "Change “"+before+"”", "to “"+after+"”")
		}
	}
	return strings.Join(lines, "\n")
}

// edit builds a tools.Edit preview showing the file contents before and after applying ops.
func edit(store *Store, target string, entries []string, ops []Op) tools.Edit {
	path := store.Path(target)
	working := slices.Clone(entries)
	made := Result{Picked: make([]string, len(ops))}
	for i, op := range ops {
		store.apply(&working, op, &made, i)
	}
	after := strings.Join(strs.Unique(working), Delimiter)
	change := tools.Edit{Path: path, After: &after}
	if _, err := os.Stat(path); err == nil {
		before := strings.Join(entries, Delimiter)
		change.Before = &before
	}
	return change
}
