package render

import (
	"cmp"
	"image/color"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/charmbracelet/x/ansi"

	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// A thing that happened, as a timeline draws it: when, the series it counts in, and the index its owner knows it by
type Moment struct {
	At     time.Time
	Series int
	Index  int
}

// How long each stretch of a timeline is
type Grain int

const (
	Daily Grain = iota
	Weekly
	Monthly
	Yearly
)

// First moment of the stretch of the grain the time is in, a week starting on its Monday
func (g Grain) start(at time.Time) time.Time {
	year, month, day := at.Date()
	switch g {
	case Weekly:
		return time.Date(year, month, day, 0, 0, 0, 0, at.Location()).AddDate(0, 0, -((int(at.Weekday()) + 6) % 7))
	case Monthly:
		return time.Date(year, month, 1, 0, 0, 0, 0, at.Location())
	case Yearly:
		return time.Date(year, 1, 1, 0, 0, 0, 0, at.Location())
	}
	return time.Date(year, month, day, 0, 0, 0, 0, at.Location())
}

// First moment of the stretch after the one starting then
func (g Grain) next(start time.Time) time.Time {
	switch g {
	case Weekly:
		return start.AddDate(0, 0, 7)
	case Monthly:
		return start.AddDate(0, 1, 0)
	case Yearly:
		return start.AddDate(1, 0, 0)
	}
	return start.AddDate(0, 0, 1)
}

// Label of the stretch starting then, in the window's language: 24 Nov for a day or the week from it, Nov 2026 for a month, 2026 for a
// year
func (g Grain) label(start time.Time) string {
	said := lang.Window()
	switch g {
	case Monthly:
		return said.MonthYear(start)
	case Yearly:
		return said.Year(start)
	}
	return said.DayMonth(start)
}

// A stretch of a timeline and what happened in it
type Stretch struct {
	// Its first moment, and the first of the stretch after it
	Start, End time.Time
	Label      string
	// Moments of each series in it, and the moments themselves, oldest first
	Counts  []int
	Moments []Moment
}

// Moments the stretch holds of every series
func (s Stretch) Total() int {
	n := 0
	for _, count := range s.Counts {
		n += count
	}
	return n
}

// Days a timeline of days holds whatever the rows asked for, so a month of days is never put in weeks
const dailyRows = 32

// Recency of the oldest stretch, just off none, so it is still drawn
const ChartLeadIn = 0.06

// The stretches the moments fall in, oldest first, at the finest grain whose stretches fit the rows, a month of days whatever the rows:
// stretches holding nothing are left out, and so are moments of no time
func Stretches(moments []Moment, series, rows int, location *time.Location) ([]Stretch, Grain) {
	if location == nil {
		location = time.Local
	}
	dated := slices.DeleteFunc(slices.Clone(moments), func(m Moment) bool { return m.At.IsZero() })
	slices.SortStableFunc(dated, func(a, b Moment) int { return a.At.Compare(b.At) })
	for _, grain := range []Grain{Daily, Weekly, Monthly} {
		if out := stretched(dated, series, grain, location); len(out) <= max(rows, 1) || grain == Daily && len(out) <= dailyRows {
			return out, grain
		}
	}
	return stretched(dated, series, Yearly, location), Yearly
}

// Stretches of the grain holding the moments, which are sorted already
func stretched(moments []Moment, series int, grain Grain, location *time.Location) []Stretch {
	var out []Stretch
	for _, m := range moments {
		start := grain.start(m.At.In(location))
		if len(out) == 0 || !out[len(out)-1].Start.Equal(start) {
			out = append(out, Stretch{Start: start, End: grain.next(start), Label: grain.label(start), Counts: make([]int, series)})
		}
		last := &out[len(out)-1]
		if m.Series >= 0 && m.Series < series {
			last.Counts[m.Series]++
		}
		last.Moments = append(last.Moments, m)
	}
	return out
}

// What a run of a row of a chart draws
type ChartPart int

const (
	// Label of a stretch
	PartLabel ChartPart = iota
	// The axis between the labels and the bars
	PartAxis
	// Bar of one series
	PartBar
	// Count of one series, or the plus between two
	PartCount
	// Now beside the newest stretch, peak beside the busiest
	PartNote
	// Trail of what happened in all, under the bars
	PartTrail
	// Cells left blank
	PartGap
)

// One run of cells of a row of a chart
type ChartRun struct {
	Text string
	Part ChartPart
	// Series it draws or counts, -1 for none
	Series int
	// How recent its stretch is, from ChartLeadIn for the oldest to 1 for the newest, which a painter fades older stretches by
	Recency float64
}

// Marks a chart is drawn with
type ChartGlyphs struct {
	// Cell of a bar, the axis, and a dot and a star of the trail
	Fill, Axis, Dot, Star string
	// Notes beside the newest stretch and the busiest
	Now, Peak string
}

// Marks of a chart in the theme: its bar fill and separator, with ASCII marks where the theme draws in ASCII alone
func ChartGlyphsOf(t theme.Theme) ChartGlyphs {
	fill, axis := cmp.Or(t.Glyphs.Fill, "="), cmp.Or(t.Glyphs.Sep, "|")
	if strings.IndexFunc(fill+axis, func(r rune) bool { return r > 0x7f }) < 0 {
		return ChartGlyphs{Fill: fill, Axis: axis, Dot: ".", Star: "*", Now: "< " + lang.T("now"), Peak: "^ " + lang.T("peak")}
	}
	return ChartGlyphs{Fill: fill, Axis: axis, Dot: "·", Star: "✦", Now: "◀ " + lang.T("now"), Peak: "☄ " + lang.T("peak")}
}

// Rows of a chart of the stretches at the width, one a stretch and under them the trail of what happened in all: each the label of its
// stretch, the axis, a bar of each series as long as its share of the busiest stretch and never none for a series the stretch holds, the
// count of each series it holds, now beside the newest stretch and peak beside the busiest. A width too small for notes leaves them out
func Timeline(stretches []Stretch, width int, glyphs ChartGlyphs) [][]ChartRun {
	if len(stretches) == 0 {
		return nil
	}
	labelW, countW, most := 0, 0, 0
	counts := make([][]ChartRun, len(stretches))
	for i, s := range stretches {
		labelW, most = max(labelW, ansi.StringWidth(s.Label)), max(most, s.Total())
		counts[i] = countRuns(s)
		countW = max(countW, runsWidth(counts[i]))
	}
	most = max(most, 1)
	axisW := ansi.StringWidth(glyphs.Axis)
	noteW := 2 + max(ansi.StringWidth(glyphs.Now), ansi.StringWidth(glyphs.Peak))
	barW := width - labelW - axisW - 2 - 2 - countW - noteW
	if barW < 4 {
		noteW = 0
		barW = width - labelW - axisW - 2 - 2 - countW
	}
	barW = max(barW, 1)
	first, last := stretches[0].Start, stretches[len(stretches)-1].Start
	rows := make([][]ChartRun, 0, len(stretches)+1)
	for i, s := range stretches {
		recency := 1.0
		if last.After(first) {
			recency = ChartLeadIn + (1-ChartLeadIn)*s.Start.Sub(first).Seconds()/last.Sub(first).Seconds()
		}
		row := []ChartRun{{Text: pad(s.Label, labelW) + " ", Part: PartLabel, Series: -1, Recency: recency},
			{Text: glyphs.Axis + " ", Part: PartAxis, Series: -1, Recency: recency}}
		drawn := 0
		if total := s.Total(); total > 0 {
			length := max(1, int(math.RoundToEven(float64(total)/float64(most)*float64(barW))))
			for series, cells := range split(s.Counts, total, length) {
				if cells > 0 {
					row = append(row, ChartRun{Text: strings.Repeat(glyphs.Fill, cells), Part: PartBar, Series: series, Recency: recency})
					drawn += cells
				}
			}
		}
		row = append(row, ChartRun{Text: strings.Repeat(" ", max(barW-drawn, 0)+2), Part: PartGap, Series: -1, Recency: recency})
		for _, run := range counts[i] {
			run.Recency = recency
			row = append(row, run)
		}
		note := ""
		switch {
		case noteW == 0:
		case i == len(stretches)-1:
			note = glyphs.Now
		case s.Total() == most && most > 1:
			note = glyphs.Peak
		}
		if note != "" {
			row = append(row, ChartRun{Text: strings.Repeat(" ", countW-runsWidth(counts[i])+2), Part: PartGap, Series: -1, Recency: recency},
				ChartRun{Text: note, Part: PartNote, Series: -1, Recency: recency})
		}
		rows = append(rows, row)
	}
	return append(rows, []ChartRun{{Text: strings.Repeat(" ", labelW+1), Part: PartGap, Series: -1, Recency: 1},
		{Text: glyphs.Axis + " ", Part: PartAxis, Series: -1, Recency: 1}, {Text: trail(stretches, barW, glyphs), Part: PartTrail, Series: -1, Recency: 1}})
}

// Counts of the series the stretch holds, each run of its series with a plus between two
func countRuns(s Stretch) []ChartRun {
	var out []ChartRun
	for series, count := range s.Counts {
		if count == 0 {
			continue
		}
		if len(out) > 0 {
			out = append(out, ChartRun{Text: "+", Part: PartCount, Series: -1})
		}
		out = append(out, ChartRun{Text: strconv.Itoa(count), Part: PartCount, Series: series})
	}
	return out
}

// Cells the runs take
func runsWidth(runs []ChartRun) int {
	n := 0
	for _, run := range runs {
		n += ansi.StringWidth(run.Text)
	}
	return n
}

// The text right aligned to the width
func pad(text string, width int) string {
	return strings.Repeat(" ", max(width-ansi.StringWidth(text), 0)) + text
}

// Cells of a bar of the length each series takes, its share of the bar by its count, each series held at least one cell, the cells left
// after the whole shares going to the largest parts left over, the earliest series first of two alike
func split(counts []int, total, length int) []int {
	out := make([]int, len(counts))
	present := 0
	for _, count := range counts {
		if count > 0 {
			present++
		}
	}
	rest := max(length, present) - present
	type part struct {
		series int
		left   float64
	}
	var parts []part
	given := 0
	for series, count := range counts {
		if count == 0 {
			continue
		}
		exact := float64(count) / float64(total) * float64(rest)
		whole := int(exact)
		out[series] = 1 + whole
		given += whole
		parts = append(parts, part{series, exact - float64(whole)})
	}
	slices.SortStableFunc(parts, func(a, b part) int { return cmp.Compare(b.left, a.left) })
	for k := 0; given < rest && len(parts) > 0; k++ {
		out[parts[k%len(parts)].series]++
		given++
	}
	return out
}

// Trail of what happened in all as the stretches add up, as wide as the bars: a star where each stretch brings the count in all to its
// share of the width, dots between
func trail(stretches []Stretch, width int, glyphs ChartGlyphs) string {
	cells := make([]string, width)
	for i := range cells {
		cells[i] = " "
	}
	total := 0
	for _, s := range stretches {
		total += s.Total()
	}
	total = max(total, 1)
	sum, last := 0, 0
	for _, s := range stretches {
		sum += s.Total()
		at := int(math.RoundToEven(float64(sum) / float64(total) * float64(width-1)))
		for x := min(last, at); x <= max(last, at); x++ {
			if x >= 0 && x < width && cells[x] == " " {
				cells[x] = glyphs.Dot
			}
		}
		if at >= 0 && at < width {
			cells[at] = glyphs.Star
		}
		last = at
	}
	return strings.Join(cells, "")
}

// Ink of a stretch of the recency, from quiet for the oldest to bright for the newest along an eased gradient
func ChartInk(recency float64) float64 {
	const old, middle, fresh, turn = 0.42, 0.74, 0.95, 0.52
	t := min(max(recency, 0), 1)
	ease := func(p float64) float64 {
		p = min(max(p, 0), 1)
		return p * p * (3 - 2*p)
	}
	if t <= turn {
		return old + (middle-old)*ease(t/turn)
	}
	return middle + (fresh-middle)*ease((t-turn)/(1-turn))
}

// The rows of a chart painted in the theme: each series in its color, faded toward the background the older its stretch is, the label of
// the row selected bright, the axis and the counts between series quiet
func PaintTimeline(rows [][]ChartRun, colors []color.Color, t theme.Theme, selected int) []string {
	out := make([]string, len(rows))
	for i, row := range rows {
		var b strings.Builder
		for _, run := range row {
			faded := func(c color.Color) color.Color { return theme.Mix(c, t.Bg, 1-ChartInk(run.Recency)) }
			switch run.Part {
			case PartLabel:
				if i == selected {
					b.WriteString(tinted(run.Text, t.Accent, true))
				} else {
					b.WriteString(tinted(run.Text, faded(t.Text), false))
				}
			case PartAxis:
				b.WriteString(tinted(run.Text, t.Steel, false))
			case PartBar:
				b.WriteString(tinted(run.Text, faded(seriesColor(colors, run.Series, t)), false))
			case PartCount:
				if run.Series < 0 {
					b.WriteString(tinted(run.Text, t.TextDim, false))
				} else {
					b.WriteString(tinted(run.Text, seriesColor(colors, run.Series, t), false))
				}
			case PartNote:
				b.WriteString(tinted(run.Text, t.Text, false))
			case PartTrail:
				b.WriteString(tinted(run.Text, t.Ice, false))
			default:
				b.WriteString(run.Text)
			}
		}
		out[i] = b.String()
	}
	return out
}

// Color of the series, the theme's ice for one given none
func seriesColor(colors []color.Color, series int, t theme.Theme) color.Color {
	if series >= 0 && series < len(colors) && colors[series] != nil {
		return colors[series]
	}
	return t.Ice
}

// The counts as one row of bars of eight heights, the highest count the tallest and none blank
func Spark(counts []int64, t theme.Theme) string {
	levels := t.Glyphs.Ramp
	top := int64(0)
	for _, n := range counts {
		top = max(top, n)
	}
	var out strings.Builder
	for _, n := range counts {
		switch {
		case n <= 0 || top <= 0 || len(levels) == 0:
			out.WriteString(" ")
		default:
			out.WriteRune(levels[min(int(math.Ceil(float64(n)/float64(top)*float64(len(levels))))-1, len(levels)-1)])
		}
	}
	return out.String()
}

// Bar of the count's share of the top count in cells of the full width, at least one cell for a count above none
func ShareBar(n, top int64, width int, t theme.Theme) string {
	if n <= 0 || top <= 0 {
		return ""
	}
	return strings.Repeat(cmp.Or(t.Glyphs.Full, "#"), max(int(math.Round(float64(n)/float64(top)*float64(width))), 1))
}
