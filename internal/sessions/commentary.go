package sessions

import (
	"cmp"
	"slices"
	"strings"

	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/icebath/v2/internal/config"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Commenting is a registrant that says whether the transcripts of a profile show the notes a model writes between steps apart from its
// reasoning, such as the agent, whose setting that is
type Commenting interface {
	ShowsCommentary(cfg *config.Config) bool
}

// Commentary reports whether a transcript read with the settings shows the notes a model wrote between steps apart from its reasoning: the
// answer of the first registrant implementing Commenting, in this registry or one nested in it, and false when none answers, so no note
// shows. A registry nested in the host asks the host registry.
func (r *Registry) Commentary(cfg *config.Config) bool {
	if r.host != nil && &r.host.Registry != r {
		return r.host.Registry.Commentary(cfg)
	}
	shows, _ := r.commenting(cfg)
	return shows
}

// commenting returns the answer of the first registrant implementing Commenting in this registry or one nested in it, and false when none
// does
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

// Without returns the reasoning without each whole-line occurrence of a commentary text, the longest texts first: one that starts the
// reasoning or a line and ends it or a line. What stood on either side is joined by a blank line when a blank line stood on either side of
// it, by a line break otherwise, and by nothing at either end. A text inside a line stays, and so does the reasoning between occurrences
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

// Project returns the agent message as a reader is shown it, a copy when anything of it changes: Commentary holds the notes the model wrote
// between steps as visible shows them while enabled, those it shows nothing of left out, and none otherwise, and ShownReasoning the
// reasoning without them either way, so a profile that hides them never reads them in the reasoning. The reasoning of the copy is empty too
// when nothing else is left of it.
// A text that holds a note as well as more than the model's own prose is shown as visible shows it, and a note it starts with shows in it
// alone. Any other message, and a hidden one, comes back as it is, and a copy projected again stays as it was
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
	// A note that stands only inside a line of the text is the model's own prose saying the same, which the text keeps as it is
	if holds && Without(content, raw) != content {
		out.Shown = visible(content)
		if slices.ContainsFunc(raw, func(text string) bool { return strings.HasPrefix(content, text) }) {
			out.Commentary = nil
		}
	}
	return out
}
