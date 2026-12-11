package gateway

import (
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	slackconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/slack/config"
	"github.com/nickheyer/icebath/v2/internal/tools"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
)

// What the agent may promise about Slack's own API, which depends on whether Slack tools are offered on Slack.
const (
	toolsNote = " You have Slack tools this session. Read their schemas for what they can do, such as channel history and thread " +
		"lookups, posting and reactions, use them for Slack requests, and do not promise Slack actions they do not offer."
	apilessNote = " You have no access to Slack's own API here: you cannot search channel history, pin or unpin messages, manage " +
		"channels or list users, so do not promise to."
)

// sharedNote closes the identity line of a chat several people share, where the agent must not mention someone it only guessed.
const sharedNote = " Several people share this chat: the sender of the current message, whose name starts its line, is the only " +
	"person you know is here now. Mention people only by a name shown in this chat, written exactly as shown after @, and do not guess " +
	"or reuse mentions from names, memory or earlier conversations."

// slackTools reports whether a reply on Slack in cfg's profile has Slack tools: a tool of a toolset whose name says Slack, such as an
// MCP server for Slack, is selected for Slack chats and not disabled.
func slackTools(cfg *config.Config, offered *tools.Registry) bool {
	if offered == nil {
		return false
	}
	disabled := cfg.GetStringSlice(toolsconfig.Disabled)
	for name, origin := range offered.Select(cfg, slackconfig.Name).Tools {
		if strings.Contains(strings.ToLower(origin.Def.Toolset), slackconfig.Name) && !slices.Contains(disabled, name) {
			return true
		}
	}
	return false
}

// hinted returns the Slack hint for cfg: the formatting of its layout, how to send files, and what the agent may promise about
// Slack's own API.
func hinted(cfg *config.Config, offered *tools.Registry) string {
	hint, ok := layoutHints[cfg.GetString(slackconfig.Layout)]
	if !ok {
		hint = layoutHints[slackconfig.LayoutText]
	}
	if slackTools(cfg, offered) {
		return hint + fileHint + toolsNote
	}
	return hint + fileHint + apilessNote
}
