package chat

import (
	"context"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/contexts"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Default encrypted reasoning bytes-per-token ratio when the provider spec omits CipherChars.
const cipherChars = 13.5

// Replayed returns the estimated reasoning tokens replayed for each message in request.Messages.
// Returns nil when no message replays reasoning.
func (b *Builder) Replayed(ctx context.Context, route provider.Route, request *provider.Request) []int {
	p := b.shape(ctx, route, request, nil)
	r := newReplaying(route, p)
	ratio := cipherChars
	for _, stated := range []float64{p.spec.CipherChars, p.hosted.CipherChars} {
		if stated > 0 {
			ratio = stated
			break
		}
	}
	out := make([]int, len(request.Messages))
	replayed := false
	for i, m := range request.Messages {
		if m.GetRole() != sessionsv1.Role_ROLE_ASSISTANT {
			continue
		}
		message := r.assistant(m)
		untaught(message, p.call.Facts)
		out[i] = p.replayCost(message, m, ratio)
		replayed = replayed || out[i] > 0
	}
	if !replayed {
		return nil
	}
	return out
}

// replayCost estimates the token cost of replaying one assistant message's reasoning.
// Signed or encrypted reasoning uses the stored token stamp when available, or falls back to character-ratio and text estimates.
func (p *prepared) replayCost(message map[string]any, m *sessionsv1.Message, ratio float64) int {
	text := ""
	for _, key := range slices.Concat([]string{reasoningContent, reasoningField}, p.texts) {
		if value, _ := message[key].(string); value != "" {
			text = value
			break
		}
	}
	signed, cipher := false, 0
	var readable []string
	details, _ := message[reasoningDetails].([]any)
	shown := redactable()
	for _, item := range details {
		detail, ok := item.(map[string]any)
		if !ok {
			continue
		}
		for _, key := range opaqueKeys {
			if config.Truthy(detail[key]) {
				signed = true
			}
		}
		for _, key := range []string{"encrypted_content", "data"} {
			if value, ok := detail[key].(string); ok {
				cipher += len(value)
			}
		}
		kind, _ := detail["type"].(string)
		if key, ok := shown[kind]; ok {
			if value, ok := detail[key].(string); ok && value != "" {
				readable = append(readable, value)
			}
		}
	}
	for _, key := range p.opaque {
		if value, ok := message[key].(string); ok && value != "" {
			signed = true
			cipher += len(value)
		}
	}
	if stamp := m.GetReasoningTokens(); signed && stamp > 0 {
		return int(stamp)
	}
	if text == "" {
		text = strings.Join(readable, "")
	}
	return max(contexts.EstimateText(text), int(float64(cipher)/ratio))
}
