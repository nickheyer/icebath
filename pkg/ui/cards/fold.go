package cards

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

const (
	// Lines and characters a paste folds into a chip from, alpha's defaults
	DefaultFoldLines      = 5
	DefaultFoldCharacters = 2000
	// Kind of a chip that stands for pasted text
	PasteChip = "paste"
	// foldWhole is the most characters of a paste that its chip shows whole beside its count. A longer paste's chip shows its count alone,
	// and unfolding the chip shows the paste in full
	foldWhole = 48
	// Chips of pastes the prompt keeps at most, and bytes of their text, the newest kept, alpha's
	maxChips     = 32
	maxChipBytes = 4 << 20
	// Lines the prompt holds with a paste unfolded into it at most, below the 10,000 its input cuts at
	maxUnfolded = 9000
)

// Label of a chip of a paste as PasteLabel writes it: its start and end around the count of its lines, a number of its own after the count
// where two pastes would read alike. Its start and end are each left out first and taken as short as they can be, so a match ends at the
// first ]] after the count and never runs on into the label of the next chip
var pasteLabel = regexp.MustCompile(`\[\[ (?:[^\n]*? )??\[[0-9][0-9.]*[kM]? lines?(?: · [0-9]+ characters?)?(?: #[0-9]+)?\](?: [^\n]*?)?? \]\]`)

// Pasted text as the prompt takes it: the line breaks at its end left out, unless it holds nothing else
func CleanPaste(text string) string {
	if strings.Trim(text, "\n") == "" {
		return text
	}
	return strings.TrimRight(text, "\n")
}

// Whether a paste folds into a chip: it has at least lines lines or chars characters, a bound of 0 never folding by it
func Folds(text string, lines, chars int) bool {
	count := strings.Count(text, "\n") + 1
	return (lines > 0 && count >= lines) || (chars > 0 && utf8.RuneCountInString(text) >= chars)
}

// A count in a few characters: thousands as k and millions as M with a decimal when it says something
func compact(n int) string {
	scaled := func(v float64, suffix string) string {
		return strings.TrimSuffix(strconv.FormatFloat(v, 'f', 1, 64), ".0") + suffix
	}
	switch {
	case n >= 999_950:
		return scaled(float64(n)/1_000_000, "M")
	case n >= 1000:
		return scaled(float64(n)/1000, "k")
	}
	return strconv.Itoa(n)
}

// shortLine returns a text as one line, white space collapsed and ]] broken so a label holds none, and whether the line is short enough
// for a chip to show it whole, foldWhole characters at most.
func shortLine(text string) (string, bool) {
	one := strings.ReplaceAll(strings.Join(strings.Fields(text), " "), "]]", "] ]")
	return one, utf8.RuneCountInString(one) <= foldWhole
}

// Label of the chip a paste folds into: [[ text [5 lines] ]] with the whole text of a short paste before the count of its lines, and the
// counts alone, [[ [12 lines · 840 characters] ]], for a longer paste or one of white space. A label never shows part of its paste, and
// its exact character count lets a sent message's pastes be read back from it (Unfolded)
func PasteLabel(text string) string {
	return chipLabel(text, 0)
}

// Label of the chip of a paste with the number that tells it apart from another that would read alike, none for 0 or 1
func chipLabel(text string, n int) string {
	lines := strings.Count(text, "\n") + 1
	count := "[" + compact(lines) + " lines"
	if lines == 1 {
		count = "[1 line"
	}
	one, short := shortLine(text)
	short = short && one != ""
	if !short {
		count += " · " + strconv.Itoa(utf8.RuneCountInString(text)) + " characters"
	}
	if n > 1 {
		count += " #" + strconv.Itoa(n)
	}
	count += "]"
	if short {
		return "[[ " + one + " " + count + " ]]"
	}
	return "[[ " + count + " ]]"
}

// The text with every label of a paste chip in place of the paste it stands for, in one pass, so a paste that holds a label is never
// expanded again. Labels of no chip given stay as they are
func Expand(text string, chips []Chip) string {
	var pairs []string
	for _, chip := range chips {
		if chip.Kind == PasteChip && chip.Label != "" {
			pairs = append(pairs, chip.Label, chip.Text)
		}
	}
	if len(pairs) == 0 {
		return text
	}
	return strings.NewReplacer(pairs...).Replace(text)
}

// A line as it is sent, its chips of pastes expanded, and as it was typed where that differs, empty where it does not
func expanded(text string, chips []Chip) (string, string) {
	sent := Expand(text, chips)
	if sent == text {
		return text, ""
	}
	return sent, text
}

// A paste a sent message carried, read back from it: the label of its chip as typed, and the text it stood for
type Folded struct {
	Label, Text string
}

// Pastes of a message sent with its chips expanded: shown is the message as typed, sent the message as it went. The text between two labels
// of shown is found in sent in turn, what lies between such texts the paste, each paste taken only where its own label reads it; false
// when sent does not read as shown with its pastes in place, or shown holds no label of a paste
func Unfolded(shown, sent string) ([]Folded, bool) {
	at := pasteLabel.FindAllStringIndex(shown, -1)
	if len(at) == 0 {
		return nil, false
	}
	// The text before, between and after the labels
	parts := make([]string, 0, len(at)+1)
	from := 0
	for _, span := range at {
		parts = append(parts, shown[from:span[0]])
		from = span[1]
	}
	parts = append(parts, shown[from:])
	if !strings.HasPrefix(sent, parts[0]) || !strings.HasSuffix(sent, parts[len(parts)-1]) {
		return nil, false
	}
	rest, end := len(parts[0]), len(sent)-len(parts[len(parts)-1])
	if end < rest {
		return nil, false
	}
	var out []Folded
	for i, span := range at {
		label := shown[span[0]:span[1]]
		// A label with a character count takes exactly that many characters, and the text after it must follow them
		if n, counted := labelChars(label); counted {
			k := rest
			for range n {
				if k >= end {
					return nil, false
				}
				_, size := utf8.DecodeRuneInString(sent[k:end])
				k += size
			}
			paste, next := sent[rest:k], ""
			if i < len(at)-1 {
				next = parts[i+1]
			}
			if !reads(label, paste) || !strings.HasPrefix(sent[k:], next) || i == len(at)-1 && k != end {
				return nil, false
			}
			out = append(out, Folded{Label: label, Text: paste})
			rest = k + len(next)
			continue
		}
		// The last paste runs to the text after the last label. Any other to the first place its own label reads it up to
		if i == len(at)-1 {
			paste := sent[rest:end]
			if !reads(label, paste) {
				return nil, false
			}
			out = append(out, Folded{Label: label, Text: paste})
			break
		}
		// The lines of what lies before each place the next text reads are counted as the places are tried, so a place whose count the label
		// does not show is passed over without reading the label of all it holds
		next, found := parts[i+1], false
		lines, counted := 1, rest
		for from := rest; from <= end; {
			k := strings.Index(sent[from:end], next)
			if k < 0 {
				break
			}
			lines += strings.Count(sent[counted:from+k], "\n")
			counted = from + k
			if paste := sent[rest : from+k]; strings.Contains(label, "["+compact(lines)+" line") && reads(label, paste) {
				out = append(out, Folded{Label: label, Text: paste})
				rest, found = from+k+len(next), true
				break
			}
			from += k + 1
		}
		if !found {
			return nil, false
		}
	}
	return out, true
}

// Whether the label is the chip a paste of the text folds into, whatever number tells it apart
func reads(label, text string) bool {
	if label == chipLabel(text, 0) {
		return true
	}
	if i := strings.LastIndex(label, " #"); i >= 0 {
		if j := strings.IndexByte(label[i:], ']'); j >= 0 {
			n, err := strconv.Atoi(label[i+2 : i+j])
			return err == nil && label == chipLabel(text, n)
		}
	}
	return false
}

// labelChars returns the character count that a long paste's label gives, and false for a label that shows its paste whole.
func labelChars(label string) (int, bool) {
	end := strings.LastIndex(label, " characters")
	if end < 0 {
		end = strings.LastIndex(label, " character")
	}
	start := strings.LastIndex(label[:max(end, 0)], " · ")
	if end < 0 || start < 0 {
		return 0, false
	}
	n, err := strconv.Atoi(label[start+len(" · ") : end])
	return n, err == nil
}

// Span of runes of the prompt, a label or a paste unfolded into it
type foldSpan struct {
	start, end int
}

// The span kept on the same text across one edit of the prompt from prev to next, alpha's: typing inside it or at its very end grows it,
// typing before it moves it, and an edit that takes in the whole of it or leaves it empty ends it
func shiftSpan(prev, next []rune, span foldSpan) *foldSpan {
	if slices.Equal(prev, next) {
		return &span
	}
	limit := min(len(prev), len(next))
	head := 0
	for head < limit && prev[head] == next[head] {
		head++
	}
	tail := 0
	for tail < limit-head && prev[len(prev)-1-tail] == next[len(next)-1-tail] {
		tail++
	}
	oldEnd, newEnd := len(prev)-tail, len(next)-tail
	start, end := span.start, span.end
	switch {
	case oldEnd <= start:
		start, end = start+newEnd-oldEnd, end+newEnd-oldEnd
	case head > end:
	case head >= start && oldEnd <= end:
		end += newEnd - oldEnd
	case head <= start && oldEnd >= end:
		return nil
	case head < start:
		start, end = head, end+newEnd-oldEnd
	default:
		end = newEnd
	}
	if end <= start {
		return nil
	}
	return &foldSpan{start: start, end: end}
}

// How many lines and characters a paste folds from, as the settings of the kit say, alpha's defaults for what they do not
func (c *Composer) foldBounds() (int, int) {
	lines, chars := DefaultFoldLines, DefaultFoldCharacters
	if c.Settings == nil {
		return lines, chars
	}
	values := c.Settings()
	if n, err := strconv.Atoi(values[FoldLines]); err == nil && n >= 0 {
		lines = n
	}
	if n, err := strconv.Atoi(values[FoldCharacters]); err == nil && n >= 0 {
		chars = n
	}
	return lines, chars
}

// Chip of the text, kept among the prompt's, and its label: the chip of the same text when there is one, otherwise a new one whose label no
// chip of other text holds. The oldest chips past alpha's bounds are let go of
func (c *Composer) chip(text string) string {
	for n := 0; ; n++ {
		if n == 1 {
			continue
		}
		label := chipLabel(text, n)
		at := slices.IndexFunc(c.folded, func(chip Chip) bool { return chip.Label == label })
		if at >= 0 && c.folded[at].Text != text {
			continue
		}
		if at < 0 {
			c.folded = append(c.folded, Chip{Kind: PasteChip, Label: label, Text: text})
		}
		c.trimChips()
		return label
	}
}

// Lets go of chips past the most the prompt keeps and the bytes of text they hold: the oldest whose label the prompt does not show first,
// then the oldest, the newest always kept
func (c *Composer) trimChips() {
	value := c.ta.Value()
	size := 0
	for _, chip := range c.folded {
		size += len(chip.Text)
	}
	for len(c.folded) > 1 && (len(c.folded) > maxChips || size > maxChipBytes) {
		at := slices.IndexFunc(c.folded[:len(c.folded)-1], func(chip Chip) bool { return !strings.Contains(value, chip.Label) })
		at = max(at, 0)
		size -= len(c.folded[at].Text)
		c.folded = slices.Delete(c.folded, at, at+1)
	}
}

// Chips of pastes whose labels the text shows
func (c *Composer) pastesIn(text string) []Chip {
	var out []Chip
	for _, chip := range c.folded {
		if strings.Contains(text, chip.Label) {
			out = append(out, chip)
		}
	}
	return out
}

// Takes back the chips of pastes an entry put back into the prompt holds, a label of the entry naming its own paste from then on
func (c *Composer) retake(chips []Chip) {
	for _, chip := range chips {
		if chip.Kind != PasteChip || chip.Label == "" {
			continue
		}
		c.folded = slices.DeleteFunc(c.folded, func(held Chip) bool { return held.Label == chip.Label })
		c.folded = append(c.folded, chip)
	}
	c.trimChips()
}

// Key that unfolds and folds pastes, the keys after the leader where it has none of its own, empty while none reaches it
func (c *Composer) foldKey() string {
	if key := c.keys.Display("composer.fold"); key != "" {
		return key
	}
	return c.keys.Sequence(keys.LeaderID + ".composer.fold")
}

// Whether a paste folds into a chip where the cursor stands: long enough by the settings, and not inside a paste unfolded into the prompt,
// which it joins
func (c *Composer) folds(content string) bool {
	lines, chars := c.foldBounds()
	if !Folds(CleanPaste(content), lines, chars) {
		return false
	}
	if c.followUnfolded(); c.unfolded != nil {
		if at := c.snap().cursor; at > c.unfolded.start && at <= c.unfolded.end {
			return false
		}
	}
	return true
}

// Puts the chip of a paste at the cursor with a space after it, as alpha does, the prompt before the paste recorded so undo takes the paste
// back as one edit
func (c *Composer) foldAt(content string, before composerSnap) tea.Cmd {
	text := CleanPaste(content)
	c.ta.InsertString(c.chip(text) + " ")
	c.fitted.ok = false
	c.tracked(before)
	c.follow()
	lines := strings.Count(text, "\n") + 1
	said := lang.N(lines, "Collapsed %s pasted line. The full text will be sent.",
		"Collapsed %s pasted lines. The full text will be sent.", lang.Window().Number(lines))
	if key := c.foldKey(); key != "" {
		said += " " + lang.T("%s unfolds it.", key)
	}
	return tea.Batch(c.persist(), wm.Notify(said, wm.Info))
}

// Follows the paste unfolded into the prompt across the edits since it was last looked at, alpha's: text put in at the cursor inside it or
// at its very end joins it, other edits move it or end it
func (c *Composer) followUnfolded() {
	if c.unfolded == nil {
		return
	}
	value := c.ta.Value()
	if value == c.unfoldedAt {
		return
	}
	prev, next, span := []rune(c.unfoldedAt), []rune(value), *c.unfolded
	c.unfoldedAt = value
	grown := len(next) - len(prev)
	if at := c.snap().cursor - grown; grown > 0 && at > span.start && at <= min(span.end, len(prev)) && slices.Equal(next[:at], prev[:at]) &&
		slices.Equal(next[at+grown:], prev[at:]) {
		c.unfolded = &foldSpan{start: span.start, end: span.end + grown}
		return
	}
	c.unfolded = shiftSpan(prev, next, span)
}

// Spans of the labels the prompt edits as one unit, in order: the chips of pastes and the labels of images
func (c *Composer) labelSpans(value string) []foldSpan {
	var found [][2]int
	for _, chip := range c.folded {
		for from := 0; ; {
			k := strings.Index(value[from:], chip.Label)
			if k < 0 {
				break
			}
			found = append(found, [2]int{from + k, from + k + len(chip.Label)})
			from += k + len(chip.Label)
		}
	}
	for _, span := range imageLabel.FindAllStringIndex(value, -1) {
		found = append(found, [2]int{span[0], span[1]})
	}
	slices.SortFunc(found, func(a, b [2]int) int { return a[0] - b[0] })
	var out []foldSpan
	end := -1
	for _, span := range found {
		if span[0] < end {
			continue
		}
		end = span[1]
		out = append(out, foldSpan{start: utf8.RuneCountInString(value[:span[0]]), end: utf8.RuneCountInString(value[:span[1]])})
	}
	return out
}

// Moves over or deletes a label as one whole, a chip of a paste or the label of an image: backspace at its end or inside it deletes it, as
// delete does at its start, and an arrow beside it crosses it. false for any other key, a selection, or a cursor beside no label
func (c *Composer) atomic(id string) (tea.Cmd, bool) {
	switch id {
	case "text.delete.back", "text.delete.forward", "text.left", "text.right":
	default:
		return nil, false
	}
	if c.ta.HasSelection() {
		return nil, false
	}
	now := c.snap()
	for _, span := range c.labelSpans(now.value) {
		before := now.cursor > span.start && now.cursor <= span.end
		after := now.cursor >= span.start && now.cursor < span.end
		switch {
		case id == "text.delete.back" && before, id == "text.delete.forward" && after:
			runes := []rune(now.value)
			c.restore(composerSnap{value: string(runes[:span.start]) + string(runes[span.end:]), cursor: span.start})
			c.tracked(now)
			c.follow()
			return c.persist(), true
		case id == "text.left" && before:
			c.restore(composerSnap{value: now.value, cursor: span.start})
			return nil, true
		case id == "text.right" && after:
			c.restore(composerSnap{value: now.value, cursor: span.end})
			return nil, true
		}
	}
	return nil, false
}

// Paste key on the prompt: a paste unfolded into it folds back into a chip of the text it holds now. Otherwise the chip at the cursor, or
// the last one of the prompt, unfolds into its text to read and edit, each as one edit undo takes back. False when the prompt holds
// neither, for the owner to do what the key does then
func (c *Composer) TogglePaste() (tea.Cmd, bool) {
	if c.search != nil {
		return nil, false
	}
	if c.followUnfolded(); c.unfolded != nil {
		return c.refold(), true
	}
	now := c.snap()
	var spans []foldSpan
	var chips []Chip
	runes := []rune(now.value)
	for _, span := range c.labelSpans(now.value) {
		label := string(runes[span.start:span.end])
		if at := slices.IndexFunc(c.folded, func(chip Chip) bool { return chip.Label == label }); at >= 0 {
			spans, chips = append(spans, span), append(chips, c.folded[at])
		}
	}
	if len(spans) == 0 {
		return nil, false
	}
	pick := len(spans) - 1
	for i, span := range spans {
		if now.cursor >= span.start && now.cursor <= span.end {
			pick = i
			break
		}
	}
	span, text := spans[pick], chips[pick].Text
	// The input holds 10,000 lines and cuts what goes past them, so a paste too long for it stays folded and loses nothing
	if lines := strings.Count(now.value, "\n") + strings.Count(text, "\n") + 1; lines > maxUnfolded {
		pasted := strings.Count(text, "\n") + 1
		return wm.Notify(lang.N(pasted,
			"The %s pasted line exceeds the editor limit and stays collapsed. The full text will be sent.",
			"The %s pasted lines exceed the editor limit and stay collapsed. The full text will be sent.",
			lang.Window().Number(pasted)), wm.Info), true
	}
	end := span.start + utf8.RuneCountInString(text)
	c.restore(composerSnap{value: string(runes[:span.start]) + text + string(runes[span.end:]), cursor: end})
	c.tracked(now)
	c.follow()
	c.unfolded, c.unfoldedAt = &foldSpan{start: span.start, end: end}, c.ta.Value()
	return c.persist(), true
}

// Folds the paste unfolded into the prompt back into a chip of the text it holds now. A paste a label landed in stays text, as its chip
// would carry that label in place of what it stands for
func (c *Composer) refold() tea.Cmd {
	span := c.unfolded
	c.unfolded = nil
	now := c.snap()
	runes := []rune(now.value)
	if span.start < 0 || span.end > len(runes) || span.end <= span.start {
		return nil
	}
	for _, label := range c.labelSpans(now.value) {
		if label.start < span.end && label.end > span.start {
			return wm.Notify(lang.T("Text containing a label cannot be collapsed."), wm.Info)
		}
	}
	label := c.chip(string(runes[span.start:span.end]))
	c.restore(composerSnap{value: string(runes[:span.start]) + label + string(runes[span.end:]),
		cursor: span.start + utf8.RuneCountInString(label)})
	c.tracked(now)
	c.follow()
	return c.persist()
}

// What the prompt says of the pastes it holds folded: how many and their lines, empty for none
func (c *Composer) foldStatus() string {
	chips := c.pastesIn(c.ta.Value())
	if len(chips) == 0 {
		return ""
	}
	lines := 0
	for _, chip := range chips {
		lines += strings.Count(chip.Text, "\n") + 1
	}
	number := lang.Window().Number
	pastes := lang.N(len(chips), "%s paste folded", "%s pastes folded", number(len(chips)))
	return lang.T("%[1]s, %[2]s", pastes, lang.N(lines, "%s line", "%s lines", number(lines)))
}
