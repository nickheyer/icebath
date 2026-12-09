package models

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"unicode"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/models"
	metaaiconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/metaai/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// ExtraTrains is the Extra key that marks whether Meta may train on what is sent to the model: true when the listing allows training,
// false when the listing rules it out, and absent when the listing does not mention training.
const ExtraTrains = "trains_on_input"

// training is the kind of the guard's warning.
const training = "training"

// subjects are the words that, beside a word about training, make a listing field say what is trained on: what a user sends.
var subjects = []string{"input", "prompt", "data", "user", "content", "request"}

func Register(registry *models.Registry) {
	registry.Register(models.Listing{Provider: metaaiconfig.Name, Read: Read})
	registry.Register(guard{})
}

// Read takes the facts that only Meta's listing states from one listed item: whether Meta may train on what is sent to the model, from
// any true or false field in the item, at any depth, with a name about training on what a user sends, and what the model takes and
// answers with, from modality fields at any depth where the fields every listing uses say nothing.
func Read(item map[string]any, facts *provider.Facts) {
	if len(facts.Outputs) == 0 {
		facts.Outputs = modalities(item, "output", false)
	}
	if len(facts.Inputs) == 0 {
		facts.Inputs = modalities(item, "input", false)
	}
	stated, trains := false, false
	visit(item, func(key string, value any) {
		lower := strings.ToLower(key)
		if !strings.Contains(lower, "train") || !slices.ContainsFunc(subjects, func(word string) bool { return strings.Contains(lower, word) }) {
			return
		}
		on, ok := value.(bool)
		if !ok {
			log.Debug().Str("model", facts.ID).Str("field", key).Msg("Meta's model list has a training field that is not true or false")
			return
		}
		stated, trains = true, trains || on
	})
	if !stated {
		return
	}
	if facts.Extra == nil {
		facts.Extra = map[string]any{}
	}
	facts.Extra[ExtraTrains] = trains
}

// visit calls see for every field in the object and in every nested object, in key order.
func visit(object map[string]any, see func(key string, value any)) {
	for _, key := range slices.Sorted(maps.Keys(object)) {
		see(key, object[key])
		switch nested := object[key].(type) {
		case map[string]any:
			visit(nested, see)
		case []any:
			for _, entry := range nested {
				if inner, ok := entry.(map[string]any); ok {
					visit(inner, see)
				}
			}
		}
	}
}

// modalities returns the modalities the object states for the side, input or output, at any depth: the words of a field whose name holds
// the side and modality, the words under the side's name in a field about modalities, or the side of an in->out modality. nil when the
// object states none.
func modalities(object map[string]any, side string, about bool) []string {
	for _, key := range slices.Sorted(maps.Keys(object)) {
		name := strings.ToLower(key)
		modal := strings.Contains(name, "modalit")
		value := object[key]
		if arrow, ok := value.(string); ok && modal && strings.Contains(arrow, "->") {
			in, out, _ := strings.Cut(arrow, "->")
			if side == "output" {
				in = out
			}
			if found := words(in); len(found) > 0 {
				return found
			}
			continue
		}
		if strings.Contains(name, side) && (modal || about) {
			if found := listed(value); len(found) > 0 {
				return found
			}
		}
		var nested []map[string]any
		switch inner := value.(type) {
		case map[string]any:
			nested = append(nested, inner)
		case []any:
			for _, entry := range inner {
				if table, ok := entry.(map[string]any); ok {
					nested = append(nested, table)
				}
			}
		}
		for _, inner := range nested {
			if found := modalities(inner, side, modal); len(found) > 0 {
				return found
			}
		}
	}
	return nil
}

// listed returns the modalities a field value names: each word of a list of words, of one text joined by plus signs or commas, or each
// name an object of flags sets to true.
func listed(value any) []string {
	var out []string
	switch stated := value.(type) {
	case string:
		out = words(stated)
	case []any:
		for _, entry := range stated {
			if word, ok := entry.(string); ok {
				out = append(out, words(word)...)
			}
		}
	case map[string]any:
		for _, name := range slices.Sorted(maps.Keys(stated)) {
			if on, ok := stated[name].(bool); ok && on {
				out = append(out, words(name)...)
			}
		}
	}
	return out
}

// words returns the lower-case words of a text joined by plus signs, commas or spaces.
func words(text string) []string {
	return strings.FieldsFunc(strings.ToLower(text), func(r rune) bool { return r == '+' || r == ',' || unicode.IsSpace(r) })
}

// guard warns when Meta's listing says that Meta may train on what is sent to a picked model.
type guard struct{}

func (guard) Kinds() []string {
	return []string{metaaiconfig.Name}
}

// Guard returns the training warning for a pick on Meta's API when the listed facts say Meta may train on what is sent to the model.
func (guard) Guard(ctx context.Context, env *models.Env, pick models.Pick) []models.Warning {
	if strings.TrimSpace(pick.Route.Model) == "" {
		return nil
	}
	// A route of another kind at Meta's address is listed by Meta's listing too.
	if pick.Route.Spec != metaaiconfig.Name && env.Host.Kind(pick.Route.BaseURL) != metaaiconfig.Name {
		return nil
	}
	facts := env.Host.Facts(ctx, env.Config, pick.Route)
	if trains, _ := facts.Extra[ExtraTrains].(bool); !trains {
		return nil
	}
	text := fmt.Sprintf("Meta's model list says that Meta may use your prompts to %s and the answers to train its future models. Don't "+
		"send anything confidential, private or sensitive to it. Go ahead only if training on what you send is fine.", pick.Route.Model)
	return []models.Warning{{Kind: training, Title: "Data-training model", Text: text, Lasting: true}}
}
