package traces

import (
	"github.com/nickheyer/icebath/v2/internal/hooks"
)

// Tokens a model call took as Langfuse counts them: the input not read from a cache, the output with the reasoning taken out so the parts
// add up to the whole, the input read from and written to the cache, and the reasoning; nil when the provider said nothing of them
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

// What a model call cost as Langfuse takes it, in USD: the whole and each part by the names of the tokens it is the price of, the reasoning
// priced as the output it is part of. Nil when the price is not known or a subscription covers the call, which leaves the estimate to
// Langfuse, as alpha left it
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
