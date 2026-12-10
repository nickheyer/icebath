package server

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/peers"
	roomsconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/policy"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/turns"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/runner"
)

// Verbs implements room operations for the UI, /rooms slash commands, and HTTP API.
type Verbs struct {
	config  *config.Config
	store   *room.Store
	runtime *turns.Runtime
	host    *runner.Runner
	// Peer registry and sync pump for remote members and shared rooms.
	peers *peers.Peers
	pump  *Pump
}

// From identifies the caller profile, session, and chat permission constraints.
type From struct {
	Profile, Session string
	Limited, Chat    bool
}

// State aggregates a room with its runtime status, pending tasks, approvals, stalls, pauses, remote links, shares, or replica info.
type State struct {
	Room room.Room
	// True when this instance is the current authority for the room.
	Here     bool
	Standing room.Standing
	// Active or pending reply tasks in order; nil in list results.
	Tasks []room.Task
	// Pending or recently answered approval requests; nil in list results.
	Asks  []room.Ask
	Stall room.Stall
	// Pause state for the most recently paused discussion; zero in list results.
	Pause room.Pause
	// Remote member links keyed by member ID; nil in list results.
	Links map[string]room.Link
	// Active shares for locally hosted rooms.
	Shares []room.Share
	// Replica metadata and queued local operation count for shared replicas.
	Replica *room.Replica
	Queued  int
}

// Told is the host work summary serialized into replica sync payloads.
type Told struct {
	Standing room.Standing
	Tasks    []room.Task
	Asks     []room.Ask
	Stall    room.Stall
	Pause    room.Pause
}

// Limits describes the hosting identity, member bounds, discussion caps, and eligible local profiles.
type Limits struct {
	// Authority ID of this instance.
	Authority string
	// Minimum and maximum members per room.
	LeastMembers, MostMembers int
	// Configured discussion round and message limits.
	Rounds, Messages int
	// Local profiles eligible for new rooms.
	Profiles []string
}

// Pending represents a deferred/indeterminate task or stalled room preparation awaiting user action.
type Pending struct {
	// Task ID, or "prepare:<latest_seq>" for stalled room preparation.
	Task string
	// Member ID for reply tasks, or empty for room preparation.
	Member string
	// One of deferred, indeterminate, or stalled.
	Status string
	// Human-readable reason or error message.
	Reason string
	// Supported user actions.
	Retry, Discard bool
	// Optimistic concurrency fence values for Retry and Discard.
	Generation, Cancels int64
	// Timestamp when the item entered its pending state.
	Since time.Time
}

// Working reports whether any reply is queued, running, or stopping.
func (s State) Working() bool {
	return s.Standing.Counts[room.Queued]+s.Standing.Counts[room.Running]+s.Standing.Counts[room.Stopping] > 0
}

// Blocked reports whether an indeterminate or stopping reply is blocking subsequent replies.
func (s State) Blocked() bool {
	return s.Standing.Counts[room.Indeterminate]+s.Standing.Counts[room.Stopping] > 0
}

// Waiting returns the count of items awaiting user action: unanswered approvals, deferred/indeterminate tasks, and room stalls.
func (s State) Waiting() int {
	waiting := s.Standing.Asks + s.Standing.Counts[room.Deferred] + s.Standing.Counts[room.Indeterminate]
	if s.Stall.Stalled {
		waiting++
	}
	return waiting
}

// Pending returns deferred/indeterminate tasks and any stalled room preparation in display order.
func (s State) Pending() []Pending {
	var out []Pending
	for _, task := range s.Tasks {
		reason := ""
		if task.Result != nil {
			reason = task.Result.Reason
		}
		switch task.Status {
		case room.Deferred:
			out = append(out, Pending{Task: task.Task, Member: task.Work.Member, Status: task.Status, Reason: reason, Retry: true,
				Discard: true, Generation: task.Generation, Cancels: task.Cancels, Since: first(task.Finished, task.Updated)})
		case room.Indeterminate:
			out = append(out, Pending{Task: task.Task, Member: task.Work.Member, Status: task.Status, Reason: reason, Discard: true,
				Generation: task.Generation, Cancels: task.Cancels, Since: first(task.Lost, task.Updated)})
		}
	}
	if s.Stall.Stalled {
		out = append(out, Pending{Task: "prepare:" + strconv.FormatInt(s.Room.Latest, 10), Status: "stalled", Reason: s.Stall.Error,
			Retry: true, Since: s.Stall.At})
	}
	return out
}

// first returns the first non-zero timestamp, or the zero time.
func first(times ...time.Time) time.Time {
	for _, at := range times {
		if !at.IsZero() {
			return at
		}
	}
	return time.Time{}
}

// refusal wraps a room.Refusal category with a specific error message.
type refusal struct {
	kind *room.Refusal
	text string
}

func (r *refusal) Error() string { return r.text }

// Is reports whether target matches the underlying room refusal category.
func (r *refusal) Is(target error) bool { return errors.Is(r.kind, target) }

// refuse constructs a formatted refusal error under kind.
func refuse(kind *room.Refusal, format string, args ...any) error {
	return &refusal{kind: kind, text: fmt.Sprintf(format, args...)}
}

// worded extracts the user-facing message from a refusal or room.Refusal, falling back to err.Error().
func worded(err error) string {
	if mine, ok := errors.AsType[*refusal](err); ok {
		return mine.text
	}
	if theirs, ok := errors.AsType[*room.Refusal](err); ok {
		return theirs.Message
	}
	return err.Error()
}

// ruled normalizes non-refusal policy errors into room.ErrInvalid refusals.
func ruled(err error) error {
	if err == nil {
		return nil
	}
	if _, ok := errors.AsType[*refusal](err); ok {
		return err
	}
	if _, ok := errors.AsType[*room.Refusal](err); ok {
		return err
	}
	return &refusal{kind: room.ErrInvalid, text: err.Error()}
}

// profiles lists local profile names with the default profile first.
func (v *Verbs) profiles() ([]string, error) {
	names, err := profile.Names(v.config)
	if err != nil {
		return nil, fmt.Errorf("Failed to list local profiles: %w. Check that the profiles directory is readable.", err)
	}
	return names, nil
}

// seatable returns local profiles eligible for new rooms, filtered by the allowed-profiles setting if non-empty.
func (v *Verbs) seatable() ([]string, error) {
	names, err := v.profiles()
	if err != nil {
		return nil, err
	}
	allowed := v.config.GetStringSlice(roomsconfig.Profiles)
	if len(allowed) == 0 {
		return names, nil
	}
	return slices.DeleteFunc(names, func(name string) bool { return !slices.Contains(allowed, name) }), nil
}

// Capabilities returns local hosting identity, member/discussion limits, and eligible profiles.
func (v *Verbs) Capabilities(ctx context.Context, from From) (Limits, error) {
	authority, err := v.store.Authority(ctx)
	if err != nil {
		return Limits{}, err
	}
	profiles, err := v.seatable()
	if err != nil {
		return Limits{}, err
	}
	return Limits{Authority: authority, LeastMembers: policy.MinMembers, MostMembers: policy.MaxMembers,
		Rounds: v.config.GetInt(roomsconfig.MaxRounds), Messages: v.config.GetInt(roomsconfig.MaxMessages), Profiles: profiles}, nil
}
