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

// Moment is an event plotted on a timeline with its timestamp, series index, and source list index.
type Moment struct {
	At     time.Time
	Series int
	Index  int
}

// Grain is the time bucket granularity of a timeline.
type Grain int

const (
	Daily Grain = iota
	Weekly
	Monthly
	Yearly
)

// start returns the start of the Grain bucket containing at; weeks start on Monday.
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

// next returns the start of the bucket following start.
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

// label formats the bucket start timestamp for the active window locale.
func (g Grain) label(start time.Time) string {
	loc := lang.Window()
	switch g {
	case Monthly:
		return loc.MonthYear(start)
	case Yearly:
		return loc.Year(start)
	}
	return loc.DayMonth(start)
}

// Stretch represents one time bucket in a timeline and the moments it contains.
type Stretch struct {
	// Start and End bound the half-open time interval [Start, End).
	Start, End time.Time
	Label      string
	// Counts stores the moment count per series; Moments lists the bucket's moments oldest-first.
	Counts  []int
	Moments []Moment
}

// Total returns the total number of moments across all series in the stretch.
func (s Stretch) Total() int {
	n := 0
	for _, count := range s.Counts {
		n += count
	}
	return n
}

// dailyRows caps the number of days kept at Daily granularity regardless of requested rows.
const dailyRows = 32

// ChartLeadIn is the minimum recency factor assigned to the oldest stretch so it remains visible.
const ChartLeadIn = 0.06

// Stretches groups non-zero moments into the finest Grain that fits within rows (keeping up to dailyRows in Daily),
// omitting empty buckets.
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

// stretched groups sorted moments into buckets of size grain.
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

// ChartPart identifies the semantic role of a run in a timeline chart row.
type ChartPart int

const (
	// PartLabel is the bucket date label.
	PartLabel ChartPart = iota
	// PartAxis is the vertical axis separator.
	PartAxis
	// PartBar is a proportional bar segment for one series.
	PartBar
	// PartCount is a series count or "+" separator.
	PartCount
	// PartNote is the trailing "now" or "peak" annotation.
	PartNote
	// PartTrail is the cumulative total spark trail row below the bars.
	PartTrail
	// PartGap is spacing between chart columns.
	PartGap
)

// ChartRun is a styled segment within a timeline chart row.
type ChartRun struct {
	Text string
	Part ChartPart
	// Series is the series index for the run, or -1 if unassociated.
	Series int
	// Recency scales from ChartLeadIn (oldest) to 1.0 (newest) for age fading.
	Recency float64
}

// ChartGlyphs defines the symbols and annotations used to render a timeline chart.
type ChartGlyphs struct {
	// Fill, Axis, Dot, and Star draw the bars, vertical axis, and cumulative trail.
	Fill, Axis, Dot, Star string
	// Now and Peak annotate the newest and busiest stretches.
	Now, Peak string
}

// ChartGlyphsOf returns ChartGlyphs configured for theme t, using ASCII marks when t uses ASCII.
func ChartGlyphsOf(t theme.Theme) ChartGlyphs {
	fill, axis := cmp.Or(t.Glyphs.Fill, "="), cmp.Or(t.Glyphs.Sep, "|")
	if strings.IndexFunc(fill+axis, func(r rune) bool { return r > 0x7f }) < 0 {
		return ChartGlyphs{Fill: fill, Axis: axis, Dot: ".", Star: "*", Now: "< " + lang.T("now"), Peak: "^ " + lang.T("peak")}
	}
	return ChartGlyphs{Fill: fill, Axis: axis, Dot: "·", Star: "✦", Now: "◀ " + lang.T("now"), Peak: "☄ " + lang.T("peak")}
}

// barLeast is the minimum bar column width kept before dropping notes or counts.
const barLeast = 4

// Timeline lays out chart rows and the cumulative trail within width cells,
// progressively shedding notes, counts, and bars when width is constrained.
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
	// Reserve at least one cell per active series and barLeast cells alongside counts and notes.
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

// countRuns builds the per-series count runs for a stretch joined by "+".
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

// runsWidth returns the total display width in cells of runs.
func runsWidth(runs []ChartRun) int {
	n := 0
	for _, run := range runs {
		n += ansi.StringWidth(run.Text)
	}
	return n
}

// pad right-aligns text within width cells.
func pad(text string, width int) string {
	return strings.Repeat(" ", max(width-ansi.StringWidth(text), 0)) + text
}

// split distributes length cells proportionally across active series using largest-remainder rounding,
// guaranteeing at least 1 cell per non-zero series.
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

// trail renders the cumulative total dot-and-star line across width cells.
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

// ChartInk maps recency [0, 1] to an eased foreground intensity factor.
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

// PaintTimeline renders chart runs with theme colors, fading older stretches toward t.Bg
// and highlighting the selected row label.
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

// seriesColor returns the color for series, falling back to t.Ice.
func seriesColor(colors []color.Color, series int, t theme.Theme) color.Color {
	if series >= 0 && series < len(colors) && colors[series] != nil {
		return colors[series]
	}
	return t.Ice
}

// Spark renders counts as an 8-level sparkline, using spaces for zero or negative counts.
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

// ShareBar renders a horizontal progress bar proportional to n/top within width cells.
func ShareBar(n, top int64, width int, t theme.Theme) string {
	if n <= 0 || top <= 0 {
		return ""
	}
	return strings.Repeat(cmp.Or(t.Glyphs.Full, "#"), max(int(math.Round(float64(n)/float64(top)*float64(width))), 1))
}
