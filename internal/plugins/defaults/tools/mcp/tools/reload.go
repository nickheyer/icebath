package tools

import (
	"maps"
	"reflect"
	"slices"
	"strings"

	mcpconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/mcp/config"
)

// entries maps enabled server names to their variable-expanded configuration maps.
type entries map[string]map[string]any

// entriesOf extracts expanded configurations for enabled servers from specs.
func entriesOf(specs map[string]*spec) entries {
	out := entries{}
	for name, s := range specs {
		if s.Enabled {
			out[name] = s.rendered
		}
	}
	return out
}

// holds reports whether entries matches s with identical expanded configuration.
func (e entries) holds(s *spec) bool {
	held, ok := e[s.Name]
	return ok && reflect.DeepEqual(held, s.rendered)
}

// drifted compares applied and current entries, returning sorted removed, added, and modified server names.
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

// alike reports whether two entry maps contain identical servers and configurations.
func alike(a, b entries) bool {
	gone, fresh, moved := drifted(a, b)
	return len(gone)+len(fresh)+len(moved) == 0
}

// policyKeys lists settings that can update on a live server without reconnecting.
var policyKeys = []string{mcpconfig.Enabled, mcpconfig.Filter, "timeout", "trust", "tool_costs", "spend_limit", "cost_unit",
	"supports_parallel_tool_calls", "runs_code"}

// policyOnly reports whether two configs differ exclusively in hot-reloadable policyKeys.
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

// waitText notifies the user when server settings change while tools.mcp.auto_reload is disabled.
const waitText = "MCP server settings changed and are not active yet. Run /reload-mcp to reconnect servers, and your next message will send the updated session."

// appliedText summarizes applied server changes by category.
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

// signal queues a non-blocking config reload notification for the watcher loop.
func (m *Servers) signal() {
	select {
	case m.changed <- struct{}{}:
	default:
	}
}

// follow starts watching global and active profile configuration changes on first pool creation.
func (m *Servers) follow() {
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

// following applies config changes across all profile pools until the manager closes.
func (m *Servers) following() {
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

// followed reconciles pool servers with updated configuration when auto_reload is enabled, or notifies the user once per pending change when disabled.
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
		// Config matches applied state again, so clear any pending notification.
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
	// Rebuild tool definitions to reflect in-place policy updates and dropped servers.
	p.drop(slices.Concat(gone, fresh, again)...)
	p.mu.Lock()
	if p.applied == nil {
		// Pool closed concurrently, so let the next discovery apply fresh settings.
		p.mu.Unlock()
		return
	}
	// Wait for both any prior in-flight pass and the new pass before announcing changes.
	running := p.run
	p.applied, p.looked, p.run = now, nil, nil
	p.mu.Unlock()
	run := p.discover("")
	p.m.say(p.cfg, appliedText(gone, fresh, again, updated))
	// Announce changes to open sessions once newly started servers finish connecting.
	changed := map[string]string{}
	for change, names := range map[string][]string{changeAdded: fresh, changeRemoved: gone, changeRestarted: again, changeUpdated: updated} {
		for _, name := range names {
			changed[name] = change
		}
	}
	p.announceAfter(p.keepChanges(changed, running, run))
}

// took records s's rendered spec in applied while holding p.mu.
func (p *pool) took(s *spec) {
	if p.loan == nil && p.applied != nil && s.Enabled {
		p.applied[s.Name] = s.rendered
	}
}

// settle pins the workspace folder for variable expansion and rebases applied and pending server maps accordingly.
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

// rebased replaces entries in kept that still match before with their corresponding entries in after.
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

// revived returns the spec for retrying a parked server (preserving running when auto_reload is off and config changed), or false if removed or disabled.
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
