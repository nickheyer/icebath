package gateway

import (
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
)

// AutoThreads reports whether the gateway opens a thread, and with it a session of its own, for a top-level message in chat on the chat
// app named platform: chat is a group or channel, automatic threads are on for the app, and chat is not among the chats it keeps
// unthreaded (by ID, or by title with or without its leading #).
func AutoThreads(cfg *config.Config, platform string, chat Chat) bool {
	if chat.Kind != Group && chat.Kind != Channel || !cfg.GetBool(gatewayconfig.AutoThread(platform)) {
		return false
	}
	for _, kept := range cfg.GetStringSlice(gatewayconfig.NoThread(platform)) {
		if kept = strings.TrimSpace(kept); kept == chat.ID ||
			kept != "" && strings.EqualFold(strings.TrimPrefix(kept, "#"), strings.TrimPrefix(chat.Title, "#")) {
			return false
		}
	}
	return true
}
