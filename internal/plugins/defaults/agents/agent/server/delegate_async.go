package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog/log"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/config"
	delegationconfig "github.com/nickheyer/icebath/v2/internal/delegation/config"
	"github.com/nickheyer/icebath/v2/internal/git"
	"github.com/nickheyer/icebath/v2/internal/running"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const (
	// tailLines and tailChars are the budget, in lines and characters, of the model's context for the end of a transcript that a recovered
	// unit quotes: the quote is headed "last lines", a cut one starts with "...", and the message gives the transcript's path for the rest
	tailLines = 20
	tailChars = 2000
	// maxDeliveries is the number of times a result starts a reply on its own, and maxReplayAge is the age since its unit ended up to which
	// it does. Past either limit the result is late: it still reaches its session, where it waits in the queue for the user (deliverOwed)
	maxDeliveries = 8
	maxReplayAge  = 48 * time.Hour
	// A background unit inside a tool gets at least stallInTool before it is stopped. Then it has stallGrace to end, checked every
	// stallCheck.
	stallInTool = 1200 * time.Second
	stallGrace  = 120 * time.Second
	stallCheck  = 30 * time.Second
	// Longest a change of the ledger waits for another process's change to end
	ledgerWait = 30 * time.Second
)

// Refusal of background work for a session that is closing
const closingRefusal = "This session was closed (exit, /clear or /new): no new background work."

// Refusal of background work while as many units run as the settings allow
var errPoolFull = errors.New("the background pool is full")

// Why a call that asked for the background ran in it instead
const (
	syncNoAsync = "background=true is not available in this session. It cannot receive a subagent's result after its turn ends (a one-shot " +
		"run, a /bg background task, a scheduled job, a Kanban worker, or a request with no session to come back to). %s ran SYNCHRONOUSLY and " +
		"the result is included above."
	syncAtCapacity = "The background delegation limit was already reached, so %s ran SYNCHRONOUSLY and the " +
		"result is included above."
	syncRefused = "%s ran SYNCHRONOUSLY because it could not run in the background (%s). The result is " +
		"included above."
	backgroundOne = "Subagent is running in the background. When it finishes, its full result re-enters the conversation in a new message. Results " +
		"are delivered only after you END YOUR TURN: do anything that does not depend on it, then stop with a one-line status. Do not poll its " +
		"transcript or artifacts to wait for it."
	backgroundMany = "%d subagents are running in parallel in the background as %s. Each unit's results re-enter the conversation " +
		"as their own new message when THAT unit finishes. Results are delivered only after you END YOUR TURN: do anything that does not depend on " +
		"them, then stop with a one-line status. Do not poll transcripts or artifacts to wait for them."
	controlHint = "While a child runs you can orchestrate it live with this same tool: delegate_task(action='list') to see live children, " +
		"action='steer' with subagent_id + message to redirect one, action='stop' with subagent_id to end one early."
	transcriptsHint = "Each subagent streams a human-readable transcript of its operations to the file listed above (append-only, one per task). " +
		"Read or `tail -f` these paths at any time to watch a child work while it runs."
)

// Background delegations of this process, each unit of a call running apart and told to its session as a message once it ends, and the
// ledger they are kept in so a restart knows of those it cut short. A unit that nothing more comes of and that owes its session nothing
// moves from the ledger to its session's records in the store (archive), which keep it for as long as the session exists
type delegations struct {
	a     *Agent
	mu    sync.Mutex
	units map[string]*unit
	// The stall watch runs while units do, and an archive pass runs, with another asked for after it
	watching             bool
	archiving, rearchive bool
	// Sessions this process runs that wait for a unit another live process runs, by run, with the conversation of each, and whether the
	// watch of the ledger runs, which it does while any session waits and at no other time
	waiting   map[*run]string
	following bool
	// Results claimed for a session this process let go of before it read them, to give back to the ledger
	returned []string
	// The ledger as last read for reading alone, with the size and time its file had then
	ledger struct {
		mu      sync.Mutex
		held    bool
		version string
		settled bool
		records []*record
	}
}

// A unit is one background unit: the subagents that a call, or one group in a call, started, which report together.
type unit struct {
	id     string
	b      *batch
	r      *record
	cancel context.CancelFunc
	// seen is the progress its subagents last showed, and idle is how long this process ran since that progress changed, never counting a
	// pause. Once they were stopped for going quiet, quiet is how long they had been quiet then, and stopped is how long this process ran
	// since. Only the stall watch reads and writes these
	seen     []fingerprint
	idle     time.Duration
	stalling bool
	stopped  time.Duration
	quiet    time.Duration
	// Ends the unit once, its subagents returning or the stall watch giving up on them
	ended sync.Once
}

func newDelegations(a *Agent) *delegations {
	return &delegations{a: a, units: map[string]*unit{}, waiting: map[*run]string{}}
}

// A unit as the ledger keeps it
type record struct {
	ID      string `json:"delegation_id"`
	Session string `json:"parent_session_id"`
	// Conversation of that session, whose session taken up hears of the unit's end however often it was compressed since
	Conversation string            `json:"conversation_id,omitempty"`
	Profile      string            `json:"profile"`
	Goals        []string          `json:"goals"`
	Indexes      []int             `json:"task_indexes"`
	Context      string            `json:"context,omitempty"`
	Role         string            `json:"role"`
	Model        string            `json:"model,omitempty"`
	Group        *string           `json:"group,omitempty"`
	Transcripts  map[string]string `json:"task_transcripts,omitempty"`
	Cwd          string            `json:"owner_cwd,omitempty"`
	// Who started it when another than the agent did, such as the extension foo, and the id of the subagent of each of its tasks
	By        string   `json:"started_by,omitempty"`
	Subagents []string `json:"subagent_ids,omitempty"`
	// running, completed, error, unknown
	State      string    `json:"state"`
	Dispatched time.Time `json:"dispatched_at"`
	Completed  time.Time `json:"completed_at,omitzero"`
	// Key of the process that runs the unit, whose record's lock says whether it still runs
	Owner   string   `json:"owner"`
	Results []*entry `json:"results,omitempty"`
	// What the session is told of its end, secrets masked, whether it was told, and the times it was offered
	Message   string `json:"message,omitempty"`
	Title     string `json:"title,omitempty"`
	Delivered bool   `json:"delivered,omitempty"`
	Attempts  int    `json:"delivery_attempts,omitempty"`
	// Claimer is the claiming process's key: the process that put the result in the session's queue (Delivered). Read says that the
	// session's transcript has the result, or that the result was only for the unit's starter. A result that is claimed and not read is
	// in the claiming process's queue, and it is offered again when that process is gone
	Claimer string `json:"claimed_by,omitempty"`
	Read    bool   `json:"read,omitempty"`
	// Announced says that the user was shown the result's title, and Explained that they were shown the notice about a late result waiting
	// in the queue. The session stores both notices, so each is given one time
	Announced bool `json:"announced,omitempty"`
	Explained bool `json:"explained,omitempty"`
	// What its subagents cost, how much of it the session that dispatched it was charged, and whether nothing more comes of the unit: its
	// goroutine counted its cost, or its process is gone
	Cost    float64 `json:"cost_usd,omitempty"`
	Charged float64 `json:"cost_charged_usd,omitempty"`
	Settled bool    `json:"settled,omitempty"`
}

// What one look at the ledger took on for a session this process runs: the result to tell it and the cost to add to its usage
type claimed struct {
	id, message, title string
	cost               float64
	// late says that the result waits in the queue for the user. announce says that the user is shown its title now, and explain that the
	// notice about sending a late result is shown now
	late, announce, explain bool
}

// untitled is the queue's line for a background result when its record has no title.
const untitled = "A background subagent ended."

// File of the ledger, one for every profile of the config folder
func (g *delegations) path() string {
	return filepath.Join(g.a.config.Dir(), "delegations.json")
}

// Changes the ledger under its lock, every process sharing the config folder seeing one change at a time. Whether the change was written.
// Nothing slow is done under the lock, so it waits only on another change
func (g *delegations) change(edit func(records []*record) []*record) bool {
	path := g.path()
	release, err := fsx.Lock(context.Background(), path+".lock", ledgerWait)
	if err != nil {
		log.Warn().Err(err).Msg("The background delegation ledger could not be locked")
		return false
	}
	defer release()
	var records []*record
	if data, err := os.ReadFile(path); err == nil {
		if err := json.Unmarshal(data, &records); err != nil {
			log.Warn().Err(err).Msg("The background delegation ledger could not be read, so it starts over")
			records = nil
		}
	}
	records = edit(records)
	data, err := json.Marshal(records)
	if err == nil {
		err = fsx.Write(path, data, 0o600)
	}
	if err != nil {
		log.Warn().Err(err).Msg("The background delegation ledger could not be written")
		return false
	}
	return true
}

// The ledger's records for reading alone, decoded again only once a look at its file finds another version than the read kept, or while
// the file had changed too lately then for its version to tell a later write (fsx.Settled): two writes within one tick of the file's
// times can leave the same size and time, a new file taking the number of the one it replaced
func (g *delegations) read() []*record {
	path := g.path()
	version, settled := fsx.Settled(path)
	if version == "" {
		return nil
	}
	g.ledger.mu.Lock()
	if g.ledger.held && g.ledger.settled && g.ledger.version == version {
		records := g.ledger.records
		g.ledger.mu.Unlock()
		return records
	}
	g.ledger.mu.Unlock()
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var records []*record
	json.Unmarshal(data, &records)
	g.ledger.mu.Lock()
	g.ledger.held, g.ledger.version, g.ledger.settled, g.ledger.records = true, version, settled, records
	g.ledger.mu.Unlock()
	return records
}

// archived reports whether the record is finished and owes nothing, so it belongs in its session's records in the store (archive): its
// unit ended, its cost is counted or its process is gone, its session has its result or the result was only for the unit's starter, and
// its cost was charged.
func (g *delegations) archived(r *record) bool {
	return r.State != "running" && (r.Settled || !g.ownerAlive(r)) && (r.Read || r.Message == "") && r.Cost <= r.Charged
}

// orphaned reports whether a process claimed the record's result for a session's queue and ended before the session got the result.
func (g *delegations) orphaned(r *record) bool {
	return r.Delivered && !r.Read && r.Claimer != "" && r.Claimer != g.a.processKey() && !running.Live(g.a.config.Dir(), r.Claimer)
}

// unread reports whether the record has a result that its session does not have and that no live process has in a session's queue.
func (g *delegations) unread(r *record) bool {
	return r.State != "running" && r.Message != "" && !r.Read && (!r.Delivered || g.orphaned(r))
}

// late reports whether the record's result no longer starts a reply on its own, because it was offered maxDeliveries times or its unit
// ended more than maxReplayAge ago.
func late(r *record) bool {
	return r.Attempts >= maxDeliveries || time.Since(r.Completed) > maxReplayAge
}

// told records that the session has the background delegation's result: its transcript stores it, or the user removed it from the queue.
// The result is not offered again after that, and its record can move to its session's records in the store (archive).
func (g *delegations) told(id string) {
	if g.update(id, func(r *record) { r.Delivered, r.Read = true, true }) {
		g.tidy()
	}
}

// failedTask reports whether the status is a failure, so the task is in its session's list of failed background tasks.
func failedTask(status string) bool {
	switch status {
	case "error", "failed", "failure", "timeout", "stalled", "unknown", "interrupted":
		return true
	}
	return false
}

// tidy asks for an archive pass in the background. A pass asked for while one runs runs once more after it.
func (g *delegations) tidy() {
	g.mu.Lock()
	if g.archiving {
		g.rearchive = true
		g.mu.Unlock()
		return
	}
	g.archiving = true
	g.mu.Unlock()
	pass := func() {
		for {
			g.archive()
			g.mu.Lock()
			again := g.rearchive
			g.rearchive, g.archiving = false, again
			g.mu.Unlock()
			if !again {
				return
			}
		}
	}
	if !g.a.aside(pass) {
		g.mu.Lock()
		g.archiving, g.rearchive = false, false
		g.mu.Unlock()
	}
}

// archive moves every record that nothing more comes of (archived) from the ledger to the store, under the session that started its unit,
// so the ledger holds only the work that runs or owes its session something. The records stay listed and reachable from their session for
// as long as it exists (failed, Subagent), read only when someone asks, and go when it is deleted. A record whose session was deleted
// goes with it. The store is written outside the ledger's lock, and a record leaves the ledger only when it did not change since.
func (g *delegations) archive() {
	store, err := g.a.store()
	if err != nil {
		return
	}
	moved := map[string]string{}
	for _, r := range g.read() {
		if !g.archived(r) {
			continue
		}
		data, err := json.Marshal(r)
		if err != nil {
			continue
		}
		failed := slices.ContainsFunc(r.Results, func(e *entry) bool { return failedTask(e.Status) })
		err = store.KeepDelegation(g.a.ctx, sessions.KeptDelegation{ID: r.ID, Session: r.Session, By: r.By, Completed: r.Completed, Failed: failed,
			Record: data})
		switch {
		case err == nil, errors.Is(err, sessions.ErrNotFound):
			moved[r.ID] = string(data)
		default:
			log.Debug().Str("delegation", r.ID).Err(err).Msg("A finished background delegation could not be kept with its session")
		}
	}
	if len(moved) == 0 {
		return
	}
	g.change(func(records []*record) []*record {
		return slices.DeleteFunc(records, func(r *record) bool {
			data, err := json.Marshal(r)
			return err == nil && moved[r.ID] == string(data)
		})
	})
}

// kept returns the archived records in the store for the given sessions' conversations. With by set, it returns only that starter's
// records. With failed set, it returns only the records with a failed task. A failed read returns nil.
func (g *delegations) kept(ctx context.Context, ids []string, by string, failed bool) []*record {
	store, err := g.a.store()
	if err != nil {
		return nil
	}
	read, err := store.KeptDelegations(ctx, sessions.DelegationFilter{Sessions: ids, By: by, Failed: failed})
	if err != nil {
		log.Debug().Err(err).Msg("A session's finished background delegations could not be read")
		return nil
	}
	out := make([]*record, 0, len(read))
	for _, data := range read {
		r := &record{}
		if json.Unmarshal(data, r) == nil {
			out = append(out, r)
		}
	}
	return out
}

func (g *delegations) update(id string, edit func(r *record)) bool {
	return g.change(func(records []*record) []*record {
		for _, r := range records {
			if r.ID == id {
				edit(r)
			}
		}
		return records
	})
}

// Live background units at once, a batch's units counting each
func (g *delegations) live() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.units)
}

// Background units of the session's delegations running now
func (g *delegations) liveFor(session string) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	n := 0
	for _, u := range g.units {
		if u.b.parent.sessionID() == session || u.b.call.SessionID == session {
			n++
		}
	}
	return n
}

// Records one finished subagent of a background unit, so a crash loses only those that did not finish
func (g *delegations) recordChild(b *batch, e *entry, honour bool) {
	if honour || b.unit == "" {
		return
	}
	g.update(b.unit, func(r *record) {
		r.Results = slices.DeleteFunc(r.Results, func(old *entry) bool { return old.TaskIndex == e.TaskIndex })
		r.Results = append(r.Results, forcedCopy(b.cfg, e))
	})
}

// Copy of an entry with its summary as disk keeps it, secrets always masked
func forcedCopy(cfg *config.Config, e *entry) *entry {
	copied := *e
	if copied.forced != "" {
		copied.Summary = text(copied.forced)
	} else if copied.Summary != nil {
		copied.Summary = text(childText(cfg, *copied.Summary, true))
	}
	copied.Error = childText(cfg, copied.Error, true)
	return &copied
}

// Tells the session at once of one failed subagent of a unit whose siblings still run, while this process runs it. The unit's end tells
// it in any case
func (g *delegations) taskFailed(b *batch, e *entry) {
	if !g.a.holds(b.parent) {
		return
	}
	lines := []string{fmt.Sprintf("[ASYNC DELEGATION TASK FAILED: %s, task %d/%d]", b.unit, e.TaskIndex+1, len(b.tasks)),
		"One subagent in a background fan-out you dispatched has failed while its siblings are still running. The batch's consolidated results will " +
			"still arrive when the last sibling finishes. This is an early warning so you can re-dispatch or investigate now instead of then."}
	if e.TaskIndex < len(b.tasks) {
		lines = append(lines, "Task: "+b.tasks[e.TaskIndex].goal)
	}
	status := fmt.Sprintf("Status: %s   Duration: %ss", e.Status, strconv.FormatFloat(e.Duration, 'f', -1, 64))
	if reason := strs.Line(e.Error); reason != "" {
		status += "\nError: " + reason
	}
	lines = append(lines, status)
	if e.TaskIndex < len(b.writers) && b.writers[e.TaskIndex].path != "" {
		lines = append(lines, "Live transcript: "+b.writers[e.TaskIndex].path)
	}
	if err := g.a.deliver(b.parent, tools.Notice{Text: strings.Join(lines, "\n"), Title: "The background subagent working on “" + strs.Line(b.tasks[e.TaskIndex].goal) + "” failed."}); err != nil {
		log.Debug().Err(err).Msg("task failure notice failed")
	}
}

// Units of a background call: one per group and one per ungrouped task when each reports on its own, otherwise the call as one
func split(b *batch) []*batch {
	if !b.cfg.GetBool(delegationconfig.IndependentCompletions) {
		return []*batch{b}
	}
	type key struct {
		grouped bool
		name    string
		index   int
	}
	var order []key
	members := map[key][]*child{}
	for _, c := range b.children {
		if c == nil {
			continue
		}
		t := b.tasks[c.index]
		k := key{index: c.index}
		if t.grouped {
			k = key{grouped: true, name: t.group}
		}
		if _, seen := members[k]; !seen {
			order = append(order, k)
		}
		members[k] = append(members[k], c)
	}
	var units []*batch
	for _, k := range order {
		u := *b
		u.children = make([]*child, len(b.tasks))
		for _, c := range members[k] {
			u.children[c.index] = c
		}
		u.refused, u.group, u.grouped = nil, k.name, k.grouped
		units = append(units, &u)
	}
	return units
}

// Whether a session can hear of a unit after its turn ends: something can reach it later, and it is no one-shot run or scheduled job. A
// unit whose result goes to whoever started it alone needs none of that
func (a *Agent) laterResults(b *batch) bool {
	if b.quiet {
		return true
	}
	env := b.call.Env
	if env.Notify == nil || env.OneShot || tools.Scheduled(env.Platform) {
		return false
	}
	store, err := a.store()
	if err != nil {
		return false
	}
	session, err := store.Get(a.ctx, b.parent.sessionID())
	return err == nil && !tools.Scheduled(surfaceOf(session))
}

// Runs a background call: each unit handed to a goroutine of its own and the session told of each as it ends. The call runs in the turn
// when the session can't hear of it later or nothing more may run in the background
func (a *Agent) dispatch(ctx context.Context, b *batch) string {
	if !a.laterResults(b) {
		log.Info().Msg("delegate_task: async delivery unsupported on this session runtime, running the batch synchronously instead.")
		return a.inline(ctx, b, fmt.Sprintf(syncNoAsync, strs.Count(len(b.tasks), "subagent")))
	}
	units := split(b)
	var dispatched []*batch
	var inline []*entry
	for k, u := range units {
		u.unit = b.delegation
		if len(units) != 1 && b.delegation != "" {
			u.unit = fmt.Sprintf("%s-%d", b.delegation, k+1)
		}
		if u.unit == "" {
			u.unit = "deleg_" + strs.Random(4)
		}
		if err := a.async.start(u); err != nil {
			if len(dispatched) == 0 {
				log.Info().Msgf("delegate_task: not run in the background (%s), running the whole batch synchronously instead.", err)
				note := fmt.Sprintf(syncRefused, strs.Count(len(b.tasks), "subagent"), err)
				if errors.Is(err, errPoolFull) {
					note = fmt.Sprintf(syncAtCapacity, strs.Count(len(b.tasks), "subagent"))
				}
				return a.inline(ctx, b, note)
			}
			log.Warn().Msgf("delegate_task: unit %d/%d not accepted (%s), running it inline.", k+1, len(units), err)
			inline = append(inline, a.execute(ctx, u, true).Results...)
			continue
		}
		dispatched = append(dispatched, u)
	}
	return tools.JSON(dispatchedPayload(b, dispatched, inline))
}

// Runs the call in the turn, saying why it did not go to the background
func (a *Agent) inline(ctx context.Context, b *batch, note string) string {
	result := a.execute(ctx, b, true)
	result.Note = note
	return tools.JSON(result)
}

// What the model is told of a background call it dispatched: what runs, as which units, and how to follow and steer it
func dispatchedPayload(b *batch, units []*batch, inline []*entry) map[string]any {
	goals := make([]string, len(b.tasks))
	for i, t := range b.tasks {
		goals[i] = t.goal
	}
	count := 0
	var ids []any
	for _, c := range b.children {
		if c != nil {
			count++
			ids = append(ids, c.id)
		}
	}
	id := b.delegation
	if id == "" && len(units) > 0 {
		id = units[0].unit
	}
	note := backgroundOne
	if count != 1 {
		note = fmt.Sprintf(backgroundMany, count, strs.Count(len(units), "completion unit"))
	}
	payload := map[string]any{"status": "dispatched", "mode": "background", "count": count, "delegation_id": id, "goals": goals, "note": note}
	if len(units) > 1 {
		var list []map[string]any
		for _, u := range units {
			var indexes []int
			for _, c := range u.children {
				if c != nil {
					indexes = append(indexes, c.index)
				}
			}
			var group any
			if u.grouped {
				group = u.group
			}
			list = append(list, map[string]any{"delegation_id": u.unit, "group": group, "task_indexes": indexes})
		}
		payload["units"] = list
	}
	if len(ids) > 0 {
		payload["subagent_ids"], payload["control_hint"] = ids, controlHint
	}
	if len(b.refused) > 0 {
		payload["refused"] = b.refused
	}
	var paths []string
	for _, w := range b.writers {
		if w.path != "" {
			paths = append(paths, w.path)
		}
	}
	if len(paths) > 0 {
		payload["live_transcripts"], payload["live_transcripts_hint"] = paths, transcriptsHint
	}
	if len(inline) > 0 {
		payload["inline_results"] = inline
	}
	return payload
}

// Starts a unit in the background unless the pool is full or its session is closing, its record kept in the ledger
func (g *delegations) start(b *batch) error {
	a := b.a
	r := &record{ID: b.unit, Session: b.parent.sessionID(), Profile: b.cfg.Profile(), Context: b.context, Role: b.role, By: b.by, State: "running",
		Dispatched: time.Now(), Owner: a.processKey(), Transcripts: map[string]string{}, Cwd: a.workspace(b.parent, b.cfg, b.call.Env.Cwd)}
	if b.grouped {
		r.Group = &b.group
	}
	if store, err := a.store(); err == nil {
		if session, err := store.Get(a.ctx, r.Session); err == nil {
			r.Conversation = session.GetConversationId()
		}
	}
	for _, c := range b.children {
		if c == nil {
			continue
		}
		r.Goals = append(r.Goals, b.tasks[c.index].goal)
		r.Indexes = append(r.Indexes, c.index)
		r.Subagents = append(r.Subagents, c.id)
		r.Model = cmp.Or(r.Model, c.model)
		if c.transcript.path != "" {
			r.Transcripts[strconv.Itoa(c.index)] = c.transcript.path
		}
	}
	// The record is in the ledger before the unit can be seen, so whatever ends the unit finds it there. A unit refused takes it out again,
	// and one whose record could not be written runs in the turn, as its session could never be told of it
	if !g.change(func(records []*record) []*record { return append(records, r) }) {
		return errors.New("the background delegation ledger could not be written")
	}
	refused := func(err error) error {
		g.change(func(records []*record) []*record {
			return slices.DeleteFunc(records, func(kept *record) bool { return kept.ID == r.ID })
		})
		return err
	}
	limit := maxChildren(b.cfg)
	ctx, cancel := context.WithCancel(a.ctx)
	u := &unit{id: b.unit, b: b, r: r, cancel: cancel}
	// A session closed while its turn dispatched takes no new background work. The test and the start are made under the agent's lock, which
	// letting go of a run takes too (closeIdle, close), so the run is never let go of between them for want of work
	a.mu.Lock()
	if a.ctx.Err() != nil || !a.runsHere(b.parent) {
		a.mu.Unlock()
		cancel()
		return refused(errors.New(closingRefusal))
	}
	g.mu.Lock()
	if len(g.units) >= limit {
		running := len(g.units)
		g.mu.Unlock()
		a.mu.Unlock()
		cancel()
		return refused(fmt.Errorf("%w: %d background delegations already run", errPoolFull, running))
	}
	b.background = true
	g.units[b.unit] = u
	g.mu.Unlock()
	a.working.Add(1)
	a.mu.Unlock()
	go func() {
		defer a.working.Done()
		defer cancel()
		result := a.execute(ctx, b, false)
		// The unit counts among the session's live work until its end is told, so the session is not let go of in between
		u.ended.Do(func() {
			g.finish(b, r, result)
			g.mu.Lock()
			delete(g.units, b.unit)
			g.mu.Unlock()
		})
		// A unit the stall watch ended first counts its cost only now: a session this process runs is charged it at once, one another process
		// runs as that process sees the ledger change, one nobody runs as it is taken up
		if a.holds(b.parent) {
			g.pending(b.parent)
		}
		g.tidy()
	}()
	g.watch()
	g.tidy()
	return nil
}

// watch starts the stall watch unless it runs. The watch ends once no unit is left or icebath closes, and counts only the time this process
// ran (awake). Only a turn starts it, and Close waits for the turns.
func (g *delegations) watch() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.watching {
		return
	}
	g.watching = true
	a := g.a
	a.working.Add(1)
	go func() {
		defer a.working.Done()
		ticker := time.NewTicker(stallCheck)
		defer ticker.Stop()
		clock := newAwake(stallCheck)
		for {
			select {
			case <-a.ctx.Done():
				g.mu.Lock()
				g.watching = false
				g.mu.Unlock()
				return
			case <-ticker.C:
			}
			if !g.sweep(clock.look(time.Now())) {
				return
			}
		}
	}()
}

// sweep takes one look at the background units, given how long this process ran since the last look (awake). A unit with subagents that
// went quiet past their limit is stopped, and a stopped unit that did not end within the grace is ended as stalled. Only the time this
// process ran counts, so a pause never stalls a unit. It returns false once no unit is left to watch.
func (g *delegations) sweep(ran time.Duration) bool {
	g.mu.Lock()
	if len(g.units) == 0 {
		g.watching = false
		g.mu.Unlock()
		return false
	}
	units := slices.Collect(maps.Values(g.units))
	g.mu.Unlock()
	for _, u := range units {
		if u.stalling {
			if u.stopped += ran; u.stopped >= stallGrace {
				g.stalled(u)
			}
			continue
		}
		var seen []fingerprint
		inTool := false
		for _, c := range u.b.children {
			if c != nil {
				f := c.fingerprint()
				seen, inTool = append(seen, f), inTool || f.tool != ""
			}
		}
		if !slices.Equal(seen, u.seen) {
			u.seen, u.idle = seen, 0
			continue
		}
		u.idle += ran
		limit := childTimeout(u.b.cfg)
		if inTool && limit > 0 {
			limit = max(limit, stallInTool)
		}
		if quiet := u.idle; limit > 0 && quiet >= limit {
			u.stalling, u.quiet = true, quiet
			log.Warn().Msgf("Async delegation %s made no progress for %.0fs (in_tool=%t), interrupting with a grace window of %.0fs", u.id,
				quiet.Seconds(), inTool, stallGrace.Seconds())
			for _, c := range u.b.children {
				if c != nil {
					c.interrupt("background delegation stalled")
				}
			}
		}
	}
	return true
}

// Ends a unit whose subagents did not return within the grace after they were stopped for going quiet, each reported stalled
func (g *delegations) stalled(u *unit) {
	u.ended.Do(func() {
		u.cancel()
		duration := seconds(time.Since(u.r.Dispatched))
		log.Error().Msgf("Async delegation %s force-finalized as stalled after %.0fs", u.id, duration)
		var results []*entry
		for _, c := range u.b.children {
			if c != nil {
				e := failedEntry(c.index, "stalled", stalledText(c.goal, u.quiet), duration)
				e.ExitReason = "stalled"
				results = append(results, e)
			}
		}
		g.finish(u.b, u.r, &combined{Results: results, TotalDuration: duration})
		// Its cost, which its goroutine counts once it returns, reaches the ledger after this. The session is charged it as owed tells
		g.mu.Lock()
		delete(g.units, u.id)
		g.mu.Unlock()
	})
}

// What the session is told of a task its subagent stopped responding to: which, after how long quiet, and what to do
func stalledText(goal string, quiet time.Duration) string {
	label := "The background task"
	if goal = strs.Line(goal); goal != "" {
		label = "Background task \"" + goal + "\""
	}
	silence := ""
	if quiet >= time.Minute {
		silence = fmt.Sprintf(" after %d min without progress", int(math.RoundToEven(quiet.Minutes())))
	}
	return label + " stopped responding" + silence + " and was cancelled. Nothing else was affected. Ask me to run it again if you still need it."
}

// Writes the end of a unit to the ledger and tells its session, the message kept to tell it again after a restart when this one fails
func (g *delegations) finish(b *batch, r *record, result *combined) {
	state := "error"
	if len(result.Results) == 0 || slices.ContainsFunc(result.Results, func(e *entry) bool { return done(e.Status) }) {
		state = "completed"
	}
	r.State, r.Completed = state, time.Now()
	message := g.a.batchMessage(b.cfg, r, result.Results, result.TotalDuration)
	title := displayTitle(r, result.Results)
	forced := make([]*entry, len(result.Results))
	for i, e := range result.Results {
		forced[i] = forcedCopy(b.cfg, e)
	}
	stored := g.a.batchMessage(b.cfg, &record{ID: r.ID, Goals: r.Goals, Indexes: r.Indexes, Context: r.Context, Role: r.Role, Model: r.Model, Group: r.Group,
		Dispatched: r.Dispatched, Completed: r.Completed}, forced, result.TotalDuration)
	g.update(r.ID, func(kept *record) {
		kept.State, kept.Completed, kept.Results, kept.Message, kept.Title = state, r.Completed, forced, childText(b.cfg, stored, true), title
		// A unit's starter reads a quiet unit's result from its record (Subagent), and the session does not get it
		kept.Delivered, kept.Read = b.quiet, b.quiet
	})
	// The session hears of the end through the run this process holds for it, told the result as it stands here. One this process let go
	// of hears of it from whichever process takes it up next
	if g.a.holds(b.parent) {
		g.owed(b.parent, r.ID, message)
	}
}

// Message a finished unit re-enters its session with: what was dispatched and when, then each subagent's result in task order
func (a *Agent) batchMessage(cfg *config.Config, r *record, results []*entry, total float64) string {
	count := len(results)
	if count == 0 {
		count = len(r.Goals)
	}
	what := strs.Count(count, "subagent")
	if r.Group != nil {
		what = fmt.Sprintf("group '%s' (%s)", *r.Group, what)
	}
	lines := preamble(r, fmt.Sprintf("[ASYNC DELEGATION BATCH COMPLETE: %s]", r.ID), fmt.Sprintf("A background fan-out unit you dispatched "+
		"earlier (%s) has finished. Its consolidated results are below. Any other units from the same delegate_task call report separately as they "+
		"finish. You may have moved on since dispatching, so act on these or re-dispatch if things have changed. If you are still waiting on siblings, "+
		"end your turn after acting on this one.", what))
	lines[len(lines)-1] += fmt.Sprintf("   Total duration: %ss", strconv.FormatFloat(total, 'f', -1, 64))
	if notice := a.modelRejected(cfg, results); notice != nil {
		lines = append(lines, notice...)
	}
	n := len(r.Goals)
	for _, e := range results {
		goal := ""
		if i := slices.Index(r.Indexes, e.TaskIndex); i >= 0 && i < len(r.Goals) {
			goal = r.Goals[i]
		}
		truncated := e.Truncated || e.ExitReason == "max_iterations"
		icon := "✗"
		switch {
		case truncated:
			icon = "⚠"
		case done(e.Status):
			icon = "✓"
		}
		header := fmt.Sprintf("--- %s TASK %d/%d", icon, e.TaskIndex+1, max(n, e.TaskIndex+1))
		if goal != "" {
			header += ": " + goal
		}
		header += fmt.Sprintf("  (status=%s", e.Status)
		if e.APICalls != 0 {
			header += fmt.Sprintf(", api_calls=%d", e.APICalls)
		}
		header += fmt.Sprintf(", %ss", strconv.FormatFloat(e.Duration, 'f', -1, 64))
		if truncated {
			header += ", TRUNCATED: hit max_iterations, work may be incomplete"
		}
		lines = append(lines, "", header+") ---")
		summary := e.summaryText()
		switch {
		case done(e.Status) && summary != "":
			if truncated {
				lines = append(lines, truncatedNote)
			}
			lines = append(lines, summary)
		case summary != "":
			if e.Error != "" {
				lines = append(lines, fmt.Sprintf("(%s: %s)", e.Status, e.Error))
			}
			lines = append(lines, "Partial output:", summary)
		default:
			line := fmt.Sprintf("(no summary, status=%s", e.Status)
			if e.Error != "" {
				line += ": " + e.Error
			}
			lines = append(lines, line+")")
		}
		if e.LiveTranscript != "" {
			lines = append(lines, "Full live transcript (complete tool/assistant trace): "+e.LiveTranscript)
		}
		lines = append(lines, processLines(e)...)
	}
	return strings.Join(lines, "\n")
}

// Lines every delegation message starts with: its title and intro, when it was dispatched, the context given, its role and model
func preamble(r *record, title, intro string) []string {
	lines := []string{title, intro, ""}
	completed := r.Completed
	if completed.IsZero() {
		completed = time.Now()
	}
	lines = append(lines, fmt.Sprintf("Dispatched: %s (%s ago)", r.Dispatched.Local().Format("2006-01-02 15:04:05"), strs.Rounded(completed.Sub(r.Dispatched))))
	if r.Context != "" {
		lines = append(lines, "Context you provided: "+r.Context)
	}
	line := "Role: " + cmp.Or(r.Role, "leaf")
	if r.Model != "" {
		line += "   Model: " + r.Model
	}
	return append(lines, line)
}

// Short title the windows show for a finished unit
func displayTitle(r *record, results []*entry) string {
	labels := map[string]string{"failed": "failed", "error": "failed", "cancelled": "was cancelled", "interrupted": "was interrupted",
		"timeout": "ran out of time", "stalled": "stalled", "unknown": "ended in an unknown state", "rejected": "failed"}
	var outcome, titles []string
	for _, e := range results {
		label := "stopped before finishing"
		switch {
		case done(e.Status) && !e.Truncated:
			label = "finished"
		case labels[e.Status] != "":
			label = labels[e.Status]
		}
		outcome = append(outcome, label)
		goal := ""
		if i := slices.Index(r.Indexes, e.TaskIndex); i >= 0 && i < len(r.Goals) {
			goal = r.Goals[i]
		}
		if goal = strs.Line(goal); goal != "" {
			titles = append(titles, goal)
		}
	}
	if len(results) == 0 {
		return "The background subagents working on “" + strs.Line(strings.Join(r.Goals, ", ")) + "” ended in an unknown state."
	}
	if len(results) == 1 {
		if len(titles) == 0 {
			return "The background subagent " + outcome[0] + "."
		}
		return fmt.Sprintf("The background subagent working on “%s” %s.", titles[0], outcome[0])
	}
	verdict := outcome[0]
	for _, o := range outcome[1:] {
		if o != verdict {
			verdict = "finished, some with problems"
			break
		}
	}
	title := ""
	if r.Group != nil {
		title = strs.Line(*r.Group)
	}
	if title = cmp.Or(title, strings.Join(titles, ", ")); title == "" {
		return strs.Count(len(results), "background subagent") + " " + verdict + "."
	}
	return fmt.Sprintf("%s working on “%s” %s.", strs.Count(len(results), "background subagent"), title, verdict)
}

// Stops the background units of the session, as it closes, /stop ends them or icebath exits. How many were stopped
func (g *delegations) stop(session string) int {
	g.mu.Lock()
	var stopped []*unit
	for _, u := range g.units {
		if session == "" || u.b.parent.sessionID() == session || u.b.call.SessionID == session {
			stopped = append(stopped, u)
		}
	}
	g.mu.Unlock()
	for _, u := range stopped {
		log.Info().Msgf("Interrupting async delegation %s (session ended)", u.id)
		u.cancel()
	}
	return len(stopped)
}

// failed returns every failed task from the background delegations that the session or its compression chain started, newest first, for
// as long as the session exists. It reads the ledger's records first, then the session's records in the store (archive), and lists each
// task one time.
func (g *delegations) failed(ctx context.Context, cfg *config.Config, session string, lineage func() []string) []*agentv1.FailedDelegation {
	var out []*agentv1.FailedDelegation
	seen := map[string]bool{}
	var records []*record
	for _, r := range g.read() {
		if r.Profile != cfg.Profile() || r.State == "running" {
			continue
		}
		if r.Session != session && !slices.Contains(lineage(), r.Session) {
			continue
		}
		seen[r.ID] = true
		records = append(records, r)
	}
	for _, r := range g.kept(ctx, []string{session}, "", true) {
		if !seen[r.ID] {
			seen[r.ID] = true
			records = append(records, r)
		}
	}
	for _, r := range records {
		for _, e := range r.Results {
			if !failedTask(e.Status) {
				continue
			}
			goal := ""
			if i := slices.Index(r.Indexes, e.TaskIndex); i >= 0 && i < len(r.Goals) {
				goal = r.Goals[i]
			}
			out = append(out, &agentv1.FailedDelegation{DelegationId: r.ID, TaskIndex: int32(e.TaskIndex), Status: e.Status, Goal: goal, Error: e.Error,
				Dispatched: timestamppb.New(r.Dispatched), Completed: timestamppb.New(r.Completed)})
		}
	}
	slices.SortStableFunc(out, func(x, y *agentv1.FailedDelegation) int {
		return y.GetCompleted().AsTime().Compare(x.GetCompleted().AsTime())
	})
	return out
}

// Whether the process that runs the unit of the record still runs: this one, or one whose record's lock is held
func (g *delegations) ownerAlive(r *record) bool {
	if r.Owner == "" {
		return false
	}
	return r.Owner == g.a.processKey() || running.Live(g.a.config.Dir(), r.Owner)
}

// recover runs when the server starts. A unit that was still running when its process ended is marked outcome unknown, with its
// recorded results. Every session that is owed a cost, or a result that starts a reply on its own, is taken up so it gets them: the
// conversation's newest session, unless another live process runs that session and gives them itself. A late result waits for the user
// to open its session (claim). A deleted session's records are settled, and every record that owes nothing moves to the store (archive).
func (g *delegations) recover(ctx context.Context) {
	defer g.tidy()
	// owed lists the sessions to take up. waiting lists the sessions with only a late result, which are looked up so that a deleted
	// session's records are settled
	var owed, waiting []string
	ends := g.endings(func(*record) bool { return true })
	g.change(func(records []*record) []*record {
		owed, waiting = nil, nil
		for _, r := range records {
			if r.State == "running" {
				if g.ownerAlive(r) {
					continue
				}
				g.abandoned(r, ends)
			}
			switch unread := g.unread(r); {
			case unread && !late(r) || r.Cost > r.Charged:
				if !slices.Contains(owed, r.Session) {
					owed = append(owed, r.Session)
				}
			case unread && !slices.Contains(waiting, r.Session):
				waiting = append(waiting, r.Session)
			}
		}
		return records
	})
	store, err := g.a.store()
	if err != nil {
		return
	}
	waiting = slices.DeleteFunc(waiting, func(id string) bool { return slices.Contains(owed, id) })
	for _, id := range slices.Concat(owed, waiting) {
		tip, err := store.Tip(ctx, id)
		if err != nil || tip == "" {
			tip = id
		}
		session, err := store.Get(ctx, tip)
		if errors.Is(err, sessions.ErrNotFound) {
			log.Warn().Str("session", id).Msg("A background delegation's session was deleted, so its result was dropped")
			g.change(func(records []*record) []*record {
				for _, r := range records {
					if r.Session == id && r.State != "running" {
						r.Delivered, r.Read, r.Charged = true, true, r.Cost
					}
				}
				return records
			})
			continue
		}
		if err != nil || slices.Contains(waiting, id) {
			continue
		}
		if owner := session.GetOwner(); owner.GetProcess() != "" && !owner.GetHere() {
			continue
		}
		target, err := g.a.run(tip)
		if err != nil {
			log.Warn().Str("session", tip).Err(err).Msg("A background delegation's result waits for its session")
			continue
		}
		g.pending(target)
	}
}

// Tells the session of the run, which this process runs, the results of its background subagents nobody told it yet and charges it what
// they cost: those of every session of its conversation, whichever process ran them, and those a process that is gone left running, which
// end here as outcome unknown. Each is claimed in the ledger before it is told, so it is told once whichever process looks
func (g *delegations) pending(target *run) {
	g.owed(target, "", "")
}

// Tells the session of the run what it is owed, as pending does, the result of the unit of the id given told as the message given when it
// is among them
func (g *delegations) owed(target *run, unit, message string) {
	id := target.sessionID()
	if !slices.ContainsFunc(g.read(), func(r *record) bool { return r.Session == id || r.Conversation != "" }) {
		g.wait(target, "", false)
		return
	}
	conversation := ""
	if store, err := g.a.store(); err == nil {
		if session, err := store.Get(g.a.ctx, id); err == nil {
			conversation = session.GetConversationId()
		}
	}
	g.owedIn(target, conversation, unit, message)
}

// Tells the session of the run, of the conversation given, what the records of its conversation owe it, claimed first, then has it wait
// for the units of it another live process runs, or no longer
func (g *delegations) owedIn(target *run, conversation, unit, message string) {
	id := target.sessionID()
	of := func(r *record) bool { return r.Session == id || conversation != "" && r.Conversation == conversation }
	records := g.read()
	if slices.ContainsFunc(records, func(r *record) bool { return of(r) && g.owes(r) }) {
		for _, c := range g.claim(id, conversation) {
			if c.id == unit && c.message != "" {
				c.message = message
			}
			g.settle(target, c)
		}
		g.tidy()
		records = g.read()
	}
	g.wait(target, conversation, slices.ContainsFunc(records, func(r *record) bool { return of(r) && g.awaited(r) }))
}

// owes reports whether the record owes its session anything: a result that the session does not have (unread), a cost, or an end
// because its process is gone.
func (g *delegations) owes(r *record) bool {
	if r.State == "running" {
		return !g.ownerAlive(r)
	}
	return g.unread(r) || r.Cost > r.Charged
}

// Whether a session waits on the record for more: its unit runs in another live process, which has yet to write its end or its cost. The
// cost is written before the end, so a record that still runs is waited on whatever its cost says. This process's own units tell their
// sessions themselves as they end
func (g *delegations) awaited(r *record) bool {
	return (r.State == "running" || !r.Settled) && r.Owner != g.a.processKey() && g.ownerAlive(r)
}

// Has the session of the run wait for units another live process runs, of the conversation given, or no longer. The watch of the ledger
// runs while any session waits, started with the first and ended with the last
func (g *delegations) wait(target *run, conversation string, waits bool) {
	g.mu.Lock()
	if !waits {
		delete(g.waiting, target)
		g.mu.Unlock()
		return
	}
	g.waiting[target] = conversation
	start := !g.following
	g.following = true
	g.mu.Unlock()
	if start {
		g.follow()
	}
}

// claim records in the ledger, under its lock, that this process settles the debts to the session from its own records and its
// conversation's records. A unit ends as outcome unknown when its process is gone. A result that the session does not have is claimed
// for this process, which puts it in the session's queue, and a cost that was not charged is marked charged. A result that was offered
// too often or is too old is claimed as late, so it waits in the queue for the user and is never dropped. Each claim says which notices
// the user has not been given yet.
func (g *delegations) claim(id, conversation string) []claimed {
	var out []claimed
	of := func(r *record) bool { return r.Session == id || conversation != "" && r.Conversation == conversation }
	ends := g.endings(of)
	self := g.a.processKey()
	written := g.change(func(records []*record) []*record {
		out = nil
		for _, r := range records {
			if !of(r) {
				continue
			}
			if r.State == "running" {
				if g.ownerAlive(r) {
					continue
				}
				g.abandoned(r, ends)
			}
			c := claimed{id: r.ID}
			if g.unread(r) {
				c.message, c.title, c.late = r.Message, cmp.Or(r.Title, untitled), late(r)
				c.announce, c.explain = !r.Announced, c.late && !r.Explained
				r.Delivered, r.Claimer, r.Announced = true, self, true
				if c.late {
					r.Explained = true
				} else {
					r.Attempts++
				}
			}
			// What the unit cost beyond what was charged, taken whole, so every part of the cost is charged once however its parts and the
			// claims interleave
			if due := r.Cost - r.Charged; due > 0 {
				r.Charged, c.cost = r.Cost, due
			}
			if c.message != "" || c.cost > 0 {
				out = append(out, c)
			}
		}
		return records
	})
	// What the ledger did not keep as claimed is not taken on, so no other look tells it again
	if !written {
		return nil
	}
	return out
}

// Charges the session of the run and tells it what the claim took on, giving back to the ledger what did not reach it
func (g *delegations) settle(target *run, c claimed) {
	if c.cost > 0 {
		if err := g.a.countSubagents(g.a.ctx, target.sessionID(), c.cost); err != nil {
			log.Warn().Str("delegation", c.id).Err(err).Msg("The cost of a background delegation could not be added to its session")
			g.update(c.id, func(kept *record) { kept.Charged = max(kept.Charged-c.cost, 0) })
		}
	}
	if c.message == "" {
		return
	}
	if err := g.a.deliverOwed(target, c); err != nil {
		log.Warn().Str("delegation", c.id).Err(err).Msg("A background delegation's result could not reach its session")
		// The claim is undone with the notices it counted as given, so the next claim gives them
		g.update(c.id, func(kept *record) {
			kept.Delivered = false
			kept.Announced = kept.Announced && !c.announce
			kept.Explained = kept.Explained && !c.explain
		})
	}
}

// giveBack returns the results of the delegations with these ids to the ledger. This process released their session before reading those
// results, so the process that runs the session next reports them, in the background or when icebath shuts down. It takes only its own
// lock.
func (g *delegations) giveBack(ids []string) {
	if len(ids) == 0 {
		return
	}
	g.mu.Lock()
	g.returned = append(g.returned, ids...)
	g.mu.Unlock()
	g.a.aside(g.returning)
}

// Gives back to the ledger what giveBack holds
func (g *delegations) returning() {
	g.mu.Lock()
	ids := g.returned
	g.returned = nil
	g.mu.Unlock()
	if len(ids) == 0 {
		return
	}
	if !g.change(func(records []*record) []*record {
		for _, r := range records {
			if slices.Contains(ids, r.ID) {
				r.Delivered = false
			}
		}
		return records
	}) {
		g.mu.Lock()
		g.returned = append(g.returned, ids...)
		g.mu.Unlock()
	}
}

// How often the ledger is looked at while a session this process runs waits for a unit another process runs
const ledgerPoll = 2 * time.Second

// Watches the ledger while sessions this process runs wait for units another live process runs: every look reads the ledger again only
// when its file changed, tells each waiting session what came, and ends that session's wait once its units are settled, their process is
// gone (which ends them here as outcome unknown) or this process let the session go. It ends with the last wait, or with the agent. Started
// by wait alone, with following set
func (g *delegations) follow() {
	a := g.a
	started := a.aside(func() {
		ticker := time.NewTicker(ledgerPoll)
		defer ticker.Stop()
		for {
			select {
			case <-a.ctx.Done():
				g.mu.Lock()
				g.following = false
				g.mu.Unlock()
				return
			case <-ticker.C:
			}
			g.mu.Lock()
			waiting := maps.Clone(g.waiting)
			if len(waiting) == 0 {
				g.following = false
				g.mu.Unlock()
				return
			}
			g.mu.Unlock()
			for r, conversation := range waiting {
				if !a.holds(r) {
					g.wait(r, "", false)
					continue
				}
				g.owedIn(r, conversation, "", "")
			}
		}
	})
	if !started {
		g.mu.Lock()
		g.following = false
		g.mu.Unlock()
	}
}

// What a unit whose process is gone ends with: its results, and the message and title its session is told
type ending struct {
	results        []*entry
	message, title string
}

// Endings of the running units of the records the test takes whose process is gone, by id: read before the ledger is locked, as the
// transcripts and the checkout they quote are slow to read
func (g *delegations) endings(of func(r *record) bool) map[string]ending {
	out := map[string]ending{}
	for _, r := range g.read() {
		if r.State == "running" && of(r) && !g.ownerAlive(r) {
			out[r.ID] = endingOf(r, true)
		}
	}
	return out
}

// Marks a unit whose owner died as outcome unknown with the ending worked out for it, under the ledger's lock. One whose process ended
// since the endings were read ends without the transcripts and the checkout quoted
func (g *delegations) abandoned(r *record, ends map[string]ending) {
	end, ok := ends[r.ID]
	if !ok {
		end = endingOf(r, false)
	}
	// Nothing more comes of a unit whose process is gone
	r.State, r.Completed, r.Results, r.Settled = "unknown", time.Now(), end.results, true
	r.Message, r.Title = end.message, end.title
}

// Ending of a unit whose owner died, read from its record without changing it: its recorded children kept and the rest unknown, with, when
// slow reads are allowed, the last lines of each transcript and the state of the checkout it worked in
func endingOf(kept *record, slow bool) ending {
	copied := *kept
	r := &copied
	reason := "Delegation owner exited before recording a terminal result. Outcome unknown."
	var results []*entry
	if len(r.Indexes) > 0 {
		recorded := 0
		for _, index := range r.Indexes {
			i := slices.IndexFunc(r.Results, func(e *entry) bool { return e.TaskIndex == index })
			if i >= 0 {
				results = append(results, r.Results[i])
				recorded++
				continue
			}
			results = append(results, failedEntry(index, "unknown", reason, 0))
		}
		if recorded > 0 {
			reason = fmt.Sprintf("Delegation owner exited before the unit finished. %d/%d child results were recorded and are included below, and the rest are "+
				"unknown.", recorded, len(r.Indexes))
		}
	}
	last := r.State
	r.State, r.Completed, r.Results = "unknown", time.Now(), results
	lines := preamble(r, fmt.Sprintf("[ASYNC DELEGATION BATCH COMPLETE: %s]", r.ID), "A background fan-out unit you dispatched earlier ("+
		strs.Count(len(r.Goals), "subagent")+") ended without its owner recording a result. The known details are below.")
	lines = append(lines, fmt.Sprintf("Last persisted unit status: %s (before owner exit, not current liveness). Unrecorded outcomes remain unknown, so "+
		"inspect evidence before retrying side effects.", last))
	for _, index := range slices.Sorted(maps.Keys(r.Transcripts)) {
		lines = append(lines, fmt.Sprintf("Task index %s transcript (may be incomplete): %s", index, r.Transcripts[index]))
		if !slow {
			continue
		}
		if tail := transcriptTail(r.Transcripts[index]); tail != "" {
			lines = append(lines, fmt.Sprintf("--- last lines of task %s transcript ---", index), tail, "--- end ---")
		}
	}
	if slow {
		if hint := gitHint(r.Cwd); hint != "" {
			lines = append(lines, "Owner working tree at recovery: "+hint)
		}
	}
	lines = append(lines, "--- ERROR ---", reason)
	for _, e := range results {
		lines = append(lines, "", fmt.Sprintf("--- TASK %d/%d  (status=%s) ---", e.TaskIndex+1, len(r.Goals), e.Status))
		if summary := e.summaryText(); summary != "" {
			lines = append(lines, summary)
		} else if e.Error != "" {
			lines = append(lines, "("+e.Error+")")
		}
	}
	return ending{results: results, message: strings.Join(lines, "\n"), title: displayTitle(r, results)}
}

// Last lines of a transcript, bounded in characters, empty when it can't be read
func transcriptTail(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	size, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		return ""
	}
	f.Seek(max(0, size-int64(tailChars)*4), io.SeekStart)
	data, err := io.ReadAll(f)
	if err != nil {
		return ""
	}
	all := strings.Split(strings.ToValidUTF8(string(data), "�"), "\n")
	tail := strings.TrimSpace(strings.Join(all[max(0, len(all)-tailLines):], "\n"))
	if utf8.RuneCountInString(tail) > tailChars {
		tail = "..." + strs.Tail(tail, tailChars)
	}
	return tail
}

// Branch, head and count of uncommitted files of the checkout the unit's owner worked in, empty outside one
func gitHint(cwd string) string {
	if !fsx.IsDir(cwd) {
		return ""
	}
	ctx := context.Background()
	head, ok := git.Output(ctx, cwd, nil, 5*time.Second, "log", "-1", "--format=%h %s")
	if !ok {
		return ""
	}
	branch := "?"
	if b, ok := git.Output(ctx, cwd, nil, 5*time.Second, "rev-parse", "--abbrev-ref", "HEAD"); ok && b != "" {
		branch = b
	}
	dirty := "an unknown number of uncommitted files"
	if status, ok := git.Output(ctx, cwd, nil, 5*time.Second, "status", "--porcelain"); ok {
		dirty = strs.Count(len(git.Lines(status)), "uncommitted file")
	}
	return fmt.Sprintf("%s @ %s (%s) in %s", strings.TrimSpace(branch), strings.TrimSpace(head), dirty, cwd)
}
