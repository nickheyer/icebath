package server

import (
	"context"
	"maps"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
)

// touchedDepth bounds how many ancestors of a live session are followed to find one a window wrote to.
const touchedDepth = 64

// touch records that window wrote to session, and when it first did, for LiveSession.touched, Parting and Depart.
func (a *Agent) touch(window, session string) {
	if window == "" || session == "" {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.touched == nil {
		a.touched = map[string]map[string]time.Time{}
	}
	if a.touched[window] == nil {
		a.touched[window] = map[string]time.Time{}
	}
	if _, kept := a.touched[window][session]; !kept {
		a.touched[window][session] = time.Now()
	}
}

// touchedBy returns the sessions window wrote to while it was connected.
func (a *Agent) touchedBy(window string) map[string]bool {
	if window == "" {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	wrote := make(map[string]bool, len(a.touched[window]))
	for session := range a.touched[window] {
		wrote[session] = true
	}
	return wrote
}

// touchedSince returns the sessions window wrote to while it was connected, with when it first wrote to each.
func (a *Agent) touchedSince(window string) map[string]time.Time {
	if window == "" {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return maps.Clone(a.touched[window])
}

// untouch forgets the sessions of a window that disconnected.
func (a *Agent) untouch(window string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.touched, window)
}

// markTouched sets Touched on the sessions of live a window wrote to and on the sessions below them: a session whose parent, parent's
// parent and so on up to touchedDepth, or the first session of whose conversation, the window wrote to. A parent that is not live is
// read from store, once per call.
func markTouched(ctx context.Context, store sessions.Store, live []*agentv1.LiveSession, wrote map[string]bool) {
	if len(wrote) == 0 {
		return
	}
	type link struct{ parent, conversation string }
	links := make(map[string]link, len(live))
	for _, session := range live {
		links[session.GetSessionId()] = link{parent: session.GetParentId(), conversation: session.GetConversationId()}
	}
	up := func(id string) link {
		if found, ok := links[id]; ok || store == nil {
			return found
		}
		var found link
		if read, err := store.Get(ctx, id); err == nil {
			found = link{parent: read.GetParentId(), conversation: read.GetConversationId()}
		}
		links[id] = found
		return found
	}
	for _, session := range live {
		seen := map[string]bool{}
		for id := session.GetSessionId(); id != "" && !seen[id] && len(seen) < touchedDepth; {
			seen[id] = true
			found := up(id)
			if wrote[id] || wrote[found.conversation] {
				session.Touched = true
				break
			}
			id = found.parent
		}
	}
}

// rootOf returns the root ancestor of id across every parent relation, or id when the store cannot say.
func rootOf(ctx context.Context, store sessions.Store, id string) string {
	if store == nil {
		return id
	}
	if root, err := store.Root(ctx, id); err == nil && root != "" {
		return root
	}
	return id
}

// livingSessions tells the session host what this agent is doing with the sessions it runs, for tree listings of SessionService.List.
type livingSessions struct {
	agent *Agent
}

// Stores returns nil because the agent keeps its sessions in the shared session store.
func (livingSessions) Stores() map[string]sessions.Store { return nil }

// Living returns the sessions of profile this agent runs, as the window of ctx sees them.
func (l livingSessions) Living(ctx context.Context, profile string) map[string]sessions.Live {
	live, _ := l.agent.liveIn(ctx, profile, server.WindowID(ctx), server.Own(ctx))
	out := make(map[string]sessions.Live, len(live))
	for _, session := range live {
		out[session.GetSessionId()] = sessions.Live{Busy: session.GetBusy(), Waiting: session.GetWaiting(), WaitingOn: session.GetWaitingOn(),
			Failed: session.GetFailed(), Holder: session.GetHolder(), Mine: session.GetMine(), Shared: session.GetShared(),
			Activity: session.GetActivity()}
	}
	return out
}

// unblocking takes out the queued messages of an idle session when SessionService deletes it with clear_blockers.
type unblocking struct {
	agent *Agent
}

// Stores returns nil because the agent keeps its sessions in the shared session store.
func (unblocking) Stores() map[string]sessions.Store { return nil }

// Unblock takes out the queued messages of session while no turn of it runs, and reports whether its queued admissions went down. A
// session no run held here before is shut again once idle by release.
func (u unblocking) Unblock(ctx context.Context, session string) (bool, func(), error) {
	release := func() {}
	r := u.agent.here(session)
	if r == nil {
		release = func() {
			if err := u.agent.ShutIdle(session); err != nil {
				log.Debug().Err(err).Str("session", session).Msg("A session opened to clear its queue for a delete stayed open")
			}
		}
	} else {
		r.mu.Lock()
		busy := r.busy
		r.mu.Unlock()
		if busy {
			return false, release, nil
		}
	}
	store, err := u.agent.store()
	if err != nil {
		return false, release, err
	}
	queued := func() int {
		rows, err := store.Ledger().List(ctx, session, true)
		if err != nil {
			return 0
		}
		n := 0
		for _, row := range rows {
			if row.Status == authority.AdmissionQueued {
				n++
			}
		}
		return n
	}
	before := queued()
	if _, err := u.agent.ClearQueue(ctx, session); err != nil {
		return false, release, err
	}
	return before > 0 && queued() < before, release, nil
}
