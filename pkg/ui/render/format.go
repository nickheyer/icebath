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

// Wrap wraps a string at width, breaking long words. Styling carries over the breaks, so each line reads in the style the text had there.
func Wrap(s string, width int) string {
	if width <= 0 {
		return s
	}
	wrapped := ansi.Hardwrap(ansi.Wordwrap(s, width, ""), width, true)
	if !strings.Contains(wrapped, "\x1b[") || !strings.Contains(wrapped, "\n") {
		return wrapped
	}
	return strings.Join(Carry(strings.Split(wrapped, "\n")), "\n")
}

// Carry carries the styling of lines cut from one text over the breaks between them, in place. Each line opens with the style sequences in
// force at the previous line's end, and a line that leaves a style in force ends with a reset, so every line keeps the style it had in the
// text.
func Carry(lines []string) []string {
	active := ""
	for i, line := range lines {
		lines[i] = active + line
		for at := 0; at < len(line); {
			n := sequenceLen(line[at:])
			if n == 0 {
				at++
				continue
			}
			if seq := line[at : at+n]; strings.HasPrefix(seq, "\x1b[") && strings.HasSuffix(seq, "m") {
				switch params := seq[2 : len(seq)-1]; {
				case params == "", params == "0":
					active = ""
				case strings.HasPrefix(params, "0;"):
					active = "\x1b[" + params[2:] + "m"
				default:
					active += seq
				}
			}
			at += n
		}
		if active != "" {
			lines[i] += "\x1b[m"
		}
	}
	return lines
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

// Fit pads a line with blanks to width columns. It never cuts: the caller wraps its text to the width first (Wrap), so a line wider than
// the width comes back unchanged.
func Fit(s string, width int) string {
	if w := ansi.StringWidth(s); w < width {
		return s + strings.Repeat(" ", width-w)
	}
	return s
}

// wrapKey is a line's text color, ground and weight. A nil ground leaves the ground under the text.
type wrapKey struct {
	fg, bg color.Color
	bold   bool
}

// wraps has the sequences that open and close a line of text in a style for each color, ground and weight, learned once each.
var wraps sync.Map

// tinted returns text in the foreground color, bold when asked, exactly the way a style with that color and weight renders it.
func tinted(text string, fg color.Color, bold bool) string { return tintedOn(text, fg, nil, bold) }

// tintedOn returns text in the foreground color on the ground color, bold when asked, keeping its styling across inner resets and newlines.
func tintedOn(text string, fg, bg color.Color, bold bool) string {
	key := wrapKey{fg: fg, bg: bg, bold: bold}
	var w *[2]string
	if known, ok := wraps.Load(key); ok {
		w = known.(*[2]string)
	} else {
		st := lipgloss.NewStyle().Foreground(fg).Bold(bold)
		if bg != nil {
			st = st.Background(bg)
		}
		probe := st.Render("x")
		if at := strings.IndexByte(probe, 'x'); at >= 0 {
			w = &[2]string{probe[:at], probe[at+1:]}
		} else {
			w = &[2]string{}
		}
		wraps.Store(key, w)
	}
	if strings.ContainsRune(text, '\r') {
		text = strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "")
	}
	if strings.ContainsRune(text, '\t') {
		text = Untab(text)
	}
	if w[0] != "" && strings.Contains(text, "\x1b[") {
		text = strings.ReplaceAll(text, "\x1b[0m", "\x1b[m")
		text = strings.ReplaceAll(text, "\x1b[m", "\x1b[m"+w[0])
	}
	if !strings.ContainsRune(text, '\n') {
		return w[0] + text + w[1]
	}
	lines := strings.Split(text, "\n")
	if strings.Contains(text, "\x1b[") {
		Carry(lines)
	}
	for i, line := range lines {
		lines[i] = w[0] + line + w[1]
	}
	return strings.Join(lines, "\n")
}

// Clock returns a running time in whole seconds with every part it has reached: seconds, then minutes and seconds, then hours, minutes and
// seconds. A part never leaves once it shows, so the text only grows as the time runs, and a time that has run for hours shows to the
// second as it did in its first minute.
func Clock(d time.Duration) string {
	t := int64(max(d, 0) / time.Second)
	h, m, s := t/3600, t%3600/60, t%60
	switch {
	case h > 0:
		return fmt.Sprintf("%dh %02dm %02ds", h, m, s)
	case m > 0:
		return fmt.Sprintf("%dm %02ds", m, s)
	}
	return fmt.Sprintf("%ds", s)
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

// When returns the moment in the user's own zone: the time for today, the day for this year, otherwise the day and the year. It returns
// empty text for a zero time.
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

// On returns the moment the way a sentence puts it after a verb, in the user's own zone: at the time for today, on the day for this year,
// otherwise on the day and the year. It returns empty text for a zero time.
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

// Relative returns a future or past time in words: now, in 5 minutes, 3 hours ago, or the day and time beyond a day either way. It returns
// empty text for a zero time.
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

// Bytes returns a byte count in the largest unit that fits, the way every screen shows a size: 512 bytes, 1.5 KB, 5 MB.
func Bytes(n int64) string { return strs.Size(float64(max(n, 0))) }

// Money returns dollars with cents, or with cent fractions for tiny amounts.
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

// dividerMark is the width of a rule's middle: the info mark with a blank on each side. dividerLeast is the narrowest rule that shows the
// mark, with two dashes on each side of it.
const dividerMark, dividerLeast = 3, 7

// Divider returns a dashed rule that is width cells wide, with the theme's info mark in its middle by the same rule that centers text: an
// odd dash goes to the right of the mark. A rule too narrow for the mark has only dashes.
func Divider(width int, t theme.Theme) string {
	if width <= 0 {
		return ""
	}
	if width < dividerLeast {
		return tinted(strings.Repeat(t.Glyphs.Dashed, width), t.Steel, false)
	}
	left := (width - dividerMark) / 2
	right := width - dividerMark - left
	return tinted(strings.Repeat(t.Glyphs.Dashed, left)+" ", t.Steel, false) + tinted(t.Glyphs.Info, t.SteelBright, false) +
		tinted(" "+strings.Repeat(t.Glyphs.Dashed, right), t.Steel, false)
}

// ToolGlyph returns the glyph for a tool icon that a tool registers, such as "read" or "shell", and the plain tool glyph for an unknown
// icon.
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

// Group returns a list's group heading, in capitals.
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
