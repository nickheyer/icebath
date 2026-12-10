package tools

import (
	"maps"
	"slices"
	"strings"
	"unicode"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/mcp"
	"github.com/nickheyer/icebath/v2/internal/tools"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Key the note of what changed among the MCP servers of a profile is announced under, a newer note taking the place of an older one
const reconcileKey = "mcp:reconcile"

// Most servers a note names in one list and tells a line each of, and most characters it gives of one name and of why a server did not
// connect
const (
	noteServers     = 12
	noteNameChars   = 80
	noteReasonChars = 300
)

// What a reload or an applied change of the settings did to one server, as the note names it
const (
	changeAdded     = "added"
	changeRestarted = "restarted"
	changeUpdated   = "updated"
	changeRemoved   = "removed"
)

// What the change of a server since the last note comes to once a later change of it is kept: a server added and then removed was never
// told and comes to nothing, one removed and then back is restarted, one added stays added whatever changed it since, and one restarted
// stays restarted through a change that only updated it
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

// Keeps what a reload or an applied change did to the servers of the pool beside what no note told yet, and gives the number of this change
// and the discovery passes still running that its note waits for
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

// Tells the open sessions of the profile what the changes no note told yet did once the discovery passes they wait for ended, unless the
// manager closes first, which waits for it. Nothing is told by a manager registered in no tools host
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

// Tells the open sessions of the profile what the changes no note told yet did, and clears them, unless a later change was kept since
// the one numbered, whose note tells both. failed names the servers that did not connect besides those the changes name. A note that would
// name no server is told only when always is set, as a reload tells it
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

// Note that tells the open sessions of the profile what a reload or an applied change of its MCP servers did: the servers added,
// restarted, updated, removed and not connected, then a line for each server of them that is still set up, with how many tools it serves
// and the start of their names, or why it is not connected, and how many MCP tools the sessions have now. Every name and reason is masked,
// on one line and cut short, and the body cannot close the reminder it is in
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
				line += "connected, with no tools."
			} else {
				serving = true
				line += strs.Count(status.Tools, "tool") + ", " + noteText(profile, toolPrefix(name), nameLimit) + "*."
			}
		case "connecting":
			line += "still connecting."
		default:
			unconnected = append(unconnected, name)
			reason := "It did not start."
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
	// A server still set up that did not connect again is named as not connected, not as removed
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
		head += "; " + strs.Count(total, "MCP tool") + " available."
	} else {
		head += "; no MCP tools available."
	}
	body := append([]string{head}, lines...)
	if serving && search {
		body = append(body, "Find their tools with "+tools.SearchTool+" when they are not among your tools.")
	}
	return "<system-reminder>\n" + escaped.Replace(strings.Join(body, "\n")) + "\n</system-reminder>"
}

// Marks of a note's body that could open or close a tag, written as entities
var escaped = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")

// Start of the name of every tool of the server, as long as a name cut to what providers take keeps it whole
func toolPrefix(server string) string {
	prefix := Prefix + sanitize(server) + "__"
	return prefix[:min(len(prefix), nameLimit-hashChars-1)]
}

// Text a server or the settings control as a note gives it: its secrets masked whatever the profile's switch says, on one line with no
// control or format character, cut to the most characters given
func noteText(profile, text string, most int) string {
	text = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return ' '
		}
		return r
	}, redact.Text(profile, mcp.Redact(text), redact.Mode{Force: true}))
	return strs.Clip(strs.Line(text), most)
}

// Whether the profile turned the agent's tool search off, by its setting or by turning off one of the tools that reach what it finds
func searchOff(cfg *config.Config) bool {
	if tools.SearchingOf(cfg).Enabled == toolsconfig.SearchOff {
		return true
	}
	off := cfg.GetStringSlice(toolsconfig.Disabled)
	return slices.ContainsFunc([]string{tools.SearchTool, tools.DescribeTool, tools.CallTool}, func(name string) bool {
		return slices.Contains(off, name)
	})
}
