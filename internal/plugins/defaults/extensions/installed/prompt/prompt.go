// Sections of the agent's system prompt the code of the extensions of a session's profile adds
package prompt

import (
	"cmp"
	"context"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/extensions"
	"github.com/nickheyer/icebath/v2/internal/prompt"
	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Kind of the prompt sections of extensions, as a call names it
var kind = extensions.KindOf(&protocolv1.Section{})

// Longest an extension may take to build the text of a section
const buildLimit = 10 * time.Second

// Part of the system prompt each tier of a section goes in, the turn's for none
var tiers = map[protocolv1.Tier]prompt.Tier{protocolv1.Tier_TIER_STABLE: prompt.Stable, protocolv1.Tier_TIER_PROJECT: prompt.Project,
	protocolv1.Tier_TIER_KEPT: prompt.Kept, protocolv1.Tier_TIER_TURN: prompt.Turn}

type sections struct {
	host *extensions.Extensions
}

func Register(registry *prompt.Registry, kinds *extensions.Registry) {
	kinds.Register(extensions.Parts{Take: []extensions.Kind{{Noun: "prompt section", Spec: &protocolv1.Section{}, Project: true}}})
	registry.Register(sections{host: kinds.Host()})
}

// Sections of the extensions of the session's profile, each started first, and of those of the project it works in that run: a section's
// own text, otherwise the text its extension builds for the turn
func (s sections) Sections(ctx context.Context, env *prompt.Env) ([]prompt.Section, error) {
	if env == nil || env.Config == nil {
		return nil, nil
	}
	var out []prompt.Section
	for _, guest := range append(s.host.Guests(env.Config), s.host.Placed(env.Config.Profile())...) {
		if !guest.Serves(env.Config, env.Cwd) {
			continue
		}
		name := guest.Extension().Name
		for _, item := range extensions.Specs[protocolv1.Section](guest) {
			spec, id := item.Spec, cmp.Or(item.Spec.GetId(), item.Key)
			tier, ok := tiers[spec.GetTier()]
			if !ok {
				tier = prompt.Turn
			}
			text := spec.GetText()
			if text == "" {
				var built protocolv1.Text
				err := guest.Call(ctx, kind, item.Key, &protocolv1.SectionBuild{Session: env.SessionID, Cwd: env.Cwd, Provider: env.Provider,
					Model: env.Model, Platform: env.Platform}, &built, buildLimit)
				if err != nil {
					log.Debug().Str("extension", name).Str("section", id).Err(err).Msg("A prompt section of an extension was not built")
					continue
				}
				text = built.GetText()
			}
			// The extension sets its section's character limit, and the section ends with a marker where it was cut
			if limit := int(spec.GetMaxChars()); limit > 0 && utf8.RuneCountInString(text) > limit {
				text = strs.Head(text, limit) + "\n[cut]"
			}
			if strings.TrimSpace(text) != "" {
				out = append(out, prompt.Section{Tier: tier, Name: name + ":" + id, Text: text})
			}
		}
	}
	return out, nil
}
