package render

import (
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"

	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// monday is the first case's Monday, at noon in UTC.
var monday = time.Date(2026, 11, 2, 12, 0, 0, 0, time.UTC)

// on returns one moment in the series on each given day after the first Monday.
func on(series int, days ...int) []Moment {
	var out []Moment
	for _, day := range days {
		out = append(out, Moment{At: monday.AddDate(0, 0, day), Series: series, Index: len(out)})
	}
	return out
}

// shown returns a row's text, which the terminal shows, and its width in cells.
func shown(row []ChartRun) (string, int) {
	var b strings.Builder
	for _, run := range row {
		b.WriteString(run.Text)
	}
	return b.String(), ansi.StringWidth(b.String())
}

// barsOf returns the bar cells per series in a row.
func barsOf(row []ChartRun) map[int]int {
	out := map[int]int{}
	for _, run := range row {
		if run.Part == PartBar {
			out[run.Series] += ansi.StringWidth(run.Text)
		}
	}
	return out
}

var marks = ChartGlyphs{Fill: "━", Axis: "│", Dot: "·", Star: "✦", Now: "◀ now", Peak: "☄ peak"}

func TestTheStretchesOfATimeline(t *testing.T) {
	moments := append(on(0, 0, 0, 1, 3), on(1, 3, 9)...)
	moments = append(moments, Moment{Series: 1}, Moment{At: monday, Series: 7})
	stretches, grain := Stretches(moments, 2, 8, time.UTC)
	if grain != Daily || len(stretches) != 4 {
		t.Fatalf("grain %v, %d stretches", grain, len(stretches))
	}
	first := stretches[0]
	if first.Label != "2 Nov" || first.Total() != 2 || len(first.Moments) != 3 || !slices.Equal(first.Counts, []int{2, 0}) {
		t.Fatalf("first day %+v: a moment without a series counts nowhere and stays among the moments", first)
	}
	last := stretches[3]
	if !slices.Equal(stretches[2].Counts, []int{1, 1}) || last.Label != "11 Nov" || !last.End.Equal(last.Start.AddDate(0, 0, 1)) {
		t.Fatalf("stretches %+v", stretches)
	}

	var many []Moment
	for day := 0; day < 70; day += 2 {
		many = append(many, on(day%2, day)...)
	}
	weeks, grain := Stretches(many, 2, 12, time.UTC)
	if grain != Weekly || len(weeks) != 10 || weeks[0].Start.Weekday() != time.Monday || weeks[0].Label != "2 Nov" {
		t.Fatalf("grain %v, %d stretches, the first %+v", grain, len(weeks), weeks[0])
	}
	if days, grain := Stretches(many, 2, 40, time.UTC); grain != Daily || len(days) != 35 {
		t.Fatalf("rows enough for every day: grain %v, %d stretches", grain, len(days))
	}
	if month, grain := Stretches(on(0, 0, 3, 5, 8, 10, 12, 15, 18, 20, 22, 25, 27), 1, 4, time.UTC); grain != Daily || len(month) != 12 {
		t.Fatalf("a month of days stays in days: grain %v, %d stretches", grain, len(month))
	}

	var years []Moment
	for month := 0; month < 40; month++ {
		years = append(years, Moment{At: monday.AddDate(0, month, 0)}, Moment{At: monday.AddDate(0, month, 10)})
	}
	months, grain := Stretches(years, 1, 45, time.UTC)
	if grain != Monthly || len(months) != 40 || months[0].Label != "Nov 2026" || months[0].Total() != 2 {
		t.Fatalf("grain %v, %d stretches", grain, len(months))
	}
	if long, grain := Stretches(years, 1, 2, time.UTC); grain != Yearly || len(long) != 5 || long[4].Label != "2030" {
		t.Fatalf("grain %v, %+v", grain, long)
	}
}

func TestTheRowsOfAChartAtEveryWidth(t *testing.T) {
	// Days 2, 3, 6 and 8 of November: 3+1, 1, 1+4 and 0+1
	moments := append(on(0, 0, 0, 0, 1, 4), on(1, 0, 4, 4, 4, 4, 6)...)
	stretches, _ := Stretches(moments, 2, 8, time.UTC)
	if len(stretches) != 4 || stretches[2].Total() != 5 {
		t.Fatalf("stretches %+v", stretches)
	}
	const inset = 2
	side := strings.Repeat(" ", inset)
	for _, width := range []int{40, 72, 120} {
		rows := Timeline(stretches, width, inset, marks)
		if len(rows) != len(stretches)+1 {
			t.Fatalf("width %d: %d rows for %d stretches and the trail", width, len(rows), len(stretches))
		}
		// The labels take five cells, the axis takes the inset on each side, then come a column gap, three cells of counts, and the widest
		// note after its column gap
		barW := width - 5 - (inset + 1 + inset) - ColumnGap - 3 - (ColumnGap + 6)
		for i, row := range rows[:len(stretches)] {
			text, cells := shown(row)
			if cells > width {
				t.Errorf("width %d: row %q takes %d cells", width, text, cells)
			}
			bars := barsOf(row)
			for series, count := range stretches[i].Counts {
				if count > 0 && bars[series] == 0 {
					t.Errorf("width %d: %s holds series %d and draws none of it", width, stretches[i].Label, series)
				}
			}
			if i == 2 && bars[0]+bars[1] != barW {
				t.Errorf("width %d: the busiest stretch draws %d cells, want %d", width, bars[0]+bars[1], barW)
			}
		}
		newest, _ := shown(rows[len(stretches)-1])
		busiest, _ := shown(rows[2])
		if !strings.HasSuffix(newest, "◀ now") || !strings.HasSuffix(busiest, "☄ peak") || !strings.HasPrefix(busiest, "6 Nov"+side+"│"+side) {
			t.Fatalf("width %d: newest %q, busiest %q", width, newest, busiest)
		}
		trailRow, cells := shown(rows[len(stretches)])
		if cells > width || !strings.HasSuffix(strings.TrimRight(trailRow, " "), "✦") || strings.Count(trailRow, "✦") != len(stretches) {
			t.Fatalf("width %d: trail %q", width, trailRow)
		}
		if rows[0][0].Recency != ChartLeadIn || rows[len(stretches)-1][0].Recency < 0.999 {
			t.Fatalf("width %d: recency from %v to %v", width, rows[0][0].Recency, rows[len(stretches)-1][0].Recency)
		}
	}
	narrow := Timeline(stretches, 24, inset, marks)
	for _, row := range narrow {
		if text, _ := shown(row); strings.Contains(text, "now") || strings.Contains(text, "peak") {
			t.Fatalf("a narrow chart keeps its notes: %q", text)
		}
	}
	if Timeline(nil, 80, inset, marks) != nil {
		t.Fatal("a chart of nothing has rows")
	}
}

func TestTheShareOfEachSeriesInABar(t *testing.T) {
	for _, step := range []struct {
		counts       []int
		total, cells int
		want         []int
	}{
		{[]int{3, 1, 0}, 4, 10, []int{7, 3, 0}},
		{[]int{1, 1, 1}, 3, 2, []int{1, 1, 1}},
		{[]int{9, 1}, 10, 4, []int{3, 1}},
		{[]int{2, 2}, 4, 5, []int{3, 2}},
	} {
		if got := split(step.counts, step.total, step.cells); !slices.Equal(got, step.want) {
			t.Errorf("%v in %d cells: %v, want %v", step.counts, step.cells, got, step.want)
		}
	}
}

func TestTheInkOfOlderStretches(t *testing.T) {
	if math.Abs(ChartInk(0)-0.42) > 1e-9 || math.Abs(ChartInk(1)-0.95) > 1e-9 {
		t.Fatalf("ends %v %v", ChartInk(0), ChartInk(1))
	}
	last := 0.0
	for i := 0; i <= 10; i++ {
		ink := ChartInk(float64(i) / 10)
		if ink < last {
			t.Fatalf("ink falls at %d: %v after %v", i, ink, last)
		}
		last = ink
	}
	if g := ChartGlyphsOf(theme.Theme{Glyphs: theme.ASCIIGlyphs()}); g.Star != "*" || g.Now != "< now" || g.Fill != "=" {
		t.Fatalf("ascii marks %+v", g)
	}
	if g := ChartGlyphsOf(theme.Theme{Glyphs: theme.IcebathGlyphs()}); g.Star != "✦" || g.Fill != "━" {
		t.Fatalf("marks %+v", g)
	}
}
