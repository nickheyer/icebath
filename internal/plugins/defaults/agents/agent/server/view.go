package server

import (
	"context"
	"errors"
	"slices"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/icebath/v2/internal/running"
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// How often a window that shows a session another process runs reads its owner again, to learn when that process is gone
const ownerRecheck = 5 * time.Second

// view shows the window a session that this process does not run, from the store: its current state, its committed messages with its
// stored notices in their places, and each change written after that, by whatever process writes it. The window joins the session's run,
// from the last message and notice it was shown, once this process runs the session: when another window in this process takes it, and,
// for a session in the window's scope (scoped), as soon as no live process runs it and it may be taken up for the window (shown), such as
// when the process that ran it releases it or ends.
func (a *Agent) view(ctx context.Context, session *sessionsv1.Session, client string, scoped bool, deliver func(*agentv1.WatchResponse) error) error {
	store, err := a.store()
	if err != nil {
		return err
	}
	changes, stop := store.Subscribe()
	defer stop()
	// Told when this process takes a session up, which the window then joins
	wake := make(chan struct{}, 1)
	a.ongoing.mu.Lock()
	if a.ongoing.streams == nil {
		a.ongoing.streams = map[chan struct{}]struct{}{}
	}
	a.ongoing.streams[wake] = struct{}{}
	a.ongoing.mu.Unlock()
	defer func() {
		a.ongoing.mu.Lock()
		delete(a.ongoing.streams, wake)
		a.ongoing.mu.Unlock()
	}()
	profile := ""
	if settings, err := server.Profile(ctx, a.config, ""); err == nil {
		profile = settings.Profile()
	}
	id := session.GetId()
	foreign := session.GetOwner() != nil && session.GetOwner().GetProcess() != "" && !session.GetOwner().GetHere()
	var shown []*sessionsv1.Message
	// Notices shown so far, the first of those the store keeps for the session in its order
	noted := 0
	var told *agentv1.State
	title, activity := session.GetTitle(), session.GetActivity()
	tellState := func(session *sessionsv1.Session) error {
		state := a.state(a.detached(session)).GetState()
		state.ProfileInUse = state.GetProfile() == profile
		state.Owner = session.GetOwner()
		state.Mine = !foreign && (state.GetOwner() == nil || state.GetOwner().GetHere()) &&
			leftBehind(surfaceOf(session)) && session.GetRelation() != sessions.RelationSubagent && session.GetEnded() == nil
		if told != nil && proto.Equal(told, state) {
			return nil
		}
		told = state
		return deliver(&agentv1.WatchResponse{Event: &agentv1.WatchResponse_State{State: state}})
	}
	// The messages in the store now, compared with the messages the window was shown: what was taken back, changed and added since. The
	// notices stored since the last look follow the added messages
	tellMessages := func(messages []*sessionsv1.Message, notes []sessions.Note) error {
		kept := 0
		for kept < len(shown) && kept < len(messages) && shown[kept].GetId() == messages[kept].GetId() {
			kept++
		}
		if kept < len(shown) {
			if err := deliver(&agentv1.WatchResponse{Event: &agentv1.WatchResponse_Rewind{Rewind: &agentv1.Rewind{Messages: uint32(kept)}}}); err != nil {
				return err
			}
			shown = shown[:kept]
		}
		for i := range kept {
			if !proto.Equal(shown[i], messages[i]) {
				if err := deliver(&agentv1.WatchResponse{Event: &agentv1.WatchResponse_Changed{Changed: messages[i]}}); err != nil {
					return err
				}
				shown[i] = messages[i]
			}
		}
		for _, message := range messages[kept:] {
			// A notice given before the message, which the window was not shown yet, goes in its place before it
			for ; noted < len(notes) && notes[noted].After < message.GetId(); noted++ {
				if err := deliver(noticeEvent(notes[noted].Text)); err != nil {
					return err
				}
			}
			if err := deliver(messageEvent(message)); err != nil {
				return err
			}
			shown = append(shown, message)
		}
		for ; noted < len(notes); noted++ {
			if err := deliver(noticeEvent(notes[noted].Text)); err != nil {
				return err
			}
		}
		return nil
	}
	// The notices the store keeps for the session, none while it can't be read, in which case the window is shown them at the next look
	notesOf := func() []sessions.Note {
		notes, err := store.Notes(ctx, id)
		if err != nil || len(notes) < noted {
			return nil
		}
		return notes
	}
	// The window joins the session's run once this process runs it, and the session is taken up for the window when that is allowed. It
	// reports whether the window joined, and the error that ended its watch
	join := func(read *sessionsv1.Session) (bool, error) {
		r := a.here(id)
		if r == nil && scoped && !foreign && read != nil {
			r, _ = a.shown(read, client)
		}
		if r == nil {
			return false, nil
		}
		var after int64
		if n := len(shown); n > 0 {
			after = shown[n-1].GetId()
		}
		if err := a.watch(ctx, r, client, after, noted, deliver); !errors.Is(err, errUnwatched) {
			return true, err
		}
		return false, nil
	}
	if err := tellState(session); err != nil {
		return err
	}
	// The title is told even while the session has none, as a window takes its title from the Title events alone
	if err := deliver(&agentv1.WatchResponse{Event: &agentv1.WatchResponse_Title{Title: title}}); err != nil {
		return err
	}
	messages, err := store.Messages(ctx, id, sessions.Display)
	if err != nil {
		return err
	}
	if err := tellMessages(messages, notesOf()); err != nil {
		return err
	}
	if activity != "" {
		if err := deliver(&agentv1.WatchResponse{Event: &agentv1.WatchResponse_Activity{Activity: activity}}); err != nil {
			return err
		}
	}
	// A process that runs the session and dies changes nothing in the store, so while another process runs it its owner is read again now
	// and then, and the window may write the session once that process is gone
	recheck := time.NewTicker(ownerRecheck)
	defer recheck.Stop()
	for {
		// The owner is read again only while another live process actively runs the session
		var due <-chan time.Time
		if owner := told.GetOwner(); owner != nil && !owner.GetHere() && running.Live(a.config.Dir(), owner.GetProcess()) {
			due = recheck.C
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-a.ctx.Done():
			return connect.NewError(connect.CodeUnavailable, "icebath is shutting down.")
		case <-wake:
		case <-due:
			// Refresh state when the owning process exits; never auto-claim a foreign session as writable (user must explicitly clone it).
			if owner := told.GetOwner(); owner != nil && !owner.GetHere() && !running.Live(a.config.Dir(), owner.GetProcess()) {
				if read, err := store.Get(ctx, id); err == nil {
					if !foreign {
						if joined, err := join(read); joined {
							return err
						}
					}
					if err := tellState(read); err != nil {
						return err
					}
				}
			}
			continue
		case ids, ok := <-changes:
			if !ok {
				return connect.NewError(connect.CodeAborted, "The session store stopped telling its changes. Open the session again to see new messages.")
			}
			if len(ids) > 0 && !slices.Contains(ids, id) {
				continue
			}
		}
		// This process runs the session now: the window joins its run past what it was shown, and goes on viewing it when the run was let go
		// of before the window could join it
		if joined, err := join(nil); joined {
			return err
		}
		read, err := store.Get(ctx, id)
		if errors.Is(err, sessions.ErrNotFound) {
			return connect.NewError(connect.CodeNotFound, "The session was deleted.")
		}
		if err != nil {
			continue
		}
		// A compression continued the conversation in another session, which the window follows from now on, showing what it showed
		if read.GetEndReason() == sessions.EndCompression {
			if tip, err := store.Tip(ctx, id); err == nil && tip != "" && tip != id {
				if err := deliver(&agentv1.WatchResponse{Event: &agentv1.WatchResponse_Continued{Continued: tip}}); err != nil {
					return err
				}
				id = tip
				if read, err = store.Get(ctx, id); err != nil {
					continue
				}
				if shown, err = store.Messages(ctx, id, sessions.Display); err != nil {
					shown = nil
				}
				noted = len(notesOf())
			}
		}
		// A session that no live process runs any more, such as one its process released, is taken up for the window when that is allowed
		if joined, err := join(read); joined {
			return err
		}
		if read.GetTitle() != title {
			title = read.GetTitle()
			if err := deliver(&agentv1.WatchResponse{Event: &agentv1.WatchResponse_Title{Title: title}}); err != nil {
				return err
			}
		}
		if read.GetActivity() != activity {
			activity = read.GetActivity()
			if err := deliver(&agentv1.WatchResponse{Event: &agentv1.WatchResponse_Activity{Activity: activity}}); err != nil {
				return err
			}
		}
		if err := tellState(read); err != nil {
			return err
		}
		if messages, err := store.Messages(ctx, id, sessions.Display); err == nil {
			if err := tellMessages(messages, notesOf()); err != nil {
				return err
			}
		}
	}
}
