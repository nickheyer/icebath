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
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog/log"

	skillsconfig "github.com/lotekrelay/icebath/v2/internal/skills/config"
	"github.com/lotekrelay/icebath/v2/internal/skills/pending"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/internal/tools/diff"
	"github.com/lotekrelay/icebath/v2/internal/tools/fuzzy"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// waitingNotice is shown once to notify the user of staged skill changes awaiting approval.
const waitingNotice = "Skill changes are waiting for your approval. Review them with /skills pending, and settle them with /skills approve " +
	"or /skills reject."

// ErrNotWaiting indicates a staged write is no longer pending.
var ErrNotWaiting = pending.ErrGone

// Queue returns the pending approval queue for profile skill writes.
func (s *Scope) Queue() pending.Queue {
	return pending.Of(s.Home(), pending.Skills)
}

// Waiting pairs a staged approval record with its decoded operations and rendered diff.
type Waiting struct {
	pending.Record
	Ops []Op
	// Unified diff of the staged operations in sequence, or an error message if unreadable.
	Diff string
}

// batchPayload matches the JSON structure used for staged multi-operation skill_manage writes.
type batchPayload struct {
	Action     string `json:"action"`
	Operations []Op   `json:"operations"`
}

// opsOf decodes one or more skill_manage operations from a staged record payload.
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

// payloadOf marshals operations into a staged payload and returns the action and comma-separated target names.
func payloadOf(ops []Op) (json.RawMessage, string, string, error) {
	if len(ops) == 0 {
		return nil, "", "", errors.New("A write requires at least one operation.")
	}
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

// nobodyAnswers reports whether the current platform or gate cannot interactively prompt a user.
func nobodyAnswers(platform string, asks bool) bool {
	return !asks || tools.Scheduled(platform) || tools.Unattended(platform)
}

// heldMessage formats the tool response for a staged write, including the queue directory when unattended.
func (s *Scope) heldMessage(id string, alone bool) string {
	message := "Staged for approval as " + id + " because skills.write_approval is on. It is not saved yet: the user reviews it with " +
		"/skills pending and settles it with /skills approve " + id + " or /skills reject " + id + "."
	if alone {
		message += " The staged write is stored in " + s.Queue().Dir + "."
	}
	return message
}

// queued stages operations in the pending queue and emits a one-time notice if registered.
func (s *Scope) queued(ctx context.Context, ops []Op, summary, reason, source string) (pending.Record, error) {
	payload, action, target, err := payloadOf(ops)
	if err != nil {
		return pending.Record{}, err
	}
	held, err := s.Queue().Stage(ctx, pending.Record{Subsystem: pending.Skills, Action: action, Summary: summary, Origin: Origin(ctx),
		Payload: payload, Session: s.Session, Source: source, Reason: reason, Target: target})
	if err != nil {
		return pending.Record{}, err
	}
	if tell := s.registry.shared().tell; tell != nil {
		tell(s.Config.Profile(), waitingNotice)
	}
	return held, nil
}

// stage queues operations for approval and returns the tool result, including the queue path when unattended.
func (s *Scope) stage(ctx context.Context, ops []Op, summary, reason string, alone bool) Result {
	held, err := s.queued(ctx, ops, summary, reason, s.Platform)
	if err != nil {
		return failure("Failed to stage write for approval: "+strs.Sentence(pathError(err))+" Not saved.", nil)
	}
	return Result{"success": true, "staged": true, "pending_id": held.ID, "message": s.heldMessage(held.ID, alone)}
}

// approve enforces skills.write_approval for skill_manage writes, prompting interactively or staging unattended writes.
func (s *Scope) approve(ctx context.Context, gist string, ops []Op) Result {
	if !skillsconfig.Approval(s.Config) || actor(ctx) == ActorUser {
		return nil
	}
	alone := nobodyAnswers(s.Platform, s.Gate != nil)
	switch {
	case reviewing(ctx) != nil:
		return s.stage(ctx, ops, gist, "Made by a background review while unattended.", alone)
	case actor(ctx) == ActorCurator:
		return s.stage(ctx, ops, gist, "Made by the curator while unattended.", alone)
	case s.Gate == nil:
		return s.stage(ctx, ops, gist, "No approval prompt was available here.", true)
	}
	steps := s.fold(ops)
	err := s.Gate(ctx, tools.Gate{Key: RiskWrite, Description: RiskWrite, Target: gist + "\n\n" + describe(steps), Strict: true,
		Edits: editsOf(steps)})
	if err == nil {
		return nil
	}
	if reason, held := unapproved(err); held {
		return s.stage(ctx, ops, gist, reason, alone || reason == nobodyThere)
	}
	return failure("Skill write not approved: "+strs.Sentence(err.Error())+" Not saved.", nil)
}

// nobodyThere is recorded when an approval prompt was blocked because no user was present.
const nobodyThere = "No user was present to approve it."

// unapproved classifies an approval gate error into a staging reason, or false when the user explicitly denied.
func unapproved(err error) (string, bool) {
	refusal, isRefusal := errors.AsType[*tools.Refusal](err)
	switch {
	case !isRefusal:
		return "Prompt failed: " + strings.TrimSuffix(err.Error(), ".") + ".", true
	case refusal.Outcome == "denied":
		return "", false
	case refusal.Outcome == "blocked":
		return nobodyThere, true
	case refusal.Outcome == "timeout":
		return "Timed out waiting for approval.", true
	case refusal.Outcome == "cancelled":
		return "Cancelled before anyone answered.", true
	}
	return "No answer received (" + refusal.Outcome + ").", true
}

// expire prunes staged writes older than the configured pending expiry duration.
func (s *Scope) expire(ctx context.Context) {
	gone, err := s.Queue().Expire(ctx, s.Config.GetDuration(skillsconfig.PendingExpiry), time.Now())
	if err != nil {
		log.Debug().Err(err).Msg("skills: failed to expire pending skill writes")
	}
	for _, r := range gone {
		log.Info().Str("id", r.ID).Str("summary", r.Summary).Msg("skills: pending skill write expired unanswered")
	}
}

// Waiting lists pending skill writes oldest-first with rendered diffs, optionally updating the queue's seen timestamp.
func (s *Scope) Waiting(ctx context.Context, looked bool) ([]Waiting, error) {
	s.expire(ctx)
	q := s.Queue()
	records, _, err := q.List()
	if err != nil {
		return nil, err
	}
	if looked {
		if err := q.Look(time.Now()); err != nil {
			log.Debug().Err(err).Msg("skills: failed to record pending queue view timestamp")
		}
	}
	out := make([]Waiting, 0, len(records))
	for _, r := range records {
		ops, err := opsOf(r.Payload)
		w := Waiting{Record: r, Ops: ops}
		if err != nil {
			w.Diff = "Cannot read write payload: " + err.Error()
		} else {
			w.Diff = s.diffOf(ops)
		}
		out = append(out, w)
	}
	return out, nil
}

// textOf reads a file as UTF-8 text with any BOM stripped, returning nil if unreadable.
func textOf(file string) *string {
	if file == "" {
		return nil
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return nil
	}
	text := string(bytes.TrimPrefix(data, []byte{0xef, 0xbb, 0xbf}))
	return &text
}

// fileOfOp returns the skill-relative target path for op.
func fileOfOp(op Op) string {
	if op.Action == "create" || op.Action == "edit" || op.Action == "delete" || op.Action == "patch" && set(op.Content) || !set(op.FilePath) {
		return "SKILL.md"
	}
	return path.Clean(strings.TrimLeft(*op.FilePath, "/"))
}

// step holds the simulated before/after state for one operation in a staged write.
type step struct {
	op              Op
	file, dir, path string
	before, after   *string
	said            string
}

// located resolves the full path for op inside dir and validates supporting file rules.
func located(op Op, dir string) (string, string) {
	switch op.Action {
	case "write_file", "remove_file":
	case "patch":
		if set(op.Content) || !set(op.FilePath) {
			return filepath.Join(dir, "SKILL.md"), ""
		}
	default:
		return filepath.Join(dir, "SKILL.md"), ""
	}
	file := strs.Deref(op.FilePath)
	target := filepath.Join(dir, filepath.FromSlash(file))
	if filepath.IsAbs(file) {
		target = file
	}
	problem := filePathError(file)
	if problem == "" {
		problem = outside(target, dir)
	}
	return target, problem
}

// fold simulates ops in order, carrying forward modified file contents for sequential patches.
func (s *Scope) fold(ops []Op) []step {
	dirs := map[string]string{}
	dirOf := func(op Op) string {
		if op.Action == "create" {
			category, _ := op.Category.(string)
			dirs[op.Name] = s.newDir(op.Name, strings.TrimSpace(category))
		}
		if dir, ok := dirs[op.Name]; ok {
			return dir
		}
		dir, _ := s.Find(op.Name)
		dirs[op.Name] = dir
		return dir
	}
	left := map[[2]string]*string{}
	out := make([]step, 0, len(ops))
	for _, op := range ops {
		st := step{op: op, file: fileOfOp(op), dir: dirOf(op)}
		if st.dir != "" {
			target, problem := located(op, st.dir)
			if problem != "" {
				st.said = "The operation would not apply: " + strs.Sentence(problem)
				out = append(out, st)
				continue
			}
			st.path = target
		}
		key := [2]string{op.Name, st.file}
		if text, touched := left[key]; touched {
			st.before = text
		} else {
			st.before = textOf(st.path)
		}
		switch op.Action {
		case "create", "edit":
			content := strs.Deref(op.Content)
			st.after = &content
		case "patch":
			if set(op.Content) {
				content := *op.Content
				st.after = &content
				break
			}
			edit, err := fuzzy.Replace(strs.Deref(st.before), strs.Deref(op.OldString), strs.Deref(op.NewString), op.ReplaceAll)
			if err != nil {
				st.said = "The patch would not apply now: " + strs.Sentence(err.Error())
				if strs.Deref(st.before) == "" {
					st.said += " It would replace " + strconv.Quote(strs.Deref(op.OldString)) + " with " + strconv.Quote(strs.Deref(op.NewString)) + "."
				}
				break
			}
			st.after = &edit.Content
		case "write_file":
			content := strs.Deref(op.FileContent)
			st.after = &content
		case "remove_file":
			st.said = "Removes " + st.file + " from skill " + op.Name + "."
			left[key] = nil
		case "delete":
			st.said = "Deletes skill " + op.Name + "."
		default:
			st.said = "Applies " + op.Action + " to skill " + op.Name + "."
		}
		if st.said == "" {
			left[key] = st.after
		}
		out = append(out, st)
	}
	return out
}

// describe formats simulated steps as unified diffs or summary lines, numbered when multiple operations are present.
func describe(steps []step) string {
	parts := make([]string, 0, len(steps))
	for i, st := range steps {
		said := st.said
		if said == "" {
			if said = diff.Files(strs.Deref(st.before), strs.Deref(st.after), st.op.Name+"/"+st.file); said == "" {
				said = "The contents are unchanged."
			}
		}
		if len(steps) > 1 {
			said = fmt.Sprintf("Operation %d of %d: %s\n%s", i+1, len(steps), gist(st.op), said)
		}
		parts = append(parts, said)
	}
	return strings.Join(parts, "\n\n")
}

// diffOf simulates ops and returns the formatted diff preview.
func (s *Scope) diffOf(ops []Op) string {
	if len(ops) == 0 {
		return "No operations staged."
	}
	return describe(s.fold(ops))
}

// editsOf converts simulated steps into deduplicated tools.Edit entries for the approval request.
func editsOf(steps []step) []tools.Edit {
	var edits []tools.Edit
	for _, st := range steps {
		switch {
		case st.path == "":
		case st.op.Action == "delete":
			edits = append(edits, removals(st.dir)...)
		case st.op.Action == "remove_file" || st.said == "":
			edits = append(edits, tools.Edit{Path: st.path, Before: st.before, After: st.after})
		}
	}
	return merged(edits)
}

// removals returns tools.Edit entries representing removal of all files under dir.
func removals(dir string) []tools.Edit {
	var out []tools.Edit
	for _, rel := range files(dir) {
		file := filepath.Join(dir, filepath.FromSlash(rel))
		out = append(out, tools.Edit{Path: file, Before: textOf(file)})
	}
	return out
}

// merged collapses multiple edits per file into net before/after changes and replaces binary content with a size label.
func merged(edits []tools.Edit) []tools.Edit {
	var out []tools.Edit
	at := map[string]int{}
	for _, e := range edits {
		if i, seen := at[e.Path]; seen {
			out[i].After = e.After
			continue
		}
		at[e.Path] = len(out)
		out = append(out, e)
	}
	kept := out[:0]
	for _, e := range out {
		if e.Before == nil && e.After == nil || e.Before != nil && e.After != nil && *e.Before == *e.After {
			continue
		}
		kept = append(kept, tools.Edit{Path: e.Path, Before: readable(e.Before), After: readable(e.After)})
	}
	return kept
}

// readable returns text as-is if valid UTF-8, or a human-readable binary size label.
func readable(text *string) *string {
	if text == nil || utf8.ValidString(*text) {
		return text
	}
	said := "(" + strs.Size(float64(len(*text))) + " of binary data)"
	return &said
}

// Allow applies the pending write identified by id and any earlier writes targeting the same skills.
// If any write fails to apply, it and all subsequent dependent writes are discarded together.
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
				problem = "cannot parse payload: " + err.Error()
				return errors.New(problem)
			}
			replayed := As(ctx, ActorAgent)
			if r.Origin == pending.Curator || r.Origin == pending.Review {
				replayed = As(replay(ctx), ActorCurator)
			}
			var result Result
			if len(ops) == 1 {
				result, err = s.one(replayed, ops[0], true)
			} else {
				result, err = s.batchOf(replayed, ops, true)
			}
			if err != nil {
				return err
			}
			if !result.OK() {
				problem = strs.Full(cmp.Or(result.Text("error"), "operation failed."))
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
		// Discard this failed write and all dependent writes queued after it.
		refused := append(slices.Clone(upTo[i:]), after...)
		for _, r := range refused {
			if err := q.Discard(ctx, r.ID); err != nil && !errors.Is(err, pending.ErrGone) {
				return "", err
			}
		}
		return fmt.Sprintf("Applied %s. %s could not be applied (%s), so %s discarded.", strs.Count(applied, "write"),
			strs.Capital(r.Summary), strings.TrimSuffix(problem, "."), strs.Count(len(refused), "write")), nil
	}
	if applied == 1 {
		return "Applied " + upTo[0].Summary + ".", nil
	}
	skills := strings.ReplaceAll(upTo[len(upTo)-1].Target, ",", ", ")
	return "Applied " + strs.Count(applied, "write") + " to " + skills + " in order.", nil
}

// Refuse discards the pending write identified by id without applying it.
func (s *Scope) Refuse(ctx context.Context, id string) error {
	return s.Queue().Discard(ctx, id)
}

// ReadOps parses JSON into one or more skill_manage operations.
func ReadOps(text string) ([]Op, error) {
	var ops []Op
	if err := json.Unmarshal([]byte(text), &ops); err == nil {
		return ops, nil
	}
	var op Op
	if err := json.Unmarshal([]byte(text), &op); err != nil {
		return nil, fmt.Errorf("Operations must be valid skill_manage JSON: %s.", strings.TrimSuffix(err.Error(), "."))
	}
	return []Op{op}, nil
}

// Revise replaces a pending write's operations and summary after validating the updated operations.
func (s *Scope) Revise(ctx context.Context, id string, ops []Op) (pending.Record, error) {
	if len(ops) == 0 {
		return pending.Record{}, errors.New("A write requires at least one operation.")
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
	return s.Queue().Revise(ctx, id, pending.Record{Action: action, Target: target, Summary: summarized(ops), Payload: payload})
}
