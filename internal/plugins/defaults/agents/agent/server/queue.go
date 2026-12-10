package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/rs/zerolog/log"

	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Why what waits in a session's queue is held out of line, as the session says it after "held because"
const (
	heldClosed  = "the session was closed"
	heldStopped = "icebath stopped"
	heldLate    = "a background result was not sent automatically"
)

// What a message waiting its turn shows as, the text the user typed
func (q queued) shown() string {
	if q.display != "" {
		return q.display
	}
	return q.text
}

// Whether the user sent the message, so the queue lists it: notices, compressions, the prompts that continue a goal and what runs
// nobody types into send are the session's own
func (q queued) mine() bool {
	return !q.notice && !q.hidden && q.compact == nil && !q.auto
}

// listed reports whether the queue lists the message for the user: a message they sent, or a late background result that waits for them.
func (q queued) listed() bool {
	return q.mine() || q.late
}

// Tells the windows the messages that wait their turn, r.mu held
func (r *run) publishQueue() {
	r.publish(queueEvent(r))
}

func queueEvent(r *run) *agentv1.WatchResponse {
	return &agentv1.WatchResponse{Event: &agentv1.WatchResponse_Queue{Queue: &agentv1.Queue{Messages: r.waitingMessages(), Held: r.heldWhy()}}}
}

// enqueue puts a message on the session's queue, showing its display text when the model gets text other than the user's typed text, and
// sending it through its mixture when a mixture is set. It starts the turn when no turn is running. It returns the now note when the turn
// starts immediately, or the later note when a reply is running and the message waits for that reply.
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
	// A message a command queues for its sender is written by them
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

// Queues the message for after the reply running whatever enter does while the agent works, starting it now when none runs
func (a *Agent) QueueMessage(ctx context.Context, id, text string) (string, error) {
	if text = strings.TrimSpace(text); text == "" {
		return "", errors.New("Type the message to queue after /queue.")
	}
	return a.enqueue(ctx, id, queued{text: text}, "", "Queued for when the current reply finishes: “"+strs.Line(text)+"”.")
}

// A message that waits, named by its id or by its place among those the queue lists, from 1
type pick struct {
	id    string
	place int
}

// Refusal of a message no longer waiting, or of a place none holds
func (p pick) missing(listed []*agentv1.Pending) error {
	switch {
	case p.id != "":
		return errors.New("That message is no longer waiting. The agent read it or it was taken out.")
	case len(listed) == 0:
		return errors.New("No messages are waiting.")
	}
	return fmt.Errorf("There is no waiting message %d. Messages 1 to %d are waiting.", p.place, len(listed))
}

// The message the pick names among those listed, with its place, r.mu held
func (p pick) of(listed []*agentv1.Pending) (*agentv1.Pending, int, error) {
	for i, pending := range listed {
		if p.id != "" && pending.GetId() == p.id || p.id == "" && p.place == i+1 {
			return pending, i + 1, nil
		}
	}
	return nil, 0, p.missing(listed)
}

// queuedAt returns the queue index of the listed message with the id, with r.mu held. It returns -1 when the queue does not list one.
func (r *run) queuedAt(id string) int {
	return slices.IndexFunc(r.queue, func(q queued) bool { return q.listed() && pendingID(q.seq) == id })
}

// The user's steer of the id at the session's own agent, nil for none, r.mu held
func (r *run) steerOf(id string) *steer {
	for _, s := range r.steering {
		if s.from == fromPerson && s.of == nil && pendingID(s.seq) == id {
			return s
		}
	}
	return nil
}

// Runs a look at or a change of the messages the user sent that the agent has not read, under the session's lock: the change gets them
// as the queue lists them. What it says comes back with the messages that wait after it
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

// The messages the user sent that the agent has not read yet, in the order they go, and why those held wait. None for a session this
// process does not run, which it does not take to tell
func (a *Agent) Queued(id string) ([]*agentv1.Pending, string, error) {
	r := a.here(id)
	if r == nil {
		return nil, "", nil
	}
	listed, held := r.waitingNow()
	return listed, held, nil
}

// The messages the user sent that the agent of the run has not read yet, in the order they go, and why those held wait
func (r *run) waitingNow() ([]*agentv1.Pending, string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.waitingMessages(), r.heldWhy()
}

// Where a waiting message is, as a note of the session says it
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

// Names in quotes as a user lists them
func quotedAnd(names []string) string {
	quoted := make([]string, len(names))
	for i, name := range names {
		quoted[i] = "“" + name + "”"
	}
	return strs.And(quoted)
}

// The waiting messages as numbered lines of a note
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

// Gives the waiting message new text, the images it hands the model kept. The store keeps the new text, so a restart sends what waits now.
// A steer some subagent read already stays as it is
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
			// The new text is all its writer's own words, with nothing a chat put above them
			s.text, s.display, s.byline = text, "", byline{author: s.author}
			s.admission = a.admit(r, text, s.byline)
		} else {
			item := &r.queue[r.queuedAt(pending.GetId())]
			if item.late {
				return "", fmt.Errorf("Waiting message %d was not changed because it is a background result. Send it or remove it.", n)
			}
			a.settleAdmission(r, item.admission)
			item.text, item.display, item.byline = text, "", byline{author: item.author}
			item.admission = a.admit(r, text, item.byline)
		}
		r.publishQueue()
		return fmt.Sprintf("Waiting message %d is now “%s”.", n, strs.Line(text)), nil
	})
}

// Takes the waiting message out, its record in the store settled. A steer goes from the subagents that did not read it yet too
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

// dropPending removes the listed message with the id from the queue or from the running reply's steering, with r.mu held. The message's
// record in the store is settled, and a caller that waited for its turn is notified that the turn was stopped. A late background result
// that the user removes is recorded as received, so it is not offered again.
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
		if owed := r.queue[at].owed; owed != "" {
			a.outside(func() { a.async.told(owed) })
		}
		r.queue = slices.Delete(r.queue, at, at+1)
	}
}

// Puts the queued or held message at place to among them, from 1, or with listed at place to among every message the queue lists, as
// /queue list numbers them. Each message keeps its id, so a change that names it after the move still finds it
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
		// The messages steering the reply are listed first, and the queued ones take the places after them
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

// Has the agent read the queued message at the next step of the reply running and every subagent running under it, rather than once the
// reply ends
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
		// The message starts no turn of its own any more, which what waited for that turn hears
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

// Sends the held messages now, in their order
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

// Takes every message the user sent that the agent has not read out
func (a *Agent) ClearQueue(_ context.Context, id string) (string, error) {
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
	return note, err
}

// Gives waiting message n, counting from 1, new text
func (a *Agent) EditQueued(_ context.Context, id string, n int, text string) (string, error) {
	note, _, err := a.editQueued(id, pick{place: n}, text)
	return note, err
}

// Takes waiting message n out, counting from 1
func (a *Agent) RemoveQueued(_ context.Context, id string, n int) (string, error) {
	note, _, err := a.removeQueued(id, pick{place: n})
	return note, err
}

// Puts waiting message n at place to, both counting from 1 as /queue list numbers the messages
func (a *Agent) MoveQueued(_ context.Context, id string, n, to int) (string, error) {
	note, _, err := a.moveQueued(id, pick{place: n}, to, true)
	return note, err
}

// Has the agent read waiting message n, counting from 1, at the next step of the reply running
func (a *Agent) SteerQueued(ctx context.Context, id string, n int) (string, error) {
	note, _, err := a.steerQueued(ctx, id, pick{place: n})
	return note, err
}

// Sends the held messages now
func (a *Agent) ReleaseQueue(_ context.Context, id string) (string, error) {
	note, _, err := a.releaseQueue(id)
	return note, err
}

// Keeps what the session was sent that its agent has not read for when the session is run again, the session let go of: the user's
// steers among it as their messages, those for one subagent taken back from it so it is read once. What runs nobody types into sent hears
// that its turn was stopped, its record settled, and so does what waited for the turn of a message the user sent. r.mu held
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
		// What was sent after a run was let go of for want of work stays for handOn, which takes it to the session's next run
		if q.idle {
			going = append(going, q)
			continue
		}
		if q.auto {
			a.settleAdmission(r, q.admission)
			q.ticket.end(turnEnd{stopped: true})
			continue
		}
		// A background result goes back to the ledger, which tells it to whichever process runs the session next
		if q.owed != "" {
			owed = append(owed, q.owed)
			continue
		}
		// What waited for the turn of a message the user sent hears that it does not run now: the message is kept for when the
		// session is held again, and nothing waits for it then
		q.ticket.end(turnEnd{stopped: true})
		q.ticket = nil
		kept = append(kept, q)
	}
	r.queue = going
	r.publishQueue()
	if a.async != nil {
		a.async.giveBack(owed)
	}
	if len(kept) == 0 {
		return
	}
	id := r.sessionID()
	a.mu.Lock()
	a.left[id] = append(a.left[id], kept...)
	again := a.runs[id]
	a.mu.Unlock()
	// The session was run again before its turn ended, so what it kept goes to its new run now
	if again != nil && again != r {
		a.aside(func() { a.restoreLeft(again, nil) })
	}
}

// Puts back what the session was sent before it was let go of: what the user sent held until they send another message or send it from
// the queue, the rest, such as a background result, going in its turn. Still says which records of the store still wait, nil for all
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
	// What a closed session was sent waits for the user, unless they sent a message after a run was let go of for want of work, which
	// sends it all, as their next message would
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
		log.Debug().Str("session", id).Err(err).Msg("Could not send on what a closed session was sent")
	}
}

// What waits in the session's queue: the run's when this process runs it, none otherwise, as only the process that runs a session keeps
// its queue; read-only, so nothing is taken
func (s *service) ListQueue(ctx context.Context, request *agentv1.ListQueueRequest) (*agentv1.ListQueueResponse, error) {
	if err := s.agent.scoped(ctx, request.GetProfile(), request.GetSessionId()); err != nil {
		return nil, err
	}
	messages, held, err := s.agent.Queued(request.GetSessionId())
	if err != nil {
		return nil, err
	}
	return &agentv1.ListQueueResponse{Messages: messages, Held: held}, nil
}

func (s *service) EditQueued(ctx context.Context, request *agentv1.EditQueuedRequest) (*agentv1.EditQueuedResponse, error) {
	if _, err := s.agent.gate(ctx, request.GetProfile(), request.GetSessionId()); err != nil {
		return nil, err
	}
	said, messages, err := s.agent.editQueued(request.GetSessionId(), pick{id: request.GetId()}, request.GetText())
	if err != nil {
		return nil, refusal(err)
	}
	return &agentv1.EditQueuedResponse{Said: said, Messages: messages}, nil
}

func (s *service) RemoveQueued(ctx context.Context, request *agentv1.RemoveQueuedRequest) (*agentv1.RemoveQueuedResponse, error) {
	if _, err := s.agent.gate(ctx, request.GetProfile(), request.GetSessionId()); err != nil {
		return nil, err
	}
	said, messages, err := s.agent.removeQueued(request.GetSessionId(), pick{id: request.GetId()})
	if err != nil {
		return nil, refusal(err)
	}
	return &agentv1.RemoveQueuedResponse{Said: said, Messages: messages}, nil
}

func (s *service) MoveQueued(ctx context.Context, request *agentv1.MoveQueuedRequest) (*agentv1.MoveQueuedResponse, error) {
	if _, err := s.agent.gate(ctx, request.GetProfile(), request.GetSessionId()); err != nil {
		return nil, err
	}
	said, messages, err := s.agent.moveQueued(request.GetSessionId(), pick{id: request.GetId()}, int(request.GetTo()), false)
	if err != nil {
		return nil, refusal(err)
	}
	return &agentv1.MoveQueuedResponse{Said: said, Messages: messages}, nil
}

func (s *service) SteerQueued(ctx context.Context, request *agentv1.SteerQueuedRequest) (*agentv1.SteerQueuedResponse, error) {
	if _, err := s.agent.gate(ctx, request.GetProfile(), request.GetSessionId()); err != nil {
		return nil, err
	}
	said, messages, err := s.agent.steerQueued(ctx, request.GetSessionId(), pick{id: request.GetId()})
	if err != nil {
		return nil, refusal(err)
	}
	return &agentv1.SteerQueuedResponse{Said: said, Messages: messages}, nil
}

func (s *service) ReleaseQueue(ctx context.Context, request *agentv1.ReleaseQueueRequest) (*agentv1.ReleaseQueueResponse, error) {
	if _, err := s.agent.gate(ctx, request.GetProfile(), request.GetSessionId()); err != nil {
		return nil, err
	}
	said, messages, err := s.agent.releaseQueue(request.GetSessionId())
	if err != nil {
		return nil, refusal(err)
	}
	return &agentv1.ReleaseQueueResponse{Said: said, Messages: messages}, nil
}

func (s *service) ClearQueue(ctx context.Context, request *agentv1.ClearQueueRequest) (*agentv1.ClearQueueResponse, error) {
	if _, err := s.agent.gate(ctx, request.GetProfile(), request.GetSessionId()); err != nil {
		return nil, err
	}
	said, err := s.agent.ClearQueue(ctx, request.GetSessionId())
	if err != nil {
		return nil, refusal(err)
	}
	return &agentv1.ClearQueueResponse{Said: said}, nil
}
