package tools

import (
	"maps"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
)

// shownTyped returns a copy of args with typed text redacted: the arguments a call record carries, so secrets never appear in them.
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
