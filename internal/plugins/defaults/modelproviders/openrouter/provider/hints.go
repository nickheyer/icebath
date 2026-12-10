package provider

import (
	"encoding/json"
	"net/http"
	"regexp"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	openrouterconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openrouter/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// Page where an OpenRouter account's credit is seen and added
const creditsURL = "https://openrouter.ai/settings/credits"

// Page where OpenRouter lists a model with the providers that serve it
const modelsPage = "https://openrouter.ai/models"

// What OpenRouter says when no provider behind it serves the model with tool calls under the request's routing
const toolUse = "support tool use"

// Patterns a guardrail refusal names, in a JSON body or a text that quotes one
var guardPatterns = regexp.MustCompile(`['"]patterns['"]\s*:\s*\[([^\]]*)\]`)

// What to do about a refusal from OpenRouter's prompt injection guardrail
var guardrailSteps = []string{
	"OpenRouter's prompt injection guardrail refused the request before any model saw it, so the key is fine and sending it again " +
		"gets the same refusal.",
	"To let such requests through, open Workspaces, then Guardrails on OpenRouter and set Prompt injection detection to Redact or Flag, " +
		"or allow the phrase under Settings, then Privacy.",
}

// hinted returns the kind's reading of a refusal for a provider with the settings and the address: what to do about a refusal that
// OpenRouter's guardrail, its routing of tool calls or a rejected key caused, added to the failure's message
func hinted(settings config.View, base string) func(failure *provider.APIError) {
	reached := own(base)
	return func(failure *provider.APIError) {
		// OpenRouter's wrapper around a refusal of the provider behind it, even with no metadata naming that provider: the key is good, so
		// the model falls back and no account is benched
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
		case reached && strings.Contains(said(failure), toolUse):
			lines = tooling(settings, failure.Model)
		case reached && failure.Kind == provider.ErrAuth:
			lines = []string{"If the key is right, check the account's credit at " + creditsURL + "."}
		}
		if len(lines) > 0 {
			failure.Message = strings.TrimRight(failure.Message, "\n") + "\n" + strings.Join(lines, "\n")
		}
	}
}

// wrapper reports the error object OpenRouter sends in place of the refusal of the provider behind it
func wrapper(body map[string]any) bool {
	inner, _ := body["error"].(map[string]any)
	message, _ := inner["message"].(string)
	return strings.ToLower(strings.TrimSpace(message)) == "provider returned error"
}

// own reports an address at OpenRouter's own host. An empty address is the kind's own
func own(base string) bool {
	base = strings.TrimSpace(base)
	return base == "" || httpx.BaseHostMatches(base, httpx.BaseHost(openrouterconfig.BaseURL))
}

// said returns the failure's message and the text of its error in lower case
func said(failure *provider.APIError) string {
	text := failure.Message
	if failure.Err != nil {
		text += "\n" + failure.Err.Error()
	}
	return strings.ToLower(text)
}

// tooling returns what to do when no provider behind OpenRouter takes tool calls for the model, naming the routing's only list when the
// model's routing has one
func tooling(settings config.View, model string) []string {
	shown, page := model, modelsPage
	if strings.TrimSpace(model) == "" {
		shown = "the model"
	} else {
		page += "/" + strings.TrimSpace(model)
	}
	lines := []string{"No provider behind OpenRouter takes tool calls for " + shown + " with the current settings."}
	routing, _ := settings.Get(openrouterconfig.Routing).(map[string]any)
	if _, only := preferences(routing, model)["only"]; only {
		lines = append(lines, "The only list of the Routing setting leaves out the providers that take tool calls. Remove the list, or add a "+
			"provider that takes tool calls for this model.")
	}
	return append(lines, "The providers that take tool calls for the model are listed at "+page+".")
}

// matched returns the patterns a guardrail refusal names, joined with commas, from its body, then its message, then its error. Empty when
// it names none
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
	for _, text := range texts {
		found := guardPatterns.FindStringSubmatch(text)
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
