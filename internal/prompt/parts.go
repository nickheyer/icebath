package prompt

import (
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
)

// separator stands between the sections of a joined prompt.
const separator = "\n\n"

// Received returns the tiers of the system prompt route's provider receives, in assembly order: the tiers its System prompt setting
// names, or with that setting empty every tier the service of the route's kind does not refuse.
func Received(cfg *config.Config, route provider.Route) []Tier {
	var tiers []Tier
	for _, part := range provider.PromptParts(cfg, route) {
		if tier, ok := TierNamed(part); ok {
			tiers = append(tiers, tier)
		}
	}
	return tiers
}

// Unsent returns the tiers of the system prompt route's provider does not receive, in assembly order.
func Unsent(cfg *config.Config, route provider.Route) []Tier {
	received := Received(cfg, route)
	return slices.DeleteFunc(slices.Clone(Tiers), func(tier Tier) bool { return slices.Contains(received, tier) })
}

// Sent returns the sections outside the unsent tiers, for showing or sizing a prompt as the session's provider receives it.
func Sent(sections []Section, unsent []Tier) []Section {
	return slices.DeleteFunc(slices.Clone(sections), func(section Section) bool { return slices.Contains(unsent, section.Tier) })
}

// Spans returns how many bytes each tier takes in Join(sections), in Tiers order, so a tier can later be cut from the joined text.
func Spans(sections []Section) []int {
	spans := make([]int, len(Tiers))
	for i, tier := range Tiers {
		spans[i] = len(Join(slices.DeleteFunc(slices.Clone(sections), func(section Section) bool { return section.Tier != tier })))
	}
	return spans
}

// Cut returns the tiers in keep cut from text, a prompt Join built from sections with the given spans. It reports false when spans
// do not describe text, as for a prompt stored without them.
func Cut(text string, spans []int, keep []Tier) (string, bool) {
	if len(spans) != len(Tiers) {
		return "", false
	}
	var kept []string
	at := 0
	for i, tier := range Tiers {
		size := spans[i]
		if size == 0 {
			continue
		}
		if at > 0 {
			if !strings.HasPrefix(text[at:], separator) {
				return "", false
			}
			at += len(separator)
		}
		if size < 0 || size > len(text)-at {
			return "", false
		}
		if slices.Contains(keep, tier) {
			kept = append(kept, text[at:at+size])
		}
		at += size
	}
	if at != len(text) {
		return "", false
	}
	return strings.Join(kept, separator), true
}
