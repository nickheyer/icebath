package approvals

// A background child's hold on the prompts of the session it was dispatched from, taken when it is dispatched and let go when it ends, so
// its prompts reach the windows and chats that show that session after the turn that dispatched it ended. A prompt nothing can show while
// the lease is held is refused at once, never left waiting where nobody sees it
type Lease struct {
	a *Approvals
	// Session whose windows and chats show the child's prompts
	session string
	// Held, until the child ends or the session is let go of; a.mu guards it
	active bool
}

// Takes a lease on the session's prompts for a background child dispatched from it, which the child lets go of with Release once it ends
func (a *Approvals) Acquire(session string) *Lease {
	l := &Lease{a: a, session: session, active: true}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.leases == nil {
		a.leases = map[string]map[*Lease]struct{}{}
	}
	if a.leases[session] == nil {
		a.leases[session] = map[*Lease]struct{}{}
	}
	a.leases[session][l] = struct{}{}
	return l
}

// Lets go of the lease as its child ends: the prompts of the child still waiting are withdrawn, their waits woken, and the windows of the
// session told. Releasing it again does nothing
func (l *Lease) Release() {
	if l == nil || l.a == nil {
		return
	}
	a := l.a
	a.mu.Lock()
	l.active = false
	a.dropLease(l)
	var ended []*prompt
	var notify func()
	if s := a.sessions[l.session]; s != nil {
		var kept []*prompt
		for _, p := range s.queue {
			if p.owner == l {
				p.cancelled = "background task ended"
				ended = append(ended, p)
			} else {
				kept = append(kept, p)
			}
		}
		s.queue, notify = kept, s.notify
	}
	a.mu.Unlock()
	for _, p := range ended {
		p.finish()
	}
	if len(ended) > 0 {
		a.tell(l.session, notify)
	}
}

// Whether a prompt of the lease's child can be shown: false only while the lease is held and no window or chat shows its session's prompts
func (l *Lease) deliverable() bool {
	l.a.mu.Lock()
	defer l.a.mu.Unlock()
	return l.deliverableLocked()
}

// deliverable with a.mu held
func (l *Lease) deliverableLocked() bool {
	s := l.a.sessions[l.session]
	return !l.active || s != nil && s.notify != nil
}

// Forgets the lease; a.mu held
func (a *Approvals) dropLease(l *Lease) {
	if held := a.leases[l.session]; held != nil {
		delete(held, l)
		if len(held) == 0 {
			delete(a.leases, l.session)
		}
	}
}

// Lets go of every lease on the session as the session itself is let go of, before its waits are woken, so no child's prompt is asked in
// it after; a.mu held
func (a *Approvals) revoke(session string) {
	for l := range a.leases[session] {
		l.active = false
	}
	delete(a.leases, session)
}

// Hands every lease on the session to the one its conversation goes on in, with the prompts of their children still waiting, so a
// background child keeps asking where the conversation is shown after a compression continued it in a new session. The prompts it moved;
// a.mu held
func (a *Approvals) carry(previous, next string) []*prompt {
	held := a.leases[previous]
	if len(held) == 0 {
		return nil
	}
	delete(a.leases, previous)
	if a.leases[next] == nil {
		a.leases[next] = map[*Lease]struct{}{}
	}
	for l := range held {
		l.session = next
		a.leases[next][l] = struct{}{}
	}
	s := a.sessions[previous]
	if s == nil {
		return nil
	}
	var kept, moved []*prompt
	for _, p := range s.queue {
		if _, ok := held[p.owner]; ok && p.owner.active {
			p.at = next
			moved = append(moved, p)
		} else {
			kept = append(kept, p)
		}
	}
	s.queue = kept
	if len(moved) > 0 {
		to := a.session(next)
		to.queue = append(to.queue, moved...)
	}
	return moved
}

// Session a decision of the context reads its prompts, answers and switches in: for a background child the session its lease holds now,
// which goes on with the conversation when a compression continues it in a new session, else the context's own
func (a *Approvals) home(c Context) string {
	if l := c.Lease; l != nil {
		a.mu.Lock()
		defer a.mu.Unlock()
		return l.session
	}
	return c.Session
}

// Refusal of a background child's prompt that nothing can show: the turn that showed the session's prompts ended
func strandedMessage(noun string) string {
	return "BLOCKED: no approval channel is available to ask the user. The turn that delivers approval prompts has ended, so this " + noun +
		" did not run and no prompt can be answered from this context. Do NOT retry or rephrase; run it from an interactive turn instead."
}
