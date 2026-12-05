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

// Moment is an event that a timeline draws: its time, its series, and its index in the owner's list.
type Moment struct {
	At     time.Time
	Series int
	Index  int
}

// Grain is the length of each stretch in a timeline.
type Grain int

const (
	Daily Grain = iota
	Weekly
	Monthly
	Yearly
)

// start returns the first moment in the grain's stretch around the time. A week starts on its Monday.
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

// next returns the first moment in the stretch after the stretch that starts at start.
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

// label returns the label for the stretch that starts at start, in the window's language: 24 Nov for a day or the week from that day,
// Nov 2026 for a month, and 2026 for a year.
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

// Stretch is a stretch in a timeline, with the moments in it.
type Stretch struct {
	// Start is its first moment, and End is the next stretch's first moment
	Start, End time.Time
	Label      string
	// Counts has each series' moment count in the stretch, and Moments has the moments, oldest first
	Counts  []int
	Moments []Moment
}

// Total returns the stretch's moment count over every series.
func (s Stretch) Total() int {
	n := 0
	for _, count := range s.Counts {
		n += count
	}
	return n
}

// dailyRows is the number of days that a timeline keeps in days regardless of the rows asked for, so a month of days never turns into
// weeks.
const dailyRows = 32

// ChartLeadIn is the oldest stretch's recency, just above zero, so the stretch is still drawn.
const ChartLeadIn = 0.06

// Stretches returns the stretches around the moments, oldest first, at the finest grain with stretches that fit the rows, and in days for
// a month of days regardless of the rows. Empty stretches are left out, and so are moments without a time.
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

// stretched returns the grain's stretches around the moments, which come sorted.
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

// ChartPart is what a run in a chart row draws.
type ChartPart int

const (
	// PartLabel is a stretch's label
	PartLabel ChartPart = iota
	// PartAxis is the axis between the labels and the bars
	PartAxis
	// PartBar is one series' bar
	PartBar
	// PartCount is one series' count, or the plus between two counts
	PartCount
	// PartNote is now beside the newest stretch, or peak beside the busiest stretch
	PartNote
	// PartTrail is the running total's trail under the bars
	PartTrail
	// PartGap is blank cells
	PartGap
)

// ChartRun is one run of cells in a chart row.
type ChartRun struct {
	Text string
	Part ChartPart
	// Series is the series that the run draws or counts, and -1 when it has no series
	Series int
	// Recency is the stretch's recency, from ChartLeadIn for the oldest stretch to 1 for the newest stretch. A painter fades older
	// stretches by it
	Recency float64
}

// ChartGlyphs has a chart's marks.
type ChartGlyphs struct {
	// Fill is a bar's cell, Axis is the axis, and Dot and Star are the trail's marks
	Fill, Axis, Dot, Star string
	// Now and Peak are the notes beside the newest stretch and the busiest stretch
	Now, Peak string
}

// ChartGlyphsOf returns a chart's marks in the theme: its bar fill and separator, with ASCII marks when the theme draws only in ASCII.
func ChartGlyphsOf(t theme.Theme) ChartGlyphs {
	fill, axis := cmp.Or(t.Glyphs.Fill, "="), cmp.Or(t.Glyphs.Sep, "|")
	if strings.IndexFunc(fill+axis, func(r rune) bool { return r > 0x7f }) < 0 {
		return ChartGlyphs{Fill: fill, Axis: axis, Dot: ".", Star: "*", Now: "< " + lang.T("now"), Peak: "^ " + lang.T("peak")}
	}
	return ChartGlyphs{Fill: fill, Axis: axis, Dot: "·", Star: "✦", Now: "◀ " + lang.T("now"), Peak: "☄ " + lang.T("peak")}
}

// barLeast is the narrowest bar column that a chart keeps its notes and its counts beside.
const barLeast = 4

// Timeline returns a chart's rows for the stretches at the width: one row per stretch, then the running total's trail. Each row has the
// stretch's label, the axis, a bar per series as long as its share of the busiest stretch, at least one cell for every series in the
// stretch, the count per series, now beside the newest stretch and peak beside the busiest stretch. The axis is a vertical line, so inset
// blank columns sit on each side of it: the inset that a frame keeps inside its border. The bars, the counts and the notes are ColumnGap
// apart, like a table's columns. Every row fits the width, and a width too small for all of it gives way in this order, never by giving up
// a blank: the notes leave first, then the counts while the bars stay at least barLeast wide, then the axis and the bars leave with the
// trail and the labels keep their counts beside them, then the counts leave too, and a width too small for the labels leaves the rows
// empty.
func Timeline(stretches []Stretch, width, inset int, glyphs ChartGlyphs) [][]ChartRun {
	if len(stretches) == 0 {
		return nil
	}
	labelW, countW, most, present := 0, 0, 0, 1
	counts := make([][]ChartRun, len(stretches))
	for i, s := range stretches {
		labelW, most = max(labelW, ansi.StringWidth(s.Label)), max(most, s.Total())
		counts[i] = countRuns(s)
		countW = max(countW, runsWidth(counts[i]))
		shown := 0
		for _, n := range s.Counts {
			if n > 0 {
				shown++
			}
		}
		present = max(present, shown)
	}
	most = max(most, 1)
	inset = max(inset, 0)
	side := strings.Repeat(" ", inset)
	axisW := inset + ansi.StringWidth(glyphs.Axis) + inset
	countsW := ColumnGap + countW
	noteW := ColumnGap + max(ansi.StringWidth(glyphs.Now), ansi.StringWidth(glyphs.Peak))
	// The bars need a cell for each series in a stretch, and at least barLeast cells beside the counts and the notes
	barNeed := max(present, barLeast)
	barW := width - labelW - axisW - countsW - noteW
	if barW < barNeed {
		noteW = 0
		barW = width - labelW - axisW - countsW
	}
	if barW < barNeed {
		countsW = 0
		barW = width - labelW - axisW
	}
	bars := barW >= present
	if !bars {
		countsW = ColumnGap + countW
		if labelW+countsW > width {
			countsW = 0
		}
	}
	if labelW > width {
		return make([][]ChartRun, len(stretches))
	}
	first, last := stretches[0].Start, stretches[len(stretches)-1].Start
	rows := make([][]ChartRun, 0, len(stretches)+1)
	for i, s := range stretches {
		recency := 1.0
		if last.After(first) {
			recency = ChartLeadIn + (1-ChartLeadIn)*s.Start.Sub(first).Seconds()/last.Sub(first).Seconds()
		}
		row := []ChartRun{{Text: pad(s.Label, labelW), Part: PartLabel, Series: -1, Recency: recency}}
		if bars {
			row = append(row, ChartRun{Text: side, Part: PartGap, Series: -1, Recency: recency},
				ChartRun{Text: glyphs.Axis + side, Part: PartAxis, Series: -1, Recency: recency})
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
			if countsW > 0 {
				row = append(row, ChartRun{Text: strings.Repeat(" ", max(barW-drawn, 0)), Part: PartGap, Series: -1, Recency: recency})
			}
		}
		if countsW > 0 {
			row = append(row, ChartRun{Text: strings.Repeat(" ", ColumnGap), Part: PartGap, Series: -1, Recency: recency})
			for _, run := range counts[i] {
				run.Recency = recency
				row = append(row, run)
			}
		}
		note := ""
		switch {
		case noteW == 0 || countsW == 0 || !bars:
		case i == len(stretches)-1:
			note = glyphs.Now
		case s.Total() == most && most > 1:
			note = glyphs.Peak
		}
		if note != "" {
			row = append(row, ChartRun{Text: strings.Repeat(" ", countW-runsWidth(counts[i])+ColumnGap), Part: PartGap, Series: -1,
				Recency: recency}, ChartRun{Text: note, Part: PartNote, Series: -1, Recency: recency})
		}
		rows = append(rows, row)
	}
	if !bars {
		return rows
	}
	return append(rows, []ChartRun{{Text: strings.Repeat(" ", labelW+inset), Part: PartGap, Series: -1, Recency: 1},
		{Text: glyphs.Axis + side, Part: PartAxis, Series: -1, Recency: 1}, {Text: trail(stretches, barW, glyphs), Part: PartTrail, Series: -1, Recency: 1}})
}

// countRuns returns the counts per series in the stretch, each run in its series, with a plus between two counts.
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

// runsWidth returns the runs' width in cells.
func runsWidth(runs []ChartRun) int {
	n := 0
	for _, run := range runs {
		n += ansi.StringWidth(run.Text)
	}
	return n
}

// pad returns the text aligned to the right in width cells.
func pad(text string, width int) string {
	return strings.Repeat(" ", max(width-ansi.StringWidth(text), 0)) + text
}

// split returns each series' cells in a bar that is length cells long: its count's share of the bar, at least one cell per series. The
// cells left after the whole shares go to the largest leftover parts, and the earlier series goes first between two equal parts.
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

// trail returns the running total's trail, as wide as the bars: a star where each stretch brings the running total to its share of the
// width, and dots between the stars.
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

// ChartInk returns the ink for a stretch at the recency, from quiet for the oldest stretch to bright for the newest, along an eased
// gradient.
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

// PaintTimeline returns a chart's rows painted in the theme: each series in its color, faded toward the background by its stretch's age,
// the selected row's label bright, and the axis and the pluses between counts quiet.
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

// seriesColor returns the series' color, and the theme's ice color for a series without one.
func seriesColor(colors []color.Color, series int, t theme.Theme) color.Color {
	if series >= 0 && series < len(colors) && colors[series] != nil {
		return colors[series]
	}
	return t.Ice
}

// Spark returns the counts as one row of bars in eight heights, the highest count the tallest and a zero count blank.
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

// ShareBar returns a bar for n's share of top, where top fills width cells, and at least one cell for a count above zero.
func ShareBar(n, top int64, width int, t theme.Theme) string {
	if n <= 0 || top <= 0 {
		return ""
	}
	return strings.Repeat(cmp.Or(t.Glyphs.Full, "#"), max(int(math.Round(float64(n)/float64(top)*float64(width))), 1))
}
