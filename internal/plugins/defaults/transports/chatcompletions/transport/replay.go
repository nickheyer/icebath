package transport

import (
	"context"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/contexts"
	"github.com/nickheyer/icebath/v2/internal/provider"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Characters of encrypted reasoning a token holds when the kind states no ratio of its own
const cipherChars = 13.5

// Replayed returns the tokens of reasoning each message of the request replays as this wire sends it, aligned with request.Messages: each
// assistant message with the reasoning fields the route reads, after every field a refusal taught it to leave out. nil when no message
// replays any
func (c *client) Replayed(ctx context.Context, request *provider.Request) []int {
	p := c.shape(ctx, request, nil)
	r := c.replaying(p)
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

// replayCost returns the tokens of reasoning one assistant message costs as it is sent. The provider bills the reasoning once whichever
// fields carry it: at the count its reply was stamped with when it goes back signed or encrypted, since the provider rebuilds all of it
// from that, otherwise as its readable text, the text fields first and the detail entries' text after. Ciphertext with no stamp counts at
// ratio characters a token when that is more, never as text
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
		if key, ok := redactable[kind]; ok {
			if value, _ := detail[key].(string); value != "" {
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
