package provider

import (
	"net/url"
	"slices"
	"strconv"
	"strings"

	customconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/custom/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// Hosts with servers that refuse every reasoning field in a replayed message
var noCarriers = []string{"mistral.ai", "groq.com", "cerebras.ai", "sambanova.ai", "hunyuan.cloud.tencent.com"}

// Whether the address looks like an Ollama server: its port, ollama.com, or a host named ollama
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

// window returns the context window to ask an Ollama server for: the setting, otherwise the window the server reports, or 0 to leave it
// to the server
func window(call *provider.Call) int {
	if n := call.Settings.GetInt(customconfig.OllamaNumCtx); n > 0 {
		return n
	}
	if call.Window != nil {
		return call.Window()
	}
	return 0
}

// defaultReasoning returns medium reasoning for a request without a reasoning ask, except on an Ollama server for a model that the server
// does not report as thinking.
func defaultReasoning(call *provider.Call) provider.Ask {
	if reasoning := call.Facts.Reasoning; (ollama(call.Route.BaseURL) || window(call) != 0) && !(reasoning.Known && reasoning.Takes) {
		return provider.Ask{}
	}
	return *provider.Effort("medium")
}

// shape returns the Ollama context window to ask for and the effort at the top of the body: none when reasoning is off, with Ollama's
// think switch off too, Groq's default effort on Groq, otherwise the effort moved onto the efforts the model takes.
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

// carriers returns the reasoning fields your server reads back: an empty list for the hosts that refuse them, otherwise
// reasoning_content and reasoning
func carriers(base string) []string {
	if slices.ContainsFunc(noCarriers, func(host string) bool { return httpx.BaseHostMatches(base, host) }) {
		return []string{}
	}
	return []string{"reasoning_content", "reasoning"}
}

// Names Perplexity's API keeps for its own tools
var perplexityReserved = []string{"web_search", "search_files", "fetch_url", "people_search", "finance_search"}
