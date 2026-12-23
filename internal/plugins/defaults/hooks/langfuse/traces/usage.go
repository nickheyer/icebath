package traces

import (
	"github.com/lotekrelay/icebath/v2/internal/hooks"
)

// usageOf splits token counts for Langfuse, subtracting reasoning from output so parts sum to total.
func usageOf(u *hooks.Usage) map[string]int64 {
	if u == nil {
		return nil
	}
	output := max(u.Output, 0)
	reasoning := min(max(u.Reasoning, 0), output)
	out := map[string]int64{"input": max(u.Input, 0), "output": output - reasoning}
	if u.CacheRead > 0 {
		out["cache_read_input_tokens"] = u.CacheRead
	}
	if u.CacheWrite > 0 {
		out["cache_creation_input_tokens"] = u.CacheWrite
	}
	if reasoning > 0 {
		out["output_reasoning_tokens"] = reasoning
	}
	return out
}

// costOf converts hook cost details to Langfuse USD breakdown, returning nil when included or unknown.
func costOf(u *hooks.Usage, c *hooks.Cost) map[string]float64 {
	if c == nil || c.Total == nil || c.Status == "included" || *c.Total <= 0 {
		return nil
	}
	out := map[string]float64{"total": *c.Total}
	names := map[string]string{"input": "input", "cache_read": "cache_read_input_tokens", "cache_write": "cache_creation_input_tokens",
		"request": "request"}
	for part, amount := range c.Parts {
		if name, ok := names[part]; ok && amount > 0 {
			out[name] = amount
		}
	}
	if output := c.Parts["output"]; output > 0 {
		reasoning := 0.0
		if u != nil && u.Output > 0 {
			reasoning = output * float64(min(max(u.Reasoning, 0), u.Output)) / float64(u.Output)
		}
		out["output"] = output - reasoning
		if reasoning > 0 {
			out["output_reasoning_tokens"] = reasoning
		}
	}
	return out
}
