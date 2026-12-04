package render

import (
	"fmt"
	"image/color"
	"math"
	"strings"
	"sync"
	"time"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// Cuts a styled string to width, marking the cut with the theme ellipsis
func Truncate(s string, width int, t theme.Theme) string {
	if width <= 0 {
		return ""
	}
	if ansi.StringWidth(s) <= width {
		return s
	}
	tail := t.Glyphs.Ellipsis
	if width <= ansi.StringWidth(tail) {
		return ansi.Truncate(tail, width, "")
	}
	return ansi.Truncate(s, width, tail)
}

// Wraps a string at width, breaking long words
func Wrap(s string, width int) string {
	if width <= 0 {
		return s
	}
	return ansi.Hardwrap(ansi.Wordwrap(s, width, ""), width, true)
}

// Renders text in the style, restarting the style after every reset inside the text so its background runs unbroken
func Paint(st lipgloss.Style, text string) string {
	probe := st.Render("x")
	at := strings.IndexByte(probe, 'x')
	if at <= 0 {
		return st.Render(text)
	}
	text = strings.ReplaceAll(text, "\x1b[0m", "\x1b[m")
	return st.Render(strings.ReplaceAll(text, "\x1b[m", "\x1b[m"+probe[:at]))
}

// Pads or cuts a string to exactly width columns, measuring a string that fits once
func Fit(s string, width int, t theme.Theme) string {
	if width <= 0 {
		return ""
	}
	w := ansi.StringWidth(s)
	if w > width {
		s = Truncate(s, width, t)
		w = ansi.StringWidth(s)
	}
	if w < width {
		s += strings.Repeat(" ", width-w)
	}
	return s
}

// Color and weight a line of text is set in
type wrapKey struct {
	fg   color.Color
	bold bool
}

// Sequences a style of each color and weight opens and closes a line of text with, learned once each
var wraps sync.Map

// Text in the foreground color, bold when asked, exactly as a style of that color and weight renders it. One line of text, what nearly
// every caller hands, is wrapped in the sequences the style opens and closes a line with, learned once for each color and weight. Text over
// several lines or with tabs or carriage returns, which the style lays out itself, is rendered by the style
func tinted(text string, fg color.Color, bold bool) string {
	if strings.ContainsAny(text, "\n\r\t") {
		return lipgloss.NewStyle().Foreground(fg).Bold(bold).Render(text)
	}
	key := wrapKey{fg: fg, bold: bold}
	if known, ok := wraps.Load(key); ok {
		w := known.(*[2]string)
		return w[0] + text + w[1]
	}
	probe := lipgloss.NewStyle().Foreground(fg).Bold(bold).Render("x")
	at := strings.IndexByte(probe, 'x')
	w := &[2]string{probe[:at], probe[at+1:]}
	wraps.Store(key, w)
	return w[0] + text + w[1]
}

// Duration rounded to a readable unit
func Elapsed(d time.Duration) string {
	switch {
	case d < 0:
		return "0s"
	case d < time.Second:
		return fmt.Sprintf("%dms", d.Milliseconds())
	case d < time.Minute:
		return fmt.Sprintf("%.1fs", d.Seconds())
	case d < time.Hour:
		return fmt.Sprintf("%dm%02ds", int(d.Minutes()), int(d.Seconds())%60)
	}
	return fmt.Sprintf("%dh%02dm", int(d.Hours()), int(d.Minutes())%60)
}

// When something happened, in the user's own zone: the time for today, the day for this year, otherwise the day and the year. Empty for no
// time
func When(at time.Time) string {
	if at.IsZero() || at.Unix() == 0 {
		return ""
	}
	at = at.Local()
	now := time.Now()
	switch {
	case at.Year() == now.Year() && at.YearDay() == now.YearDay():
		return at.Format("15:04")
	case at.Year() == now.Year():
		return at.Format("Jan 2")
	}
	return at.Format("Jan 2 2006")
}

// When something happened as a sentence says it after a verb, in the user's own zone: at the time for today, on the day for this year,
// otherwise on the day and the year. Empty for no time
func On(at time.Time) string {
	switch text := When(at); {
	case text == "":
		return ""
	case strings.Contains(text, ":"):
		return "at " + text
	default:
		return "on " + text
	}
}

// A time to come or gone, in words: now, in 5 minutes, 3 hours ago, or the day and time past a day either way. Empty for no time
func Relative(at time.Time) string {
	if at.IsZero() {
		return ""
	}
	d := time.Until(at)
	switch {
	case d > -time.Minute && d < time.Minute:
		return "now"
	case d <= -24*time.Hour || d >= 24*time.Hour:
		return at.Local().Format("Mon Jan 2 15:04")
	case d < 0:
		return strs.Span(-d.Truncate(time.Minute)) + " ago"
	}
	// A part of a minute left counts as a minute, so a time a minute away reads in 1 minute
	return "in " + strs.Span((d + time.Minute - 1).Truncate(time.Minute))
}

// Token count with a k or M suffix past a thousand
func Tokens(n int) string {
	switch {
	case n < 0:
		return "0"
	case n < 1000:
		return fmt.Sprint(n)
	case n < 1_000_000:
		return trimZero(fmt.Sprintf("%.1fk", float64(n)/1000))
	}
	return trimZero(fmt.Sprintf("%.2fM", float64(n)/1_000_000))
}

// Byte count in the largest unit that fits, as every screen says a size: 512 bytes, 1.5 KB, 5 MB
func Bytes(n int64) string { return strs.Size(float64(max(n, 0))) }

// Dollars with cents, or fractions of a cent for tiny amounts
func Money(f float64) string {
	switch {
	case f <= 0:
		return "$0.00"
	case f < 0.01:
		return fmt.Sprintf("$%.4f", f)
	}
	return fmt.Sprintf("$%.2f", f)
}

// Share as a whole percentage
func Percent(f float64) string {
	return fmt.Sprintf("%d%%", int(math.Round(min(max(f, 0), 1)*100)))
}

func trimZero(s string) string {
	if i := strings.Index(s, "."); i >= 0 {
		j := i + 1
		for j < len(s) && (s[j] >= '0' && s[j] <= '9') {
			j++
		}
		digits := strings.TrimRight(s[i:j], "0")
		if digits == "." {
			digits = ""
		}
		return s[:i] + digits + s[j:]
	}
	return s
}

// Spinner frame for a tick from the theme frames
func Spinner(tick int, t theme.Theme) string {
	frames := t.Glyphs.Spinner
	if len(frames) == 0 {
		return ""
	}
	return frames[tick%len(frames)]
}

// Dashed rule of width with the theme info mark at its middle, dashes alone when too narrow for one
func Divider(width int, t theme.Theme) string {
	if width <= 0 {
		return ""
	}
	if width < 7 {
		return tinted(strings.Repeat(t.Glyphs.Dashed, width), t.Steel, false)
	}
	left := (width - 3) / 2
	right := width - 3 - left
	return tinted(strings.Repeat(t.Glyphs.Dashed, left)+" ", t.Steel, false) + tinted(t.Glyphs.Info, t.SteelBright, false) +
		tinted(" "+strings.Repeat(t.Glyphs.Dashed, right), t.Steel, false)
}

// Glyph of a tool icon a tool registers, such as "read" or "shell", the plain tool glyph for an unknown icon
func ToolGlyph(icon string, t theme.Theme) string {
	g := t.Glyphs
	switch icon {
	case "read":
		return g.Read
	case "write":
		return g.Write
	case "edit":
		return g.Edit
	case "find":
		return g.Glob
	case "search":
		return g.Grep
	case "shell":
		return g.Shell
	case "output":
		return g.Output
	case "kill":
		return g.Kill
	case "fetch":
		return g.Fetch
	case "agent":
		return g.Spawn
	case "record":
		return g.Record
	case "plan":
		return g.Plan
	case "server":
		return g.Server
	case "ask":
		return g.Ask
	}
	return g.Tool
}

// Heading of a group of rows in a list, in capitals
func Group(text string, t theme.Theme) string { return tinted(lang.Upper(text), t.TextDim, true) }

// Section heading in bold text
func Heading(text string, t theme.Theme) string { return tinted(text, t.Text, true) }

// Dim text for secondary information
func Dim(text string, t theme.Theme) string { return tinted(text, t.TextDim, false) }

// Text in the alarm color
func Bad(text string, t theme.Theme) string { return tinted(text, t.Alarm, false) }

// Text in the alive color
func Good(text string, t theme.Theme) string { return tinted(text, t.Alive, false) }

// Text in the accent color
func Warm(text string, t theme.Theme) string { return tinted(text, t.Accent, false) }

// Text in the ice color
func Cool(text string, t theme.Theme) string { return tinted(text, t.Ice, false) }
