package skills

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	skillsconfig "github.com/nickheyer/icebath/v2/internal/skills/config"
	"github.com/nickheyer/icebath/v2/internal/skills/pending"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/internal/tools/diff"
	"github.com/nickheyer/icebath/v2/internal/tools/fuzzy"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// What the person is told once a write of a skill waits for them, the same each time so it is told once while it waits to be shown
const waitingNotice = "Changes to skills wait for your approval. Review them with /skills pending, or on the Waiting page of /skills."

// Error of a held write that is no longer waiting: applied, refused or expired
var ErrNotWaiting = pending.ErrGone

// The queue of the profile's skill writes held for the person's approval
func (s *Scope) Queue() pending.Queue {
	return pending.Of(s.Home(), pending.Skills)
}

// A write of skills held for approval, with its operations and what they would change
type Waiting struct {
	pending.Record
	Ops []Op
	// Unified diff of what the write would change, each operation against what those before it left; why it can't be read where it can't
	Diff string
}

// Payload of a write held for approval in alpha's shape: one operation as skill_manage takes it, or several as a batch
type batchPayload struct {
	Action     string `json:"action"`
	Operations []Op   `json:"operations"`
}

// Operations of a held write's payload
func opsOf(payload json.RawMessage) ([]Op, error) {
	var batch batchPayload
	if err := json.Unmarshal(payload, &batch); err != nil {
		return nil, err
	}
	if batch.Action == "batch" {
		return batch.Operations, nil
	}
	var op Op
	if err := json.Unmarshal(payload, &op); err != nil {
		return nil, err
	}
	return []Op{op}, nil
}

// The payload of the operations, the action it does and the skills it writes to, comma separated
func payloadOf(ops []Op) (json.RawMessage, string, string, error) {
	var names []string
	for _, op := range ops {
		if op.Name != "" && !slices.Contains(names, op.Name) {
			names = append(names, op.Name)
		}
	}
	slices.Sort(names)
	var data []byte
	var err error
	action := ops[0].Action
	if len(ops) == 1 {
		data, err = json.Marshal(ops[0])
	} else {
		action = "batch"
		data, err = json.Marshal(batchPayload{Action: action, Operations: ops})
	}
	return data, action, strings.Join(names, ","), err
}

// Holds the operations for the person's approval, answering the tool what became of them, and tells the person once that something waits
func (s *Scope) stage(ctx context.Context, ops []Op, summary, reason string) Result {
	payload, action, target, err := payloadOf(ops)
	if err != nil {
		return failure("The write could not be held for approval: "+err.Error()+" Not saved.", nil)
	}
	origin := pending.Foreground
	if actor(ctx) == ActorCurator {
		origin = pending.Curator
	}
	if reviewing(ctx) != nil {
		origin = pending.Review
	}
	held, err := s.Queue().Stage(ctx, pending.Record{Subsystem: pending.Skills, Action: action, Summary: summary, Origin: origin,
		Payload: payload, Session: s.Session, Source: s.Platform, Reason: reason, Target: target})
	if err != nil {
		return failure("The write could not be held for approval: "+pathError(err)+". Not saved.", nil)
	}
	if tell := s.registry.shared().tell; tell != nil {
		tell(s.Config.Profile(), waitingNotice)
	}
	return Result{"success": true, "staged": true, "pending_id": held.ID,
		"message": "Staged for approval (skills.write_approval is on and nobody could approve it here). Not yet saved: the user reviews it " +
			"with /skills pending."}
}

// What becomes of a write that may need the person's approval: nil to go ahead, else what the tool answers, a refusal or the write held
// for approval. A person's own write needs none; a review or the curator holds its writes, as nobody it runs for watches it; the agent
// asks the person, and holds the write where nobody can be asked or nobody answered
func (s *Scope) approve(ctx context.Context, gist string, ops []Op) Result {
	if !s.Config.GetBool(skillsconfig.WriteApproval) || actor(ctx) == ActorUser {
		return nil
	}
	switch {
	case reviewing(ctx) != nil:
		return s.stage(ctx, ops, gist, "A background review made it while nobody watched.")
	case actor(ctx) == ActorCurator:
		return s.stage(ctx, ops, gist, "The curator made it while nobody watched.")
	case s.Approve == nil:
		return s.stage(ctx, ops, gist, "Nobody could be asked where it was made.")
	}
	err := s.Approve(ctx, gist, RiskWrite)
	if err == nil {
		return nil
	}
	if refusal, ok := errors.AsType[*tools.Refusal](err); ok && (refusal.Outcome == "blocked" || refusal.Outcome == "timeout") {
		reason := "Nobody answered in time."
		if refusal.Outcome == "blocked" {
			reason = "Nobody was there to approve it."
		}
		return s.stage(ctx, ops, gist, reason)
	}
	return failure("Skill write not approved: "+err.Error()+" Not saved.", nil)
}

// Drops the writes held longer than the settings keep them, saying so in the log
func (s *Scope) expire(ctx context.Context) {
	gone, err := s.Queue().Expire(ctx, s.Config.GetDuration(skillsconfig.PendingExpiry), time.Now())
	if err != nil {
		log.Debug().Err(err).Msg("skills: the writes held for approval could not be pruned")
	}
	for _, r := range gone {
		log.Info().Str("id", r.ID).Str("summary", r.Summary).Msg("skills: a write held for approval expired unanswered")
	}
}

// The skill writes of the profile waiting for approval, oldest first, each with what it would change; those held longer than the settings
// keep them are dropped first. A person reading them marks the queue looked at, which Doctor reads
func (s *Scope) Waiting(ctx context.Context, looked bool) ([]Waiting, error) {
	s.expire(ctx)
	q := s.Queue()
	records, _, err := q.List()
	if err != nil {
		return nil, err
	}
	if looked {
		if err := q.Look(time.Now()); err != nil {
			log.Debug().Err(err).Msg("skills: a look at the writes held for approval was not noted")
		}
	}
	out := make([]Waiting, 0, len(records))
	for _, r := range records {
		ops, err := opsOf(r.Payload)
		w := Waiting{Record: r, Ops: ops}
		if err != nil {
			w.Diff = "The write can't be read: " + err.Error()
		} else {
			w.Diff = s.diffOf(ops)
		}
		out = append(out, w)
	}
	return out, nil
}

// Text of a file of a skill as it is now, empty for one that is not there
func (s *Scope) fileOf(name, file string) string {
	dir, found := s.Find(name)
	if !found {
		return ""
	}
	data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(file)))
	if err != nil {
		return ""
	}
	return string(bytes.TrimPrefix(data, []byte{0xef, 0xbb, 0xbf}))
}

// File of its skill an operation writes: SKILL.md for a whole skill, else the supporting file it names
func fileOfOp(op Op) string {
	if op.Action == "create" || op.Action == "edit" || op.Action == "patch" && set(op.Content) || !set(op.FilePath) {
		return "SKILL.md"
	}
	return path.Clean(strings.TrimLeft(*op.FilePath, "/"))
}

// What the operations would change, alpha's diff: each operation against what the ones before it in the write left of its file, else the
// file as it is now; a removal and a deletion said in words, a patch that would not apply said so
func (s *Scope) diffOf(ops []Op) string {
	left := map[[2]string]*string{}
	base := func(name, file string) string {
		if text, ok := left[[2]string{name, file}]; ok {
			return strs.Deref(text)
		}
		return s.fileOf(name, file)
	}
	var parts []string
	for i, op := range ops {
		file := fileOfOp(op)
		key := [2]string{op.Name, file}
		before, said := base(op.Name, file), ""
		var after string
		switch op.Action {
		case "create", "edit":
			after = strs.Deref(op.Content)
		case "patch":
			if set(op.Content) {
				after = *op.Content
				break
			}
			edit, err := fuzzy.Replace(before, strs.Deref(op.OldString), strs.Deref(op.NewString), op.ReplaceAll)
			if err != nil {
				said = "The patch would not apply now: " + err.Error()
				break
			}
			after = edit.Content
		case "write_file":
			after = strs.Deref(op.FileContent)
		case "remove_file":
			said = "Removes " + file + " from the skill " + op.Name + "."
			empty := ""
			left[key] = &empty
		case "delete":
			said = "Deletes the skill " + op.Name + ", which goes to the archive."
		default:
			said = "Does " + op.Action + " to the skill " + op.Name + "."
		}
		if said == "" {
			if said = diff.Files(before, after, op.Name+"/"+file); said == "" {
				said = "The text stays as it is."
			}
			kept := after
			left[key] = &kept
		}
		if len(ops) > 1 {
			said = fmt.Sprintf("Operation %d of %d: %s\n%s", i+1, len(ops), gist(op), said)
		}
		parts = append(parts, said)
	}
	return strings.Join(parts, "\n\n")
}

// Applies the held write of the id through the one write path, its guard scan and the change log, as its origin made it: the writes to the
// same skills held before it first, oldest first. Where one of them can't be applied, as a skill changed since, it and every later write to
// those skills are refused together, the reason said. What was applied, as a sentence a person reads
func (s *Scope) Allow(ctx context.Context, id string) (string, error) {
	s.expire(ctx)
	q := s.Queue()
	records, _, err := q.List()
	if err != nil {
		return "", err
	}
	upTo, after := pending.Chain(records, id)
	if len(upTo) == 0 {
		return "", pending.ErrGone
	}
	applied := 0
	for i, r := range upTo {
		var problem string
		err := q.Take(ctx, r.ID, func(r pending.Record) error {
			ops, err := opsOf(r.Payload)
			if err != nil {
				problem = "it can't be read: " + err.Error()
				return errors.New(problem)
			}
			who := ActorAgent
			if r.Origin == pending.Curator || r.Origin == pending.Review {
				who = ActorCurator
			}
			result, err := s.batchOf(As(ctx, who), ops, true)
			if err != nil {
				return err
			}
			if !result.OK() {
				problem = strs.Full(cmp.Or(result.Text("error"), "it did not apply."))
				return errors.New(problem)
			}
			return nil
		})
		if err != nil && problem == "" {
			return "", err
		}
		if problem == "" {
			applied++
			continue
		}
		// The write could not be applied: it and every later write to its skills are refused together, as each built on what it would
		// have made
		refused := append(slices.Clone(upTo[i:]), after...)
		for _, r := range refused {
			if err := q.Discard(ctx, r.ID); err != nil && !errors.Is(err, pending.ErrGone) {
				return "", err
			}
		}
		return fmt.Sprintf("Applied %s. %s could not be applied, as %s So %s refused with it.", strs.Count(applied, "write"),
			strs.Capital(r.Summary), problem, strs.Count(len(refused), "write")), nil
	}
	if applied == 1 {
		return "Applied " + upTo[0].Summary + ".", nil
	}
	skills := strings.ReplaceAll(upTo[len(upTo)-1].Target, ",", ", ")
	return "Applied " + strs.Count(applied, "write") + " to " + skills + ", in the order they were made.", nil
}

// Drops the held write of the id unapplied
func (s *Scope) Refuse(ctx context.Context, id string) error {
	return s.Queue().Discard(ctx, id)
}

// Operations of a write as a person writes them in JSON: a list of skill_manage operations, or one alone
func ReadOps(text string) ([]Op, error) {
	var ops []Op
	if err := json.Unmarshal([]byte(text), &ops); err == nil {
		return ops, nil
	}
	var op Op
	if err := json.Unmarshal([]byte(text), &op); err != nil {
		return nil, fmt.Errorf("The operations are not JSON of skill_manage operations: %s.", strings.TrimSuffix(err.Error(), "."))
	}
	return []Op{op}, nil
}

// Puts the operations a person changed in place of the held write's, checked as skill_manage checks them, its summary said again
func (s *Scope) Revise(ctx context.Context, id string, ops []Op) (pending.Record, error) {
	if len(ops) == 0 {
		return pending.Record{}, errors.New("A write needs at least one operation.")
	}
	for i, op := range ops {
		if problem := shapeError(op); problem != "" {
			return pending.Record{}, fmt.Errorf("Operation %d: %s", i+1, problem)
		}
	}
	payload, action, target, err := payloadOf(ops)
	if err != nil {
		return pending.Record{}, err
	}
	summary := gist(ops[0])
	if len(ops) > 1 {
		summary = fmt.Sprintf("%s and %s more", gist(ops[0]), strs.Count(len(ops)-1, "operation"))
	}
	return s.Queue().Revise(ctx, id, pending.Record{Action: action, Target: target, Summary: summary, Payload: payload})
}
