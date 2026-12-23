package transport

import (
	"context"
	"math"

	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// cipherChars is the default character-to-token ratio for encrypted reasoning blobs.
const cipherChars = 13.5

// Replayed returns the reasoning token cost for each message in request based on which encrypted items are actually replayed.
func (c *client) Replayed(ctx context.Context, request *provider.Request) []int {
	if request == nil || len(request.Messages) == 0 {
		return nil
	}
	p, err := c.prepare(ctx, request, nil)
	if err != nil {
		return nil
	}
	return p.replayCosts(request.Messages)
}

// replayCosts computes per-message reasoning token costs by matching replayed reasoning items back to their source messages.
func (p *prepared) replayCosts(messages []*sessionsv1.Message) []int {
	ratio := cipherChars
	for _, stated := range []float64{p.spec.CipherChars, p.hosted.CipherChars} {
		if stated > 0 {
			ratio = stated
			break
		}
	}
	holders := map[string][]int{}
	whole := make([]int, len(messages))
	for i, m := range messages {
		if m.GetRole() != sessionsv1.Role_ROLE_ASSISTANT {
			continue
		}
		for _, item := range transport.Carried[carried](m, carrier).Reasoning {
			blob, _ := item["encrypted_content"].(string)
			if blob == "" || item["type"] != "reasoning" {
				continue
			}
			holders[blob] = append(holders[blob], i)
			whole[i] += len(blob)
		}
	}
	sent := make([]int, len(messages))
	items, _ := p.body["input"].([]any)
	for _, entry := range items {
		item, ok := entry.(map[string]any)
		if !ok || item["type"] != "reasoning" {
			continue
		}
		blob, _ := item["encrypted_content"].(string)
		if queue := holders[blob]; blob != "" && len(queue) > 0 {
			sent[queue[0]] += len(blob)
			holders[blob] = queue[1:]
		}
	}
	costs := make([]int, len(messages))
	for i, chars := range sent {
		stamp := messages[i].GetReasoningTokens()
		switch {
		case chars == 0:
		case stamp <= 0:
			costs[i] = int(float64(chars) / ratio)
		case chars >= whole[i]:
			costs[i] = int(stamp)
		default:
			costs[i] = int(math.Round(float64(stamp) * float64(chars) / float64(whole[i])))
		}
	}
	return costs
}

// replayedTokens returns the total estimated reasoning tokens replayed across messages.
func (p *prepared) replayedTokens(messages []*sessionsv1.Message) int {
	total := 0
	for _, cost := range p.replayCosts(messages) {
		total += cost
	}
	return total
}
