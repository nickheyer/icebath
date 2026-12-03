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
)

// What a message waiting its turn shows as, the text the person typed
func (q queued) shown() string {
	if q.display != "" {
		return q.display
	}
	return q.text
}

// Whether the person sent the message, so the queue lists it: notices, compressions, the prompts that continue a goal and what runs
// nobody types into send are the session's own
func (q queued) mine() bool {
	return !q.notice && !q.hidden && q.compact == nil && !q.auto
}

// Tells the windows the messages that wait their turn, r.mu held
func (r *run) publishQueue() {
	r.publish(queueEvent(r))
}

func queueEvent(r *run) *agentv1.WatchResponse {
	return &agentv1.WatchResponse{Event: &agentv1.WatchResponse_Queue{Queue: &agentv1.Queue{Messages: r.waitingMessages(), Held: r.held}}}
}

// A message that waits as one line of a note
func queueLine(text string) string {
	return strs.Head(strs.Line(text), 80)
}

// Puts a message on the session's queue, shown as its display when the model is sent text other than what the person typed and sent
// through its mixture when it names one, and starts the turn when none runs: the note now when it starts at once, the note later when a
// reply runs and it waits for it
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
	item := r.said(message.text, false).admitted(a.admit(r, message.text))
	item.display, item.mixture, item.ticket = cmp.Or(message.display, item.display), message.mixture, message.ticket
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
	return a.enqueue(ctx, id, queued{text: text}, "", "Queued for when the current reply finishes: “"+steerPreview(text)+"”.")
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

// Place in the queue of the message of the id, -1 for none, r.mu held
func (r *run) queuedAt(id string) int {
	return slices.IndexFunc(r.queue, func(q queued) bool { return q.mine() && pendingID(q.seq) == id })
}

// The person's steer of the id at the session's own agent, nil for none, r.mu held
func (r *run) steerOf(id string) *steer {
	for _, s := range r.steering {
		if s.from == fromPerson && s.of == nil && pendingID(s.seq) == id {
			return s
		}
	}
	return nil
}

// Runs a look at or a change of the messages the person sent that the agent has not read, under the session's lock: the change gets them
// as the queue lists them; what it says comes back with the messages that wait after it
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

// The messages the person sent that the agent has not read yet, in the order they go, and why those held wait; none for a session this
// process does not run, which it does not take to tell
func (a *Agent) Queued(id string) ([]*agentv1.Pending, string, error) {
	r := a.here(id)
	if r == nil {
		return nil, "", nil
	}
	listed, held := r.waitingNow()
	return listed, held, nil
}

// The messages the person sent that the agent of the run has not read yet, in the order they go, and why those held wait
func (r *run) waitingNow() ([]*agentv1.Pending, string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.waitingMessages(), r.held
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

// Names in quotes as a person lists them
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
		if r.held != "" {
			lines[0] = "Waiting for the agent, held because " + r.held + ". /queue send sends them now:"
		}
		for i, p := range listed {
			lines = append(lines, fmt.Sprintf("%d. %s · %s", i+1, queueLine(p.GetText()), pendingWords(p)))
		}
		return strings.Join(lines, "\n"), nil
	})
	return note, err
}

// Gives the waiting message new text, the images it hands the model kept; the store keeps the new text, so a restart sends what waits now.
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
			s.text, s.display, s.admission = text, "", a.admit(r, text)
		} else {
			item := &r.queue[r.queuedAt(pending.GetId())]
			a.settleAdmission(r, item.admission)
			item.text, item.display = text, ""
			item.admission = a.admit(r, text)
		}
		r.publishQueue()
		return fmt.Sprintf("Waiting message %d is now “%s”.", n, queueLine(text)), nil
	})
}

// Takes the waiting message out, its record in the store settled; a steer goes from the subagents that did not read it yet too
func (a *Agent) removeQueued(id string, p pick) (string, []*agentv1.Pending, error) {
	return a.onQueue(id, func(r *run, listed []*agentv1.Pending) (string, error) {
		pending, n, err := p.of(listed)
		if err != nil {
			return "", err
		}
		a.dropPending(r, pending.GetId())
		r.unhold()
		r.publishQueue()
		return fmt.Sprintf("Took out waiting message %d: “%s”.", n, queueLine(pending.GetText())), nil
	})
}

// Takes the person's message of the id out of the queue or the steering of the reply, its record in the store settled and what waited for
// its turn told it was stopped, r.mu held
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
			if q.mine() {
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
		return fmt.Sprintf("Moved waiting message %d to place %d among the queued ones.", n, to), nil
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
		case !r.busy || r.child != nil:
			return "", errors.New("No reply is running, so the message goes as the next one.")
		case r.queue[at].mixture != "":
			return "", errors.New("That message goes through a mixture of agents, which answers it as a reply of its own, so it can't be added to " +
				"the reply running.")
		}
		q := r.queue[at]
		r.queue = slices.Delete(r.queue, at, at+1)
		// The message starts no turn of its own any more, which what waited for that turn hears
		q.ticket.end(turnEnd{})
		moved = &steer{seq: q.seq, text: q.text, display: q.display, from: fromPerson, voice: q.voice, admission: q.admission, platform: q.platform}
		r.steering = append(r.steering, moved)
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
		if r.held == "" {
			return "Nothing is held, so the waiting messages go in their turn.", nil
		}
		count := len(slices.DeleteFunc(slices.Clone(r.queue), func(q queued) bool { return !q.mine() }))
		r.release()
		if err := a.kick(r); err != nil {
			return "", err
		}
		return "Sending " + strs.Count(count, "held message") + " now.", nil
	})
}

// Takes every message the person sent that the agent has not read out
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

// Keeps what the session was sent that its agent has not read for when the session is run again, the session let go of: the person's
// steers among it as their messages, those for one subagent taken back from it so it is read once; what runs nobody types into sent hears
// that its turn was stopped, its record settled, and so does what waited for the turn of a message the person sent. r.mu held
func (a *Agent) leave(r *run) {
	for _, s := range r.steering {
		if s.from == fromPerson && s.of == nil {
			s.dropped = s.to != nil
			r.place(s.queued())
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
		// What waited for the turn of a message the person sent hears that it does not run now: the message is kept for when the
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

// Puts back what the session was sent before it was let go of: what the person sent held until they send another message or send it from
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
	// What a closed session was sent waits for the person, unless they sent a message after a run was let go of for want of work, which
	// sends it all, as their next message would
	closed, sent := false, false
	for _, q := range kept {
		q.seq = 0
		if q.carried {
			q.admission, q.carried = a.admit(r, q.text), false
		}
		closed = closed || !q.idle
		sent = sent || q.idle && q.mine()
		q.idle = false
		r.push(q)
	}
	if closed && !sent {
		r.hold(heldClosed, "")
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
