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
	sessionsconfig "github.com/nickheyer/icebath/v2/internal/sessions/config"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// How often a window that shows a session another process runs reads its owner again, to learn when that process is gone
const ownerRecheck = 5 * time.Second

const (
	// viewPage is how many shown messages one keyset page of a viewed session holds, as many as a stored read of a transcript returns
	// when its reader names no limit
	viewPage = 100
	// viewReads is how many times a look at a viewed session reads in one view of the store before it gives up on one state, as a stored
	// read of a transcript polls it. A view that is one read transaction and ended early is read again up to that many times, and then the
	// look fails. A view that is not, which a write broke into, is read once more, and when a write broke into that one too the look reads
	// every message again outside a view with a cursor no look proved, so the next look reads every message again
	viewReads = 4
)

// view shows the window a session that this process does not run, from the store: its current state, its committed messages with its
// stored notices in their places, and each change written after that, by whatever process writes it. The window joins the session's run,
// from the last message and notice it was shown, once this process runs the session: when another window in this process takes it, and,
// for a session in the window's scope (scoped), as soon as no live process runs it and it may be taken up for the window (shown), such as
// when the process that ran it releases it or ends. The messages are read a page at a time (peek): after the first read, a change that
// only appended messages reads the pages past the newest message the window was shown, and only another change reads them all again.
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
	// Where the window stands in the session's messages after the last look, nil until a look read them
	var cursor *viewCursor
	// following says that the window followed the conversation into the session that continues it, and that no look at that session
	// succeeded since. The first that does gives what the window shows from then on
	following := false
	// shows reports whether the window shows rows of the session: the session it views, or an earlier session of its lineage that the
	// last look showed, whose rows a reaction or an edit changes as well
	shows := func(session string) bool {
		return session == id || cursor != nil && slices.Contains(cursor.segments(), session)
	}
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
	// The messages added past those the window was shown, each after the notices stored before it that the window was not shown yet, and
	// then the notices stored after them
	tellAdded := func(added []*sessionsv1.Message, notes []sessions.Note) error {
		for _, message := range added {
			for ; noted < len(notes) && notes[noted].After < message.GetId(); noted++ {
				if err := deliver(noticeEvent(notes[noted].Text)); err != nil {
					return err
				}
			}
			if err := deliver(messageEvent(a.showMessage(a.config.In(session.GetProfile()), message))); err != nil {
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
				if err := deliver(&agentv1.WatchResponse{Event: &agentv1.WatchResponse_Changed{Changed: a.showMessage(a.config.In(session.GetProfile()), messages[i])}}); err != nil {
					return err
				}
				shown[i] = messages[i]
			}
		}
		return tellAdded(messages[kept:], notes)
	}
	// What a look read, shown to the window: after a look that read every message the window is shown, what changed since the window was
	// shown them, and otherwise the messages appended since. A look that read fewer notices than the window was shown, such as one that
	// could not read them, adds none, and the window is shown them at a later look
	looked := func(seen viewLook) error {
		cursor = seen.cursor
		notes := seen.notes
		if len(notes) < noted {
			notes = nil
		}
		if seen.reset {
			return tellMessages(seen.messages, notes)
		}
		return tellAdded(seen.messages, notes)
	}
	// Once the window followed the conversation into the session that continues it, a look at that session gives what the window shows
	// from then on, which goes on from what it showed, and the window is told nothing of it. The window joins no run before that look
	// succeeds, so a run never shows it again what it shows already. It reports whether the window shows what the session it follows reads
	followed := func() bool {
		if !following {
			return true
		}
		seen, err := a.peek(ctx, store, id, nil)
		if err != nil {
			return false
		}
		shown, noted, cursor, following = seen.messages, len(seen.notes), seen.cursor, false
		return true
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
		// The run goes on past the newest row the window was shown, which a message's place in the order does not always tell: a copy of a
		// message keeps the place of the message it copies
		var after int64
		for _, message := range shown {
			after = max(after, message.GetId())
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
	seen, err := a.peek(ctx, store, id, nil)
	if errors.Is(err, sessions.ErrNotFound) {
		return connect.NewError(connect.CodeNotFound, "The session was deleted.")
	}
	if err != nil {
		return err
	}
	if err := looked(seen); err != nil {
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
					if !foreign && followed() {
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
			if len(ids) > 0 && !slices.ContainsFunc(ids, shows) {
				continue
			}
		}
		// This process runs the session now: the window joins its run past what it was shown, and goes on viewing it when the run was let go
		// of before the window could join it
		ready := followed()
		if ready {
			if joined, err := join(nil); joined {
				return err
			}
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
				id, cursor, following = tip, nil, true
				if read, err = store.Get(ctx, id); err != nil {
					continue
				}
				ready = followed()
			}
		}
		// A session that no live process runs any more, such as one its process released, is taken up for the window when that is allowed
		if ready {
			if joined, err := join(read); joined {
				return err
			}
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
		// A session the window follows and could not read yet is read at the next change
		if !ready {
			continue
		}
		if seen, err := a.peek(ctx, store, id, cursor); err == nil {
			if err := looked(seen); err != nil {
				return err
			}
		}
	}
}

// viewCursor is where a window that views a session stands in its messages after a look, kept so that the next look reads only what was
// appended since. It holds the session read, the sessions of its compression lineage, and whether the window is shown all of them or
// the session alone. It also holds the highest row id of the session when the look read it, the cursor state of the rows shown up to
// that id, and the key of the newest message the session shows, nil while it shows none. A cursor that no look proved, read while
// writes kept landing, makes the next look read every message again.
type viewCursor struct {
	session string
	lineage []string
	whole   bool
	through int64
	state   sessions.CursorState
	edge    *sessions.PageKey
	proven  bool
}

// segments returns the sessions whose rows the window is shown: the whole lineage, or the session alone.
func (c *viewCursor) segments() []string {
	if c.whole {
		return c.lineage
	}
	return []string{c.session}
}

// mark sets the edge, the highest row id and the cursor state of a look that read every message the session shows, over the view of the
// store that ctx carries.
func (c *viewCursor) mark(ctx context.Context, store sessions.Store) error {
	newest, err := store.SegmentPage(ctx, c.session, true, nil, 1, false)
	if err != nil {
		return err
	}
	c.edge = newest.Edge
	if _, c.through, _, err = store.TranscriptMark(ctx, c.session); err != nil {
		return err
	}
	c.state, err = store.CursorState(ctx, c.session, c.through, c.segments())
	return err
}

// viewLook is what one look at a viewed session read. With reset it holds every message the window is shown, and otherwise only the
// messages appended past those it was shown. It also holds the notices the store keeps for the session, nil when they could not be read,
// and the cursor for the next look.
type viewLook struct {
	messages []*sessionsv1.Message
	reset    bool
	notes    []sessions.Note
	cursor   *viewCursor
}

// peek reads what the window that views the session is shown next, the way a stored read of a transcript polls it, so that every read of
// one look sees one state of the store and the cursor it leaves vouches for exactly the messages it read. While the cursor given still
// holds, only appends changed the messages since the look that left it, and the look reads the keyset pages of the session's shown
// messages past the cursor. Any other case reads every message the window is shown again: no cursor, another session, another lineage, a
// cursor no look proved, and an edit, rewind, compaction, deletion or reaction among the rows shown. A look whose view did not hold is
// made again, by the rule of a stored read's poll: a view that is one read transaction and ended early is read again, up to viewReads
// times, after which the look fails with a storage_unavailable refusal and shows nothing. A view that is not one, which a write broke
// into, is read once more, and when a write broke into that one too, no look is proven: every message is read again outside a view and
// shown with a cursor no look proved, so the next look reads every message again and a change is never missed or shown twice.
func (a *Agent) peek(ctx context.Context, store sessions.Store, id string, at *viewCursor) (viewLook, error) {
	for try := range viewReads {
		var seen viewLook
		consistent, pinned, err := store.OneRead(ctx, func(ctx context.Context) error {
			var err error
			seen, err = a.peekIn(ctx, store, id, at)
			return err
		})
		if err != nil {
			return viewLook{}, err
		}
		if consistent {
			return seen, nil
		}
		if pinned || try == 0 {
			continue
		}
		// The window keeps the sessions it is shown, and the cursor no look proved makes this read every message again
		var again *viewCursor
		if at != nil {
			stale := *at
			stale.proven = false
			again = &stale
		}
		seen, err = a.peekIn(ctx, store, id, again)
		if err != nil {
			return viewLook{}, err
		}
		unproven := *seen.cursor
		unproven.proven = false
		seen.cursor = &unproven
		return seen, nil
	}
	return viewLook{}, fault.Refuse(fault.ReasonStorageUnavailable, "", "The read of the session's messages kept ending early, so "+
		"nothing was shown. Open the session again.")
}

// peekIn is one look of peek, over the view of the store that ctx carries.
func (a *Agent) peekIn(ctx context.Context, store sessions.Store, id string, at *viewCursor) (viewLook, error) {
	lineage, err := store.ResumeLineage(ctx, id)
	if err != nil {
		return viewLook{}, err
	}
	if len(lineage) == 0 {
		lineage = []string{id}
	}
	// The notices are read in the same view as the messages, so each goes in its place among them. A failed read gives none, and the
	// window is shown them at a later look
	notes, err := store.Notes(ctx, id)
	if err != nil {
		notes = nil
	}
	same := at != nil && at.session == id && slices.Equal(at.lineage, lineage)
	if same && at.proven {
		added, next, held, err := pastCursor(ctx, store, at)
		if err != nil {
			return viewLook{}, err
		}
		if held {
			return viewLook{messages: added, notes: notes, cursor: next}, nil
		}
	}
	// A window keeps being shown the sessions that the first look at the session showed it. A lineage that grows past the reopen limit
	// meanwhile never takes the earlier sessions away from a window that shows them
	whole := same && at.whole
	if !same {
		if whole, err = a.lineageWhole(ctx, store, id, lineage); err != nil {
			return viewLook{}, err
		}
	}
	// Every message is read the way a resume shows them: each message once across the sessions shown, with its reactions
	messages, err := store.Conversation(ctx, id, sessions.Display, whole)
	if err != nil {
		return viewLook{}, err
	}
	cursor := &viewCursor{session: id, lineage: lineage, whole: whole, proven: true}
	if err := cursor.mark(ctx, store); err != nil {
		return viewLook{}, err
	}
	return viewLook{messages: messages, reset: true, notes: notes, cursor: cursor}, nil
}

// pastCursor reads the messages appended to the cursor's session since the look that left the cursor, over the view of the store that ctx
// carries: the keyset pages of the session's shown messages past the cursor's edge, oldest first, and the cursor past them. Only the
// session takes appends, since the sessions before it in its lineage ended for compression. It reports false, reading nothing more,
// when the cursor state no longer holds, which tells an append from every other change to the rows the window is shown.
func pastCursor(ctx context.Context, store sessions.Store, at *viewCursor) ([]*sessionsv1.Message, *viewCursor, bool, error) {
	state, err := store.CursorState(ctx, at.session, at.through, at.segments())
	if err != nil || state != at.state {
		return nil, nil, false, err
	}
	_, last, _, err := store.TranscriptMark(ctx, at.session)
	if err != nil {
		return nil, nil, false, err
	}
	next := *at
	if last <= at.through {
		return nil, &next, true, nil
	}
	var added []*sessionsv1.Message
	for {
		page, err := store.SegmentPage(ctx, next.session, false, next.edge, viewPage, false)
		if err != nil {
			return nil, nil, false, err
		}
		for _, paged := range page.Messages {
			added = append(added, paged.Message)
		}
		if page.Edge == nil {
			break
		}
		next.edge = page.Edge
		if !page.Full {
			break
		}
	}
	next.through = last
	if next.state, err = store.CursorState(ctx, next.session, last, next.segments()); err != nil {
		return nil, nil, false, err
	}
	return added, &next, true, nil
}

// lineageWhole reports whether a window that views the session is shown its whole compression lineage: a lineage of more than one
// session whose shown messages, the messages a resume loads, are within the reopen limit. Past that limit the window is shown the session
// alone, so one look never reads more than the limit allows a resume to load from the earlier sessions.
func (a *Agent) lineageWhole(ctx context.Context, store sessions.Store, id string, lineage []string) (bool, error) {
	if len(lineage) < 2 {
		return false, nil
	}
	limit := int64(a.config.GetInt(sessionsconfig.MaxResumeMessages))
	if limit <= 0 {
		return true, nil
	}
	_, err := store.ResumeSize(ctx, id, limit, false)
	var large *sessions.ResumeTooLarge
	if errors.As(err, &large) {
		return false, nil
	}
	return err == nil, err
}
