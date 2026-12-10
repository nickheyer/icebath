package server

import (
	"cmp"
	"slices"
	"strings"

	"github.com/rs/zerolog/log"

	agentprompt "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/prompt"
	"github.com/nickheyer/icebath/v2/internal/prompt"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// The words that open the note of a surface switch and those that close the surface's name in it, which later turns read back to know what
// the model was last told it runs on. A surface's name is free form, so the words after it end it rather than a full stop
const (
	switchNote    = "[System: This conversation is now being answered on a different interface: "
	switchNoteEnd = " — any earlier interface guidance"
	// Messages at the end of the session searched for the newest note of a switch, the only one that counts
	switchScan = 200
)

// Note for the user's next message when the session is answered on another surface than the model was last told: the newest note of a
// switch, otherwise the surface the system prompt was built on. The prompt keeps its bytes, so the provider's prompt cache holds the request
// behind it, and the note says which surface answers now and that earlier guidance about another one no longer holds, with the guidance of
// this surface when the prompt describes another one. It names the tools the session's requests still carry (pinned) that this surface did
// not build (offered), so the model is not led to call a tool that only fails here. The note rides the user's message in the text the model
// is sent, which every later turn replays as sent. Empty when the model was told of this surface last, the session names no surface, or
// the runtime of the route keeps its own prompt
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
	note := switchNote + current + switchNoteEnd + " in this conversation is superseded — follow " + where +
		" for formatting, file delivery and any interface-specific capability.]"
	if hint != "" {
		note += "\n" + hint
	}
	if inert := slices.DeleteFunc(slices.Clone(pinned), func(name string) bool { return slices.Contains(offered, name) }); len(inert) > 0 {
		note += "\n[System: These tools stay listed for this conversation (dropping them would discard the cached request prefix) but were " +
			"not loaded for this interface — expect a call to one of them to fail: " + strings.Join(inert, ", ") + ".]"
	}
	log.Info().Str("session", r.sessionID()).Str("from", told).Str("to", current).
		Msg("The session is answered on another surface, so its stored system prompt is kept and the new surface's guidance goes with the next message")
	return note
}

// Surface the newest note of a switch among the session's last messages names, empty when none does. A note goes with a user's message,
// in the text the model was sent of it after the message's own words, which never count: a person or a bot that writes the note's words
// does not tell the model a surface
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
			name, _, _ := strings.Cut(text[at+len(switchNote):], switchNoteEnd)
			return strings.TrimSpace(name)
		}
	}
	return ""
}
