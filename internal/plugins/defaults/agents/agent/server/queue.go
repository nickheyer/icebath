package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/lotekrelay/icebath/v2/pkg/pasted"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Reasons queued messages are held before dispatch, displayed after "held because".
const (
	heldClosed  = "the session was closed"
	heldStopped = "icebath stopped"
	heldLate    = "a background result was not sent automatically"
)

// shown returns the user-facing display text for a queued item.
func (q queued) shown() string {
	if q.display != "" {
		return q.display
	}
	return q.text
}

// mine reports whether q is a user-originated input rather than an internal notice, compaction, or auto-prompt.
func (q queued) mine() bool {
	return !q.notice && !q.hidden && q.compact == nil && !q.auto
}

// listed reports whether q appears in the user-visible queue list.
func (q queued) listed() bool {
	return q.mine() || q.late
}

// publishQueue broadcasts the current pending queue state to watchers (r.mu held).
func (r *run) publishQueue() {
	r.publish(queueEvent(r))
}

func queueEvent(r *run) *agentv1.WatchResponse {
	return &agentv1.WatchResponse{Event: &agentv1.WatchResponse_Queue{Queue: &agentv1.Queue{Messages: r.waitingMessages(), Held: r.heldWhy()}}}
}

// enqueue validates, admits, and queues message, starting a turn immediately if idle or returning later when busy.
func (a *Agent) enqueue(ctx context.Context, id string, message queued, now, later string) (string, error) {
	r, err := a.run(id)
	if err != nil {
		return "", err
	}
	if err := a.blocked(ctx, r); err != nil {
		return "", err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	// Attribute command-queued messages to the caller.
	by, _ := ctx.Value(sentByKey{}).(sentBy)
	from := message.byline
	from.author = cmp.Or(from.author, by.author)
	item := r.said(message.text, false).admitted(a.admit(r, message.text, from))
	item.display, item.mixture, item.ticket = cmp.Or(message.display, item.display), message.mixture, message.ticket
	item.byline = from
	r.release()
	r.push(item)
	r.publishQueue()
	if !r.busy {
		if err := a.kick(r); err != nil {
			return "", err
		}
		return now, nil
	}
	r.yield.Store(true)
	return later, nil
}

// QueueMessage queues a user message to run after the current turn, or immediately if idle.
func (a *Agent) QueueMessage(ctx context.Context, id, text string) (string, error) {
	if text = strings.TrimSpace(text); text == "" {
		return "", errors.New("Type the message to queue after /queue.")
	}
	return a.enqueue(ctx, id, queued{text: text}, "", "Queued for when the current reply finishes: “"+strs.Line(text)+"”.")
}

// pick identifies a queued item by ID or 1-based list position.
type pick struct {
	id    string
	place int
}

// missing returns a user-facing error when the target queued item cannot be found.
func (p pick) missing(listed []*agentv1.Pending) error {
	switch {
	case p.id != "":
		return errors.New("That message is no longer waiting. The agent read it or it was taken out.")
	case len(listed) == 0:
		return errors.New("No messages are waiting.")
	}
	return fmt.Errorf("There is no waiting message %d. Messages 1 to %d are waiting.", p.place, len(listed))
}

// of resolves pick against listed, returning the matching item and its 1-based index (r.mu held).
func (p pick) of(listed []*agentv1.Pending) (*agentv1.Pending, int, error) {
	for i, pending := range listed {
		if p.id != "" && pending.GetId() == p.id || p.id == "" && p.place == i+1 {
			return pending, i + 1, nil
		}
	}
	return nil, 0, p.missing(listed)
}

// queuedAt returns the index of the listed queue entry with id, or -1 (r.mu held).
func (r *run) queuedAt(id string) int {
	return slices.IndexFunc(r.queue, func(q queued) bool { return q.listed() && pendingID(q.seq) == id })
}

// steerOf returns the active user steer matching id for the main agent, or nil (r.mu held).
func (r *run) steerOf(id string) *steer {
	for _, s := range r.steering {
		if s.from == fromPerson && s.of == nil && pendingID(s.seq) == id {
			return s
		}
	}
	return nil
}

// onQueue runs change against the session's listed queue items under r.mu and returns the updated list.
func (a *Agent) onQueue(id string, change func(r *run, listed []*agentv1.Pending) (string, error)) (string, []*agentv1.Pending, error) {
	r, err := a.run(id)
	if err != nil {
		return "", nil, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	note, err := change(r, r.waitingMessages())
	if err != nil {
		return "", nil, err
	}
	return note, r.waitingMessages(), nil
}

// Queued returns the currently queued user messages and hold reason for a local run.
func (a *Agent) Queued(id string) ([]*agentv1.Pending, string, error) {
	r := a.here(id)
	if r == nil {
		return nil, "", nil
	}
	listed, held := r.waitingNow()
	return listed, held, nil
}

// waitingNow returns the run's listed queue items and hold reason.
func (r *run) waitingNow() ([]*agentv1.Pending, string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.waitingMessages(), r.heldWhy()
}

// pendingWords formats the delivery status label for a pending queue item.
func pendingWords(p *agentv1.Pending) string {
	switch p.GetState() {
	case agentv1.PendingState_PENDING_STATE_STEERING:
		if p.GetSubagent() != "" {
			return "for “" + p.GetSubagent() + "”, read at its next step"
		}
		if reached := p.GetReached(); len(reached) > 0 {
			return "read by " + quotedAnd(reached) + ", the agent reads it at its next step"
		}
		return "the agent reads it at its next step"
	case agentv1.PendingState_PENDING_STATE_HELD:
		return "held"
	}
	return "sent after this reply"
}

// quotedAnd joins names in typographic quotes with "and".
func quotedAnd(names []string) string {
	quoted := make([]string, len(names))
	for i, name := range names {
		quoted[i] = "“" + name + "”"
	}
	return strs.And(quoted)
}

// QueueList formats the session's waiting messages into a numbered list.
func (a *Agent) QueueList(id string) (string, error) {
	note, _, err := a.onQueue(id, func(r *run, listed []*agentv1.Pending) (string, error) {
		if len(listed) == 0 {
			return "No messages are waiting. Use /queue followed by a message to send it after the current reply.", nil
		}
		lines := []string{"Waiting for the agent:"}
		if why := r.heldWhy(); why != "" {
			lines[0] = "Waiting for the agent, held because " + why + ". /queue send sends them now:"
		}
		for i, p := range listed {
			lines = append(lines, fmt.Sprintf("%d. %s · %s", i+1, strs.Line(p.GetText()), pendingWords(p)))
		}
		return strings.Join(lines, "\n"), nil
	})
	return note, err
}

// editQueued replaces the text of a queued or un-dispatched steer item, updating its admission row.
func (a *Agent) editQueued(id string, p pick, text string) (string, []*agentv1.Pending, error) {
	return a.onQueue(id, func(r *run, listed []*agentv1.Pending) (string, error) {
		pending, n, err := p.of(listed)
		if err != nil {
			return "", err
		}
		if text = strings.TrimSpace(text); text == "" {
			return "", errors.New("Type the new text of the message.")
		}
		if s := r.steerOf(pending.GetId()); s != nil {
			if len(s.reached) > 0 {
				return "", errors.New("Subagents read that message already, so it can't change. Take it out and send another.")
			}
			a.settleAdmission(r, s.admission)
			// Clear chat-platform header prefix from edited text.
			s.text, s.display, s.byline = text, "", byline{author: s.author}
			s.admission = a.admit(r, text, s.byline)
		} else {
			item := &r.queue[r.queuedAt(pending.GetId())]
			if item.late {
				return "", fmt.Errorf("Waiting message %d was not changed because it is a background result. Send it or remove it.", n)
			}
			a.settleAdmission(r, item.admission)
			// A hidden send stays hidden, a live voice delegation stays live and a quiet wakeup stays quiet. A title preview belongs to
			// the text replaced.
			item.text, item.display = text, ""
			item.byline = byline{author: item.author, unshown: item.unshown, live: item.live, spoken: item.spoken, quietWake: item.quietWake}
			item.admission = a.admit(r, text, item.byline)
			*item = item.voiced()
		}
		r.publishQueue()
		return fmt.Sprintf("Waiting message %d is now “%s”.", n, strs.Line(text)), nil
	})
}

// removeQueued removes a pending item from the queue or active steers and settles its ledger row.
func (a *Agent) removeQueued(id string, p pick) (string, []*agentv1.Pending, error) {
	return a.onQueue(id, func(r *run, listed []*agentv1.Pending) (string, error) {
		pending, n, err := p.of(listed)
		if err != nil {
			return "", err
		}
		a.dropPending(r, pending.GetId())
		r.unhold()
		r.publishQueue()
		return fmt.Sprintf("Took out waiting message %d: “%s”.", n, strs.Line(pending.GetText())), nil
	})
}

// dropPending removes the listed item by id from r.queue or r.steering and settles its admission row (r.mu held).
func (a *Agent) dropPending(r *run, id string) {
	if s := r.steerOf(id); s != nil {
		s.dropped = true
		r.steering = slices.DeleteFunc(r.steering, func(other *steer) bool { return other == s })
		a.settleAdmission(r, s.admission)
		return
	}
	if at := r.queuedAt(id); at >= 0 {
		a.settleAdmission(r, r.queue[at].admission)
		r.queue[at].ticket.end(turnEnd{stopped: true})
		if owed := r.queue[at].delegations(); len(owed) > 0 {
			a.outside(func() {
				for _, id := range owed {
					a.async.told(id)
				}
			})
		}
		r.queue = slices.Delete(r.queue, at, at+1)
	}
}

// moveQueued reorders a queued item to 1-based position to (within queue items, or all listed items when listed is true).
func (a *Agent) moveQueued(id string, p pick, to int, listed bool) (string, []*agentv1.Pending, error) {
	return a.onQueue(id, func(r *run, waiting []*agentv1.Pending) (string, error) {
		pending, n, err := p.of(waiting)
		if err != nil {
			return "", err
		}
		var places []int
		for i, q := range r.queue {
			if q.listed() {
				places = append(places, i)
			}
		}
		// Active steering items are listed first, followed by queued items.
		first, slot := 1, to
		if listed {
			first = len(waiting) - len(places) + 1
			slot = to - first + 1
		}
		from := slices.Index(places, r.queuedAt(pending.GetId()))
		switch {
		case from < 0:
			return "", errors.New("That message steers the reply running, so it goes at the agent's next step and has no place to move to.")
		case slot < 1 || slot > len(places):
			return "", fmt.Errorf("Queued messages go from place %d to %d.", first, first+len(places)-1)
		}
		if from != slot-1 {
			order := make([]queued, len(places))
			for i, at := range places {
				order[i] = r.queue[at]
			}
			moved := order[from]
			order = slices.Insert(slices.Delete(order, from, from+1), slot-1, moved)
			for i, at := range places {
				r.queue[at] = order[i]
			}
			r.publishQueue()
		}
		if listed {
			return fmt.Sprintf("Moved waiting message %d to place %d.", n, to), nil
		}
		return fmt.Sprintf("Moved waiting message %d to position %d in the queue.", n, to), nil
	})
}

// steerQueued promotes a queued message to active steering for the running turn and its subagents.
func (a *Agent) steerQueued(ctx context.Context, id string, p pick) (string, []*agentv1.Pending, error) {
	var moved *steer
	note, listed, err := a.onQueue(id, func(r *run, listed []*agentv1.Pending) (string, error) {
		pending, n, err := p.of(listed)
		if err != nil {
			return "", err
		}
		at := r.queuedAt(pending.GetId())
		switch {
		case at < 0:
			return "", errors.New("That message steers the reply running already.")
		case r.queue[at].late:
			return "", fmt.Errorf("Waiting message %d was not added to the running reply because it is a background result. /queue send "+
				"sends it in its own reply.", n)
		case !r.busy || r.child != nil:
			return "", errors.New("No reply is running, so the message goes as the next one.")
		case r.queue[at].mixture != "":
			return "", errors.New("That message goes through an agent mixture, which answers it in a separate reply, so it can't be added to " +
				"the running reply.")
		}
		q := r.queue[at]
		r.queue = slices.Delete(r.queue, at, at+1)
		// Notify waiters that the queued turn ticket will not run independently.
		q.ticket.end(turnEnd{})
		moved = &steer{seq: q.seq, text: q.text, display: q.display, from: fromPerson, voice: q.voice, admission: q.admission, platform: q.platform,
			byline: q.byline}
		r.steering = append(r.steering, moved)
		r.joined(q.asker.ID)
		r.yield.Store(true)
		r.unhold()
		r.publishQueue()
		return fmt.Sprintf("The agent reads waiting message %d at its next step.", n), nil
	})
	if err != nil || moved == nil {
		return note, listed, err
	}
	r, err := a.run(id)
	if err != nil {
		return note, listed, nil
	}
	for _, c := range a.owned(ctx, id) {
		a.share(r, moved, c)
	}
	return note, listed, nil
}

// releaseQueue clears the hold state and dispatches held queue items.
func (a *Agent) releaseQueue(id string) (string, []*agentv1.Pending, error) {
	return a.onQueue(id, func(r *run, _ []*agentv1.Pending) (string, error) {
		if r.heldWhy() == "" {
			return "Nothing is held, so the waiting messages go in their turn.", nil
		}
		held := r.held != ""
		count := len(slices.DeleteFunc(slices.Clone(r.queue), func(q queued) bool { return !q.late && !(held && q.mine()) }))
		r.release()
		if err := a.kick(r); err != nil {
			return "", err
		}
		return "Sending " + strs.Count(count, "held message") + " now.", nil
	})
}

// ClearQueue removes all listed pending items, waits for their ledger cancellations, and clears any leftover queued rows when idle.
func (a *Agent) ClearQueue(ctx context.Context, id string) (string, error) {
	note, _, err := a.onQueue(id, func(r *run, listed []*agentv1.Pending) (string, error) {
		if len(listed) == 0 {
			return "No messages are waiting.", nil
		}
		for _, p := range listed {
			a.dropPending(r, p.GetId())
		}
		r.unhold()
		r.publishQueue()
		return "Took out " + strs.Count(len(listed), "waiting message") + ".", nil
	})
	if err != nil {
		return "", err
	}
	if r := a.here(id); r != nil {
		_ = r.ledger.settled(ctx)
		r.mu.Lock()
		idle := !r.busy
		r.mu.Unlock()
		if idle {
			if store, err := a.store(); err == nil {
				if pending, err := store.Ledger().List(ctx, id, true); err == nil {
					for _, row := range pending {
						if row.Status == authority.AdmissionQueued {
							cancelRow(ctx, store, id, row.ID)
						}
					}
				}
			}
		}
	}
	return note, nil
}

// EditQueued updates the text of 1-based waiting message n.
func (a *Agent) EditQueued(_ context.Context, id string, n int, text string) (string, error) {
	note, _, err := a.editQueued(id, pick{place: n}, text)
	return note, err
}

// QueuedText says what 1-based waiting message n holds and how to replace it, for /queue edit N given no new text. A client that
// edits the message in place reads it with ListQueue and sends the new text with EditQueued.
func (a *Agent) QueuedText(_ context.Context, id string, n int) (string, error) {
	note, _, err := a.onQueue(id, func(_ *run, listed []*agentv1.Pending) (string, error) {
		pending, place, err := pick{place: n}.of(listed)
		if err != nil {
			return "", err
		}
		if pending.GetResult() {
			return fmt.Sprintf("Waiting message %d is a background result, so its text can't change. Send it or remove it.", place), nil
		}
		return fmt.Sprintf("Waiting message %d is “%s”. Send /queue edit %d followed by the new text to replace it.", place,
			strs.Line(pending.GetText()), place), nil
	})
	return note, err
}

// RemoveQueued deletes 1-based waiting message n.
func (a *Agent) RemoveQueued(_ context.Context, id string, n int) (string, error) {
	note, _, err := a.removeQueued(id, pick{place: n})
	return note, err
}

// MoveQueued moves 1-based waiting message n to 1-based list position to.
func (a *Agent) MoveQueued(_ context.Context, id string, n, to int) (string, error) {
	note, _, err := a.moveQueued(id, pick{place: n}, to, true)
	return note, err
}

// SteerQueued promotes 1-based waiting message n to active steering.
func (a *Agent) SteerQueued(ctx context.Context, id string, n int) (string, error) {
	note, _, err := a.steerQueued(ctx, id, pick{place: n})
	return note, err
}

// ReleaseQueue dispatches held queue items immediately.
func (a *Agent) ReleaseQueue(_ context.Context, id string) (string, error) {
	note, _, err := a.releaseQueue(id)
	return note, err
}

// leave preserves unconsumed steers and queued user messages across run teardown and returns unconsumed background results to the ledger (r.mu held).
func (a *Agent) leave(r *run) {
	for _, s := range r.steering {
		if s.from == fromPerson && s.of == nil {
			s.dropped = s.to != nil
			r.place(s.queued(r.asker))
		}
	}
	r.steering = nil
	var kept, going []queued
	var owed []string
	for _, q := range r.queue {
		// Preserve items queued after an idle close for handOn to transfer.
		if q.idle {
			going = append(going, q)
			continue
		}
		if q.auto {
			a.settleAdmission(r, q.admission)
			q.ticket.end(turnEnd{stopped: true})
			continue
		}
		// Return unconsumed background results to the coordination ledger.
		if q.owed != "" {
			owed = append(owed, q.delegations()...)
			continue
		}
		// Notify callers waiting on user messages that their turns stopped before running.
		q.ticket.end(turnEnd{stopped: true})
		q.ticket = nil
		kept = append(kept, q)
	}
	r.queue = going
	r.publishQueue()
	a.async.giveBack(owed)
	if len(kept) == 0 {
		return
	}
	id := r.sessionID()
	a.mu.Lock()
	a.left[id] = append(a.left[id], kept...)
	again := a.runs[id]
	a.mu.Unlock()
	// Transfer saved items immediately if a replacement run is already active.
	if again != nil && again != r {
		a.aside(func() { a.restoreLeft(again, nil) })
	}
}

// restoreLeft re-queues inputs preserved from a previous run, holding closed-session inputs until the user sends another message.
func (a *Agent) restoreLeft(r *run, still func(admission string) bool) {
	id := r.sessionID()
	a.mu.Lock()
	kept := a.left[id]
	delete(a.left, id)
	a.mu.Unlock()
	if still != nil {
		kept = slices.DeleteFunc(kept, func(q queued) bool { return !still(q.admission) })
	}
	if len(kept) == 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	// Hold inputs from a closed run unless a new user message arrived after idle close.
	closed, sent := false, false
	for _, q := range kept {
		q.seq = 0
		if q.carried {
			q.admission, q.carried = a.admit(r, q.text, q.byline), false
		}
		closed = closed || !q.idle
		sent = sent || q.idle && q.mine()
		q.idle = false
		if q.notice {
			r.pushNotice(q)
		} else {
			r.push(q)
		}
	}
	if closed && !sent {
		r.holdQueue(heldClosed, "")
		if slices.ContainsFunc(kept, queued.mine) {
			a.notify(r, "What you sent before the session was closed waits in the queue. It goes with your next message, or /queue send sends it now.")
		}
	}
	if err := a.kick(r); err != nil {
		log.Debug().Str("session", id).Err(err).Msg("Failed to dispatch restored queue items from closed session")
	}
}

// ListQueue returns the pending queue items and hold reason for a local run.
func (s *service) ListQueue(ctx context.Context, request *agentv1.ListQueueRequest) (*agentv1.ListQueueResponse, error) {
	id, err := s.agent.scopedTip(ctx, request.GetProfile(), request.GetSessionId())
	if err != nil {
		return nil, err
	}
	messages, held, err := s.agent.Queued(id)
	if err != nil {
		return nil, err
	}
	return &agentv1.ListQueueResponse{Messages: messages, Held: held}, nil
}

func (s *service) EditQueued(ctx context.Context, request *agentv1.EditQueuedRequest) (*agentv1.EditQueuedResponse, error) {
	request.Text = pasted.Sanitize(request.GetText())
	r, err := s.agent.gate(ctx, request.GetProfile(), request.GetSessionId())
	if err != nil {
		return nil, err
	}
	said, messages, err := s.agent.editQueued(r.sessionID(), pick{id: request.GetId()}, request.GetText())
	if err != nil {
		return nil, refusal(err)
	}
	return &agentv1.EditQueuedResponse{Said: said, Messages: messages}, nil
}

// RemoveQueued takes a waiting message out of the session's queue, once per request ID.
func (s *service) RemoveQueued(ctx context.Context, request *agentv1.RemoveQueuedRequest) (*agentv1.RemoveQueuedResponse, error) {
	return once(ctx, s.agent, &s.keyed.removeQueued, request.GetProfile(), request.GetRequestId(), []string{request.GetSessionId()},
		func(ctx context.Context) (*agentv1.RemoveQueuedResponse, error) {
			r, err := s.agent.gate(ctx, request.GetProfile(), request.GetSessionId())
			if err != nil {
				return nil, err
			}
			said, messages, err := s.agent.removeQueued(r.sessionID(), pick{id: request.GetId()})
			if err != nil {
				return nil, refusal(err)
			}
			return &agentv1.RemoveQueuedResponse{Said: said, Messages: messages}, nil
		})
}

func (s *service) MoveQueued(ctx context.Context, request *agentv1.MoveQueuedRequest) (*agentv1.MoveQueuedResponse, error) {
	r, err := s.agent.gate(ctx, request.GetProfile(), request.GetSessionId())
	if err != nil {
		return nil, err
	}
	said, messages, err := s.agent.moveQueued(r.sessionID(), pick{id: request.GetId()}, int(request.GetTo()), false)
	if err != nil {
		return nil, refusal(err)
	}
	return &agentv1.MoveQueuedResponse{Said: said, Messages: messages}, nil
}

// SteerQueued hands a waiting message to the running reply, once per request ID.
func (s *service) SteerQueued(ctx context.Context, request *agentv1.SteerQueuedRequest) (*agentv1.SteerQueuedResponse, error) {
	return once(ctx, s.agent, &s.keyed.steerQueued, request.GetProfile(), request.GetRequestId(), []string{request.GetSessionId()},
		func(ctx context.Context) (*agentv1.SteerQueuedResponse, error) {
			r, err := s.agent.gate(ctx, request.GetProfile(), request.GetSessionId())
			if err != nil {
				return nil, err
			}
			said, messages, err := s.agent.steerQueued(ctx, r.sessionID(), pick{id: request.GetId()})
			if err != nil {
				return nil, refusal(err)
			}
			return &agentv1.SteerQueuedResponse{Said: said, Messages: messages}, nil
		})
}

// ReleaseQueue sends the session's held messages now, once per request ID.
func (s *service) ReleaseQueue(ctx context.Context, request *agentv1.ReleaseQueueRequest) (*agentv1.ReleaseQueueResponse, error) {
	return once(ctx, s.agent, &s.keyed.releaseQueue, request.GetProfile(), request.GetRequestId(), []string{request.GetSessionId()},
		func(ctx context.Context) (*agentv1.ReleaseQueueResponse, error) {
			r, err := s.agent.gate(ctx, request.GetProfile(), request.GetSessionId())
			if err != nil {
				return nil, err
			}
			said, messages, err := s.agent.releaseQueue(r.sessionID())
			if err != nil {
				return nil, refusal(err)
			}
			return &agentv1.ReleaseQueueResponse{Said: said, Messages: messages}, nil
		})
}

func (s *service) ClearQueue(ctx context.Context, request *agentv1.ClearQueueRequest) (*agentv1.ClearQueueResponse, error) {
	r, err := s.agent.gate(ctx, request.GetProfile(), request.GetSessionId())
	if err != nil {
		return nil, err
	}
	said, err := s.agent.ClearQueue(ctx, r.sessionID())
	if err != nil {
		return nil, refusal(err)
	}
	return &agentv1.ClearQueueResponse{Said: said}, nil
}
