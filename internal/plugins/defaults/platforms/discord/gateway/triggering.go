package gateway

import (
	"slices"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	discordconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/discord/config"
	discordtools "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/discord/tools"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
)

// Triggering names the message a reply answers, so the Discord tools can reply to, react to or pin it, while they are offered. The
// gateway puts the note on the agent's copy of that message alone and keeps it out of the transcript.
func (b *bot) Triggering(_ gateway.Chat, id string) string {
	if id == "" || !b.toolsOffered() {
		return ""
	}
	return "[Triggering message id: `" + id + "`. Use it as message_id to reply to, react to or pin this message with the Discord tools.]"
}

// toolsOffered reports whether a reply in a Discord chat of the bot's profile has the Discord tools: the Discord settings offer one of
// them (a bot token, the Server tools level and an allowed action), it is not disabled, and the tool selection for Discord holds it.
func (b *bot) toolsOffered() bool {
	cfg := b.link.Config
	names := discordtools.Configured(cfg)
	if len(names) == 0 {
		return false
	}
	disabled := cfg.GetStringSlice(toolsconfig.Disabled)
	if b.tools == nil {
		return slices.ContainsFunc(names, func(name string) bool { return !slices.Contains(disabled, name) })
	}
	held := b.tools.Select(cfg, discordconfig.Name)
	return slices.ContainsFunc(names, func(name string) bool { return !slices.Contains(disabled, name) && held.Holds(name) })
}
