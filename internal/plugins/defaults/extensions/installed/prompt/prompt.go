// Package prompt registers system prompt sections provided by profile and project extensions.
package prompt

import (
	"cmp"
	"context"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/extensions"
	"github.com/lotekrelay/icebath/v2/internal/prompt"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// kind identifies the Section extension spec.
var kind = sync.OnceValue(func() string { return extensions.KindOf(&protocolv1.Section{}) })

// buildLimit caps how long an extension may take to build a prompt section.
const buildLimit = 10 * time.Second

// tiers maps proto section tiers to prompt tiers, defaulting to prompt.Turn, built on first use.
var tiers = sync.OnceValue(func() map[protocolv1.Tier]prompt.Tier {
	return map[protocolv1.Tier]prompt.Tier{protocolv1.Tier_TIER_STABLE: prompt.Stable, protocolv1.Tier_TIER_PROJECT: prompt.Project,
		protocolv1.Tier_TIER_KEPT: prompt.Kept, protocolv1.Tier_TIER_TURN: prompt.Turn}
})

type sections struct {
	host *extensions.Extensions
}

func Register(registry *prompt.Registry, kinds *extensions.Registry) {
	kinds.Register(extensions.Parts{Take: []extensions.Kind{{Noun: "prompt section", Spec: &protocolv1.Section{}, Project: true}}})
	registry.Register(sections{host: kinds.Host()})
}

// Sections returns system prompt sections from profile and active project extensions.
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
			tier, ok := tiers()[spec.GetTier()]
			if !ok {
				tier = prompt.Turn
			}
			text := spec.GetText()
			if text == "" {
				var built protocolv1.Text
				err := guest.Call(extensions.ForSession(ctx, env.SessionID), kind(), item.Key, &protocolv1.SectionBuild{Session: env.SessionID, Cwd: env.Cwd, Provider: env.Provider,
					Model: env.Model, Platform: env.Platform}, &built, buildLimit)
				if err != nil {
					log.Debug().Str("extension", name).Str("section", id).Err(err).Msg("Failed to build extension prompt section")
					continue
				}
				text = built.GetText()
			}
			// Truncate sections exceeding max_chars and append a cut marker.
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
