package tools

import (
	"maps"
	"reflect"
	"slices"
	"strings"

	mcpconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/mcp/config"
)

// Settings of the enabled servers of a profile as they read once every ${NAME} in them is put in, by name: what each server runs with, and
// what a change of the servers table is measured against
type entries map[string]map[string]any

// Settings of each enabled server among the specs as they read once every ${NAME} in them is put in, by name
func entriesOf(specs map[string]*spec) entries {
	out := entries{}
	for name, s := range specs {
		if s.Enabled {
			out[name] = s.rendered
		}
	}
	return out
}

// Whether the entries hold the server with its settings as they read now
func (e entries) holds(s *spec) bool {
	held, ok := e[s.Name]
	return ok && reflect.DeepEqual(held, s.rendered)
}

// Servers the settings as they read now no longer have or no longer turn on, servers they have that were not applied, and servers whose
// settings changed since they were applied, each sorted by name
func drifted(applied, now entries) (gone, fresh, moved []string) {
	for name, entry := range applied {
		switch current, ok := now[name]; {
		case !ok:
			gone = append(gone, name)
		case !reflect.DeepEqual(entry, current):
			moved = append(moved, name)
		}
	}
	for name := range now {
		if _, ok := applied[name]; !ok {
			fresh = append(fresh, name)
		}
	}
	slices.Sort(gone)
	slices.Sort(fresh)
	slices.Sort(moved)
	return gone, fresh, moved
}

// Whether both hold the same servers with the same settings
func alike(a, b entries) bool {
	gone, fresh, moved := drifted(a, b)
	return len(gone)+len(fresh)+len(moved) == 0
}

// Keys of a server's settings that a running server takes up as it runs, with no new connection: which of its tools the agent sees and how
// each call of them runs, every one read from the server's settings as its tools are built or called. A change of any other key changes
// how the server is reached or started, so the server connects again
var policyKeys = []string{mcpconfig.Enabled, mcpconfig.Filter, "timeout", "trust", "tool_costs", "spend_limit", "cost_unit",
	"supports_parallel_tool_calls", "runs_code"}

// Whether two settings of a server differ only under the keys a running server takes up as it runs
func policyOnly(was, now map[string]any) bool {
	rest := func(entry map[string]any) map[string]any {
		out := maps.Clone(entry)
		for _, key := range policyKeys {
			delete(out, key)
		}
		return out
	}
	return reflect.DeepEqual(rest(was), rest(now))
}

// What the user is told once for each change of the servers settings that waits while tools.mcp.auto_reload is off
const waitText = "MCP server settings changed and are not in use yet. /reload-mcp connects the servers again. Your next message then " +
	"sends the whole session again."

// What the user is told once a change of the servers settings was applied: the servers added, removed, connected again, and changed in what
// they offer as they run, each list said when it holds a name
func appliedText(gone, fresh, again, updated []string) string {
	text := "MCP server settings changed and were applied."
	for _, part := range []struct {
		label string
		names []string
	}{{"Added", fresh}, {"Removed", gone}, {"Connected again", again}, {"Updated", updated}} {
		if len(part.names) > 0 {
			text += " " + part.label + ": " + strings.Join(part.names, ", ") + "."
		}
	}
	return text
}

// Tells following that something the settings of a pool come from changed, at once and waiting on nothing, as a follower of the settings
// must. A signal that waits already stands for this one
func (m *Manager) signal() {
	select {
	case m.changed <- struct{}{}:
	default:
	}
}

// Follows the settings in use, the file every profile shares and the profile in use among them, and starts following: once, as the first
// pool is made. Nothing follows once the manager closed
func (m *Manager) follow() {
	unfollow := m.config.Follow(m.signal)
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		unfollow()
		return
	}
	m.unfollow = unfollow
	m.watching.Add(1)
	m.mu.Unlock()
	go m.following()
}

// Takes up each change of the settings in every pool of a profile's own servers, never in a pool of servers a program lent, whose settings
// no setting changes, until the manager closes
func (m *Manager) following() {
	defer m.watching.Done()
	for range m.changed {
		m.mu.Lock()
		if m.closed {
			m.mu.Unlock()
			return
		}
		pools := slices.Collect(maps.Values(m.pools))
		m.mu.Unlock()
		for _, p := range pools {
			p.followed()
		}
	}
}

// Takes up a change of the profile's servers settings, once a discovery applied them: nothing while they read as applied. While
// tools.mcp.auto_reload is on, the servers the change removed or turned off stop, those it added connect, those it changed connect again
// with their new settings, and the user is told which. A running server whose settings changed only in which tools the agent sees and how
// their calls run takes the new settings up as it runs, as upstream's reconcile updates a view policy in place. While the switch is off
// nothing moves, and the user is told once for each change that it waits for /reload-mcp. Turning the switch on is a change of the
// settings too, which applies what waited
func (p *pool) followed() {
	p.mu.Lock()
	idle := p.applied == nil
	p.mu.Unlock()
	if idle {
		return
	}
	specs := p.specs()
	now := entriesOf(specs)
	on := p.cfg.GetBool(mcpconfig.AutoReload)
	p.mu.Lock()
	if p.applied == nil {
		p.mu.Unlock()
		return
	}
	gone, fresh, moved := drifted(p.applied, now)
	switch {
	case len(gone)+len(fresh)+len(moved) == 0:
		// The settings read as applied again, so nothing waits
		p.looked = nil
		p.mu.Unlock()
		return
	case !on && p.looked != nil && alike(p.looked, now):
		p.mu.Unlock()
		return
	case !on:
		p.looked = now
		p.mu.Unlock()
		p.m.say(p.cfg, waitText)
		return
	}
	var again, updated []string
	swaps := map[*server]*spec{}
	for _, name := range moved {
		if srv := p.servers[name]; srv != nil && policyOnly(p.applied[name], now[name]) {
			updated = append(updated, name)
			swaps[srv] = specs[name]
			continue
		}
		again = append(again, name)
	}
	p.mu.Unlock()
	for srv, s := range swaps {
		srv.mu.Lock()
		srv.spec = s
		srv.mu.Unlock()
	}
	// The drop has the tools built again, with the settings the running servers took up among them
	p.drop(slices.Concat(gone, fresh, again)...)
	p.mu.Lock()
	if p.applied == nil {
		// Every server stopped meanwhile, so the next discovery applies the settings as they read then
		p.mu.Unlock()
		return
	}
	// A discovery that runs took the settings up before they changed, so the servers connect in a pass of their own. The servers it still
	// connects are ones the change left as they were, which the note of the change waits for too
	running := p.run
	p.applied, p.looked, p.run = now, nil, nil
	p.mu.Unlock()
	run := p.discover("")
	p.m.say(p.cfg, appliedText(gone, fresh, again, updated))
	// The open sessions of the profile are told what changed once the servers it started connected
	changed := map[string]string{}
	for change, names := range map[string][]string{changeAdded: fresh, changeRemoved: gone, changeRestarted: again, changeUpdated: updated} {
		for _, name := range names {
			changed[name] = change
		}
	}
	p.announceAfter(p.keepChanges(changed, running, run))
}

// Keeps the settings a server of the profile runs with now as applied, p.mu held: a server connected, registered from its schema cache
// or tried again runs with its settings as they read then, so no look at the settings counts them as a change that waits
func (p *pool) took(s *spec) {
	if p.loan == nil && p.applied != nil && s.Enabled {
		p.applied[s.Name] = s.rendered
	}
}

// Sets the folder the servers work in from now on, that of the first session that asked, and reads what was applied and what the user was
// told waits in it: a server whose settings were applied as they read in the profile's own folder is applied as they read in the session's,
// so a ${workspaceFolder} in them is no change of them, while a change that waits keeps waiting
func (p *pool) settle(workspace string) {
	p.mu.Lock()
	kept := p.applied != nil || p.looked != nil
	p.mu.Unlock()
	var before, after entries
	if kept && p.loan == nil && !safe(p.cfg) {
		raw, values := table(p.cfg.Written(mcpconfig.Servers)), keptValues(p.cfg)
		before, after = entriesOf(p.configured(raw, values, p.dir())), entriesOf(p.configured(raw, values, workspace))
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.workspace != "" {
		return
	}
	p.workspace = workspace
	p.applied, p.looked = rebased(p.applied, before, after), rebased(p.looked, before, after)
}

// The entries with each one that is the one before holds replaced by the one after holds, nil for nil
func rebased(kept, before, after entries) entries {
	if kept == nil {
		return nil
	}
	out := make(entries, len(kept))
	for name, entry := range kept {
		if moved, ok := after[name]; ok && reflect.DeepEqual(entry, before[name]) {
			entry = moved
		}
		out[name] = entry
	}
	return out
}

// Settings a parked server of the profile is tried again with, false while it is turned off or gone from the settings. While
// tools.mcp.auto_reload is off and its settings changed since they were applied, the settings it ran with, so the change waits as every
// other one does. Otherwise its settings as they read now, kept as applied
func (p *pool) revived(name string, running *spec) (*spec, bool) {
	s, ok := p.spec(name)
	if !ok || !s.Enabled {
		return nil, false
	}
	held := p.loan == nil && !p.cfg.GetBool(mcpconfig.AutoReload)
	p.mu.Lock()
	defer p.mu.Unlock()
	if held && p.applied != nil && !p.applied.holds(s) {
		return running, true
	}
	p.took(s)
	return s, true
}
