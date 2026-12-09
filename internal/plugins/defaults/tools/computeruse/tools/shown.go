package tools

import (
	"maps"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
)

// Arguments of a computer_use call as a person sees them: the text it types masked whatever the settings say, the values the profile
// holds first, as browser_type shows the text it types, so a password it types never shows where the call is displayed. Arguments
// without a text show as they are. The handler always gets them as written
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
