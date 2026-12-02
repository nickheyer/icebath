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

// The rooms as the screens, the chats and the HTTP API reach them: each verb on the store and the runtime, and the words of /rooms
type Verbs struct {
	config  *config.Config
	store   *room.Store
	runtime *turns.Runtime
	host    *runner.Runner
	// Peers of the profiles, which rooms seat members of and are shared with, and the syncs of the rooms shared with them
	peers *peers.Peers
	pump  *Pump
}

// Who asks: the profile and session a command was typed in, a person a chat app limits to commands that read, words typed in a chat
type From struct {
	Profile, Session string
	Limited, Chat    bool
}

// A room with how its work stands, as State and List give it
type State struct {
	Room room.Room
	// This installation hosts it
	Here     bool
	Standing room.Standing
	// Replies not over, in the order they go; nil in a list
	Tasks []room.Task
	// Approvals the replies wait on, answered ones not taken up yet too; nil in a list
	Asks  []room.Ask
	Stall room.Stall
	// How the discussion that came to rest last stands for letting it go on; zero in a list
	Pause room.Pause
	// How the room reaches each member of another icebath, by member; nil in a list
	Links map[string]room.Link
	// Peers the room is shared with, of a room hosted here
	Shares []room.Share
	// The copy kept here of a room another icebath hosts, nil for any other room, and the changes queued on it that its home did not
	// make yet
	Replica *room.Replica
	Queued  int
}

// How the work of a room stands, as its home tells the icebaths it is shared with
type Told struct {
	Standing room.Standing
	Tasks    []room.Task
	Asks     []room.Ask
	Stall    room.Stall
	Pause    room.Pause
}

// What a room made here may be, as Capabilities gives it
type Limits struct {
	// Id of this installation as the host of rooms
	Authority string
	// Fewest and most members a room seats
	LeastMembers, MostMembers int
	// Most rounds and most replies after one message before the discussion pauses, as the settings have them
	Rounds, Messages int
	// Profiles a new room may seat
	Profiles []string
}

// A reply, or the preparation of the room, that waits on the person
type Pending struct {
	// What Retry and Discard take: the id of a task, or prepare: and the newest seq of the log for the preparation of a stalled room
	Task string
	// Member whose reply it is, empty for the preparation
	Member string
	// deferred, indeterminate or stalled
	Status string
	// Why it waits
	Reason string
	// Which of Retry and Discard it takes
	Retry, Discard bool
	// What Retry and Discard are fenced on
	Generation, Cancels int64
	// Since when it waits
	Since time.Time
}

// A member is answering, waits to, or is being stopped
func (s State) Working() bool {
	return s.Standing.Counts[room.Queued]+s.Standing.Counts[room.Running]+s.Standing.Counts[room.Stopping] > 0
}

// A reply whose outcome is not known, or one that is being stopped, holds the next ones up
func (s State) Blocked() bool {
	return s.Standing.Counts[room.Indeterminate]+s.Standing.Counts[room.Stopping] > 0
}

// How many things wait on the person: approvals with no answer, replies to try again or let go, and the preparation of a stalled room
func (s State) Waiting() int {
	waiting := s.Standing.Asks + s.Standing.Counts[room.Deferred] + s.Standing.Counts[room.Indeterminate]
	if s.Stall.Stalled {
		waiting++
	}
	return waiting
}

// What waits on the person to have it tried again or let go, in the order the replies go and the preparation of a stalled room last: a
// reply put off takes both, one whose outcome is not known takes Discard, the preparation takes Retry. Of a room as State gives it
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

// The first of the times that is set, the zero time when none is
func first(times ...time.Time) time.Time {
	for _, at := range times {
		if !at.IsZero() {
			return at
		}
	}
	return time.Time{}
}

// A refusal of the verbs in words of their own, which errors.Is tells as the refusal of the rooms it is a kind of
type refusal struct {
	kind *room.Refusal
	text string
}

func (r *refusal) Error() string { return r.text }

// Whether the target is the refusal of the rooms this one is a kind of, or what that is a kind of
func (r *refusal) Is(target error) bool { return errors.Is(r.kind, target) }

// A refusal of the kind in the words given
func refuse(kind *room.Refusal, format string, args ...any) error {
	return &refusal{kind: kind, text: fmt.Sprintf(format, args...)}
}

// What a refusal says, in the words of the verbs or of the rooms, whatever wraps it; the error as it reads for any other
func worded(err error) string {
	if mine, ok := errors.AsType[*refusal](err); ok {
		return mine.text
	}
	if theirs, ok := errors.AsType[*room.Refusal](err); ok {
		return theirs.Message
	}
	return err.Error()
}

// A refusal of the policy as the verbs give it: the refusal of the rooms or of the verbs it is, else a refusal of what was asked, in
// its own words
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

// Profiles of this computer by name, the default one first
func (v *Verbs) profiles() ([]string, error) {
	names, err := profile.Names(v.config)
	if err != nil {
		return nil, fmt.Errorf("The profiles of this computer could not be listed: %w. Check that the folder of the profiles can be read.", err)
	}
	return names, nil
}

// Profiles a new room may seat: every profile of this computer, those Allowed profiles names alone when it names any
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

// What a room made here may be: this installation as the host of rooms, how many members a room seats, how long a discussion goes
// before it pauses, and the profiles a new room may seat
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
