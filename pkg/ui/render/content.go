package render

import (
	"slices"
	"strings"

	"github.com/charmbracelet/x/ansi"

	"github.com/nickheyer/icebath/v2/pkg/ui/space"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// Fact is one labeled value that Facts lays out, such as a profile's folder.
type Fact struct {
	Label string
	Value string
}

// factValueLeast is the narrowest value column beside the labels, and factLabelLeast is the narrowest label column before its labels
// wrap. They equal the form layout's widths, so facts line up like form fields.
const factValueLeast, factLabelLeast = 8, 8

// Facts returns the facts in two columns that fit in width cells, laid out like a form's labels and values: each label dim in a column as
// wide as the widest label, ColumnGap blank columns, then its value. A value wraps in its own column, and a label too wide for its column
// wraps in it. A width too narrow for both columns puts each value under its label. A fact with a value that shows nothing, such as an
// empty or only styled value, is left out.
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

// wrapLines returns the text's lines wrapped to width, keeping line breaks and carrying open styles across lines.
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

// Section returns a block under a heading in a list's group heading style: the heading's row, then the lines. It returns nil for empty
// lines, so an empty section never shows a bare heading.
func Section(title string, lines []string, t theme.Theme) []string {
	if len(lines) == 0 {
		return nil
	}
	return append([]string{Group(title, t)}, lines...)
}

// Blocks returns the blocks in order with space.Gap blank rows between each two, the way a pane sets its own blocks apart. Empty blocks
// are left out, so a missing block never doubles a gap.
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

// TabWidth is the number of cells between two tab stops when Untab expands the tabs in text that a card shows.
const TabWidth = 4

// Untab returns the text with each tab expanded to blanks up to the next tab stop, counted in cells from the start of the tab's line. A
// card measures its text in cells, and a tab has no width until the terminal draws it, so text with tabs would not line up.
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

// Tick is a label that Axis sets under a row with one-cell marks. It starts at column At, or ends there when End is set.
type Tick struct {
	At   int
	Text string
	End  bool
}

// Axis returns a row up to width cells wide that sets each tick's label at its column, measured in cells, under one-cell marks such as a
// spark line. A label that would run into the previous label or past the width is left out.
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

// Nested returns the text set in by depth levels of space.Lead cells, for a row in a tree such as a report's rows under a row.
func Nested(depth int, text string) string {
	return strings.Repeat(" ", space.Lead*max(depth, 0)) + text
}

// Item returns a list item's lines that fit in width cells: the mark, such as a number or a bullet, a blank, then the first line, with
// every other line and every wrapped part set under the text after the mark. Without a mark the lines are only wrapped.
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
