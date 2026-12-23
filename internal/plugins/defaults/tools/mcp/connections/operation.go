package connections

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/mcp"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Lifetime is how long an operation stays open. It matches how long a connect link lives, so a slow authorization settles connected,
// not failed.
const Lifetime = 600 * time.Second

// ErrSettled reports a write to an operation whose result is already frozen. Callers racing the user's Continue drop the write.
var ErrSettled = errors.New("The connection operation has already finished.")

// IllegalTransition reports a move the contract does not allow, or a move of a target the operation does not have.
type IllegalTransition struct {
	Target string
	Kind   Kind
	From   State
	To     State
	Actor  Actor
}

func (e *IllegalTransition) Error() string {
	if e.Kind == "" {
		return fmt.Sprintf("The connection operation has no target named %s.", e.Target)
	}
	return fmt.Sprintf("The %s target %s cannot move from %s to %s by %s.", e.Kind, e.Target, e.From, e.To, e.Actor)
}

// Launch describes what an MCP row will run or contact, scrubbed for display before the user consents.
type Launch struct {
	// "remote" for a URL, "stdio" for a command line.
	Kind   string
	Target string
	// Names of the env vars a stdio entry adds, never their values.
	Env []string
	Cwd string
}

// Target is one thing an operation connects.
type Target struct {
	Name         string
	Kind         Kind
	Action       string
	State        State
	Detail       string
	Instructions string
	ConnectURL   string
	// Credentials the install still needs, each of which the user gives before the row can be approved.
	Required []mcp.EnvSpec
	// Install step of an initiated catalog row.
	Phase string
	// What an MCP row will run or contact.
	Launch *Launch
	// Sign-in flow behind ConnectURL, for handing over a pasted redirect.
	Signin string
	// Tool names a connected MCP target offers, and why discovery failed after it was authorized.
	Tools          []string
	DiscoveryError string
}

// Resolved reports whether the target needs nothing more from the user.
func (t *Target) Resolved() bool { return Resolves(t.Kind, t.State) }

func (t *Target) clone() *Target {
	c := *t
	c.Required, c.Tools = slices.Clone(t.Required), slices.Clone(t.Tools)
	if t.Launch != nil {
		launch := *t.Launch
		launch.Env = slices.Clone(t.Launch.Env)
		c.Launch = &launch
	}
	return &c
}

// Change is one move of one target. A refresh that changes text without a state change has From equal to To.
type Change struct {
	Target string
	From   State
	To     State
	Actor  Actor
	Detail string
}

// Display holds what a display operation shows and how the user answered it.
type Display struct {
	// Server names the prompt suggests first.
	Suggested []string
	// Words the user typed instead of answering the prompt.
	Said string
}

// Operation is one manage_connections call the backend owns until it settles.
type Operation struct {
	ID       string
	Session  string
	Profile  string
	ToolCall string
	Action   string
	Created  time.Time
	Deadline time.Time
	// When and why the operation settled, zero while it is open.
	SettledAt time.Time
	Settled   Settle
	// Monotonic write counter. Every frame carries the seq of the snapshot it was built from, so a renderer that keeps the highest seq
	// can drop a frame that arrives after a newer one.
	Seq     int
	Targets []*Target
	// Set on a display operation, which has no targets.
	Display *Display
	// The move that produced a published frame, nil on snapshots and on the settlement frame.
	Change *Change
	// Listed is set on the mark a watch sends after the operations open when it began, which carries nothing else.
	Listed bool

	runner Runner
	mu     sync.Mutex
	wake   chan struct{}
	// The settled snapshot every later read returns.
	frozen *Operation
	// Delivers frames to watchers. Nil until Live opens the operation, and for operations that run without a prompt.
	publish func(*Operation)
}

// New returns an open operation with its deadline set one Lifetime from now.
func New(session, profile, toolCall, action string, targets []*Target) *Operation {
	now := time.Now()
	return &Operation{ID: strs.Random(12), Session: session, Profile: profile, ToolCall: toolCall, Action: action, Created: now,
		Deadline: now.Add(Lifetime), Targets: targets, wake: make(chan struct{}, 1)}
}

// Target returns the named target, or nil.
func (op *Operation) Target(name string) *Target {
	for _, t := range op.Targets {
		if t.Name == name {
			return t
		}
	}
	return nil
}

// Transition moves one target to a new state when the contract lets actor cause that move, then applies set to its fields. It returns
// nil and no error when the target is already in that state, and ErrSettled once the operation's result is frozen.
func (op *Operation) Transition(name string, to State, actor Actor, set func(t *Target)) (*Change, error) {
	op.mu.Lock()
	if op.frozen != nil {
		op.mu.Unlock()
		return nil, ErrSettled
	}
	t := op.Target(name)
	if t == nil {
		op.mu.Unlock()
		return nil, &IllegalTransition{Target: name}
	}
	if t.State == to {
		op.mu.Unlock()
		return nil, nil
	}
	if Allowed(t.Kind, t.State, to) != actor {
		op.mu.Unlock()
		return nil, &IllegalTransition{Target: name, Kind: t.Kind, From: t.State, To: to, Actor: actor}
	}
	change := &Change{Target: name, From: t.State, To: to, Actor: actor}
	t.State = to
	if set != nil {
		set(t)
	}
	change.Detail = t.Detail
	op.Seq++
	frame := op.frameLocked(change)
	op.mu.Unlock()
	log.Info().Str("op", op.ID).Str("target", name).Str("from", string(change.From)).Str("to", string(to)).Str("by", string(actor)).
		Msg("connection operation target moved")
	op.Wake()
	op.emit(frame)
	return change, nil
}

// Refresh changes a target's fields without a state change, such as a repeated failure or the next step of an install. Actor names who
// produced the new text, so a second failure of a backend attempt is not reported as the user's move.
func (op *Operation) Refresh(name string, actor Actor, set func(t *Target)) error {
	op.mu.Lock()
	if op.frozen != nil {
		op.mu.Unlock()
		return ErrSettled
	}
	t := op.Target(name)
	if t == nil {
		op.mu.Unlock()
		return &IllegalTransition{Target: name}
	}
	set(t)
	op.Seq++
	frame := op.frameLocked(&Change{Target: name, From: t.State, To: t.State, Actor: actor, Detail: t.Detail})
	op.mu.Unlock()
	op.Wake()
	op.emit(frame)
	return nil
}

// Settle freezes the result once; only the first caller wins. Every unresolved target is stamped not connected.
func (op *Operation) Settle(by Settle) bool {
	op.mu.Lock()
	if op.frozen != nil {
		op.mu.Unlock()
		return false
	}
	op.Settled, op.SettledAt = by, time.Now()
	outcomes := make([]string, 0, len(op.Targets))
	for _, t := range op.Targets {
		if !t.Resolved() {
			t.State = NotConnected
		}
		outcomes = append(outcomes, t.Name+"="+string(t.State))
	}
	op.Seq++
	op.frozen = op.frameLocked(nil)
	frame := op.frozen.clone()
	op.mu.Unlock()
	log.Info().Str("op", op.ID).Str("by", string(by)).Str("targets", strings.Join(outcomes, ", ")).Msg("connection operation settled")
	op.Wake()
	op.emit(frame)
	return true
}

// SettleIfResolved settles the operation when every target is resolved, reporting whether this call settled it.
func (op *Operation) SettleIfResolved() bool {
	return op.AllResolved() && op.Settle(AllResolved)
}

// AllResolved reports whether the operation has targets and every one of them is resolved.
func (op *Operation) AllResolved() bool {
	op.mu.Lock()
	defer op.mu.Unlock()
	return len(op.Targets) > 0 && !slices.ContainsFunc(op.Targets, func(t *Target) bool { return !t.Resolved() })
}

// Done reports whether the operation has settled.
func (op *Operation) Done() bool {
	op.mu.Lock()
	defer op.mu.Unlock()
	return op.frozen != nil
}

// Remaining returns the time left before the deadline.
func (op *Operation) Remaining() time.Duration {
	return max(0, time.Until(op.Deadline))
}

// Wake makes the driving loop read the operation now instead of at its next tick.
func (op *Operation) Wake() {
	select {
	case op.wake <- struct{}{}:
	default:
	}
}

// Snapshot returns a deep copy of the operation, the frozen result once it has settled.
func (op *Operation) Snapshot() *Operation {
	op.mu.Lock()
	defer op.mu.Unlock()
	if op.frozen != nil {
		return op.frozen.clone()
	}
	return op.frameLocked(nil)
}

// Said sets the words a user typed in answer to a prompt that offers servers.
func (op *Operation) Said(text string) {
	op.mu.Lock()
	if op.Display != nil && op.frozen == nil {
		op.Display.Said = text
	}
	op.mu.Unlock()
}

// frameLocked returns a copy of the live state carrying change. The caller holds op.mu.
func (op *Operation) frameLocked(change *Change) *Operation {
	out := &Operation{ID: op.ID, Session: op.Session, Profile: op.Profile, ToolCall: op.ToolCall, Action: op.Action, Created: op.Created,
		Deadline: op.Deadline, SettledAt: op.SettledAt, Settled: op.Settled, Seq: op.Seq, Change: change}
	for _, t := range op.Targets {
		out.Targets = append(out.Targets, t.clone())
	}
	if op.Display != nil {
		out.Display = &Display{Suggested: slices.Clone(op.Display.Suggested), Said: op.Display.Said}
	}
	return out
}

// clone deep-copies a frame.
func (op *Operation) clone() *Operation {
	out := &Operation{ID: op.ID, Session: op.Session, Profile: op.Profile, ToolCall: op.ToolCall, Action: op.Action, Created: op.Created,
		Deadline: op.Deadline, SettledAt: op.SettledAt, Settled: op.Settled, Seq: op.Seq}
	if op.Change != nil {
		change := *op.Change
		out.Change = &change
	}
	for _, t := range op.Targets {
		out.Targets = append(out.Targets, t.clone())
	}
	if op.Display != nil {
		out.Display = &Display{Suggested: slices.Clone(op.Display.Suggested), Said: op.Display.Said}
	}
	return out
}

func (op *Operation) emit(frame *Operation) {
	op.mu.Lock()
	publish := op.publish
	op.mu.Unlock()
	if publish != nil {
		publish(frame)
	}
}

// Result is the model-facing record of the operation: no prompt flags, sign-in flow ids or consent lines, links only when links is true,
// and setup instructions only while the operation is open. Listing names a connected target's callable tools within a token budget; nil
// leaves them out.
func (op *Operation) Result(links bool, listing func(names []string) string) map[string]any {
	snap := op.Snapshot()
	targets := make([]map[string]any, 0, len(snap.Targets))
	for _, t := range snap.Targets {
		row := map[string]any{"name": t.Name, "kind": string(t.Kind), "action": t.Action, "state": string(t.State)}
		if t.Phase != "" && t.State == Initiated {
			row["phase"] = t.Phase
		}
		if t.Detail != "" {
			row["detail"] = t.Detail
		}
		if t.Instructions != "" && snap.Settled == "" {
			row["instructions"] = t.Instructions
		}
		if links && t.ConnectURL != "" {
			row["connect_url"] = t.ConnectURL
		}
		if len(t.Required) > 0 {
			required := make([]map[string]any, 0, len(t.Required))
			for _, spec := range t.Required {
				required = append(required, map[string]any{"name": spec.Name, "prompt": spec.Prompt, "required": spec.Required, "secret": spec.Secret})
			}
			row["required_env"] = required
		}
		if t.State == Connected {
			row["tools"] = t.Tools
			if listing != nil && len(t.Tools) > 0 {
				if text := listing(t.Tools); text != "" {
					row["tools_listing"] = text
				}
			}
		}
		if t.DiscoveryError != "" {
			row["discovery_error"] = t.DiscoveryError
		}
		targets = append(targets, row)
	}
	out := map[string]any{"op_id": snap.ID, "seq": snap.Seq, "deadline_at": seconds(snap.Deadline), "targets": targets}
	if snap.Settled != "" {
		out["settled_at"], out["settled_by"] = seconds(snap.SettledAt), string(snap.Settled)
	}
	return out
}

// seconds returns t as fractional Unix seconds.
func seconds(t time.Time) float64 {
	return float64(t.UnixNano()) / 1e9
}
