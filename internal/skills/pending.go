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

	skillsconfig "github.com/nickheyer/icebath/v2/internal/skills/config"
	"github.com/nickheyer/icebath/v2/internal/skills/pending"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/internal/tools/diff"
	"github.com/nickheyer/icebath/v2/internal/tools/fuzzy"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// What the user is told once a write of a skill waits for them, the same each time so it is told once while it waits to be shown
const waitingNotice = "Skill changes are waiting for your approval. Review them with /skills pending, or on the Waiting page in /skills."

// Error of a held write that is no longer waiting: applied, refused or expired
var ErrNotWaiting = pending.ErrGone

// The queue of the profile's skill writes held for the user's approval
func (s *Scope) Queue() pending.Queue {
	return pending.Of(s.Home(), pending.Skills)
}

// A write of skills held for approval, with its operations and what they would change
type Waiting struct {
	pending.Record
	Ops []Op
	// Unified diff of what the write would change, each operation against what those before it left. Why it can't be read where it can't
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
	if len(ops) == 0 {
		return nil, "", "", errors.New("A write needs at least one operation.")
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

// Whether nobody answers where a write is made on the surface: nothing there to ask, a scheduled job, or a surface nobody answers on
func nobodyAnswers(platform string, asks bool) bool {
	return !asks || tools.Scheduled(platform) || tools.Unattended(platform)
}

// What the tool answers of a write held for the user: the id it waits under and where they review it, and where it is kept when nobody can
// answer where it was made, such as a scheduled job
func (s *Scope) heldMessage(id string, alone bool) string {
	message := "Staged for approval as " + id + " because skills.write_approval is on. It is not saved yet: the user reviews it with " +
		"/skills pending or on the Waiting page in /skills."
	if alone {
		message += " The held write is kept in " + s.Queue().Dir + "."
	}
	return message
}

// Holds the operations as one write waiting for the user's approval, made at the source given, who asked for it read from the context, and
// tells the user once that something waits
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

// Holds the operations for the user's approval, answering the tool what became of them. Alone says nobody can answer where the write was
// made, so the answer names the folder it is kept in too
func (s *Scope) stage(ctx context.Context, ops []Op, summary, reason string, alone bool) Result {
	held, err := s.queued(ctx, ops, summary, reason, s.Platform)
	if err != nil {
		return failure("The write could not be held for approval: "+strs.Sentence(pathError(err))+" Not saved.", nil)
	}
	return Result{"success": true, "staged": true, "pending_id": held.ID, "message": s.heldMessage(held.ID, alone)}
}

// What becomes of a write that may need the user's approval: nil to go ahead, otherwise what the tool answers, a refusal or the write held
// for approval. A user's own write needs none. A review or the curator holds its writes, as nobody it runs for watches it. The agent asks
// the user every time, showing each file the write changes, with no answer that lets a later write through, and holds the write where
// nobody can be asked or nobody answered
func (s *Scope) approve(ctx context.Context, gist string, ops []Op) Result {
	if !skillsconfig.Approval(s.Config) || actor(ctx) == ActorUser {
		return nil
	}
	alone := nobodyAnswers(s.Platform, s.Gate != nil)
	switch {
	case reviewing(ctx) != nil:
		return s.stage(ctx, ops, gist, "A background review made it while nobody watched.", alone)
	case actor(ctx) == ActorCurator:
		return s.stage(ctx, ops, gist, "The curator made it while nobody watched.", alone)
	case s.Gate == nil:
		return s.stage(ctx, ops, gist, "Nobody could be asked where it was made.", true)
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

// Why a write the user was asked about waits for them, as the held write records it, for a question nobody was there to answer
const nobodyThere = "Nobody was there to approve it."

// What became of a question about a write that did not let it through: why the write waits for the user, true, for every end but the
// user's denial, which refuses it. The gate only delays a write, and only the user refuses one
func unapproved(err error) (string, bool) {
	refusal, isRefusal := errors.AsType[*tools.Refusal](err)
	switch {
	case !isRefusal:
		return "The question could not be asked: " + strings.TrimSuffix(err.Error(), ".") + ".", true
	case refusal.Outcome == "denied":
		return "", false
	case refusal.Outcome == "blocked":
		return nobodyThere, true
	case refusal.Outcome == "timeout":
		return "Nobody answered in time.", true
	case refusal.Outcome == "cancelled":
		return "The question was withdrawn before anyone answered.", true
	}
	return "The question came to no answer (" + refusal.Outcome + ").", true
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

// The skill writes of the profile waiting for approval, oldest first, each with what it would change. Those held longer than the settings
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

// Text of a file as it is now, a byte order mark dropped, nil for a file that is not there or can't be read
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

// File of its skill an operation writes: SKILL.md for a whole skill, otherwise the supporting file it names
func fileOfOp(op Op) string {
	if op.Action == "create" || op.Action == "edit" || op.Action == "delete" || op.Action == "patch" && set(op.Content) || !set(op.FilePath) {
		return "SKILL.md"
	}
	return path.Clean(strings.TrimLeft(*op.FilePath, "/"))
}

// One operation of a write over what the ones before it left: the file of its skill it writes, the skill's folder and where that file is,
// empty where the skill is not found or the file is not one skill_manage writes, its text before and after, nil where there is none, and what
// is said in place of a diff of the two where there is none
type step struct {
	op              Op
	file, dir, path string
	before, after   *string
	said            string
}

// Where the operation's file is in the skill's folder, or why skill_manage would refuse the file it names: none named where one must be, a
// path outside the support folders, or one that leaves the skill. No file outside the skill is ever read for an operation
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

// The operations of a write in order, alpha's fold: each over what the ones before it in the write left of its file, otherwise the file as
// it is now. A patch folds through the matcher an approval runs, and one that would not apply is said so and leaves its file as it was. A
// removal and a deletion are said in words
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
			st.said = "Removes " + st.file + " from the skill " + op.Name + "."
			left[key] = nil
		case "delete":
			st.said = "Deletes the skill " + op.Name + "."
		default:
			st.said = "Does " + op.Action + " to the skill " + op.Name + "."
		}
		if st.said == "" {
			left[key] = st.after
		}
		out = append(out, st)
	}
	return out
}

// What the folded operations would change, alpha's diff: each one's unified diff, or what it says in its place. Several are numbered, each
// under its gist
func describe(steps []step) string {
	parts := make([]string, 0, len(steps))
	for i, st := range steps {
		said := st.said
		if said == "" {
			if said = diff.Files(strs.Deref(st.before), strs.Deref(st.after), st.op.Name+"/"+st.file); said == "" {
				said = "The text is unchanged."
			}
		}
		if len(steps) > 1 {
			said = fmt.Sprintf("Operation %d of %d: %s\n%s", i+1, len(steps), gist(st.op), said)
		}
		parts = append(parts, said)
	}
	return strings.Join(parts, "\n\n")
}

// What the operations would change, each against what the ones before it in the write left of its file, otherwise the file as it is now
func (s *Scope) diffOf(ops []Op) string {
	if len(ops) == 0 {
		return "The write holds no operations."
	}
	return describe(s.fold(ops))
}

// The changes the folded operations make to files, as an approval shows them beside what it asks: each file written with its text before
// and after, each file removed, and every file of a deleted skill. A skill that is not found and a patch that would not apply show none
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

// Every file under the folder as a change that removes it, with its text before
func removals(dir string) []tools.Edit {
	var out []tools.Edit
	for _, rel := range files(dir) {
		file := filepath.Join(dir, filepath.FromSlash(rel))
		out = append(out, tools.Edit{Path: file, Before: textOf(file)})
	}
	return out
}

// The edits as an approval shows them: one per file, its text before the first edit of it and after the last, those that change nothing
// left out, and bytes that are no text described in words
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

// Text as a person is shown it: as it is, or in words for bytes that are no text, such as an image. nil for none
func readable(text *string) *string {
	if text == nil || utf8.ValidString(*text) {
		return text
	}
	said := "(" + strs.Size(float64(len(*text))) + " that are not text)"
	return &said
}

// Applies the held write of the id through the one write path, its guard scan and the change log, as its origin made it: the writes to the
// same skills held before it first, oldest first. A write a review or the curator made is applied as theirs, keeping the scan it needed,
// and one operation alone the way skill_manage runs one. Where one of them can't be applied, as a skill changed since, it and every later
// write to those skills are refused together, the reason said. What was applied, as a sentence a user reads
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

// Operations of a write as a user writes them in JSON: a list of skill_manage operations, or one alone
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

// Revise replaces a waiting write's operations with the user's changed operations, checked the way skill_manage checks them, and writes its
// summary again.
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
	return s.Queue().Revise(ctx, id, pending.Record{Action: action, Target: target, Summary: summarized(ops), Payload: payload})
}
