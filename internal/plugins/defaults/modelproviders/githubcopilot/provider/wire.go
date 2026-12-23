package provider

import (
	"slices"

	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

// Copilot API base domain covering individual, business, and enterprise subdomains.
const copilotHost = "githubcopilot.com"

// Hosts that accept x-initiator on user-initiated turns, and the GitHub Models free-tier host.
var (
	initiatorHosts = []string{"api.githubcopilot.com", "models.github.ai"}
	freeTierHost   = "models.inference.ai.azure.com"
)

// freeTierHint explains why GitHub Models' free tier can't run the agent.
var freeTierHint = []string{
	"GitHub Models' free tier at models.inference.ai.azure.com accepts about 8,000 tokens a request, fewer than the agent's instructions " +
		"and tools need, so it can't run the agent.",
	"Use the copilot provider with a Copilot plan signed in from /providers, or pick another provider.",
}

func copilot(base string) bool {
	return httpx.BaseHostMatches(base, copilotHost)
}

// shape builds the request's reasoning payload from the model's capabilities, or returns nil if not requested.
func shape(call *provider.Call) (map[string]any, map[string]any) {
	if payload := reasoningPayload(call); payload != nil {
		return map[string]any{provider.FieldReasoning: payload}, nil
	}
	return nil, nil
}

// reasoningPayload maps the requested reasoning effort onto Copilot's supported efforts, or returns nil.
func reasoningPayload(call *provider.Call) map[string]any {
	return provider.ResponsesReasoning(call.Facts, call.Ask)
}

// headers sets Copilot vision and user-initiator headers when applicable.
func headers(call *provider.Call) map[string]string {
	h := map[string]string{}
	if call.Images && copilot(call.Route.BaseURL) {
		h["Copilot-Vision-Request"] = "true"
	}
	if call.UserTurn && slices.ContainsFunc(initiatorHosts, func(host string) bool { return httpx.BaseHostMatches(call.Route.BaseURL, host) }) {
		h["x-initiator"] = "user"
	}
	return h
}

// replay forwards saved reasoning_opaque and reasoning_text fields on Copilot hosts only.
func replay(call *provider.Call, kept map[string]string) map[string]string {
	if !copilot(call.Route.BaseURL) || kept["reasoning_opaque"] == "" {
		return nil
	}
	out := map[string]string{"reasoning_opaque": kept["reasoning_opaque"]}
	if text := kept["reasoning_text"]; text != "" {
		out["reasoning_text"] = text
	}
	return out
}

// rejectionHint explains GitHub Models' free tier limit when the tier refuses a request for its size.
func rejectionHint(status int, base, _ string) []string {
	if status == 413 && httpx.BaseHostMatches(base, freeTierHost) {
		return slices.Clone(freeTierHint)
	}
	return nil
}

func refreshNotice(reason string) string {
	switch reason {
	case "stale":
		return "GitHub rejected the current Copilot token for this model, so icebath renewed it and is retrying."
	case "unauthorized":
		return "GitHub rejected the Copilot token, so icebath renewed it and is retrying."
	}
	return ""
}
