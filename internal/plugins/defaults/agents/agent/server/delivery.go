package server

import (
	"cmp"
	"maps"
	"slices"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/running"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// claimed stores a claimed background delegation result and cost to deliver to a local session.
type claimed struct {
	id, profile, message, title string
	cost                        float64
	// late marks a result queued for the user instead of starting a new turn, while announce and explain control immediate user notices.
	late, announce, explain bool
	// resumes wakes an idle parent session, and wakes triggers a turn on child failure.
	resumes, wakes bool
	// Data use tags from the unit's subagents, persisted on the session result message.
	dataUse []string
	// Chat sender from the delegating turn (zero when local). The result turn inherits this author.
	by tools.Author
}

// untitled is the fallback title for a background delegation result without one.
const untitled = "A background subagent ended."

// token returns the delivery lease holder token for delegation id under this process.
func (g *delegations) token(id string) string {
	return authority.LeaseHolder(g.a.processKey(), id)
}

// unread reports whether r has an undelivered result not claimed by any live process.
func (g *delegations) unread(r *record) bool {
	if r.State == string(authority.DelegationRunning) || r.Message == "" || r.Read {
		return false
	}
	return r.Claimer == "" || r.Claimer != g.a.processKey() && !running.Live(g.a.config.Dir(), r.Claimer)
}

// late reports whether r exceeded max delivery attempts, max replay age, or was dropped by the ledger.
func late(r *record) bool {
	return r.Attempts >= authority.DelegationMaxDeliveries || time.Since(r.Completed) > authority.DelegationReplayMaxAge ||
		r.delivery == authority.DeliveryDropped
}

// told marks a background delegation result as delivered in the ledger and cleans up completed rows.
func (g *delegations) told(id string) {
	c, ok := g.ledger()
	if !ok {
		return
	}
	profile, err := g.profileOf(c, id)
	if err != nil || profile == "" {
		if err != nil {
			log.Warn().Str("delegation", id).Err(err).Msg("Failed to read background delegation ledger")
		}
		return
	}
	ctx := g.background()
	delivered, err := c.CompleteDelivery(ctx, profile, id, g.token(id))
	if err == nil && !delivered {
		delivered, err = c.MarkDelivered(ctx, profile, id)
	}
	if err != nil {
		log.Warn().Str("delegation", id).Err(err).Msg("Failed to record delivered background delegation result")
		return
	}
	if delivered {
		g.tidy()
	}
}

// pending delivers all owed background subagent results and costs to target's session.
func (g *delegations) pending(target *run) {
	g.owed(target, "", "")
}

// owed delivers pending background results and costs to target's session, overriding unit's message if present.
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

// owedIn claims and delivers pending results for target's session or conversation, then updates the ledger watch state.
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

// owes reports whether r has an unread result, uncharged cost, or dead owner process.
func (g *delegations) owes(r *record) bool {
	if r.State == string(authority.DelegationRunning) {
		return !g.ownerAlive(r)
	}
	return g.unread(r) || r.Cost > r.Charged
}

// awaited reports whether r is still running or unsettled in another live process.
func (g *delegations) awaited(r *record) bool {
	return (r.State == string(authority.DelegationRunning) || !r.Settled) && r.Owner != g.a.processKey() && g.ownerAlive(r)
}

// wait registers or removes target from the cross-process ledger watch and starts or stops the background poller.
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

// claim abandons dead units, claims unread results, and atomically records due costs and user notices for matching records.
func (g *delegations) claim(c authority.Coordination, profile string, of func(r *record) bool) []claimed {
	g.abandon(c, profile, of)
	var out []claimed
	for _, r := range g.rows(c, profile) {
		if !of(r) || r.State == string(authority.DelegationRunning) {
			continue
		}
		got := claimed{id: r.ID, profile: profile, by: r.Sender}
		if g.unread(r) && g.take(c, r) {
			got.message, got.title, got.late = r.Message, cmp.Or(r.Title, untitled), late(r)
			got.resumes, got.wakes, got.dataUse = resumesParent(r), wakesParent(r, r.Results, r.Stalled > 0), r.DataUse
		}
		// Claim all uncharged cost so concurrent claims never double-charge.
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
		// Zero cost if the ledger write failed so the session is not charged twice.
		if !written {
			got.cost = 0
		}
		if got.message != "" || got.cost > 0 {
			out = append(out, got)
		}
	}
	return out
}

// take claims an unread result via ClaimDelivery for pending deliveries, or sets Placed for dropped deliveries.
func (g *delegations) take(c authority.Coordination, r *record) bool {
	if r.delivery == authority.DeliveryPending {
		taken, err := c.ClaimDelivery(g.background(), r.Profile, r.ID, g.token(r.ID))
		if err != nil {
			log.Warn().Str("delegation", r.ID).Err(err).Msg("Failed to claim background delegation result")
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

// settle applies the claimed cost and delivers the message to target's session, releasing the claim on delivery failure.
func (g *delegations) settle(target *run, got claimed) {
	c, ok := g.ledger()
	if !ok {
		return
	}
	if got.cost > 0 {
		if err := g.a.countSubagents(g.a.ctx, target.sessionID(), got.cost); err != nil {
			log.Warn().Str("delegation", got.id).Err(err).Msg("Failed to add background delegation cost to session")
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
		log.Warn().Str("delegation", got.id).Err(err).Msg("Failed to deliver background delegation result to session")
		// It releases the claim and clears notice flags so the next claim re-displays them.
		g.release(c, got.profile, got.id, func(kept *record) bool {
			changed := kept.Announced && got.announce || kept.Explained && got.explain
			kept.Announced = kept.Announced && !got.announce
			kept.Explained = kept.Explained && !got.explain
			return changed
		})
	}
}

// release returns this process's delivery claim to the ledger, clears Placed, and runs undo, returning whether the release succeeded.
func (g *delegations) release(c authority.Coordination, profile, id string, undo func(kept *record) bool) bool {
	if _, err := c.ReleaseDelivery(g.background(), profile, id, g.token(id)); err != nil {
		log.Warn().Str("delegation", id).Err(err).Msg("Failed to release claimed background delegation result")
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

// giveBack queues delegation IDs for asynchronous release when this process detaches from a session before reading them.
func (g *delegations) giveBack(ids []string) {
	if len(ids) == 0 {
		return
	}
	g.mu.Lock()
	g.returned = append(g.returned, ids...)
	g.mu.Unlock()
	g.a.aside(g.returning)
}

// returning releases queued delegation IDs back to the ledger, retaining any IDs that failed to release.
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
			log.Warn().Str("delegation", id).Err(err).Msg("Failed to read background delegation ledger")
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

// ledgerPoll is the polling interval while a local session waits on another process's delegation.
const ledgerPoll = 2 * time.Second

// follow polls the ledger for waiting sessions, delivers new results, abandons dead-owner units, and stops when no sessions wait.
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
