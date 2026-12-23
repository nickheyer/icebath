package prompt

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

// Sizing is the measured prompt a new session would start with: its text by part and by tier, its tool schemas by toolset, and the
// context files the builder looked at.
type Sizing struct {
	// Platform is the surface the prompt was built for, and Model the model the session would use.
	Platform, Model string
	// Chars and Bytes measure the whole prompt the session's provider is sent.
	Chars, Bytes int64
	// Sections are the named sections in transmission order, and Tiers the total of every tier in assembly order.
	Sections, Tiers []Measure
	// Tools counts the tool schemas, and ToolBytes is the size of all of them as one compact JSON array.
	Tools, ToolBytes int64
	// Toolsets groups the tool schemas by toolset, largest first.
	Toolsets []ToolsetSize
	// Sources are the context files the builder looked at, in lookup order.
	Sources []Source
}

// Measure is the size of one part of a prompt in characters and in bytes of UTF-8.
type Measure struct {
	Name         string
	Tier         Tier
	Chars, Bytes int64
}

// ToolsetSize is the number of the tool schemas of one toolset and their size as compact JSON.
type ToolsetSize struct {
	Name         string
	Tools, Bytes int64
}

// UnknownToolset is the toolset name Size gives a tool no registered toolset claims.
const UnknownToolset = "(unknown)"

// Size builds the prompt a new session in directory on platform would start with through the registered Keeper, and measures it as the
// session's provider is sent it, without the tiers that provider does not receive.
func (r *Registry) Size(ctx context.Context, cfg *config.Config, directory, platform string) (Sizing, error) {
	env, toolsets, err := r.Preview(ctx, cfg, directory, platform)
	if err != nil {
		return Sizing{}, err
	}
	sections, err := r.Sections(ctx, env)
	if err != nil {
		return Sizing{}, err
	}
	sections = Sent(sections, env.Unsent)
	whole := Join(sections)
	out := Sizing{Platform: env.Platform, Model: env.Model, Chars: int64(utf8.RuneCountInString(whole)), Bytes: int64(len(whole))}
	for _, tier := range Tiers {
		var in []Section
		for _, section := range sections {
			if section.Tier != tier {
				continue
			}
			in = append(in, section)
			if text := strings.TrimSpace(section.Text); section.Name != "" && text != "" {
				out.Sections = append(out.Sections, measured(section.Name, tier, text))
			}
		}
		out.Tiers = append(out.Tiers, measured(tier.String(), tier, Join(in)))
	}
	if out.Sources, err = r.Sources(ctx, env); err != nil {
		return Sizing{}, err
	}
	// The schemas are sent as one JSON array: its brackets and commas count, and a missing array is sent as null.
	all := int64(len("null"))
	if env.Definitions != nil {
		all = int64(len("[]") + max(len(env.Definitions)-1, 0))
	}
	at := map[string]int{}
	for _, definition := range env.Definitions {
		function, _ := definition["function"].(map[string]any)
		name, _ := function["name"].(string)
		toolset := cmp.Or(toolsets[name], UnknownToolset)
		i, ok := at[toolset]
		if !ok {
			i = len(out.Toolsets)
			at[toolset] = i
			out.Toolsets = append(out.Toolsets, ToolsetSize{Name: toolset})
		}
		schema, err := encoded(definition)
		if err != nil {
			return Sizing{}, err
		}
		out.Toolsets[i].Tools++
		out.Toolsets[i].Bytes += schema
		all += schema
	}
	out.Tools, out.ToolBytes = int64(len(env.Definitions)), all
	slices.SortFunc(out.Toolsets, func(a, b ToolsetSize) int { return cmp.Or(cmp.Compare(b.Bytes, a.Bytes), cmp.Compare(a.Name, b.Name)) })
	return out, nil
}

// measured returns the size of text as the part named name of tier.
func measured(name string, tier Tier, text string) Measure {
	return Measure{Name: name, Tier: tier, Chars: int64(utf8.RuneCountInString(text)), Bytes: int64(len(text))}
}

// encoded returns the compact JSON byte length of value.
func encoded(value any) (int64, error) {
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return 0, err
	}
	return int64(out.Len() - 1), nil
}
