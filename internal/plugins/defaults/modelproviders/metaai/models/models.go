package models

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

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
// any true or false field in the item, at any depth, with a name about training on what a user sends.
func Read(item map[string]any, facts *provider.Facts) {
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

// guard warns when Meta's listing says that Meta may train on what is sent to a picked model.
type guard struct{}

// Guard returns the training warning for a pick on Meta's API when the listed facts say Meta may train on what is sent to the model.
func (guard) Guard(ctx context.Context, env *models.Env, pick models.Pick) []models.Warning {
	if pick.Route.Spec != metaaiconfig.Name || strings.TrimSpace(pick.Route.Model) == "" {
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
