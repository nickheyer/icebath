package render

import (
	"slices"
	"strings"

	"github.com/charmbracelet/x/ansi"

	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/term"
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// Clean sanitizes external multi-line text for terminal cards by stripping ANSI/C1 escapes, control characters, bidi overrides, and
// Unicode TAGs while expanding tabs to TabWidth cell stops.
func Clean(text string) string {
	return Untab(term.StripToolMetadata(term.SanitizeDisplay(text)))
}

// CleanLine sanitizes external text into a single display line for list cells, facts, and titles.
func CleanLine(text string) string {
	return strs.Line(term.StripToolMetadata(term.SanitizeDisplay(text)))
}

// Fact is a labeled value laid out by Facts, such as a profile path.
type Fact struct {
	Label string
	Value string
}

// factValueLeast and factLabelLeast set the minimum column widths for values and labels, matching form field widths.
const factValueLeast, factLabelLeast = 8, 8

// Facts formats facts into two columns within width cells (dim labels, ColumnGap spacing, wrapped values),
// stacking values below labels when width is too narrow and omitting facts with zero-width Value.
func Facts(facts []Fact, width int, t theme.Theme) []string {
	labelW := 0
	shown := facts[:0:0]
	for _, f := range facts {
		if ansi.StringWidth(f.Value) > 0 {
			shown = append(shown, f)
			labelW = max(labelW, ansi.StringWidth(f.Label))
		}
	}
	facts = shown
	width = max(width, 1)
	var out []string
	if width < factLabelLeast+ColumnGap+factValueLeast {
		for _, f := range facts {
			for _, label := range wrapLines(f.Label, width) {
				out = append(out, Dim(label, t))
			}
			out = append(out, wrapLines(f.Value, width)...)
		}
		return out
	}
	labelW = min(labelW, max(width-ColumnGap-factValueLeast, factLabelLeast))
	valueW := width - labelW - ColumnGap
	gap := strings.Repeat(" ", ColumnGap)
	for _, f := range facts {
		labels, values := wrapLines(f.Label, labelW), wrapLines(f.Value, valueW)
		for k := range max(len(labels), len(values)) {
			label := ""
			if k < len(labels) {
				label = labels[k]
			}
			if k >= len(values) {
				out = append(out, Dim(label, t))
				continue
			}
			out = append(out, Dim(label, t)+strings.Repeat(" ", max(labelW-ansi.StringWidth(label), 0))+gap+values[k])
		}
	}
	return out
}

// wrapLines wraps text to width cells while preserving line breaks and carrying ANSI styles across lines.
func wrapLines(text string, width int) []string {
	lines := strings.Split(text, "\n")
	if strings.Contains(text, "\x1b[") && len(lines) > 1 {
		Carry(lines)
	}
	var out []string
	for _, line := range lines {
		out = append(out, strings.Split(Wrap(line, width), "\n")...)
	}
	return out
}

// Section prepends a group heading to lines, or returns nil when lines is empty.
func Section(title string, lines []string, t theme.Theme) []string {
	if len(lines) == 0 {
		return nil
	}
	return append([]string{Group(title, t)}, lines...)
}

// Blocks joins non-empty blocks with space.Gap blank rows between adjacent blocks.
func Blocks(blocks ...[]string) []string {
	var out []string
	for _, block := range blocks {
		if len(block) == 0 {
			continue
		}
		if len(out) > 0 {
			out = append(out, make([]string, space.Gap)...)
		}
		out = append(out, block...)
	}
	return out
}

// TabWidth is the tab-stop interval in cells used by Untab.
const TabWidth = 4

// Untab expands tabs to spaces up to the next TabWidth column stop on each line so cell-width measurements align.
func Untab(text string) string {
	if !strings.Contains(text, "\t") {
		return text
	}
	var b strings.Builder
	for i, line := range strings.Split(text, "\n") {
		if i > 0 {
			b.WriteByte('\n')
		}
		col := 0
		for j, part := range strings.Split(line, "\t") {
			if j > 0 {
				pad := TabWidth - col%TabWidth
				b.WriteString(strings.Repeat(" ", pad))
				col += pad
			}
			b.WriteString(part)
			col += ansi.StringWidth(part)
		}
	}
	return b.String()
}

// Tick defines a label positioned along an Axis starting at column At, or ending at At when End is true.
type Tick struct {
	At   int
	Text string
	End  bool
}

// Axis renders tick labels within width cells, skipping any label that overlaps a previous label or exceeds width.
func Axis(width int, ticks ...Tick) string {
	var b strings.Builder
	col := 0
	for _, tick := range ticks {
		w := ansi.StringWidth(tick.Text)
		start := tick.At
		if tick.End {
			start -= w
		}
		if start < 0 || start+w > width || col > 0 && start <= col {
			continue
		}
		b.WriteString(strings.Repeat(" ", start-col))
		b.WriteString(tick.Text)
		col = start + w
	}
	return b.String()
}

// Nested indents text by depth * space.Lead spaces.
func Nested(depth int, text string) string {
	return strings.Repeat(" ", space.Lead*max(depth, 0)) + text
}

// Item wraps lines within width cells and prefixes the first line with mark, aligning continuation lines under the text.
func Item(mark string, lines []string, width int) []string {
	src := lines
	if len(lines) > 1 && slices.ContainsFunc(lines, func(s string) bool { return strings.Contains(s, "\x1b[") }) {
		src = Carry(slices.Clone(lines))
	}
	lead := 0
	if mark != "" {
		lead = ansi.StringWidth(mark) + 1
	}
	pad := strings.Repeat(" ", lead)
	var out []string
	for i, line := range src {
		for j, part := range wrapLines(line, max(width-lead, 1)) {
			if i == 0 && j == 0 && mark != "" {
				out = append(out, mark+" "+part)
				continue
			}
			out = append(out, pad+part)
		}
	}
	return out
}
