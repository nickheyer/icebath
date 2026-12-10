package server

import (
	"cmp"
	"maps"
	"slices"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/running"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
)

// claimed records what one claim took on for a session that this process runs: the result to deliver and the cost to add to the session
// usage.
type claimed struct {
	id, profile, message, title string
	cost                        float64
	// late says that the result waits in the queue for the user. announce says that the user is shown its title now, and explain that the
	// notice about sending a late result is shown now
	late, announce, explain bool
	// The result resumes the agent that delegated while nobody watches the session, and wakes it for a subagent that failed
	resumes, wakes bool
	// Data use limits of what the unit's subagents read, which the result's row in the session keeps
	dataUse []string
}

// untitled is the queue's line for a background result when its record has no title.
const untitled = "A background subagent ended."

// token returns the delivery claim that this process takes on the result of the unit with the id: the process key and the id, so a
// takeover of a process that stopped releases its claims, and every process can tell whose claim holds a result.
func (g *delegations) token(id string) string {
	return authority.LeaseHolder(g.a.processKey(), id)
}

// unread reports whether the record has a result that its session does not have and that no live process has in a session's queue: no
// process holds it, or the process that holds it ended before the session got it.
func (g *delegations) unread(r *record) bool {
	if r.State == string(authority.DelegationRunning) || r.Message == "" || r.Read {
		return false
	}
	return r.Claimer == "" || r.Claimer != g.a.processKey() && !running.Live(g.a.config.Dir(), r.Claimer)
}

// late reports whether the record's result no longer starts a reply on its own: it was offered authority.DelegationMaxDeliveries times,
// its unit ended more than authority.DelegationReplayMaxAge ago, or the ledger dropped its delivery for one of those. A late result still
// reaches its session, where it waits in the queue for the user (deliverOwed).
func late(r *record) bool {
	return r.Attempts >= authority.DelegationMaxDeliveries || time.Since(r.Completed) > authority.DelegationReplayMaxAge ||
		r.delivery == authority.DeliveryDropped
}

// told records that the session has the background delegation's result: its transcript stores it, or the user removed it from the queue.
// The ledger delivers the result under this process's claim, or without a claim when another process or none holds it. The result is not
// offered again after that, and its record can move to its session's records in the store (archive).
func (g *delegations) told(id string) {
	c, ok := g.ledger()
	if !ok {
		return
	}
	profile, err := g.profileOf(c, id)
	if err != nil || profile == "" {
		if err != nil {
			log.Warn().Str("delegation", id).Err(err).Msg("The background delegation ledger could not be read")
		}
		return
	}
	ctx := g.background()
	delivered, err := c.CompleteDelivery(ctx, profile, id, g.token(id))
	if err == nil && !delivered {
		delivered, err = c.MarkDelivered(ctx, profile, id)
	}
	if err != nil {
		log.Warn().Str("delegation", id).Err(err).Msg("A background delegation's delivered result could not be recorded")
		return
	}
	if delivered {
		g.tidy()
	}
}

// pending delivers every background subagent result still owed to the run's session, which this process runs, and charges the session
// for their cost. That covers the units from every session in its conversation, whichever process ran them, and the units that a process
// left running before it ended, which end here as outcome unknown. The ledger records each claim before delivery, so each result reaches
// the session once, whichever process looks first.
func (g *delegations) pending(target *run) {
	g.owed(target, "", "")
}

// owed delivers to the run's session what it is owed, like pending. When the unit with the given id is among the results, the session
// receives the given message for that unit.
func (g *delegations) owed(target *run, unit, message string) {
	c, ok := g.ledger()
	if !ok {
		return
	}
	id := target.sessionID()
	if !slices.ContainsFunc(g.rows(c, target.profileName()), func(r *record) bool { return r.Session == id || r.Conversation != "" }) {
		g.wait(target, "", false)
		return
	}
	conversation := ""
	if store, err := g.a.store(); err == nil {
		if session, err := store.Get(g.a.ctx, id); err == nil {
			conversation = session.GetConversationId()
		}
	}
	g.owedIn(target, conversation, unit, message)
}

// owedIn claims and delivers what the records in the given conversation owe the run's session. Then the session waits for the units in
// that conversation that another live process runs, or stops waiting when no such unit remains.
func (g *delegations) owedIn(target *run, conversation, unit, message string) {
	c, ok := g.ledger()
	if !ok {
		return
	}
	id, profile := target.sessionID(), target.profileName()
	of := func(r *record) bool { return r.Session == id || conversation != "" && r.Conversation == conversation }
	records := g.rows(c, profile)
	if slices.ContainsFunc(records, func(r *record) bool { return of(r) && g.owes(r) }) {
		for _, each := range g.claim(c, profile, of) {
			if each.id == unit && each.message != "" {
				each.message = message
			}
			g.settle(target, each)
		}
		g.tidy()
		records = g.rows(c, profile)
	}
	g.wait(target, conversation, slices.ContainsFunc(records, func(r *record) bool { return of(r) && g.awaited(r) }))
}

// owes reports whether the record owes its session anything: a result that the session does not have (unread), a cost, or an end
// because its process is gone.
func (g *delegations) owes(r *record) bool {
	if r.State == string(authority.DelegationRunning) {
		return !g.ownerAlive(r)
	}
	return g.unread(r) || r.Cost > r.Charged
}

// awaited reports whether a session waits on the record for more: its unit runs in another live process, which has yet to write the end
// or the cost. The cost is written before the end, so a session waits on a record that still runs regardless of its cost. This process's
// own units tell their sessions themselves when they end.
func (g *delegations) awaited(r *record) bool {
	return (r.State == string(authority.DelegationRunning) || !r.Settled) && r.Owner != g.a.processKey() && g.ownerAlive(r)
}

// wait makes the run's session wait for the units in the given conversation that another live process runs, or ends that wait. The
// ledger watch runs while any session waits: the first wait starts the watch, and the end of the last wait ends it.
func (g *delegations) wait(target *run, conversation string, waits bool) {
	g.mu.Lock()
	if !waits {
		delete(g.waiting, target)
		g.mu.Unlock()
		return
	}
	g.waiting[target] = conversation
	start := !g.following
	g.following = true
	g.mu.Unlock()
	if start {
		g.follow()
	}
}

// claim settles, in the profile's ledger, the debts to a session from the records the test accepts: its own and its conversation's. A
// unit ends as outcome unknown when its process is gone (abandon). A result that the session does not have is claimed for this process,
// which puts it in the session's queue: a pending delivery through the ledger's claim, which spends one attempt, and a delivery the ledger
// dropped as placed by this process. A result that was offered too often or is too old is claimed as late, so it waits in the queue for
// the user and is never dropped. A cost that was not charged is marked charged. Each claim says which notices the user has not been given
// yet, and the notices and the charge are written while the row did not change since it was read, so each part of a cost is charged once.
func (g *delegations) claim(c authority.Coordination, profile string, of func(r *record) bool) []claimed {
	g.abandon(c, profile, of)
	var out []claimed
	for _, r := range g.rows(c, profile) {
		if !of(r) || r.State == string(authority.DelegationRunning) {
			continue
		}
		got := claimed{id: r.ID, profile: profile}
		if g.unread(r) && g.take(c, r) {
			got.message, got.title, got.late = r.Message, cmp.Or(r.Title, untitled), late(r)
			got.resumes, got.wakes, got.dataUse = resumesParent(r), wakesParent(r, r.Results, r.Stalled > 0), r.DataUse
		}
		// The claim takes the full cost beyond the charged amount, so every part of the cost is charged once however its parts and the
		// claims interleave
		written, _ := g.reviseIn(c, profile, r.ID, func(kept *record) bool {
			got.cost, got.announce, got.explain = 0, false, false
			if got.message != "" {
				got.announce, got.explain = !kept.Announced, got.late && !kept.Explained
				kept.Announced, kept.Explained = true, kept.Explained || got.late
			}
			if due := kept.Cost - kept.Charged; due > 0 {
				kept.Charged, got.cost = kept.Cost, due
			}
			return got.announce || got.explain || got.cost > 0
		})
		// When the ledger did not record the charge, this look takes on no cost, so no cost reaches the session twice
		if !written {
			got.cost = 0
		}
		if got.message != "" || got.cost > 0 {
			out = append(out, got)
		}
	}
	return out
}

// take claims the record's unread result for the queue of a session that this process runs, and reports whether it did: a pending
// delivery through the ledger's claim, which takes no result that another claim holds, and a delivery the ledger dropped as placed by
// this process, while no live process placed it first.
func (g *delegations) take(c authority.Coordination, r *record) bool {
	if r.delivery == authority.DeliveryPending {
		taken, err := c.ClaimDelivery(g.background(), r.Profile, r.ID, g.token(r.ID))
		if err != nil {
			log.Warn().Str("delegation", r.ID).Err(err).Msg("A background delegation's result could not be claimed")
		}
		return err == nil && taken
	}
	self := g.a.processKey()
	placed, _ := g.reviseIn(c, r.Profile, r.ID, func(kept *record) bool {
		if !g.unread(kept) {
			return false
		}
		kept.Placed = self
		return true
	})
	return placed
}

// settle charges the run's session and delivers what the claim took on, and gives back to the ledger anything that did not reach the
// session.
func (g *delegations) settle(target *run, got claimed) {
	c, ok := g.ledger()
	if !ok {
		return
	}
	if got.cost > 0 {
		if err := g.a.countSubagents(g.a.ctx, target.sessionID(), got.cost); err != nil {
			log.Warn().Str("delegation", got.id).Err(err).Msg("The cost of a background delegation could not be added to its session")
			g.reviseIn(c, got.profile, got.id, func(kept *record) bool {
				kept.Charged = max(kept.Charged-got.cost, 0)
				return true
			})
		}
	}
	if got.message == "" {
		return
	}
	if err := g.a.deliverOwed(target, got); err != nil {
		log.Warn().Str("delegation", got.id).Err(err).Msg("A background delegation's result could not reach its session")
		// The claim is undone with the notices it counted as given, so the next claim gives them
		g.release(c, got.profile, got.id, func(kept *record) bool {
			changed := kept.Announced && got.announce || kept.Explained && got.explain
			kept.Announced = kept.Announced && !got.announce
			kept.Explained = kept.Explained && !got.explain
			return changed
		})
	}
}

// release gives back this process's claim on the result of the unit in the profile's ledger, so the next claim offers it again: the
// ledger's claim, whose spent attempt stays spent and whose delivery the ledger drops once the attempts ran out, and the placing of a
// late result, together with what undo changes in the facts. It reports whether the ledger took the release.
func (g *delegations) release(c authority.Coordination, profile, id string, undo func(kept *record) bool) bool {
	if _, err := c.ReleaseDelivery(g.background(), profile, id, g.token(id)); err != nil {
		log.Warn().Str("delegation", id).Err(err).Msg("A claimed background result could not be given back to the ledger")
		return false
	}
	self := g.a.processKey()
	_, err := g.reviseIn(c, profile, id, func(kept *record) bool {
		changed := kept.Placed == self
		if changed {
			kept.Placed = ""
		}
		if undo != nil && undo(kept) {
			changed = true
		}
		return changed
	})
	return err == nil
}

// giveBack returns the results of the delegations with these ids to the ledger. This process released their session before reading those
// results, so the process that runs the session next reports them, in the background or when icebath shuts down. It takes only its own
// lock.
func (g *delegations) giveBack(ids []string) {
	if len(ids) == 0 {
		return
	}
	g.mu.Lock()
	g.returned = append(g.returned, ids...)
	g.mu.Unlock()
	g.a.aside(g.returning)
}

// returning gives the results that giveBack collected back to the ledger. A result whose release did not land is kept for the next
// return, and a result whose row is gone needs none.
func (g *delegations) returning() {
	g.mu.Lock()
	ids := g.returned
	g.returned = nil
	g.mu.Unlock()
	if len(ids) == 0 {
		return
	}
	c, ok := g.ledger()
	var kept []string
	for _, id := range ids {
		if !ok {
			kept = append(kept, id)
			continue
		}
		profile, err := g.profileOf(c, id)
		switch {
		case err != nil:
			log.Warn().Str("delegation", id).Err(err).Msg("The background delegation ledger could not be read")
			kept = append(kept, id)
		case profile != "" && !g.release(c, profile, id, nil):
			kept = append(kept, id)
		}
	}
	if len(kept) > 0 {
		g.mu.Lock()
		g.returned = append(g.returned, kept...)
		g.mu.Unlock()
	}
}

// ledgerPoll is the interval between ledger looks while a session that this process runs waits for a unit that another process runs.
const ledgerPoll = 2 * time.Second

// follow watches the ledger while sessions that this process runs wait for units that another live process runs. Every look delivers
// to each waiting session what came, settles the units whose process is gone through the ledger's recovery verb (abandon), which ends
// them here as outcome unknown, and ends the wait for a session once its units are settled or this process released the session. The
// watch ends with the last wait or with the agent. Only wait starts it, with following set.
func (g *delegations) follow() {
	a := g.a
	started := a.aside(func() {
		ticker := time.NewTicker(ledgerPoll)
		defer ticker.Stop()
		for {
			select {
			case <-a.ctx.Done():
				g.mu.Lock()
				g.following = false
				g.mu.Unlock()
				return
			case <-ticker.C:
			}
			g.mu.Lock()
			waiting := maps.Clone(g.waiting)
			if len(waiting) == 0 {
				g.following = false
				g.mu.Unlock()
				return
			}
			g.mu.Unlock()
			for r, conversation := range waiting {
				if !a.holds(r) {
					g.wait(r, "", false)
					continue
				}
				g.owedIn(r, conversation, "", "")
			}
		}
	})
	if !started {
		g.mu.Lock()
		g.following = false
		g.mu.Unlock()
	}
}
