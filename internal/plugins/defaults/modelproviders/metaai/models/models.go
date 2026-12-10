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

// ExtraTrains records whether Meta may train on inputs to the model.
const ExtraTrains = "trains_on_input"

// training is the warning kind emitted by guard.
const training = "training"

// subjects are field-name substrings paired with "train" to detect input-training flags.
var subjects = []string{"input", "prompt", "data", "user", "content", "request"}

func Register(registry *models.Registry) {
	registry.Register(models.Listing{Provider: metaaiconfig.Name, Read: Read})
	registry.Register(guard{})
}

// Read extracts Meta-specific input/output modalities and input-training policy flags from a model listing entry.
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
			log.Debug().Str("model", facts.ID).Str("field", key).Msg("Meta model listing has non-boolean training field")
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

// visit traverses object and nested objects in sorted key order, invoking see for each field.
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

// modalities recursively extracts input or output modalities from object, returning nil if none are found.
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

// listed parses modality tokens from a string, string slice, or boolean flag map.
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

// words splits text on '+', ',', and whitespace into lowercase tokens.
func words(text string) []string {
	return strings.FieldsFunc(strings.ToLower(text), func(r rune) bool { return r == '+' || r == ',' || unicode.IsSpace(r) })
}

// guard warns when a selected Meta model listing allows training on user inputs.
type guard struct{}

func (guard) Kinds() []string {
	return []string{metaaiconfig.Name}
}

// Guard returns a warning if the selected model listing permits training on inputs.
func (guard) Guard(ctx context.Context, env *models.Env, pick models.Pick) []models.Warning {
	if strings.TrimSpace(pick.Route.Model) == "" {
		return nil
	}
	// Custom provider routes pointing at Meta's base URL also use Meta's model listing.
	if pick.Route.Spec != metaaiconfig.Name && env.Host.Kind(pick.Route.BaseURL) != metaaiconfig.Name {
		return nil
	}
	facts := env.Host.Facts(ctx, env.Config, pick.Route)
	if trains, _ := facts.Extra[ExtraTrains].(bool); !trains {
		return nil
	}
	text := fmt.Sprintf("Meta's model listing indicates that prompts sent to %s and their responses may be used to train future models. "+
		"Avoid sending confidential, private, or sensitive data.", pick.Route.Model)
	return []models.Warning{{Kind: training, Title: "Data-training model", Text: text, Lasting: true}}
}
