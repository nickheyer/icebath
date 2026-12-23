package server

import (
	"context"
	"errors"
	"slices"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/running"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsconfig "github.com/lotekrelay/icebath/v2/internal/sessions/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// ownerRecheck controls how often a client watching a foreign-owned session polls for owner exit.
const ownerRecheck = 5 * time.Second

const (
	// viewPage is the keyset page size used when fetching newly appended messages for a viewed session.
	viewPage = 100
	// viewReads is the maximum consistent-read retry attempts per peek before falling back or failing.
	viewReads = 4
	// viewRetry is how long a view waits before it reads the store again after the store failed to answer.
	viewRetry = 250 * time.Millisecond
)

// view streams store updates for a session not actively run in this process, switching to watch() once this process acquires the run.
// After the initial full read, append-only updates fetch incrementally via keyset pagination. unfollowed says the store failed to tell
// the caller where a compaction continued the session, so the view asks again without waiting for a change.
func (a *Agent) view(ctx context.Context, session *sessionsv1.Session, client string, scoped, unfollowed bool,
	deliver func(*agentv1.WatchResponse) error) error {
	store, err := a.store()
	if err != nil {
		return err
	}
	changes, stop := store.Subscribe()
	defer stop()
	// A Bot Session's watchers are never shown a silence marker (shown.go).
	deliver = spokenTo(session, deliver)
	// Signaled when this process claims a session so the stream can hand off to watch.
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
	// Number of stored notices already emitted to this watcher.
	noted := 0
	// Latest message cursor from peek (nil before initial read or across session continuations).
	var cursor *viewCursor
	// True after jumping to a compression continuation until the first successful peek on the new session.
	following := false
	// shows reports whether store notifications for session affect the currently displayed conversation lineage.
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
	// Task list last told to this watcher (shown.go).
	var listed *agentv1.Todos
	// tellAdded emits newly appended messages interleaved with any stored notices preceding or following each message.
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
		// Tell the task list the shown transcript holds when it differs from the one last told.
		event, now := relisted(a.tools, listed, shown)
		if listed = now; event != nil {
			return deliver(event)
		}
		return nil
	}
	// tellMessages diffs store messages against shown, emitting rewind/change/append events and any new notices.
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
	// looked applies a peek result, skipping partial notice lists if fewer notices returned than already shown.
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
	// followed initializes the baseline cursor/messages silently when transitioning to a compression continuation before joining a live run.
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
	// join attaches to a local run (or claims an unowned scoped session) and delegates to watch from the last shown row ID.
	join := func(read *sessionsv1.Session) (bool, error) {
		r := a.here(id)
		if r == nil && scoped && !foreign && read != nil {
			r, _ = a.shown(read, client)
		}
		if r == nil {
			return false, nil
		}
		// Track the max message ID rather than tail position because continuation copies preserve original row IDs out of order.
		var after int64
		for _, message := range shown {
			after = max(after, message.GetId())
		}
		if err := a.watch(ctx, r, client, after, noted, replayCursor{joining: true}, deliver); !errors.Is(err, errUnwatched) {
			return true, err
		}
		return false, nil
	}
	// A stored session has no event numbering, so the stream opens at an empty cursor.
	if err := deliver(cursorEvent(0, "", false)); err != nil {
		return err
	}
	if err := tellState(session); err != nil {
		return err
	}
	// Emit initial title even if empty because clients initialize title state from Title events.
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
	// A stored session's snapshot ends here: it holds no reply, prompt, queue or draft of a run in this process.
	if err := deliver(snapshotEnd(false, false)); err != nil {
		return err
	}
	// Poll foreign owner liveness so viewers notice if the owning process exits without releasing ownership.
	recheck := time.NewTicker(ownerRecheck)
	defer recheck.Stop()
	// again fires after the store failed to answer, so what a change announced is read without waiting for the next change. Each
	// failure in a row doubles the wait, up to ownerRecheck.
	var again <-chan time.Time
	wait := viewRetry
	retry := func() {
		again = time.After(wait)
		wait = min(2*wait, ownerRecheck)
	}
	if unfollowed {
		retry()
	}
	for {
		// Poll only while a live remote process owns the session.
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
			// Refresh state when the owning process exits without auto-claiming a foreign session as writable (user must explicitly clone it).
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
				return connect.NewError(connect.CodeAborted, "The session store stopped reporting changes. Reopen the session to see new messages.")
			}
			if len(ids) > 0 && !slices.ContainsFunc(ids, shows) {
				continue
			}
		case <-again:
		}
		// Everything is read again from here, which is all a pending retry would do.
		again = nil
		// Attempt to join a locally claimed run, or remain read-only if it already released.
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
			retry()
			continue
		}
		if !server.Reaches(ctx, read.GetProfile()) {
			return connect.NewError(connect.CodeNotFound, "This session moved to a profile this connection cannot open.")
		}
		// A continuation this connection may not follow leaves the stream on the session it shows.
		next, _, err := sessionTipInProfile(ctx, store, read)
		if err != nil {
			retry()
			continue
		}
		if read = next; read.GetId() != id {
			tip := read.GetId()
			server.RetargetView(ctx, read.GetProfile(), tip)
			if err := deliver(&agentv1.WatchResponse{Event: &agentv1.WatchResponse_Continued{Continued: tip}}); err != nil {
				return err
			}
			id, cursor, following = tip, nil, true
			ready = followed()
		}
		// Re-claim unowned sessions when scoped so this process takes over cleanly.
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
		// Retry reading the continuation after the initial lookup failed.
		if !ready {
			retry()
			continue
		}
		seen, err := a.peek(ctx, store, id, cursor)
		if err != nil {
			retry()
			continue
		}
		if err := looked(seen); err != nil {
			return err
		}
		wait = viewRetry
	}
}

// viewCursor tracks incremental message pagination state for a viewed session.
// An unproven cursor forces the next peek to perform a full reload instead of trusting incremental appends.
type viewCursor struct {
	session string
	lineage []string
	whole   bool
	through int64
	state   sessions.CursorState
	edge    *sessions.PageKey
	proven  bool
}

// segments returns the sessions included in this cursor's view (full lineage or current session only).
func (c *viewCursor) segments() []string {
	if c.whole {
		return c.lineage
	}
	return []string{c.session}
}

// mark records the page edge, highest row ID, and cursor state after a full consistent read.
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

// viewLook holds the result of one peek read: either a full reset snapshot or newly appended messages, plus notes and the next cursor.
type viewLook struct {
	messages []*sessionsv1.Message
	reset    bool
	notes    []sessions.Note
	cursor   *viewCursor
}

// peek reads either newly appended messages past a valid cursor or a full snapshot within a consistent store view.
// Retries aborted pinned transactions up to viewReads times, or falls back to an unproven full read if unpinned concurrent writes interfere.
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
		// Force an unproven full reload so concurrent writes are neither skipped nor duplicated.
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
	return viewLook{}, fault.Refuse(fault.ReasonStorageUnavailable, "", "Reading session messages repeatedly failed, so "+
		"nothing was displayed. Reopen the session.")
}

// peekIn executes one read pass for peek within the transaction/view context ctx.
func (a *Agent) peekIn(ctx context.Context, store sessions.Store, id string, at *viewCursor) (viewLook, error) {
	lineage, err := store.ResumeLineage(ctx, id)
	if err != nil {
		return viewLook{}, err
	}
	if len(lineage) == 0 {
		lineage = []string{id}
	}
	// Fetch notices inside the same snapshot so placement matches message IDs, ignoring note read errors until the next pass.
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
	// Keep full lineage visibility once granted to a viewer even if subsequent turns cross MaxResumeMessages.
	whole := same && at.whole
	if !same {
		if whole, err = a.lineageWhole(ctx, store, id, lineage); err != nil {
			return viewLook{}, err
		}
	}
	// Deduplicate across segments and preserve reactions using Display mode.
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

// pastCursor fetches incremental appended messages from the tip session when CursorState confirms no edits/rewinds/deletes occurred.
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

// lineageWhole reports whether the full compression lineage fits within MaxResumeMessages for multi-session display.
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
