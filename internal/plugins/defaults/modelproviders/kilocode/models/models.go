package models

import (
	"context"
	"fmt"
	"math/big"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/models"
	kilocodeconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/kilocode/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// Extra keys a listed row carries, for the kind's guard and the API note.
const (
	// ExtraTrains is true when the model's provider may train on the prompts sent to it.
	ExtraTrains = "trains_on_input"
	// ExtraRetires is the date the gateway stops serving the model.
	ExtraRetires = "retires_on"
	// ExtraModerated is true when the gateway's top provider moderates the model's requests.
	ExtraModerated = "moderated"
	// ExtraTokenizer is the tokenizer family the gateway names for the model.
	ExtraTokenizer = "tokenizer"
	// ExtraProviders is the list of inference providers that serve the model.
	ExtraProviders = "providers"
	// ExtraRoutes is the list of models an automatic model routes requests to.
	ExtraRoutes = "routes"
	// ExtraImagePrice and ExtraSearchPrice are the listed USD prices for an input image and a web search, as numbers.
	// ExtraReasoningPrice is the USD price for a million reasoning tokens, as decimal text.
	ExtraImagePrice     = "image_price"
	ExtraSearchPrice    = "web_search_price"
	ExtraReasoningPrice = "reasoning_price"
)

// training is the kind of the guard's warning.
const training = "training"

func Register(registry *models.Registry) {
	registry.Register(models.Listing{Provider: kilocodeconfig.Name, Read: Read})
	registry.Register(guard{})
}

// Read takes the facts that only the Kilo gateway's listing states from one listed item.
func Read(item map[string]any, facts *provider.Facts) {
	extra := map[string]any{}
	pricing, priced := item["pricing"].(map[string]any)
	switch free, _ := item["isFree"].(bool); {
	case free:
		// The free flag holds over the rates, which a free router lists for the models it routes to
		facts.Price = &provider.Price{Input: "0", Output: "0", Version: models.FromProvider}
	case priced:
		// A negative rate marks a price that depends on the routed model, so a rate that is missing or no price leaves the price unknown
		for _, key := range []string{"prompt", "completion"} {
			if _, ok := models.Rate(pricing[key]); !ok {
				facts.Price = nil
			}
		}
	}
	for key, field := range map[string]string{ExtraImagePrice: "image", ExtraSearchPrice: "web_search"} {
		if n, ok := amount(pricing[field]); ok && n > 0 {
			extra[key] = n
		}
	}
	if million, ok := perMillion(pricing["internal_reasoning"]); ok {
		extra[ExtraReasoningPrice] = million
	}
	if rank, ok := item["preferredIndex"].(float64); ok && rank >= 0 {
		facts.Rank = int(rank) + 1
	}
	if target := text(item["alias_target"]); target != "" && target != facts.ID {
		facts.Canonical = target
	}
	if retires := firstText(item, "retires_on", "expiration_date"); retires != "" {
		facts.Deprecated = true
		extra[ExtraRetires] = retires
	}
	if trains, ok := item["mayTrainOnYourPrompts"].(bool); ok {
		extra[ExtraTrains] = trains
	}
	if top, ok := item["top_provider"].(map[string]any); ok {
		if moderated, stated := top["is_moderated"].(bool); stated {
			extra[ExtraModerated] = moderated
		}
	}
	if architecture, ok := item["architecture"].(map[string]any); ok {
		if tokenizer := text(architecture["tokenizer"]); tokenizer != "" {
			extra[ExtraTokenizer] = tokenizer
		}
	}
	if providers := words(item["inference_provider_ids"]); len(providers) > 0 {
		extra[ExtraProviders] = providers
	}
	if routing, ok := item["autoRouting"].(map[string]any); ok {
		if routes := words(routing["models"]); len(routes) > 0 {
			extra[ExtraRoutes] = routes
		}
	}
	reasoned(item, &facts.Reasoning)
	if len(extra) > 0 {
		facts.Extra = extra
	}
}

// reasoned takes the reasoning options the gateway lists for a model: the effort values, and a switch that turns reasoning off.
func reasoned(item map[string]any, reasoning *provider.Reasoning) {
	opencode, _ := item["opencode"].(map[string]any)
	options, _ := opencode["reasoning_options"].([]any)
	for _, raw := range options {
		option, _ := raw.(map[string]any)
		switch strings.ToLower(text(option["type"])) {
		case "effort":
			reasoning.Known, reasoning.Takes = true, true
			reasoning.Efforts = nil
			for _, value := range words(option["values"]) {
				reasoning.Efforts = append(reasoning.Efforts, strings.ToLower(value))
			}
			if lead := strings.ToLower(text(option["default"])); lead != "" {
				reasoning.Default = lead
			}
		case "toggle":
			reasoning.Known, reasoning.Takes, reasoning.Toggle = true, true, true
		case "budget_tokens", "budget":
			reasoning.Known, reasoning.Takes, reasoning.Budget = true, true, true
		}
	}
	variants, _ := opencode["variants"].(map[string]any)
	for _, raw := range variants {
		variant, _ := raw.(map[string]any)
		asks, _ := variant["reasoning"].(map[string]any)
		if enabled, ok := asks["enabled"].(bool); ok && !enabled {
			reasoning.Toggle = true
		}
	}
	if slices.Contains(reasoning.Efforts, "none") {
		reasoning.Toggle = true
	}
}

// guard warns when the listing says that a picked model's provider may train on prompts.
type guard struct{}

func (guard) Kinds() []string {
	return []string{kilocodeconfig.Name}
}

// Guard returns the training warning for a pick on the Kilo gateway when the listed facts say the model's provider may train on prompts.
func (guard) Guard(ctx context.Context, env *models.Env, pick models.Pick) []models.Warning {
	if strings.TrimSpace(pick.Route.Model) == "" {
		return nil
	}
	// A route of another kind at the gateway's address is listed by the gateway's listing too.
	if pick.Route.Spec != kilocodeconfig.Name && env.Host.Kind(pick.Route.BaseURL) != kilocodeconfig.Name {
		return nil
	}
	facts := env.Host.Facts(ctx, env.Config, pick.Route)
	if trains, _ := facts.Extra[ExtraTrains].(bool); !trains {
		return nil
	}
	text := fmt.Sprintf("The %s model list says that %s's provider may use your prompts and the answers to train its models. Don't "+
		"send anything confidential, private or sensitive to it. Go ahead only if training on what you send is fine.", kilocodeconfig.Title,
		pick.Route.Model)
	return []models.Warning{{Kind: training, Title: "Data-training model", Text: text, Lasting: true}}
}

// perMillion returns a listed price for a token as decimal text for a million tokens. ok is false when the price is not a positive
// number.
func perMillion(v any) (string, bool) {
	listed, ok := models.Rate(v)
	if !ok || listed.Sign() <= 0 {
		return "", false
	}
	text := listed.Mul(listed, big.NewRat(1_000_000, 1)).FloatString(12)
	return strings.TrimSuffix(strings.TrimRight(text, "0"), "."), true
}

// amount returns a listed price, given as a number or as its text. ok is false for a value that is no price.
func amount(v any) (float64, bool) {
	listed, ok := models.Rate(v)
	if !ok {
		return 0, false
	}
	n, _ := listed.Float64()
	return n, true
}

func text(v any) string {
	s, _ := v.(string)
	return strings.TrimSpace(s)
}

// firstText returns the first text under the keys that is not empty.
func firstText(item map[string]any, keys ...string) string {
	for _, key := range keys {
		if value := text(item[key]); value != "" {
			return value
		}
	}
	return ""
}

// words returns the non-empty texts in a decoded list.
func words(v any) []string {
	list, _ := v.([]any)
	var out []string
	for _, item := range list {
		if word := text(item); word != "" {
			out = append(out, word)
		}
	}
	return out
}
