package status

import (
	"fmt"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/tools/redact"
)

// Rows as a report shows them: each secret in the form and out of the row, and every other secret what they say quotes masked
func shown(rows []Row, form Form) []Row {
	out := make([]Row, len(rows))
	for i, row := range rows {
		out[i] = row.shown(form)
	}
	return out
}

func (r Row) shown(form Form) Row {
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
	r.Label, r.Value = masked(r.Label), masked(r.Value)
	notes := make([]string, len(r.Notes))
	for i, note := range r.Notes {
		notes[i] = masked(note)
	}
	r.Notes = notes
	r.Rows = shown(r.Rows, form)
	return r
}

// Text of a report with every secret it quotes masked whatever the profile says, such as a key in an address a failure names, the value
// of a secret assignment, or a value any profile keeps as a secret, as a report is shown and pasted where others read it
func masked(text string) string {
	return redact.Text("", text, redact.Mode{Force: true})
}

// Sign of the mark in text, empty for a plain fact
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

// The report as Markdown a session shows: the brief one as one list, every other one with the title of each section over its rows, then what
// was left out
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

// Writes the row as an item of a Markdown list at the depth, its notes inside the item and its rows a list under it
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

// What the report left out, in sentences. Empty when it left out nothing
func (r Report) Left() string {
	var said []string
	switch {
	case r.Late == 1:
		said = append(said, "1 part of the report was not ready in time and is left out.")
	case r.Late > 1:
		said = append(said, fmt.Sprintf("%d parts of the report were not ready in time and are left out.", r.Late))
	}
	switch {
	case r.Broken == 1:
		said = append(said, "1 part of the report failed and is left out. See the icebath log.")
	case r.Broken > 1:
		said = append(said, fmt.Sprintf("%d parts of the report failed and are left out. See the icebath log.", r.Broken))
	}
	return strings.Join(said, " ")
}
