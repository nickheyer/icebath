package transport

import (
	"cmp"
	"context"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/contexts"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
	"github.com/lotekrelay/icebath/v2/internal/transport"
)

// Replayed estimates replayed thinking tokens per message in request.Messages, counting signed blocks at original ReasoningTokens and demoted or unsigned blocks by text length.
func (c *client) Replayed(ctx context.Context, request *provider.Request) []int {
	if request == nil || len(request.Messages) == 0 {
		return nil
	}
	cfg := cmp.Or(request.Config, c.r.config)
	model := cmp.Or(strings.TrimSpace(request.Model), c.route.Model)
	known := transport.Know(ctx, c.r.models, cfg, c.route, model)
	costs := make([]int, len(request.Messages))
	if !known.Facts.Sends(fieldReplayedThinking) {
		return costs
	}
	settings := cfg.View(providerconfig.Key).View(c.route.Provider)
	fields, _ := requestFields(extraBody(c.kind(cfg), c.call(ctx, request, cfg, settings, model, known), settings, model), request.Extra)
	dicts, rows, _ := c.history(request, choiceOf(fields["tool_choice"]), known.Facts)
	_, result, heads := shaped(dicts, rows)
	refused := c.r.rejected.of(request.SessionID)
	for i, message := range result {
		content, ok := message["content"].([]any)
		if heads[i] < 0 || message["role"] != "assistant" || !ok {
			continue
		}
		voided, signed, readable := message["invalidated"] == true, false, 0
		for _, b := range content {
			block, _ := b.(map[string]any)
			if !slices.Contains(thinkingTypes, kind(b)) {
				continue
			}
			keep, demoted := thinkingFate(block, voided)
			switch sealed := fingerprint(block); {
			case keep && refused[sealed]:
			case keep:
				signed = signed || sealed != ""
				readable += contexts.EstimateText(transport.Text(block["thinking"]))
			case demoted != "":
				readable += contexts.EstimateText(demoted)
			}
		}
		costs[heads[i]] = readable
		if signed {
			costs[heads[i]] = cmp.Or(int(request.Messages[heads[i]].GetReasoningTokens()), readable)
		}
	}
	return costs
}
