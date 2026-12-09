package provider

import (
	"slices"

	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// Copilot API host family: the individual, business and enterprise subdomains
const copilotHost = "githubcopilot.com"

// Hosts that mark a user-started turn's first request in x-initiator, and GitHub Models' free tier host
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

// shape returns a chat request's reasoning object, built from the model's known reasoning facts. Nothing is sent when the request
// asks for nothing.
func shape(call *provider.Call) (map[string]any, map[string]any) {
	if payload := reasoningPayload(call); payload != nil {
		return map[string]any{provider.FieldReasoning: payload}, nil
	}
	return nil, nil
}

// reasoningPayload returns the request's reasoning object, with the effort moved onto the efforts Copilot lists for the model. It is
// nil when the request does not send reasoning.
func reasoningPayload(call *provider.Call) map[string]any {
	return provider.ResponsesReasoning(call.Facts, call.Ask)
}

// headers marks requests with pictures, and the first request in a user-started turn, on Copilot's hosts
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

// The opaque reasoning a reply carried, with its text, replayed on Copilot's hosts only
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
		return "GitHub refused the model with the Copilot token in use, so icebath got a new one. Trying again."
	case "unauthorized":
		return "GitHub refused the Copilot token, so icebath renewed it. Trying again."
	}
	return ""
}
