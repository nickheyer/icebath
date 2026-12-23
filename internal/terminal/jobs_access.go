package terminal

import (
	"context"
	"slices"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

// chainWait bounds one read of a session store's compression chain, which access checks and folder restores wait on.
const chainWait = 5 * time.Second

// Lineage hands the terminal a session store's compression chains: chain returns the session IDs of the chain containing session,
// oldest first, or nil when the store does not know it. A conversation that continues in a new session after compression keeps its
// background processes, their saved results and its working folder through it.
func (t *Terminal) Lineage(chain func(ctx context.Context, cfg *config.Config, session string) []string) {
	t.chains = chain
}

// chain returns the compression chain containing session, oldest first, or just session when no store knows it.
func (t *Terminal) chain(cfg *config.Config, session string) []string {
	if session == "" || cfg == nil || t.chains == nil {
		return []string{session}
	}
	ctx, cancel := context.WithTimeout(t.ctx, chainWait)
	defer cancel()
	if chain := t.chains(ctx, cfg, session); slices.Contains(chain, session) {
		return chain
	}
	return []string{session}
}

// owned returns the sessions whose processes and results belong to session: session itself and, when it is the newest continuation of
// its compression chain, every earlier session of that chain.
func (t *Terminal) owned(cfg *config.Config, session string) map[string]bool {
	chain := t.chain(cfg, session)
	if chain[len(chain)-1] != session {
		return map[string]bool{session: true}
	}
	owned := make(map[string]bool, len(chain))
	for _, id := range chain {
		owned[id] = true
	}
	return owned
}

// earlier returns the sessions before session in its compression chain, newest first.
func (t *Terminal) earlier(cfg *config.Config, session string) []string {
	chain := t.chain(cfg, session)
	at := slices.Index(chain, session)
	if at <= 0 {
		return nil
	}
	before := slices.Clone(chain[:at])
	slices.Reverse(before)
	return before
}

// sandboxOf returns the hosted sandbox a job of cfg's profile runs in, or "" for a profile that runs on this computer.
func sandboxOf(cfg *config.Config) string {
	return SandboxKey(cfg)
}

// visible reports whether cfg's profile may see j: the same profile and the same hosted sandbox it was started in (true when cfg is
// nil). Another agent's process is indistinguishable from a missing one.
func (j *Job) visible(cfg *config.Config) bool {
	return ofProfile(cfg, j) && (cfg == nil || j.sandbox == sandboxOf(cfg))
}

// access decides which jobs one caller may act on, reading compression chains at most once per request.
type access struct {
	t      *Terminal
	cfg    *config.Config
	caller string
	// Conversation the caller belongs to: its own session, or the parent session its subagent runs under.
	family string
	// Sessions the caller, and its conversation, own through compression.
	lineage, families map[string]bool
}

// accessFor returns the access rules for caller in cfg's profile. An empty caller is the daemon's own plumbing and may act on anything.
func (r *Jobs) accessFor(cfg *config.Config, caller string) *access {
	a := &access{t: r.t, cfg: cfg, caller: caller}
	if caller != "" {
		a.family = r.t.aliasOf(cfg, caller)
	}
	return a
}

// owns reports whether the caller owns session's processes through compression: session is an earlier session of the chain the caller
// is the newest continuation of.
func (a *access) owns(session string) bool {
	if a.lineage == nil {
		a.lineage = a.t.owned(a.cfg, a.caller)
	}
	return a.lineage[session]
}

// joins reports whether the caller's conversation continues conversation root after compression.
func (a *access) joins(root string) bool {
	if a.family == a.caller {
		return a.owns(root)
	}
	if a.families == nil {
		a.families = a.t.owned(a.cfg, a.family)
	}
	return a.families[root]
}

// load reads the compression chains owns and joins consult, so a later allows reads nothing and may run under a lock.
func (a *access) load() {
	if a.caller == "" {
		return
	}
	a.owns(a.caller)
	a.joins(a.family)
}

// allows reports whether the caller may poll, read, wait on, stop, type into or hide a job owned by session owner of conversation root.
// A process ID is a handle, not a permission: only the session that started it, another session of the same conversation (a subagent
// and the agent that delegated to it), or the newest continuation of either after compression may act on it, so another conversation
// that learns an ID cannot reach the process. A process that records no owner has nobody to protect.
func (a *access) allows(owner, root string) bool {
	switch {
	case a.caller == "", owner == "" && root == "", owner == a.caller:
		return true
	case root != "" && root == a.family:
		return true
	}
	return owner != "" && a.owns(owner) || root != "" && a.joins(root)
}

// allowed reports whether caller may act on j.
func (r *Jobs) allowed(cfg *config.Config, caller string, j *Job) bool {
	if caller == "" {
		return true
	}
	r.mu.Lock()
	owner, root := j.Session, j.root
	r.mu.Unlock()
	return r.accessFor(cfg, caller).allows(owner, root)
}
