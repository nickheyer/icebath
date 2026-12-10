package transport

import (
	"context"
	"math"

	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/transport"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Characters of encrypted reasoning a token holds when the kind states no ratio of its own
const cipherChars = 13.5

// Replayed returns the tokens of reasoning each message of the request replays as this wire sends it, aligned with request.Messages, from
// the body the request goes out as: the encrypted reasoning the endpoint, its model, the session's refusals and the rebuild around a
// compaction checkpoint leave in. Readable reasoning is never sent, so a message whose blobs stay out costs nothing. nil for a request with
// no messages, or one whose body can't be built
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

// Tokens of reasoning each of the messages replays in the body's input, aligned with them. A reasoning item of the input is the reply's
// whose carrier holds its blob, the first such reply still unmatched. The provider bills a replayed item as input at the reasoning count
// of the reply that made it, so a reply whose blobs all go out costs the count it was stamped with, one that sends only some of them the
// share of the count their ciphertext holds, and one with no count its ciphertext at the kind's ratio. A compaction checkpoint costs
// nothing: it is the provider's own state, which its usage prices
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

// Rough tokens of the reasoning the body replays for the messages, which the body's own estimate prices at nothing since its ciphertext is
// not what the provider bills
func (p *prepared) replayedTokens(messages []*sessionsv1.Message) int {
	total := 0
	for _, cost := range p.replayCosts(messages) {
		total += cost
	}
	return total
}
