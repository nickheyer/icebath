package tools

import (
	"maps"
	"slices"
	"strings"
	"unicode"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/mcp"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// reconcileKey is the announcement key used for profile MCP server reconciliation updates.
const reconcileKey = "mcp:reconcile"

// Formatting bounds for server reconciliation notices.
const (
	noteServers     = 12
	noteNameChars   = 80
	noteReasonChars = 300
)

// Server change categories reported in reconciliation notices.
const (
	changeAdded     = "added"
	changeRestarted = "restarted"
	changeUpdated   = "updated"
	changeRemoved   = "removed"
)

// netChange combines an unannounced prior server state transition with a new one.
func netChange(was, now string) string {
	switch {
	case was == "":
		return now
	case now == changeRemoved && was == changeAdded:
		return ""
	case now == changeRemoved:
		return changeRemoved
	case was == changeRemoved:
		return changeRestarted
	case was == changeAdded:
		return changeAdded
	case now == changeUpdated:
		return was
	}
	return now
}

// keepChanges merges new server changes into unnoted, tracks pending discovery passes, and returns the sequence number.
func (p *pool) keepChanges(changed map[string]string, passes ...*discovery) (uint64, []*discovery) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.unnoted == nil {
		p.unnoted = map[string]string{}
	}
	for name, change := range changed {
		if next := netChange(p.unnoted[name], change); next != "" {
			p.unnoted[name] = next
		} else {
			delete(p.unnoted, name)
		}
	}
	for _, pass := range passes {
		if pass != nil && !slices.Contains(p.noting, pass) {
			p.noting = append(p.noting, pass)
		}
	}
	p.noting = slices.DeleteFunc(p.noting, func(pass *discovery) bool { return !pass.alive() })
	p.changes++
	return p.changes, slices.Clone(p.noting)
}

// announceAfter waits for pending discovery passes to finish and then announces accumulated changes unless superseded.
func (p *pool) announceAfter(n uint64, passes []*discovery) {
	m := p.m
	if m.tools == nil {
		return
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.watching.Add(1)
	m.mu.Unlock()
	go func() {
		defer m.watching.Done()
		for _, pass := range passes {
			select {
			case <-pass.done:
			case <-m.ctx.Done():
				return
			}
		}
		p.announce(n, nil, false)
	}()
}

// announce formats and broadcasts pending server changes to open sessions if n matches the latest change sequence.
func (p *pool) announce(n uint64, failed []string, always bool) {
	if p.m.tools == nil || p.retired() != "" {
		return
	}
	p.mu.Lock()
	if p.changes != n {
		p.mu.Unlock()
		return
	}
	changed := p.unnoted
	p.unnoted, p.noting = nil, nil
	p.mu.Unlock()
	if len(changed)+len(failed) == 0 && !always {
		return
	}
	note := reconcileNote(p.profile, changed, failed, p.status(keptValues(p.cfg)), len(p.definitions()), !searchOff(p.cfg))
	p.m.tools.Announce(p.profile, reconcileKey, note)
}

// reconcileNote builds an XML-escaped <system-reminder> summarizing reconciled MCP servers, tool counts, and connection errors.
func reconcileNote(profile string, changed map[string]string, failed []string, statuses []Status, total int, search bool) string {
	byName := map[string]Status{}
	for _, status := range statuses {
		byName[status.Name] = status
	}
	groups := map[string][]string{}
	for _, name := range slices.Sorted(maps.Keys(changed)) {
		groups[changed[name]] = append(groups[changed[name]], name)
	}
	var lines, unconnected []string
	serving, seen := false, map[string]bool{}
	for _, name := range slices.Concat(groups[changeAdded], groups[changeRestarted], groups[changeUpdated], slices.Sorted(slices.Values(failed))) {
		status, ok := byName[name]
		if !ok || !status.Enabled || seen[name] {
			continue
		}
		seen[name] = true
		line := "- MCP server " + noteText(profile, name, noteNameChars) + ": "
		switch status.State {
		case "connected", "lazy", "recycled":
			if status.Tools == 0 {
				line += "connected, no tools."
			} else {
				serving = true
				line += strs.Count(status.Tools, "tool") + ", " + noteText(profile, toolPrefix(name), nameLimit) + "*."
			}
		case "connecting":
			line += "still connecting."
		default:
			unconnected = append(unconnected, name)
			reason := "Failed to start."
			if status.Error != "" {
				reason = strs.Full(noteText(profile, status.Error, noteReasonChars))
			}
			line += "not connected. " + reason
		}
		lines = append(lines, line)
	}
	if len(lines) > noteServers {
		lines = append(lines[:noteServers-1], "- "+strs.Count(len(lines)-noteServers+1, "more MCP server")+".")
	}
	// Report still-configured servers that failed to reconnect under "not connected" rather than "removed".
	groups[changeRemoved] = slices.DeleteFunc(groups[changeRemoved], func(name string) bool { return slices.Contains(unconnected, name) })
	slices.Sort(unconnected)
	var parts []string
	for _, group := range []struct {
		label string
		names []string
	}{{changeAdded, groups[changeAdded]}, {changeRestarted, groups[changeRestarted]}, {changeUpdated, groups[changeUpdated]},
		{changeRemoved, groups[changeRemoved]}, {"not connected", unconnected}} {
		if len(group.names) == 0 {
			continue
		}
		names := make([]string, 0, len(group.names))
		for _, name := range group.names {
			names = append(names, noteText(profile, name, noteNameChars))
		}
		parts = append(parts, group.label+": "+strs.AndMore(names, noteServers))
	}
	head := "MCP servers reconciled"
	if len(parts) > 0 {
		head += " (" + strings.Join(parts, "; ") + ")"
	}
	if total > 0 {
		head += ", with " + strs.Count(total, "MCP tool") + " available."
	} else {
		head += ", with no MCP tools available."
	}
	body := append([]string{head}, lines...)
	if serving && search {
		body = append(body, "Find their tools with "+tools.SearchTool+" when they are not among your tools.")
	}
	return "<system-reminder>\n" + escaped.Replace(strings.Join(body, "\n")) + "\n</system-reminder>"
}

// escaped escapes XML special characters so server text cannot prematurely close the system-reminder tag.
var escaped = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")

// toolPrefix returns the sanitized MCP tool name prefix for server within the length cap.
func toolPrefix(server string) string {
	prefix := Prefix + sanitize(server) + "__"
	return prefix[:min(len(prefix), nameLimit-hashChars-1)]
}

// noteText force-redacts secrets, replaces control/format characters with spaces, collapses to one line, and clips to most characters.
func noteText(profile, text string, most int) string {
	text = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return ' '
		}
		return r
	}, redact.Text(profile, mcp.Redact(text), redact.Mode{Force: true}))
	return strs.Clip(strs.Line(text), most)
}

// searchOff reports whether tool search is disabled by setting or by disabling any search meta-tool.
func searchOff(cfg *config.Config) bool {
	if tools.SearchingOf(cfg).Enabled == toolsconfig.SearchOff {
		return true
	}
	off := cfg.GetStringSlice(toolsconfig.Disabled)
	return slices.ContainsFunc([]string{tools.SearchTool, tools.DescribeTool, tools.CallTool}, func(name string) bool {
		return slices.Contains(off, name)
	})
}
