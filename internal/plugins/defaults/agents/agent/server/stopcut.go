package server

import (
	"context"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// stopCutChars is the minimum visible reply length treated as cut off when it ends without closing punctuation.
const stopCutChars = 20

// naturalClosers lists closing punctuation and brackets (including full-width characters) that mark a finished reply.
const naturalClosers = ".!?:)\"']}。！？：）】」』》^"

// naturalEnd reports whether text looks finished (ends with closing punctuation, a closing code fence, or a pictograph).
func naturalEnd(text string) bool {
	text = strings.TrimRightFunc(text, unicode.IsSpace)
	if text == "" {
		return false
	}
	last, _ := utf8.DecodeLastRuneInString(text)
	return strings.HasSuffix(text, "```") || strings.ContainsRune(naturalClosers, last) || last >= 0x1F300
}

// cutAsStop reports whether a chat completions reply with stop finish reason was actually truncated at the output limit.
// A reply that hit max output tokens was truncated, and the route remembers that its provider reports truncation as stop.
// On such a route, a post-tool-result reply without tool calls is also treated as truncated if it is long, multi-word, and lacks closing punctuation.
func (a *Agent) cutAsStop(ctx context.Context, settings *config.Config, route provider.Route, response *provider.Response, asked int,
	history []*sessionsv1.Message) bool {
	if response.FinishReason != "stop" || route.Mode != provider.ModeChatCompletions || len(response.Message.GetToolCalls()) > 0 {
		return false
	}
	if asked > 0 && response.Usage != nil && response.Usage.Output >= int64(asked) {
		a.learn(settings, route, func(f *provider.Facts) { f.StopCut = provider.Yes })
		log.Warn().Str("model", route.Model).Str("provider", route.Provider).Int("limit", asked).
			Msg("Treating stop reply at full output limit as truncated")
		return true
	}
	if a.facts(ctx, settings, route).StopCut != provider.Yes {
		return false
	}
	toolResults := false
	for _, m := range history {
		if m.GetRole() == sessionsv1.Role_ROLE_TOOL {
			toolResults = true
			break
		}
	}
	if !toolResults {
		return false
	}
	visible := strings.TrimSpace(transport.StripReasoning(response.Message.GetText()))
	if utf8.RuneCountInString(visible) < stopCutChars || !strings.ContainsFunc(visible, unicode.IsSpace) || naturalEnd(visible) {
		return false
	}
	log.Warn().Str("model", route.Model).Str("provider", route.Provider).Msg("Treating stop reply without closing punctuation as truncated")
	return true
}
