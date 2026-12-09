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
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog/log"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/approvals"
	"github.com/nickheyer/icebath/v2/internal/config"
	delegationconfig "github.com/nickheyer/icebath/v2/internal/delegation/config"
	"github.com/nickheyer/icebath/v2/internal/git"
	"github.com/nickheyer/icebath/v2/internal/running"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/workers"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const (
	// tailLines and tailChars are the budget, in lines and characters, of the model's context for the end of a transcript that a recovered
	// unit quotes: the quote is headed "last lines", a cut one starts with "...", and the message gives the transcript's path for the rest
	tailLines = 20
	tailChars = 2000
	// A background unit inside a tool gets at least stallInTool before it is stopped. Then it has stallGrace to end, checked every
	// stallCheck.
	stallInTool = 1200 * time.Second
	stallGrace  = 120 * time.Second
	stallCheck  = 30 * time.Second
)

// closingRefusal is the refusal text for background work in a session that is closing.
const closingRefusal = "This session was closed (exit, /clear or /new): no new background work."

// errPoolFull refuses background work while the number of running units has reached the limit in the settings.
var errPoolFull = errors.New("the background pool is full")

// syncNoAsync, syncAtCapacity and syncRefused explain why a call that asked for the background ran in the turn instead. The other texts
// describe a background call to the model: what runs, how its results arrive, and how to watch and steer the subagents.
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

// delegations tracks the background delegations that this process runs. A call runs as one or more units, each unit runs apart, and its
// session receives the unit's result as a message once the unit ends. The delegation ledger of the session store keeps every unit, so
// after a restart icebath finds the units that an exit cut short, and every process that shares the settings folder claims and settles
// their results through it. A unit that has ended, can produce nothing more and owes its session nothing moves from the ledger to the
// session records in the store (archive), and the store keeps it while the session exists.
type delegations struct {
	a     *Agent
	mu    sync.Mutex
	units map[string]*unit
	// The stall watch runs while units do, and an archive pass runs, with another asked for after it
	watching             bool
	archiving, rearchive bool
	// waiting lists the sessions that this process runs and that wait for a unit in another live process, by run, with each session's
	// conversation. following reports whether the ledger watch runs, which happens only while a session waits
	waiting   map[*run]string
	following bool
	// Results that this process claimed for a session that it released before the session read them. returning gives them back to the
	// ledger
	returned []string
	// streams holds, for each run whose turn runs as a worker execution, the stream of that execution while it lives. A unit that the
	// turn dispatches writes its row through that stream until the execution ends, and through the ledger's owner verbs after
	streams map[*run]workers.Producer
}

// unit is the set of subagents that one call, or one group in a call, started in the background. They report together.
type unit struct {
	id     string
	b      *batch
	r      *record
	cancel context.CancelFunc
	// profile is the profile whose ledger has the unit's row, which a rename of the profile moves, under the delegations' lock. stream is
	// the stream of the execution that dispatched the unit, nil when the ledger's owner verbs wrote the dispatch
	profile string
	stream  workers.Producer
	// seen is the progress its subagents last showed, and idle is how long this process ran since that progress changed, never counting a
	// pause. Once they were stopped for going quiet, quiet is how long they had been quiet then, and stopped is how long this process ran
	// since. Only the stall watch reads and writes these
	seen     []fingerprint
	idle     time.Duration
	stalling bool
	stopped  time.Duration
	quiet    time.Duration
	// ended ends the unit once: either its subagents return or the stall watch gives up on them
	ended sync.Once
}

// newDelegations returns an empty background delegation set for the agent.
func newDelegations(a *Agent) *delegations {
	return &delegations{a: a, units: map[string]*unit{}, waiting: map[*run]string{}, streams: map[*run]workers.Producer{}}
}

// record is one background unit as the agent reads it from its ledger row: the columns of the row, its task, the facts in its record
// and the results, message and title in its result. Its JSON form is what the session records in the store keep once the unit moved
// there (archive).
type record struct {
	ID      string `json:"delegation_id"`
	Session string `json:"parent_session_id"`
	Profile string `json:"profile"`
	// Goals, Indexes, Context, Role and Model are the task of the unit
	Goals   []string `json:"goals"`
	Indexes []int    `json:"task_indexes"`
	Context string   `json:"context,omitempty"`
	Role    string   `json:"role"`
	Model   string   `json:"model,omitempty"`
	facts
	// running while the unit runs, then completed, error or unknown
	State      string    `json:"state"`
	Dispatched time.Time `json:"dispatched_at"`
	Completed  time.Time `json:"completed_at,omitzero"`
	// Owner is the process key of the process that runs the unit. The lock on the running record of that process shows whether it still
	// runs
	Owner   string   `json:"owner"`
	Results []*entry `json:"results,omitempty"`
	// Message and Title are the text that the session receives when the unit ends, with secrets masked
	Message string `json:"message,omitempty"`
	Title   string `json:"title,omitempty"`
	// Read says that the session's transcript has the result, or that the result was only for the unit's starter: the ledger delivered
	// it. Delivered says that, or that a process holds the result in a session's queue, and Claimer is the key of that process. Attempts
	// counts the claims of the result
	Read      bool   `json:"read,omitempty"`
	Delivered bool   `json:"delivered,omitempty"`
	Claimer   string `json:"claimed_by,omitempty"`
	Attempts  int    `json:"delivery_attempts,omitempty"`
	// delivery and claim are the delivery state and the claim token of the row, key, window and origin its session key, window session
	// and origin session, execution the worker execution that dispatched it, and updated the time a revision of the row compares
	delivery                              authority.DeliveryState
	claim, key, window, origin, execution string
	updated                               time.Time
}

// facts are what icebath keeps about a unit beyond the delivery protocol, stored as the record of its ledger row.
type facts struct {
	// Conversation is the parent session's conversation, so the unit's end reaches whichever session continues that conversation after any
	// number of compressions
	Conversation string            `json:"conversation_id,omitempty"`
	Group        *string           `json:"group,omitempty"`
	Transcripts  map[string]string `json:"task_transcripts,omitempty"`
	Cwd          string            `json:"owner_cwd,omitempty"`
	// By is the starter when the agent did not start the unit, for example the extension foo. Subagents lists the subagent id for each task
	By        string   `json:"started_by,omitempty"`
	Subagents []string `json:"subagent_ids,omitempty"`
	// Placed is the key of the process that put a result whose delivery the ledger dropped into a session's queue, where it waits for the
	// user as a late result
	Placed string `json:"placed_by,omitempty"`
	// Announced says that the user was shown the result's title, and Explained that they were shown the notice about a late result waiting
	// in the queue. The session stores both notices, so each is given one time
	Announced bool `json:"announced,omitempty"`
	Explained bool `json:"explained,omitempty"`
	// Cost is the total cost of the subagents, and Charged is the amount charged to the dispatching session so far. Settled reports whether
	// the unit can produce nothing more: its goroutine counted its cost, or its process is gone
	Cost    float64 `json:"cost_usd,omitempty"`
	Charged float64 `json:"cost_charged_usd,omitempty"`
	Settled bool    `json:"settled,omitempty"`
}

// recordOf returns the unit of a ledger row. The task, the result and the record of the row are read into the unit through their JSON
// form, and the columns are set after, so a stored key never stands in for a column.
func recordOf(row authority.Delegation) *record {
	r := &record{}
	parts := []any{row.Task, row.Result}
	if row.Record != nil {
		parts = append(parts, row.Record)
	}
	for _, part := range parts {
		if part == nil {
			continue
		}
		data, err := json.Marshal(part)
		if err == nil {
			err = json.Unmarshal(data, r)
		}
		if err != nil {
			log.Debug().Str("delegation", row.ID).Err(err).Msg("Part of a background delegation's ledger row could not be read")
		}
	}
	r.ID, r.Session, r.Profile, r.State, r.Owner = row.ID, row.Parent, row.Profile, string(row.State), row.Owner
	r.Dispatched, r.Completed, r.Attempts = row.Dispatched, row.Completed, row.Attempts
	r.delivery, r.claim, r.key, r.window, r.origin = row.Delivery, row.Claim, row.SessionKey, row.UISession, row.OriginSession
	r.execution, r.updated = row.Execution, row.Updated
	r.Read = row.Delivery == authority.DeliveryDelivered
	r.Claimer = r.Placed
	if key, ok := authority.HolderProcess(row.Claim); ok {
		r.Claimer = key
	}
	r.Delivered = r.Read || r.Claimer != "" || row.Claim != ""
	return r
}

// task returns the task of the unit in the keys of authority.DelegationTaskKeys, the task of its ledger row.
func (r *record) task() map[string]any {
	return map[string]any{"goals": slices.Clone(r.Goals), "task_indexes": slices.Clone(r.Indexes), "context": r.Context, "role": r.Role,
		"model": r.Model, "is_batch": len(r.Goals) > 1}
}

// event returns the completion event of the unit in the keys of authority.DelegationEventKeys: the route of its row, its task, its
// status and times, and the results of its tasks.
func (r *record) event(results []*entry, total float64) map[string]any {
	event := map[string]any{"type": workers.CompletionEventType, "delegation_id": r.ID, "status": r.State, "session_key": r.key,
		"parent_session_id": r.Session, "origin_ui_session_id": r.window, "origin_session_id": r.origin, "goals": r.Goals,
		"task_indexes": r.Indexes, "context": r.Context, "role": r.Role, "model": r.Model, "is_batch": len(r.Goals) > 1,
		"dispatched_at": unixSeconds(r.Dispatched), "completed_at": unixSeconds(r.Completed), "total_duration_seconds": total,
		"results": results}
	if r.Group != nil {
		event["group"] = *r.Group
	}
	return event
}

// result returns the result document of the ended unit: its status, the results of its tasks, and the message and title its session
// receives.
func (r *record) result(results []*entry) map[string]any {
	return map[string]any{"status": r.State, "results": results, "message": r.Message, "title": r.Title}
}

// unixSeconds returns the time in seconds since the Unix epoch, the form the ledger's payloads carry, and zero for the zero time.
func unixSeconds(t time.Time) float64 {
	if t.IsZero() {
		return 0
	}
	return float64(t.UnixNano()) / float64(time.Second)
}

// jsonObject returns the JSON object that v encodes to, its numbers keeping the text they were written with.
func jsonObject(v any) (*jsonx.Object, error) {
	data, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	decoded, err := jsonx.Decode(data)
	if err != nil {
		return nil, err
	}
	object, ok := decoded.(*jsonx.Object)
	if !ok {
		return nil, errors.New("the value is not a JSON object")
	}
	return object, nil
}

// jsonMap returns the keys and values of the JSON object that v encodes to, the form the payloads of the receipt stream take.
func jsonMap(v any) (map[string]any, error) {
	object, err := jsonObject(v)
	if err != nil {
		return nil, err
	}
	out := make(map[string]any, object.Len())
	for _, key := range object.Keys() {
		out[key] = object.Value(key)
	}
	return out, nil
}

// ledger returns the delegation ledger of the session store, and false while the store can't be opened.
func (g *delegations) ledger() (authority.Coordination, bool) {
	store, err := g.a.store()
	if err != nil {
		return nil, false
	}
	return store.Coordination(), true
}

// background returns the context of the ledger's reads and writes. The agent's close does not end it, so what a closing process settles
// still lands, and the store bounds each wait by authority.LedgerPatience.
func (g *delegations) background() context.Context {
	return context.WithoutCancel(g.a.ctx)
}

// rows returns the units in the profile's ledger, by dispatch time. A failed read is logged and returns none.
func (g *delegations) rows(c authority.Coordination, profile string) []*record {
	rows, err := c.Delegations(g.background(), profile)
	if err != nil {
		log.Warn().Str("profile", profile).Err(err).Msg("The background delegation ledger could not be read")
		return nil
	}
	out := make([]*record, len(rows))
	for i, row := range rows {
		out[i] = recordOf(row)
	}
	return out
}

// read returns the units in the ledger of every profile, for read-only use. A failed read is logged and returns what was read.
func (g *delegations) read() []*record {
	c, ok := g.ledger()
	if !ok {
		return nil
	}
	profiles, err := c.DelegationProfiles(g.background())
	if err != nil {
		log.Warn().Err(err).Msg("The profiles of the background delegation ledger could not be read")
		return nil
	}
	var out []*record
	for _, profile := range profiles {
		out = append(out, g.rows(c, profile)...)
	}
	return out
}

// profileOf returns the profile whose ledger has the unit with the id: the unit's own while this process runs it, and otherwise the
// profile whose ledger has a row with the id. It returns an empty profile when no ledger has the id, and an error when the ledger could
// not be read.
func (g *delegations) profileOf(c authority.Coordination, id string) (string, error) {
	g.mu.Lock()
	u := g.units[id]
	profile := ""
	if u != nil {
		profile = u.profile
	}
	g.mu.Unlock()
	if profile != "" {
		return profile, nil
	}
	ctx := g.background()
	profiles, err := c.DelegationProfiles(ctx)
	if err != nil {
		return "", err
	}
	for _, each := range profiles {
		row, err := c.Delegation(ctx, each, id)
		if err != nil {
			return "", err
		}
		if row != nil {
			return each, nil
		}
	}
	return "", nil
}

// update applies edit to the facts of the unit with the id and writes them while the row did not change since it was read, reading it
// again when it did, and reports whether the change was written. Only the facts are written: the columns, the task and the result of
// the row move through the ledger's own verbs.
func (g *delegations) update(id string, edit func(r *record)) bool {
	c, ok := g.ledger()
	if !ok {
		return false
	}
	profile, err := g.profileOf(c, id)
	if err != nil {
		log.Warn().Str("delegation", id).Err(err).Msg("The background delegation ledger could not be read")
		return false
	}
	if profile == "" {
		return false
	}
	written, err := g.reviseIn(c, profile, id, func(r *record) bool {
		edit(r)
		return true
	})
	return written && err == nil
}

// reviseIn applies edit to the facts of the unit with the id in the profile's ledger and writes them while the row has the updated time
// of the read that edit saw, reading the row again until a write lands. edit reports whether it changed anything to write, and the
// facts are not written when it did not. It reports whether a write landed, false for a row that is gone, and returns the failure of a
// read or write, which it logs. Every ledger write moves the updated time, so the loop ends.
func (g *delegations) reviseIn(c authority.Coordination, profile, id string, edit func(r *record) bool) (bool, error) {
	ctx := g.background()
	for {
		row, err := c.Delegation(ctx, profile, id)
		if err != nil {
			log.Warn().Str("delegation", id).Err(err).Msg("A background delegation could not be read from the ledger")
			return false, err
		}
		if row == nil {
			return false, nil
		}
		r := recordOf(*row)
		if !edit(r) {
			return false, nil
		}
		object, err := jsonObject(r.facts)
		if err == nil {
			var written bool
			if written, err = c.ReviseDelegation(ctx, profile, id, object, row.Updated); err == nil && written {
				return true, nil
			}
		}
		if err != nil {
			log.Warn().Str("delegation", id).Err(err).Msg("A background delegation could not be written to the ledger")
			return false, err
		}
	}
}

// executing hands over the stream of the worker execution that runs the run's turn once the stream opened, and nil once that execution
// ended. While it is set, a unit that the turn dispatches writes its dispatch, its finished subagents and its end through that stream.
func (g *delegations) executing(r *run, stream workers.Producer) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if stream == nil {
		delete(g.streams, r)
		return
	}
	g.streams[r] = stream
}

// writer returns where the row of the unit with the id is written: the stream that dispatched the unit while the execution of that
// stream still runs the parent's turn, nil once it ended or when the ledger's owner verbs wrote the dispatch, and the profile whose
// ledger has the row.
func (g *delegations) writer(c authority.Coordination, id string) (workers.Producer, string) {
	g.mu.Lock()
	u := g.units[id]
	var stream workers.Producer
	profile := ""
	if u != nil {
		profile = u.profile
		if u.stream != nil && g.streams[u.b.parent] == u.stream {
			stream = u.stream
		}
	}
	g.mu.Unlock()
	if profile == "" {
		var err error
		if profile, err = g.profileOf(c, id); err != nil {
			log.Warn().Str("delegation", id).Err(err).Msg("The background delegation ledger could not be read")
		}
	}
	return stream, profile
}

// rename lists the units of the profile old that this process runs under the profile renamed, whose ledger the rename moved their rows
// to.
func (g *delegations) rename(old, renamed string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, u := range g.units {
		if u.profile == old {
			u.profile = renamed
		}
	}
}

// archived reports whether the record is finished and owes nothing, so it belongs in its session's records in the store (archive): its
// unit ended, its cost is counted or its process is gone, its session has its result or the result was only for the unit's starter, and
// its cost was charged.
func (g *delegations) archived(r *record) bool {
	return r.State != "running" && (r.Settled || !g.ownerAlive(r)) && (r.Read || r.Message == "") && r.Cost <= r.Charged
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

// archive moves every record that can produce nothing more (archived) from the ledger to the store, under the session that started its
// unit, so the ledger keeps only the work that runs or owes its session something. The records stay listed and reachable from their
// session for as long as it exists (failed, Subagent), read only when someone asks, and go when it is deleted. A record with a deleted
// session goes too. A record leaves the ledger only while its row did not change since it was read, so a row that moved is kept again on
// the next pass with what it then says.
func (g *delegations) archive() {
	store, err := g.a.store()
	if err != nil {
		return
	}
	c := store.Coordination()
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
			if _, err := c.ForgetDelegation(g.background(), r.Profile, r.ID, r.updated); err != nil {
				log.Debug().Str("delegation", r.ID).Err(err).Msg("A finished background delegation could not leave the ledger")
			}
		default:
			log.Debug().Str("delegation", r.ID).Err(err).Msg("A finished background delegation could not be kept with its session")
		}
	}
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

// live counts the background units that run now, with every unit in a batch counted separately.
func (g *delegations) live() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.units)
}

// liveFor counts the background units that run now for the session's delegations.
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

// recordChild writes one finished subagent result to the partial result of the background unit's row, in place of an earlier result of
// its task, so a crash loses only the subagents that did not finish. It goes through the stream that dispatched the unit while that
// execution still runs the parent's turn, and through the ledger's owner verbs otherwise or when the stream did not take the write.
func (g *delegations) recordChild(b *batch, e *entry, honour bool) {
	if honour || b.unit == "" {
		return
	}
	c, ok := g.ledger()
	if !ok {
		return
	}
	finished, err := jsonObject(forcedCopy(b.cfg, e))
	if err != nil {
		log.Warn().Str("delegation", b.unit).Err(err).Msg("A finished subagent of a background delegation could not be recorded")
		return
	}
	stream, profile := g.writer(c, b.unit)
	ctx := g.background()
	if stream != nil {
		sent, err := jsonMap(finished)
		if err == nil {
			if err = workers.RecordDelegationChild(ctx, stream, workers.ChildEntry{ID: b.unit, Entry: sent}); err == nil {
				return
			}
		}
		log.Debug().Str("delegation", b.unit).Err(err).Msg("The stream of the turn did not take a finished subagent, so the ledger records it")
	}
	if err := c.RecordUnitChild(ctx, cmp.Or(profile, b.cfg.Profile()), b.unit, finished); err != nil {
		log.Warn().Str("delegation", b.unit).Err(err).Msg("A finished subagent of a background delegation could not be recorded")
	}
}

// forcedCopy returns a copy of the entry with the summary in its stored form and secrets always masked.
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

// taskFailed sends the session an early notice when one subagent fails while its sibling subagents in the unit still run and this process
// runs the session. The unit's end reports the failure in any case.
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

// split divides a background call into units: one per group and one per ungrouped task when each unit reports on its own, and otherwise
// one unit for the whole call.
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

// laterResults reports whether a session can learn about a unit after its turn ends: something can reach the session later, and the
// session is not on a surface whose sessions the ledger refuses to dispatch from, a one-shot run or a scheduled job
// (workers.UndeliveredSurfaces). A quiet unit, with a result only for its starter, needs none of that.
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
	return err == nil && workers.Dispatches(surfaceOf(session))
}

// dispatch runs a background call. Each unit runs on its own goroutine, and the session learns about each unit when that unit ends. The
// call runs in the turn instead when the session cannot learn about the call later or the background refuses more work.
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

// inline runs the call in the turn and notes why it did not go to the background.
func (a *Agent) inline(ctx context.Context, b *batch, note string) string {
	result := a.execute(ctx, b, true)
	result.Note = note
	return tools.JSON(result)
}

// dispatchedPayload returns the tool result for a background call that the model dispatched: what runs, in which units, and how to follow
// and steer the call.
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

// start writes the unit's row to the ledger and starts the unit in the background, unless the pool is full or the session is closing.
func (g *delegations) start(b *batch) error {
	a := b.a
	r := &record{ID: b.unit, Session: b.parent.sessionID(), Profile: b.cfg.Profile(), Context: b.context, Role: b.role,
		State: string(authority.DelegationRunning), Dispatched: time.Now(), Owner: a.processKey(),
		facts: facts{By: b.by, Transcripts: map[string]string{}, Cwd: a.workspace(b.parent, b.cfg, b.call.Env.Cwd)}}
	r.origin = r.Session
	if b.grouped {
		r.Group = &b.group
	}
	if store, err := a.store(); err == nil {
		if session, err := store.Get(a.ctx, r.Session); err == nil {
			r.Conversation, r.key = session.GetConversationId(), session.GetPeer().GetSessionKey()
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
	// The row is in the ledger before the unit can be seen, so whatever ends the unit finds the row there. A refused unit takes its row out
	// again. A unit whose row could not be written runs in the turn because its session could never learn about the unit
	stream, err := g.dispatchRow(b.parent, r)
	if err != nil {
		return err
	}
	refused := func(err error) error {
		g.withdraw(r, stream)
		return err
	}
	limit := maxChildren(b.cfg)
	ctx, cancel := context.WithCancel(a.ctx)
	u := &unit{id: b.unit, b: b, r: r, cancel: cancel, profile: r.Profile, stream: stream}
	// A session closed while its turn dispatched cannot start new background work. The test and the start run under the agent's lock.
	// Releasing a run (closeIdle, close) takes the same lock, so the run is never released between them for lack of work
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
	var leases []*approvals.Lease
	for _, c := range b.children {
		if c != nil {
			c.lease = a.approvals.Acquire(b.parent.sessionID())
			leases = append(leases, c.lease)
		}
	}
	go func() {
		defer func() {
			for _, l := range leases {
				l.Release()
			}
		}()
		defer a.working.Done()
		defer cancel()
		result := a.execute(ctx, b, false)
		// The unit counts among the session's live work until the session learns about its end, so the session is not released in between
		u.ended.Do(func() {
			g.finish(b, r, result)
			g.mu.Lock()
			delete(g.units, b.unit)
			g.mu.Unlock()
		})
		// When the stall watch ended the unit first, the unit counts its cost only now. This process charges a session it runs at once,
		// another process charges its session when it sees the ledger change, and a session without a running process is charged when a
		// process takes it up
		if a.holds(b.parent) {
			g.pending(b.parent)
		}
		g.tidy()
	}()
	g.watch()
	g.tidy()
	return nil
}

// dispatchRow writes the running unit to the ledger. While an execution runs the parent's turn, the dispatch goes through its stream and
// the unit's facts follow through the ledger's owner verbs; otherwise, or when the stream did not take the dispatch, the owner verbs
// write the whole row. It returns the stream that took the dispatch, nil for the owner verbs, and an error when no row was written. The
// prune that bounds the profile's finished history follows every dispatch.
func (g *delegations) dispatchRow(parent *run, r *record) (workers.Producer, error) {
	c, ok := g.ledger()
	if !ok {
		return nil, errors.New("the session store could not be opened")
	}
	ctx := g.background()
	defer func() {
		if err := c.PruneDelegations(ctx, r.Profile); err != nil {
			log.Debug().Str("profile", r.Profile).Err(err).Msg("The finished background delegations could not be pruned")
		}
	}()
	written := errors.New("the background delegation ledger could not be written")
	g.mu.Lock()
	stream := g.streams[parent]
	g.mu.Unlock()
	if stream != nil {
		err := workers.DispatchDelegation(ctx, stream, workers.Dispatch{ID: r.ID, Task: r.task(), Dispatched: unixSeconds(r.Dispatched), Key: r.key,
			Parent: r.Session, OriginUI: r.window, Origin: r.origin})
		if err == nil {
			added, err := g.reviseIn(c, r.Profile, r.ID, func(kept *record) bool {
				kept.facts = r.facts
				return true
			})
			if err == nil && added {
				return stream, nil
			}
			g.withdraw(r, stream)
			return nil, written
		}
		log.Debug().Str("delegation", r.ID).Err(err).Msg("The stream of the turn did not take a background dispatch, so the ledger records it")
	}
	stored, err := jsonObject(r.facts)
	if err == nil {
		err = c.DispatchDelegation(ctx, r.Profile, authority.DelegationDispatch{ID: r.ID, SessionKey: r.key, UISession: r.window, Parent: r.Session,
			OriginSession: r.origin, Dispatched: r.Dispatched, Owner: r.Owner, Task: r.task(), Record: stored})
	}
	if err != nil {
		log.Warn().Str("delegation", r.ID).Err(err).Msg("A background delegation could not be written to the ledger")
		return nil, written
	}
	return nil, nil
}

// withdraw takes the row of a unit that never started out of the ledger: through the stream that dispatched it while that still takes
// the write, and through the ledger's owner verbs otherwise.
func (g *delegations) withdraw(r *record, stream workers.Producer) {
	ctx := g.background()
	if stream != nil {
		err := workers.WithdrawDelegation(ctx, stream, r.ID)
		if err == nil {
			return
		}
		log.Debug().Str("delegation", r.ID).Err(err).Msg("The stream of the turn did not take back a background dispatch, so the ledger deletes it")
	}
	if c, ok := g.ledger(); ok {
		if err := c.DeleteDelegation(ctx, r.Profile, r.ID); err != nil {
			log.Warn().Str("delegation", r.ID).Err(err).Msg("A background delegation that never started could not leave the ledger")
		}
	}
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

// stalled ends a unit when its subagents did not return within the grace after they were stopped for going quiet, and reports each
// subagent as stalled.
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

// stalledText returns the message about a task with a subagent that stopped responding: which task, how long it was quiet, and what to do.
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

// finish writes the unit's end to the ledger and tells its session. The ledger keeps the message, so the session can receive it after a
// restart when this delivery fails.
func (g *delegations) finish(b *batch, r *record, result *combined) {
	state := authority.DelegationError
	if len(result.Results) == 0 || slices.ContainsFunc(result.Results, func(e *entry) bool { return done(e.Status) }) {
		state = authority.DelegationCompleted
	}
	r.State, r.Completed = string(state), time.Now()
	message := g.a.batchMessage(b.cfg, r, result.Results, result.TotalDuration)
	title := displayTitle(r, result.Results)
	forced := make([]*entry, len(result.Results))
	for i, e := range result.Results {
		forced[i] = forcedCopy(b.cfg, e)
	}
	stored := g.a.batchMessage(b.cfg, &record{ID: r.ID, Goals: r.Goals, Indexes: r.Indexes, Context: r.Context, Role: r.Role, Model: r.Model,
		facts: facts{Group: r.Group}, Dispatched: r.Dispatched, Completed: r.Completed}, forced, result.TotalDuration)
	ended := *r
	ended.Message, ended.Title = childText(b.cfg, stored, true), title
	// A unit's starter reads a quiet unit's result from its row (Subagent), and the session does not get it, so its delivery is recorded
	// as done and never offered
	delivery := authority.DeliveryPending
	if b.quiet {
		delivery = authority.DeliveryDelivered
	}
	g.complete(&ended, forced, result.TotalDuration, delivery)
	// A session that this process runs learns about the end through its run and receives the result built here. A session that this
	// process released learns about the end from the process that takes the session up next
	if g.a.holds(b.parent) {
		g.owed(b.parent, r.ID, message)
	}
}

// complete writes the end of the unit to its ledger row in one write: its state and completion time, the completion event, and the
// result with the message and title its session receives. It goes through the stream that dispatched the unit while that execution still
// runs the parent's turn, and through the ledger's owner verbs otherwise or when the stream did not take the write.
func (g *delegations) complete(r *record, results []*entry, total float64, delivery authority.DeliveryState) {
	c, ok := g.ledger()
	if !ok {
		log.Warn().Str("delegation", r.ID).Msg("The end of a background delegation could not reach the ledger because the session store is closed")
		return
	}
	event, err := jsonMap(r.event(results, total))
	var result map[string]any
	if err == nil {
		result, err = jsonMap(r.result(results))
	}
	if err != nil {
		log.Warn().Str("delegation", r.ID).Err(err).Msg("The end of a background delegation could not be written to the ledger")
		return
	}
	stream, profile := g.writer(c, r.ID)
	ctx := g.background()
	if stream != nil {
		err := workers.CompleteDelegation(ctx, stream, workers.Completion{Event: event, Result: result, Delivery: delivery})
		if err == nil {
			return
		}
		log.Debug().Str("delegation", r.ID).Err(err).Msg("The stream of the turn did not take the end of a background delegation, so the ledger records it")
	}
	err = c.CompleteDelegation(ctx, cmp.Or(profile, r.Profile), authority.DelegationCompletion{ID: r.ID, State: authority.DelegationState(r.State),
		Completed: r.Completed, Event: event, Result: result, Delivery: delivery})
	if err != nil {
		log.Warn().Str("delegation", r.ID).Err(err).Msg("The end of a background delegation could not be written to the ledger")
	}
}

// batchMessage builds the message that brings a finished unit back into its session: what was dispatched and when, then each subagent's
// result in task order.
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

// preamble returns the opening lines of every delegation message: its title and intro, when it was dispatched, the context given, and its
// role and model.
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

// displayTitle returns the short title that windows show for a finished unit.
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

// stop stops the session's background units when the session closes, /stop ends them or icebath exits, and returns how many it stopped.
// An empty session id stops every unit.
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
	var rows []*record
	if c, ok := g.ledger(); ok {
		rows = g.rows(c, cfg.Profile())
	}
	for _, r := range rows {
		if r.State == string(authority.DelegationRunning) {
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

// ownerAlive reports whether the process that runs the record's unit still runs: this process, or a process with a held lock on its
// running record. The owner is a process key, or a holder whose process key LeaseHolder put first.
func (g *delegations) ownerAlive(r *record) bool {
	owner := r.Owner
	if key, ok := authority.HolderProcess(owner); ok {
		owner = key
	}
	if owner == "" {
		return false
	}
	return owner == g.a.processKey() || running.Live(g.a.config.Dir(), owner)
}

// recover runs when the server starts. A unit that was still running when its process ended is marked outcome unknown, with its
// recorded results (abandon), and a result older than the replay limit stops starting a reply on its own. Every session that is owed a
// cost, or a result that starts a reply on its own, is taken up so it gets them: the conversation's newest session, unless another live
// process runs that session and gives them itself. A late result waits for the user to open its session (claim). A deleted session's
// records are settled, and every record that owes nothing moves to the store (archive).
func (g *delegations) recover(ctx context.Context) {
	defer g.tidy()
	c, ok := g.ledger()
	if !ok {
		return
	}
	profiles, err := c.DelegationProfiles(g.background())
	if err != nil {
		log.Warn().Err(err).Msg("The profiles of the background delegation ledger could not be read")
		return
	}
	var records []*record
	for _, profile := range profiles {
		g.abandon(c, profile, func(*record) bool { return true })
		// The ledger drops the delivery of a pending result past authority.DelegationReplayMaxAge, so the result waits in its session's
		// queue as a late one instead of starting a reply nobody waits on
		if _, err := c.TakeReplayable(g.background(), profile); err != nil {
			log.Debug().Str("profile", profile).Err(err).Msg("The background results to offer again could not be read")
		}
		records = append(records, g.rows(c, profile)...)
	}
	// A profile whose ledger has no rows still holds the running subagent records of its calls that ran in the turn, which the same
	// recovery finishes when their process is gone
	for _, profile := range g.a.config.Profiles() {
		if !slices.Contains(profiles, profile) {
			g.abandon(c, profile, func(*record) bool { return true })
		}
	}
	// owed lists the sessions to take up. waiting lists the sessions with only a late result, which are looked up so that a deleted
	// session's records are settled
	var owed, waiting []string
	for _, r := range records {
		if r.State == string(authority.DelegationRunning) {
			continue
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
			g.forsake(c, records, id)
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

// ending is how a unit ends after its process is gone: its results, and the message and title that its session receives.
type ending struct {
	results        []*entry
	message, title string
}

// forsake settles the finished units of a deleted session among the records: their results can reach no one, so each is marked
// delivered and its cost charged.
func (g *delegations) forsake(c authority.Coordination, records []*record, session string) {
	for _, r := range records {
		if r.Session != session || r.State == string(authority.DelegationRunning) {
			continue
		}
		if _, err := c.MarkDelivered(g.background(), r.Profile, r.ID); err != nil {
			log.Warn().Str("delegation", r.ID).Err(err).Msg("The result of a deleted session's background delegation could not be settled")
		}
		g.reviseIn(c, r.Profile, r.ID, func(kept *record) bool {
			if kept.Charged >= kept.Cost {
				return false
			}
			kept.Charged = kept.Cost
			return true
		})
	}
}

// abandon settles, through the ledger's recovery verb, every running unit in the profile's ledger that the test accepts and whose process
// is gone, also on the watch's tick (follow): the unit ends as outcome unknown with the results its finished subagents recorded, the last
// lines of each transcript and the state of its checkout, and its result is pending for its session. The recovery writes a row only while
// it is still the row read here, so a unit that another process settled first, or whose owner wrote since, stays as it is. The slow reads
// of the transcripts and the checkout run before the write. It returns how many units it settled.
func (g *delegations) abandon(c authority.Coordination, profile string, of func(r *record) bool) int {
	ctx := g.background()
	rows, err := c.InflightDelegations(ctx, profile)
	if err != nil {
		log.Warn().Str("profile", profile).Err(err).Msg("The running background delegations could not be read")
		return 0
	}
	// The running and claimed subagent records of processes that are gone are finished in the same write, read and built before it with
	// their git reads first, and the subagents a parent can continue are named in the ending of their unit
	subagents := g.a.recoveredSubagents(ctx, profile)
	var recoveries []authority.DelegationRecovery
	for _, row := range rows {
		r := recordOf(row)
		if !of(r) || g.ownerAlive(r) {
			continue
		}
		end := endingOf(r, true)
		continuable := g.a.continuableOf(ctx, profile, r.ID, subagents)
		if len(continuable) > 0 {
			end.message += "\n" + continueNote
		}
		ended := *r
		ended.State, ended.Completed, ended.Message, ended.Title = string(authority.DelegationUnknown), time.Now(), end.message, end.title
		described := ended.event(end.results, 0)
		described["last_known_status"], described["task_transcripts"] = r.State, r.Transcripts
		if len(continuable) > 0 {
			described["resumable_subagent_ids"] = continuable
		}
		event, err := jsonMap(described)
		var result map[string]any
		if err == nil {
			result, err = jsonMap(ended.result(end.results))
		}
		if err == nil && len(continuable) > 0 {
			result["resumable_subagent_ids"] = continuable
		}
		if err != nil {
			log.Warn().Str("delegation", r.ID).Err(err).Msg("The ending of a background delegation whose process is gone could not be built")
			continue
		}
		recoveries = append(recoveries, authority.DelegationRecovery{ID: r.ID, ExpectedState: row.State, ExpectedUpdated: row.Updated,
			Completed: ended.Completed, Event: event, Result: result, Delivery: authority.DeliveryPending})
	}
	if len(recoveries) == 0 && len(subagents) == 0 {
		return 0
	}
	limits := g.a.subagentLimits(profile)
	settled, err := c.RecoverDelegations(ctx, profile, recoveries, subagentRecoveries(subagents), &limits)
	if err != nil {
		log.Warn().Str("profile", profile).Err(err).Msg("The background delegations of a process that is gone could not be settled")
		return 0
	}
	return settled
}

// endingOf works out the ending for a unit with a dead owner from its record, without changing the record. It keeps the recorded children
// and marks the rest unknown. When slow reads are allowed, the ending also quotes the last lines of each transcript and the state of the
// unit's checkout.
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

// transcriptTail returns the last lines of a transcript, bounded in characters, or an empty string when the transcript cannot be read.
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

// gitHint returns the branch, head and uncommitted file count for the checkout where the unit's owner worked, or an empty string outside
// a checkout.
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
