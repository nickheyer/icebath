package approvals

// Lease tracks a background task's attachment to its parent session so approval prompts reach active session clients after the launching
// turn ends. Prompts with no available display channel fail immediately.
type Lease struct {
	a *Approvals
	// Target session that receives the child task's prompts.
	session string
	// True until the child task ends or the session is released; guarded by a.mu.
	active bool
}

// Acquire creates an active lease on session for a background child task.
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

// Release ends the lease, cancels any pending child prompts, and notifies session clients. Calling Release more than once is a no-op.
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
				s.noteSettled(p.ID, SettledClosed)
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

// deliverable reports whether prompts for this lease can be displayed (false only while active with no session notifier).
func (l *Lease) deliverable() bool {
	l.a.mu.Lock()
	defer l.a.mu.Unlock()
	return l.deliverableLocked()
}

// deliverableLocked is deliverable with a.mu held.
func (l *Lease) deliverableLocked() bool {
	s := l.a.sessions[l.session]
	return !l.active || s != nil && s.notify != nil
}

// dropLease removes l from a.leases; a.mu must be held.
func (a *Approvals) dropLease(l *Lease) {
	if held := a.leases[l.session]; held != nil {
		delete(held, l)
		if len(held) == 0 {
			delete(a.leases, l.session)
		}
	}
}

// revoke deactivates all leases for session during session release; a.mu must be held.
func (a *Approvals) revoke(session string) {
	for l := range a.leases[session] {
		l.active = false
	}
	delete(a.leases, session)
}

// carry transfers active leases and their pending prompts from previous to next after session continuation; a.mu must be held.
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

// home returns the session ID used for prompt routing and state lookups, following c.Lease if present.
func (a *Approvals) home(c Context) string {
	if l := c.Lease; l != nil {
		a.mu.Lock()
		defer a.mu.Unlock()
		return l.session
	}
	return c.Session
}

// strandedMessage returns the refusal message when no channel can display a background child's prompt.
func strandedMessage(noun string) string {
	return "BLOCKED: no approval channel is available to ask the user. The turn that delivers approval prompts has ended, so this " + noun +
		" did not run and no prompt can be answered from this context. Do NOT retry or rephrase; run it from an interactive turn instead."
}
