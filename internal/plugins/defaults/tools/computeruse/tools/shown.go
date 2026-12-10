package tools

import (
	"maps"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
)

// shownTyped returns a display copy of args with typed text redacted so secrets are never shown in UI.
func shownTyped(cfg *config.Config, args map[string]any) map[string]any {
	typed, ok := args["text"].(string)
	if !ok {
		return args
	}
	profile := ""
	if cfg != nil {
		profile = cfg.Profile()
	}
	shown := maps.Clone(args)
	shown["text"] = redact.Text(profile, typed, redact.Mode{Force: true})
	return shown
}
