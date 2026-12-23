package server

import (
	"cmp"
	"slices"
	"strings"

	"github.com/rs/zerolog/log"

	agentprompt "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/prompt"
	"github.com/lotekrelay/icebath/v2/internal/prompt"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Prefix/suffix delimiters used to parse interface switch notes from persisted user prompts on later turns.
const (
	switchNote    = "[System: This conversation is now being answered on a different interface: "
	switchNoteEnd = ". Any earlier interface guidance"
	// Number of recent messages scanned for the latest interface switch note.
	switchScan = 200
)

// surfaceNote returns a system note to prepend to the next user prompt when the active interface differs from the last announced one.
// Keeping the stored system prompt unchanged preserves the provider prompt cache while updating interface guidance and unavailable pinned tools.
func (a *Agent) surfaceNote(r *run, built *system, history []*sessionsv1.Message, env *prompt.Env, pinned, offered []string) string {
	current := strings.TrimSpace(env.Platform)
	if built == nil || current == "" {
		return ""
	}
	told := cmp.Or(announcedSurface(history), built.surface)
	if told == "" || told == current {
		return ""
	}
	if _, route, err := a.currentBy(r, a.viewing(r)); err == nil && a.transports.Holds(route) {
		return ""
	}
	hint := ""
	if built.surface != current {
		hint = agentprompt.PlatformHint(env, a.chats)
	}
	where := "the interface section in the system prompt above"
	if hint != "" {
		where = "the guidance below"
	}
	note := switchNote + current + switchNoteEnd + " in this conversation is superseded. Follow " + where +
		" for formatting, file delivery and any interface-specific capability.]"
	if hint != "" {
		note += "\n" + hint
	}
	if inert := slices.DeleteFunc(slices.Clone(pinned), func(name string) bool { return slices.Contains(offered, name) }); len(inert) > 0 {
		note += "\n[System: These tools stay listed for this conversation (dropping them would discard the cached request prefix) but were " +
			"not loaded for this interface, so expect a call to one of them to fail: " + strings.Join(inert, ", ") + ".]"
	}
	log.Info().Str("session", r.sessionID()).Str("from", told).Str("to", current).
		Msg("Session switched interface, so the stored system prompt is kept and a guidance note is injected")
	return note
}

// announcedSurface extracts the interface name from the most recent switch note in the session tail, ignoring user-authored message text.
func announcedSurface(history []*sessionsv1.Message) string {
	for _, m := range slices.Backward(history[max(len(history)-switchScan, 0):]) {
		if m.GetRole() != sessionsv1.Role_ROLE_USER {
			continue
		}
		text := m.GetSent()
		if strings.Count(text, switchNote) <= strings.Count(m.GetText(), switchNote) {
			continue
		}
		if at := strings.LastIndex(text, switchNote); at >= 0 {
			rest := text[at+len(switchNote):]
			if name, _, ok := strings.Cut(rest, switchNoteEnd); ok {
				return strings.TrimSpace(name)
			}
			// Handle switch notes persisted before the delimiter changed from an em-dash.
			if name, _, ok := strings.Cut(rest, " \u2014 any earlier interface guidance"); ok {
				return strings.TrimSpace(name)
			}
			return strings.TrimSpace(rest)
		}
	}
	return ""
}
