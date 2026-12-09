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

// What became of a write the agent asked for: held for the user (Held set), refused (Refused set, saying why as the model reads it), or
// free to apply (neither set). Message is what the model is told of a held write: why it waits and where the user reviews it. For a
// refused write it is the line the user is shown in place of the result
type Gated struct {
	Held    *Staged
	Refused string
	Message string
}

// Key the question about a write of the notes is asked under, which the approval hooks read. A strict question keeps no answer under it
const askKey = "memory write"

// Why a held write waits, as the model is told
const (
	heldForApproval = "memory.write_approval is on."
	heldFromReview  = "a review nobody asked for may not change or remove entries."
)

// Decides a write the agent asked for, of the ops to the target's file, under memory.write_approval and the rules of a review: the one
// gate of the memory tool and of the file tools that write MEMORY.md or USER.md. A target whose writes are off refuses it. A review nobody
// asked for holds every write that patches or removes an entry for the user, whatever the setting says. With the setting on, any review
// holds its writes, and a write of the session is asked about every time, strictly, so no answer lasts past it and neither yolo nor the
// allowlist lets it through: held when nobody can be asked or nobody answers, refused when the user denies it. Before anyone is asked or
// anything is held, the ops are checked against the file under its lock and pinned to the entries they pick, so what the user sees and
// approves is the change that is made, and a change the store would refuse is refused. The session is the one the write is for, whose
// outside service hears of it once it is approved
func (m *Memory) Gate(ctx context.Context, cfg *config.Config, env *tools.Env, session, target string, ops []Op) (Gated, error) {
	if len(ops) == 0 {
		return Gated{}, nil
	}
	store := StoreOf(cfg)
	if !store.Enabled(target) {
		return Gated{Refused: "Writes to " + fileOf(store, target) + " are off in the memory settings. Nothing was written.",
			Message: "Not saved because " + Title(target) + " is off in the memory settings."}, nil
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
	// Nobody answers where nobody can be asked, in a scheduled job, or on a surface nobody answers on, so the folder the write waits in
	// is named too
	unanswered := !asking || tools.Scheduled(write.Source) || tools.Unattended(write.Source)
	switch {
	case unattended:
		return m.held(ctx, cfg, write, "A review nobody asked for may not change or remove entries.", heldFromReview, unanswered)
	case skills.Reviewing(ctx):
		return m.held(ctx, cfg, write, "It was made in a background review, whose writes wait for approval.", heldForApproval, unanswered)
	case !asking:
		return m.held(ctx, cfg, write, "Nobody could be asked where it was made.", heldForApproval, true)
	}
	asked := env.Gate(ctx, tools.Gate{Key: askKey, Description: "save to " + Title(target), Target: changes(target, pinned), Strict: true,
		Unanswered: "Nobody could be asked to approve this memory write here, so it waits for the user.",
		Edits:      []tools.Edit{edit(store, target, resolved.Entries, pinned)}})
	if asked == nil {
		return Gated{}, nil
	}
	refusal, isRefusal := errors.AsType[*tools.Refusal](asked)
	if !isRefusal {
		return m.held(ctx, cfg, write, "The question could not be asked: "+strings.TrimSuffix(asked.Error(), ".")+".", heldForApproval, unanswered)
	}
	switch refusal.Outcome {
	case "denied":
		return Gated{Refused: cmp.Or(strings.TrimSpace(refusal.Message), "The user denied this memory write.") + " Nothing was written.",
			Message: "Not saved because you denied it."}, nil
	case "blocked":
		return m.held(ctx, cfg, write, "Nobody was there to approve it.", heldForApproval, true)
	case "timeout":
		return m.held(ctx, cfg, write, "Nobody answered in time.", heldForApproval, unanswered)
	case "cancelled":
		return m.held(ctx, cfg, write, "The question was withdrawn before anyone answered.", heldForApproval, unanswered)
	}
	// Any other end of the question, such as one that could not reach the user, leaves the write waiting: the gate delays a write, and
	// only the user's denial refuses one
	return m.held(ctx, cfg, write, "The question came to no answer ("+refusal.Outcome+").", heldForApproval, unanswered)
}

// Holds the write for the user with why nobody approved it where it was made, telling the model why it waits and where the user reviews
// it, and the folder it waits in when nobody answers where it was made
func (m *Memory) held(ctx context.Context, cfg *config.Config, write Staged, reason, why string, unanswered bool) (Gated, error) {
	staged, err := m.Hold(ctx, cfg, write, reason)
	if err != nil {
		return Gated{}, fmt.Errorf("The write could not be held for the user: %w", err)
	}
	message := "Staged for approval because " + why + " It is not saved yet: review it with /memory pending or on the Memory screen."
	if unanswered {
		message += " The held write is kept in " + PendingOf(cfg).Dir() + "."
	}
	return Gated{Held: &staged, Message: message}, nil
}

// Name of the target's file
func fileOf(store *Store, target string) string {
	return filepath.Base(store.Path(target))
}

// The changes of the write as the user reads them before they allow it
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

// The change of the target's file the pinned ops make, as a surface that draws diffs shows it: what the file holds now, none when it is
// not there, and what the store writes once the ops are made on its entries
func edit(store *Store, target string, entries []string, ops []Op) tools.Edit {
	path := store.Path(target)
	working := slices.Clone(entries)
	made := Result{Picked: make([]string, len(ops))}
	for i, op := range ops {
		apply(&working, op, &made, i)
	}
	after := strings.Join(strs.Unique(working), Delimiter)
	change := tools.Edit{Path: path, After: &after}
	if _, err := os.Stat(path); err == nil {
		before := strings.Join(entries, Delimiter)
		change.Before = &before
	}
	return change
}
