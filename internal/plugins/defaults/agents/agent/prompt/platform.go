package prompt

import (
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/lotekrelay/icebath/v2/internal/prompt"
	surfaces "github.com/lotekrelay/icebath/v2/internal/surface"
)

// surfaceHint returns the built-in delivery and formatting instructions for a surface, and reports whether the surface has them.
func surfaceHint(key string) (string, bool) {
	switch key {
	case surfaces.Cron:
		return "You are running as a scheduled cron job. There is no user present, so you cannot ask questions, request clarification, or wait for follow-up. Execute the task fully and autonomously, making reasonable decisions where needed. Your final response is automatically delivered to the job's configured destination, so put the primary content directly in your response.", true
	case surfaces.CLI:
		return "You are in a command-line client of icebath. Markdown does NOT render: asterisks, headers, and fences appear as literal characters, so write plain text (indentation and blank lines are your only layout tools). Files: there is no attachment channel and MEDIA:/path tags are NOT intercepted here (they print as literal text). Deliver a file by stating its absolute path or URL in plain text, and the user opens it themselves.", true
	case surfaces.TUI:
		return "You are in a terminal client of icebath. Markdown may not render there, so keep formatting light. Files: there is no attachment channel and MEDIA:/path tags are NOT intercepted here (they print as literal text). Deliver a file by stating its absolute path or URL in plain text.", true
	case surfaces.Local:
		return "You are in an icebath client that did not say what kind of program it is, so how it shows text is unknown. Markdown may render or may show as literal characters, so keep formatting light. Files: there is no attachment channel and MEDIA:/path tags are NOT intercepted here (they print as literal text). Deliver a file by stating its absolute path or URL in plain text.", true
	case surfaces.ACP:
		return "You are in a code editor that follows this session over the Agent Client Protocol. Markdown renders. The user watches each of your tool calls there, sees every edit you make as a diff, and answers approval prompts in the editor. Files: there is no attachment channel and MEDIA:/path tags are NOT intercepted here (they print as literal text). Point at code by its path, with the line as path:line, which the editor opens.", true
	case surfaces.APIServer:
		return "You're responding through an API server. The rendering layer is unknown, so assume plain text. No markdown formatting (no asterisks, bullets, headers, code fences). Treat this like a conversation, not a document. Keep responses brief and natural. File/media delivery: images referenced as MEDIA:/absolute/path tags (any image file up to 20MB) are inlined as base64 data URLs in the final answer from the chat, completions, responses and runs endpoints, while text streamed piece by piece shows the tag as you wrote it. Non-image files are NOT intercepted anywhere: a MEDIA: tag for one renders as literal text exposing a raw host filesystem path. For those, state the plain file path in your response text instead of a MEDIA: tag.", true
	}
	return "", false
}

// PlatformHint returns the hint for env.Platform (including dynamic gateway app hints) with any user replace/append overrides applied.
func PlatformHint(env *prompt.Env, apps *gateway.Registry) string {
	key := strings.ToLower(strings.TrimSpace(env.Platform))
	hint, known := surfaceHint(key)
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
