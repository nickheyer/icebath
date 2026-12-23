package sessions

import (
	"cmp"
	"slices"
	"strings"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/config"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Commenting is implemented by registrants that control whether transcripts display intermediate model commentary separately from reasoning.
type Commenting interface {
	ShowsCommentary(cfg *config.Config) bool
}

// Commentary returns whether transcripts under cfg display model commentary separately, delegating to the host registry if nested.
func (r *Registry) Commentary(cfg *config.Config) bool {
	if r.host != nil && &r.host.Registry != r {
		return r.host.Registry.Commentary(cfg)
	}
	shows, _ := r.commenting(cfg)
	return shows
}

// commenting queries the first Commenting registrant in r or any nested registry.
func (r *Registry) commenting(cfg *config.Config) (bool, bool) {
	for _, registrant := range r.registrants {
		switch found := registrant.(type) {
		case *Registry:
			if shows, answered := found.commenting(cfg); answered {
				return shows, true
			}
		case Commenting:
			return found.ShowsCommentary(cfg), true
		}
	}
	return false, false
}

// Without removes full-line occurrences of commentary strings from reasoning (longest first), preserving blank-line spacing around remaining content.
func Without(reasoning string, commentary []string) string {
	texts := slices.DeleteFunc(slices.Clone(commentary), func(text string) bool { return text == "" })
	slices.SortStableFunc(texts, func(a, b string) int { return cmp.Or(cmp.Compare(len(b), len(a)), strings.Compare(a, b)) })
	texts = slices.Compact(texts)
	remaining := reasoning
	for _, text := range texts {
		for from := 0; ; {
			at := strings.Index(remaining[from:], text)
			if at < 0 {
				break
			}
			at += from
			end := at + len(text)
			if (at > 0 && remaining[at-1] != '\n') || (end < len(remaining) && remaining[end] != '\n') {
				from = end
				continue
			}
			before, after := remaining[:at], remaining[end:]
			prefix, suffix := strings.TrimRight(before, "\n"), strings.TrimLeft(after, "\n")
			separator := "\n"
			if strings.HasSuffix(before, "\n\n") || strings.HasPrefix(after, "\n\n") {
				separator = "\n\n"
			}
			if prefix == "" || suffix == "" {
				separator = ""
			}
			remaining, from = prefix+separator+suffix, 0
		}
	}
	return remaining
}

// Project returns a copy of an assistant message with commentary extracted and scrubbed from ShownReasoning (and Shown when commentary prefixes or lines appear in Text).
// Non-assistant, hidden, or commentary-free messages are returned unchanged.
func Project(m *sessionsv1.Message, enabled bool, visible func(string) string) *sessionsv1.Message {
	if m.GetRole() != sessionsv1.Role_ROLE_ASSISTANT || m.GetDisplay() == "hidden" || len(m.GetCommentary()) == 0 {
		return m
	}
	var raw []string
	for _, text := range m.GetCommentary() {
		if text = strings.TrimSpace(text); text != "" {
			raw = append(raw, text)
		}
	}
	out := proto.Clone(m).(*sessionsv1.Message)
	out.Commentary = nil
	if len(raw) == 0 {
		return out
	}
	if enabled {
		for _, text := range raw {
			if shown := visible(text); shown != "" {
				out.Commentary = append(out.Commentary, shown)
			}
		}
	}
	if out.ShownReasoning = Without(cmp.Or(m.GetShownReasoning(), m.GetReasoning()), raw); out.ShownReasoning == "" {
		out.Reasoning = ""
	}
	content := cmp.Or(m.GetShown(), m.GetText())
	holds := slices.ContainsFunc(raw, func(text string) bool { return strings.Contains(content, text) })
	// Leave inline substring matches untouched in Text.
	if holds && Without(content, raw) != content {
		out.Shown = visible(content)
		if slices.ContainsFunc(raw, func(text string) bool { return strings.HasPrefix(content, text) }) {
			out.Commentary = nil
		}
	}
	return out
}
