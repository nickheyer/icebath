package server

import (
	"context"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/transport"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Shortest visible text of a reply that the turn reads as cut off when it ends with no closing mark
const stopCutChars = 20

// Marks a reply that the model finished on purpose ends with: closing punctuation and brackets, full-width ones included
const naturalClosers = ".!?:)\"']}。！？：）】」』》^"

// naturalEnd reports whether the visible text of a reply looks finished: it ends with a closing mark, a fenced code block that closes, or
// an emoji or other pictograph
func naturalEnd(text string) bool {
	text = strings.TrimRightFunc(text, unicode.IsSpace)
	if text == "" {
		return false
	}
	last, _ := utf8.DecodeLastRuneInString(text)
	return strings.HasSuffix(text, "```") || strings.ContainsRune(naturalClosers, last) || last >= 0x1F300
}

// cutAsStop reports whether a chat completions reply that ended with stop was really cut at its output limit, so the turn continues it as
// a cut reply. A reply that wrote as many tokens as it was allowed was cut, and the route learns that its provider reports such a cut as
// stop. On a route known to do that, a reply after tool results with no tool calls whose visible text is long, has more than one word
// and ends with no closing mark is read as cut too
func (a *Agent) cutAsStop(ctx context.Context, settings *config.Config, route provider.Route, response *provider.Response, asked int,
	history []*sessionsv1.Message) bool {
	if response.FinishReason != "stop" || route.Mode != provider.ModeChatCompletions || len(response.Message.GetToolCalls()) > 0 {
		return false
	}
	if asked > 0 && response.Usage != nil && response.Usage.Output >= int64(asked) {
		a.learn(settings, route, func(f *provider.Facts) { f.StopCut = provider.Yes })
		log.Warn().Str("model", route.Model).Str("provider", route.Provider).Int("limit", asked).
			Msg("Treating a stop reply that used its whole output limit as truncated")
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
	log.Warn().Str("model", route.Model).Str("provider", route.Provider).Msg("Treating a stop reply that looks cut off as truncated")
	return true
}
