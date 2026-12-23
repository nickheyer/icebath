package provider

import (
	"encoding/json"
	"net/http"
	"regexp"
	"strings"
	"sync"

	"github.com/lotekrelay/icebath/v2/internal/config"
	openrouterconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/openrouter/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

// creditsURL is the OpenRouter billing and credits page.
const creditsURL = "https://openrouter.ai/settings/credits"

// modelsPage is the OpenRouter models directory URL.
const modelsPage = "https://openrouter.ai/models"

// toolUse is the error substring returned when no upstream provider supports tool calling.
const toolUse = "support tool use"

// guardPatterns extracts matched guardrail pattern arrays from error payloads, compiled on first use.
var guardPatterns = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`['"]patterns['"]\s*:\s*\[([^\]]*)\]`) })

// guardrailSteps provides user guidance when OpenRouter's prompt injection guardrail blocks a request.
var guardrailSteps = []string{
	"OpenRouter's prompt injection guardrail blocked the request before reaching a model; your API key is valid and retrying as-is will fail the same way.",
	"To allow these requests, open Workspaces > Guardrails in OpenRouter and set Prompt injection detection to Redact or Flag, " +
		"or allowlist the phrase under Settings > Privacy.",
}

// hinted returns an APIError classifier that adds actionable hints for OpenRouter guardrail, tool-routing, and credit errors.
func hinted(settings config.View, base string) func(failure *provider.APIError) {
	reached := own(base)
	return func(failure *provider.APIError) {
		// Treat OpenRouter's upstream wrapper 429 as an upstream rate limit so the model falls back without disabling the account.
		if failure.StatusCode == http.StatusTooManyRequests && failure.Reason == provider.ReasonRateLimit && wrapper(failure.Body) {
			failure.Reason = provider.ReasonUpstreamRateLimit
			failure.Kind = failure.Reason.Kind()
			failure.Hints = provider.Hints{Retry: true, Fallback: true}
		}
		var lines []string
		switch {
		case failure.Reason == provider.ReasonGuardrail:
			if found := matched(failure); found != "" {
				failure.Message = strings.TrimSpace(failure.Message) + " (matched patterns: " + found + ")"
			}
			lines = guardrailSteps
		case reached && strings.Contains(errorText(failure), toolUse):
			lines = tooling(settings, failure.Model)
		case reached && failure.Kind == provider.ErrAuth:
			lines = []string{"If the key is right, check the account's credit at " + creditsURL + "."}
		}
		if len(lines) > 0 {
			failure.Message = strings.TrimRight(failure.Message, "\n") + "\n" + strings.Join(lines, "\n")
		}
	}
}

// wrapper reports whether body contains OpenRouter's generic upstream-provider error wrapper.
func wrapper(body map[string]any) bool {
	inner, _ := body["error"].(map[string]any)
	message, _ := inner["message"].(string)
	return strings.ToLower(strings.TrimSpace(message)) == "provider returned error"
}

// own reports whether base targets OpenRouter's host (or is empty).
func own(base string) bool {
	base = strings.TrimSpace(base)
	return base == "" || httpx.BaseHostMatches(base, httpx.BaseHost(openrouterconfig.BaseURL))
}

// errorText returns the failure message and underlying error string in lowercase.
func errorText(failure *provider.APIError) string {
	text := failure.Message
	if failure.Err != nil {
		text += "\n" + failure.Err.Error()
	}
	return strings.ToLower(text)
}

// tooling builds guidance when no upstream OpenRouter provider supports tool calls for the model.
func tooling(settings config.View, model string) []string {
	shown, page := model, modelsPage
	if strings.TrimSpace(model) == "" {
		shown = "the model"
	} else {
		page += "/" + strings.TrimSpace(model)
	}
	lines := []string{"No OpenRouter upstream provider supports tool calls for " + shown + " under the current settings."}
	routing, _ := settings.Get(openrouterconfig.Routing).(map[string]any)
	if _, only := preferences(routing, model)["only"]; only {
		lines = append(lines, "The Routing 'only' allowlist excludes providers that support tool calls. Remove it or add a "+
			"provider that supports tool calls for this model.")
	}
	return append(lines, "Providers supporting tool calls for this model are listed at "+page+".")
}

// matched extracts matched guardrail pattern names from the error body, message, or error text.
func matched(failure *provider.APIError) string {
	var texts []string
	if len(failure.Body) > 0 {
		if body, err := json.Marshal(failure.Body); err == nil {
			texts = append(texts, string(body))
		}
	}
	texts = append(texts, failure.Message)
	if failure.Err != nil {
		texts = append(texts, failure.Err.Error())
	}
	patterns := guardPatterns()
	for _, text := range texts {
		found := patterns.FindStringSubmatch(text)
		if found == nil {
			continue
		}
		listed := strings.TrimSpace(found[1])
		var names []string
		if json.Unmarshal([]byte("["+listed+"]"), &names) == nil {
			return strings.Join(names, ", ")
		}
		return listed
	}
	return ""
}
