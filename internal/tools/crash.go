package tools

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"runtime/debug"
	"strings"
	"sync"

	"github.com/rs/zerolog/log"
)

// Framing tokens stripped from tool error text the model reads: role and result tags, code fence lines, and CDATA sections.
var errorFraming = sync.OnceValue(func() []*regexp.Regexp {
	return []*regexp.Regexp{
		regexp.MustCompile(`(?i)</?(?:tool_call|function_call|result|response|output|input|system|assistant|user)>`),
		regexp.MustCompile("(?m)^\\s*```(?:json|xml|html|markdown)?\\s*"),
		regexp.MustCompile("(?m)\\s*```\\s*$"),
		regexp.MustCompile(`(?s)<!\[CDATA\[.*?\]\]>`),
	}
})

// SanitizeToolError strips structural framing tokens from an unexpected tool failure, caps it at ErrorChars, and marks it as a tool
// error, so text from a crashed tool cannot pose as conversation structure.
func SanitizeToolError(text string) string {
	for _, framing := range errorFraming() {
		text = framing.ReplaceAllString(text, "")
	}
	if runes := []rune(text); len(runes) > ErrorChars {
		text = string(runes[:ErrorChars-3]) + "..."
	}
	return "[TOOL_ERROR] " + text
}

// handle runs def's handler, turning a panic into a sanitized error result so one broken tool cannot take the daemon down.
func handle(ctx context.Context, def Def, call *Call) (result string) {
	defer func() {
		p := recover()
		if p == nil {
			return
		}
		log.Error().Str("tool", def.Name).Str("panic", fmt.Sprint(p)).Bytes("stack", debug.Stack()).Msg("tool handler panicked")
		result = ErrorResult(errors.New(SanitizeToolError(fmt.Sprintf("Tool execution failed: %s: %v", panicKind(p), p))))
	}()
	return def.Handler(ctx, call)
}

// panicKind names the type of a recovered panic value without its package path or pointer marker.
func panicKind(p any) string {
	kind := strings.TrimPrefix(fmt.Sprintf("%T", p), "*")
	if at := strings.LastIndex(kind, "."); at >= 0 {
		kind = kind[at+1:]
	}
	return kind
}
