package status

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
)

// shown redacts secrets in rows according to form and masks any remaining sensitive values in text.
func shown(rows []Row, form Form, secrets []string) []Row {
	ordered := orderedSecrets(secrets)
	out := make([]Row, len(rows))
	for i, row := range rows {
		out[i] = row.shown(form, ordered)
	}
	return out
}

func (r Row) shown(form Form, secrets []string) Row {
	if r.Secret != "" {
		said := "Set"
		if form == Ends {
			said = redact.Short(r.Secret)
		}
		if r.Value == "" {
			r.Value = said
		} else {
			r.Value = said + ", " + r.Value
		}
		r.Secret = ""
	}
	r.Label, r.Value = masked(r.Label, form, secrets), masked(r.Value, form, secrets)
	notes := make([]string, len(r.Notes))
	for i, note := range r.Notes {
		notes[i] = masked(note, form, secrets)
	}
	r.Notes = notes
	r.Rows = shown(r.Rows, form, secrets)
	return r
}

// orderedSecrets filters and sorts secret values longest-first so full values replace before shorter substrings.
func orderedSecrets(secrets []string) []string {
	var kept []string
	for _, value := range secrets {
		if value = strings.TrimSpace(value); utf8.RuneCountInString(value) >= redact.Least && !slices.Contains(kept, value) {
			kept = append(kept, value)
		}
	}
	slices.SortFunc(kept, func(a, b string) int {
		return cmp.Or(cmp.Compare(len(b), len(a)), strings.Compare(a, b))
	})
	return kept
}

// masked redacts secrets from report text using full Shared scrubbing for Set form and shortened local masking for Ends form.
func masked(text string, form Form, secrets []string) string {
	if text == "" {
		return ""
	}
	if form == Set {
		return redact.Shared(text, secrets...)
	}
	for _, value := range secrets {
		if strings.Contains(text, value) {
			text = strings.ReplaceAll(text, value, redact.Short(value))
		}
	}
	return redact.Text("", text, redact.Mode{Force: true})
}

// Glyph returns the Unicode symbol for a status mark, or an empty string for Plain.
func (m Mark) Glyph() string {
	switch m {
	case Good:
		return "✓"
	case Off:
		return "○"
	case Warn:
		return "⚠"
	case Bad:
		return "✗"
	}
	return ""
}

// Markdown formats the report into a Markdown list.
func (r Report) Markdown() string {
	var out strings.Builder
	for i, section := range r.Sections {
		if r.Depth != Brief {
			if i > 0 {
				out.WriteString("\n")
			}
			fmt.Fprintf(&out, "**%s**\n", section.Title)
		}
		for _, row := range section.Rows {
			markdown(&out, row, 0)
		}
	}
	if left := r.Left(); left != "" {
		fmt.Fprintf(&out, "\n%s\n", left)
	}
	return out.String()
}

// markdown writes a row and its notes and nested rows into a Markdown list item.
func markdown(out *strings.Builder, row Row, depth int) {
	indent := strings.Repeat("  ", depth)
	line := "**" + row.Label + "**"
	if glyph := row.Mark.Glyph(); glyph != "" {
		line = glyph + " " + line
	}
	if row.Value != "" {
		line += ": " + row.Value
	}
	out.WriteString(indent + "- " + line + "\n")
	for _, note := range row.Notes {
		out.WriteString(indent + "  " + note + "\n")
	}
	for _, child := range row.Rows {
		markdown(out, child, depth+1)
	}
}

// Left returns a summary of report sections that timed out or failed, or an empty string.
func (r Report) Left() string {
	var said []string
	switch {
	case r.Late == 1:
		said = append(said, "1 part of the report timed out and was omitted.")
	case r.Late > 1:
		said = append(said, fmt.Sprintf("%d parts of the report timed out and were omitted.", r.Late))
	}
	switch {
	case r.Broken == 1:
		said = append(said, "1 part of the report failed and was omitted. Check the icebath log.")
	case r.Broken > 1:
		said = append(said, fmt.Sprintf("%d parts of the report failed and were omitted. Check the icebath log.", r.Broken))
	}
	return strings.Join(said, " ")
}
