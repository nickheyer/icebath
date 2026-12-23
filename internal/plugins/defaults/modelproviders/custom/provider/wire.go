package provider

import (
	"net/url"
	"slices"
	"strconv"
	"strings"

	customconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/custom/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

// Hosts that reject reasoning fields in replayed assistant messages.
var noCarriers = []string{"mistral.ai", "groq.com", "cerebras.ai", "sambanova.ai", "hunyuan.cloud.tencent.com"}

// ollama reports whether base looks like an Ollama server URL by port or hostname.
func ollama(base string) bool {
	raw := strings.TrimSpace(base)
	if raw == "" {
		return false
	}
	if !strings.Contains(raw, "://") {
		raw = "//" + raw
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return false
	}
	if port := parsed.Port(); port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n > 65535 {
			return false
		}
		if n == 11434 {
			return true
		}
	}
	host := strings.TrimSuffix(strings.ToLower(parsed.Hostname()), ".")
	return host != "" && (host == "ollama.com" || strings.HasSuffix(host, ".ollama.com") || slices.Contains(strings.Split(host, "."), "ollama"))
}

// window returns the configured Ollama context size, or the server-reported window (0 for server default).
func window(call *provider.Call) int {
	if n := call.Settings.GetInt(customconfig.OllamaNumCtx); n > 0 {
		return n
	}
	if call.Window != nil {
		return call.Window()
	}
	return 0
}

// defaultReasoning defaults to medium effort unless the target is an Ollama model without reported thinking support.
func defaultReasoning(call *provider.Call) provider.Ask {
	if reasoning := call.Facts.Reasoning; (ollama(call.Route.BaseURL) || window(call) != 0) && !(reasoning.Known && reasoning.Takes) {
		return provider.Ask{}
	}
	return *provider.Effort("medium")
}

// shape builds Ollama context options and top-level reasoning parameters for the target host.
func shape(call *provider.Call) (map[string]any, map[string]any) {
	extra, top := map[string]any{}, map[string]any{}
	if n := window(call); n > 0 {
		extra["options"] = map[string]any{"num_ctx": n}
	}
	switch reasoned := call.Facts.Reasoned(call.Ask, provider.ChatFields); {
	case !reasoned.Send:
	case reasoned.Off:
		top[provider.FieldReasoningEffort] = "none"
		if ollama(call.Route.BaseURL) {
			extra["think"] = false
		}
	case reasoned.Effort != "" && httpx.BaseHostMatches(call.Route.BaseURL, "api.groq.com"):
		top[provider.FieldReasoningEffort] = "default"
	case reasoned.Effort != "":
		top[provider.FieldReasoningEffort] = provider.ClampEffort(reasoned.Effort, provider.Efforts, nil)
	}
	return extra, call.Facts.ApplyRefused(top)
}

// carriers returns the reasoning replay fields accepted by the target host.
func carriers(base string) []string {
	if slices.ContainsFunc(noCarriers, func(host string) bool { return httpx.BaseHostMatches(base, host) }) {
		return []string{}
	}
	return []string{"reasoning_content", "reasoning"}
}

// Reserved tool names used internally by Perplexity's API.
var perplexityReserved = []string{"web_search", "search_files", "fetch_url", "people_search", "finance_search"}
