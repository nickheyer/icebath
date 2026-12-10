package prompt

import (
	"strings"

	"github.com/nickheyer/icebath/v2/internal/gateway"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/nickheyer/icebath/v2/internal/prompt"
)

// How replies are shown and files are delivered on each surface
var platformHints = map[string]string{
	"cron":       "You are running as a scheduled cron job. There is no user present, so you cannot ask questions, request clarification, or wait for follow-up. Execute the task fully and autonomously, making reasonable decisions where needed. Your final response is automatically delivered to the job's configured destination, so put the primary content directly in your response.",
	"cli":        "You are in a plain terminal (CLI). Markdown does NOT render: asterisks, headers, and fences appear as literal characters, so write plain text (indentation and blank lines are your only layout tools). Files: there is no attachment channel and MEDIA:/path tags are NOT intercepted here (they print as literal text). Deliver a file by stating its absolute path or URL in plain text, and the user opens it themselves.",
	"tui":        "You are in the Icebath terminal UI (TUI). Files: there is no attachment channel and MEDIA:/path tags are NOT intercepted here (they print as literal text). Deliver a file by stating its absolute path or URL in plain text.",
	"acp":        "You are in a code editor that follows this session over the Agent Client Protocol. Markdown renders. The user watches each of your tool calls there, sees every edit you make as a diff, and answers approval prompts in the editor. Files: there is no attachment channel and MEDIA:/path tags are NOT intercepted here (they print as literal text). Point at code by its path, with the line as path:line, which the editor opens.",
	"api_server": "You're responding through an API server. The rendering layer is unknown, so assume plain text. No markdown formatting (no asterisks, bullets, headers, code fences). Treat this like a conversation, not a document. Keep responses brief and natural. File/media delivery: images referenced as MEDIA:/absolute/path tags (any image file up to 20MB) are inlined as base64 data URLs in the final answer from the chat, completions, responses and runs endpoints, while text streamed piece by piece shows the tag as you wrote it. Non-image files are NOT intercepted anywhere: a MEDIA: tag for one renders as literal text exposing a raw host filesystem path. For those, state the plain file path in your response text instead of a MEDIA: tag.",
}

// The surface's hint with the user's change to it: the surface hints setting holds, by surface, text to append, or a table whose replace
// takes the hint's place and whose append follows it. A malformed entry keeps the hint. A session of a chat app is told what the app
// says of writing there, as the profile has the app set up. The prompt carries it, and so does the note that tells a session taken up on
// another surface what the surface it is answered on now asks
func PlatformHint(env *prompt.Env, apps *gateway.Registry) string {
	key := strings.ToLower(strings.TrimSpace(env.Platform))
	hint, known := platformHints[key]
	if env.Config == nil {
		return hint
	}
	if !known && key != "" && apps != nil {
		if app, ok := apps.Platform(env.Config, key); ok {
			hint = strings.TrimSpace(app.Told(env.Config))
		}
	}
	overrides, _ := env.Config.Get(agentconfig.PlatformHints).(map[string]any)
	spec := overrides[key]
	if text, ok := spec.(string); ok {
		spec = map[string]any{"append": text}
	}
	change, ok := spec.(map[string]any)
	if key == "" || !ok {
		return hint
	}
	text := func(value any) string {
		s, _ := value.(string)
		return strings.TrimSpace(s)
	}
	if replace := text(change["replace"]); replace != "" {
		hint = replace
	}
	if extra := text(change["append"]); extra != "" {
		return strings.TrimSpace(hint + "\n\n" + extra)
	}
	return hint
}
