package render

import (
	"fmt"
	"image/color"
	"math"
	"strconv"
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

type sgrMask uint16

const (
	maskFg sgrMask = 1 << iota
	maskBg
	maskUlColor
	maskBold
	maskFaint
	maskItalic
	maskUnderline
	maskBlink
	maskReverse
	maskConceal
	maskStrike
	maskOverline
	maskAll = maskFg | maskBg | maskUlColor | maskBold | maskFaint | maskItalic | maskUnderline | maskBlink | maskReverse | maskConceal | maskStrike | maskOverline
)

// sgrState tracks the currently active ANSI SGR attributes so Carry and reapplySGR handle full resets (0), compound resets (0;31, 31;0),
// and partial resets (39, 49, 59, 22-29, 55) cleanly without accumulating stale resets across lines.
type sgrState struct {
	fg, bg, ulColor string
	bold            bool
	faint           bool
	italic          bool
	underline       string
	blink           string
	reverse         bool
	conceal         bool
	strike          bool
	overline        bool
}

func (s sgrState) active() bool {
	return s.fg != "" || s.bg != "" || s.ulColor != "" || s.bold || s.faint || s.italic ||
		s.underline != "" || s.blink != "" || s.reverse || s.conceal || s.strike || s.overline
}

func (s sgrState) seq() string {
	if !s.active() {
		return ""
	}
	var codes [12]string
	n := 0
	if s.bold {
		codes[n] = "1"
		n++
	}
	if s.faint {
		codes[n] = "2"
		n++
	}
	if s.italic {
		codes[n] = "3"
		n++
	}
	if s.underline != "" {
		codes[n] = s.underline
		n++
	}
	if s.blink != "" {
		codes[n] = s.blink
		n++
	}
	if s.reverse {
		codes[n] = "7"
		n++
	}
	if s.conceal {
		codes[n] = "8"
		n++
	}
	if s.strike {
		codes[n] = "9"
		n++
	}
	if s.overline {
		codes[n] = "53"
		n++
	}
	if s.fg != "" {
		codes[n] = s.fg
		n++
	}
	if s.bg != "" {
		codes[n] = s.bg
		n++
	}
	if s.ulColor != "" {
		codes[n] = s.ulColor
		n++
	}
	return "\x1b[" + strings.Join(codes[:n], ";") + "m"
}

func (s sgrState) only(mask sgrMask) sgrState {
	var out sgrState
	if mask&maskFg != 0 {
		out.fg = s.fg
	}
	if mask&maskBg != 0 {
		out.bg = s.bg
	}
	if mask&maskUlColor != 0 {
		out.ulColor = s.ulColor
	}
	if mask&maskBold != 0 {
		out.bold = s.bold
	}
	if mask&maskFaint != 0 {
		out.faint = s.faint
	}
	if mask&maskItalic != 0 {
		out.italic = s.italic
	}
	if mask&maskUnderline != 0 {
		out.underline = s.underline
	}
	if mask&maskBlink != 0 {
		out.blink = s.blink
	}
	if mask&maskReverse != 0 {
		out.reverse = s.reverse
	}
	if mask&maskConceal != 0 {
		out.conceal = s.conceal
	}
	if mask&maskStrike != 0 {
		out.strike = s.strike
	}
	if mask&maskOverline != 0 {
		out.overline = s.overline
	}
	return out
}

func (s *sgrState) applyTrack(params string) sgrMask {
	if params == "" {
		*s = sgrState{}
		return maskAll
	}
	var cleared sgrMask
	parts := strings.Split(params, ";")
	for i := 0; i < len(parts); i++ {
		tok := parts[i]
		if head, _, hasColon := strings.Cut(tok, ":"); hasColon {
			switch head {
			case "", "0":
				*s = sgrState{}
				cleared = maskAll
			case "4":
				if tok == "4:0" {
					s.underline = ""
					cleared |= maskUnderline
				} else {
					s.underline = tok
					cleared &^= maskUnderline
				}
			case "38":
				s.fg = tok
				cleared &^= maskFg
			case "48":
				s.bg = tok
				cleared &^= maskBg
			case "58":
				s.ulColor = tok
				cleared &^= maskUlColor
			}
			continue
		}
		code := 0
		if tok != "" {
			n, err := strconv.Atoi(tok)
			if err != nil {
				continue
			}
			code = n
		}
		switch {
		case code == 0:
			*s = sgrState{}
			cleared = maskAll
		case code == 1:
			s.bold = true
			cleared &^= maskBold
		case code == 2:
			s.faint = true
			cleared &^= maskFaint
		case code == 3:
			s.italic = true
			cleared &^= maskItalic
		case code == 4:
			s.underline = "4"
			cleared &^= maskUnderline
		case code == 5 || code == 6:
			s.blink = tok
			cleared &^= maskBlink
		case code == 7:
			s.reverse = true
			cleared &^= maskReverse
		case code == 8:
			s.conceal = true
			cleared &^= maskConceal
		case code == 9:
			s.strike = true
			cleared &^= maskStrike
		case code == 21:
			s.underline = "21"
			cleared &^= maskUnderline
		case code == 22:
			s.bold, s.faint = false, false
			cleared |= maskBold | maskFaint
		case code == 23:
			s.italic = false
			cleared |= maskItalic
		case code == 24:
			s.underline = ""
			cleared |= maskUnderline
		case code == 25:
			s.blink = ""
			cleared |= maskBlink
		case code == 27:
			s.reverse = false
			cleared |= maskReverse
		case code == 28:
			s.conceal = false
			cleared |= maskConceal
		case code == 29:
			s.strike = false
			cleared |= maskStrike
		case (code >= 30 && code <= 37) || (code >= 90 && code <= 97):
			s.fg = tok
			cleared &^= maskFg
		case code == 38:
			if i+2 < len(parts) && parts[i+1] == "5" {
				s.fg = "38;5;" + parts[i+2]
				cleared &^= maskFg
				i += 2
			} else if i+4 < len(parts) && parts[i+1] == "2" {
				s.fg = "38;2;" + parts[i+2] + ";" + parts[i+3] + ";" + parts[i+4]
				cleared &^= maskFg
				i += 4
			}
		case code == 39:
			s.fg = ""
			cleared |= maskFg
		case (code >= 40 && code <= 47) || (code >= 100 && code <= 107):
			s.bg = tok
			cleared &^= maskBg
		case code == 48:
			if i+2 < len(parts) && parts[i+1] == "5" {
				s.bg = "48;5;" + parts[i+2]
				cleared &^= maskBg
				i += 2
			} else if i+4 < len(parts) && parts[i+1] == "2" {
				s.bg = "48;2;" + parts[i+2] + ";" + parts[i+3] + ";" + parts[i+4]
				cleared &^= maskBg
				i += 4
			}
		case code == 49:
			s.bg = ""
			cleared |= maskBg
		case code == 53:
			s.overline = true
			cleared &^= maskOverline
		case code == 55:
			s.overline = false
			cleared |= maskOverline
		case code == 58:
			if i+2 < len(parts) && parts[i+1] == "5" {
				s.ulColor = "58;5;" + parts[i+2]
				cleared &^= maskUlColor
				i += 2
			} else if i+4 < len(parts) && parts[i+1] == "2" {
				s.ulColor = "58;2;" + parts[i+2] + ";" + parts[i+3] + ";" + parts[i+4]
				cleared &^= maskUlColor
				i += 4
			}
		case code == 59:
			s.ulColor = ""
			cleared |= maskUlColor
		}
	}
	return cleared
}

func (s *sgrState) feed(text string) {
	for at := 0; at < len(text); {
		n := sequenceLen(text[at:])
		if n == 0 {
			at++
			continue
		}
		if seq := text[at : at+n]; strings.HasPrefix(seq, "\x1b[") && strings.HasSuffix(seq, "m") {
			s.applyTrack(seq[2 : len(seq)-1])
		}
		at += n
	}
}

// reapplySGR re-injects any attribute of base cleared by an inner SGR reset (full, compound, or partial such as 39/49/22-29).
func reapplySGR(text string, base sgrState) string {
	if !base.active() || !strings.Contains(text, "\x1b[") {
		return text
	}
	var inner sgrState
	var b strings.Builder
	last := 0
	for at := 0; at < len(text); {
		n := sequenceLen(text[at:])
		if n == 0 {
			at++
			continue
		}
		if seq := text[at : at+n]; strings.HasPrefix(seq, "\x1b[") && strings.HasSuffix(seq, "m") {
			if cleared := inner.applyTrack(seq[2 : len(seq)-1]); cleared != 0 {
				if patch := base.only(cleared).seq(); patch != "" {
					if b.Len() == 0 {
						b.Grow(len(text) + len(patch)*2)
					}
					b.WriteString(text[last : at+n])
					b.WriteString(patch)
					last = at + n
				}
			}
		}
		at += n
	}
	if last == 0 {
		return text
	}
	b.WriteString(text[last:])
	return b.String()
}

// Carry carries the styling of lines cut from one text over the breaks between them, in place. Each line opens with the minimal style
// sequence currently in force at the previous line's end, and a line that leaves a style in force ends with a reset, so every line keeps
// the exact style it had in the text.
func Carry(lines []string) []string {
	var st sgrState
	for i, line := range lines {
		prefix := st.seq()
		if strings.Contains(line, "\x1b[") {
			st.feed(line)
		}
		if prefix != "" {
			line = prefix + line
		}
		if st.active() {
			line += "\x1b[m"
		}
		lines[i] = line
	}
	return lines
}

// Paint renders text in the style, restarting the style after every inner reset (including partial resets such as \x1b[39m and \x1b[49m)
// and carrying inner styles cleanly across newlines.
func Paint(st lipgloss.Style, text string) string {
	probe := st.Render("x")
	at := strings.IndexByte(probe, 'x')
	if at <= 0 {
		return st.Render(text)
	}
	open, close := probe[:at], probe[at+1:]
	var base sgrState
	base.feed(open)
	if ansi.Strip(probe) != "x" {
		return st.Render(reapplySGR(text, base))
	}
	if !strings.ContainsRune(text, '\n') {
		return open + reapplySGR(text, base) + close
	}
	lines := strings.Split(text, "\n")
	if strings.Contains(text, "\x1b[") {
		Carry(lines)
	}
	for i, line := range lines {
		lines[i] = open + reapplySGR(line, base) + close
	}
	return strings.Join(lines, "\n")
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

type wrapStyle struct {
	open, close string
	base        sgrState
}

// tintedOn returns text in the foreground color on the ground color, bold when asked, keeping its styling across inner resets and newlines.
func tintedOn(text string, fg, bg color.Color, bold bool) string {
	key := wrapKey{fg: fg, bg: bg, bold: bold}
	var w *wrapStyle
	if known, ok := wraps.Load(key); ok {
		w = known.(*wrapStyle)
	} else {
		st := lipgloss.NewStyle().Foreground(fg).Bold(bold)
		if bg != nil {
			st = st.Background(bg)
		}
		probe := st.Render("x")
		ws := &wrapStyle{}
		if at := strings.IndexByte(probe, 'x'); at >= 0 {
			ws.open, ws.close = probe[:at], probe[at+1:]
			ws.base.feed(ws.open)
		}
		w = ws
		wraps.Store(key, w)
	}
	if strings.ContainsRune(text, '\r') {
		text = strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "")
	}
	if strings.ContainsRune(text, '\t') {
		text = Untab(text)
	}
	if !strings.ContainsRune(text, '\n') {
		return w.open + reapplySGR(text, w.base) + w.close
	}
	lines := strings.Split(text, "\n")
	if strings.Contains(text, "\x1b[") {
		Carry(lines)
	}
	for i, line := range lines {
		lines[i] = w.open + reapplySGR(line, w.base) + w.close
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
