package cards

import (
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/pkg/pasted"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

const (
	// Kind of a chip that stands for pasted text
	PasteChip = "paste"
	// Limits on the paste chips the prompt keeps, the same as alpha: the count of chips and the bytes of text across them. The newest
	// chip is always kept
	maxChips     = 32
	maxChipBytes = 4 << 20
	// Line limit for the prompt with a paste unfolded into it, kept below the 10,000 lines where the text input cuts off
	maxUnfolded = 9000
)

// expanded returns the line to send, with its paste chips expanded, and the line as typed when the two differ. The second value is
// empty when they match.
func expanded(text string, chips []Chip) (string, string) {
	var pastes []pasted.Folded
	for _, chip := range chips {
		if chip.Kind == PasteChip && chip.Label != "" {
			pastes = append(pastes, pasted.Folded{Label: chip.Label, Text: chip.Text})
		}
	}
	sent := pasted.Expand(text, pastes)
	if sent == text {
		return text, ""
	}
	return sent, text
}

// Rune span in the prompt that a label or an unfolded paste covers
type foldSpan struct {
	start, end int
}

// shiftSpan moves a span across one prompt edit from prev to next, the way alpha does. Typing inside the span or right at its end grows
// the span, and typing before it moves it. It returns nil when the edit covers the whole span or leaves it empty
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

// foldBounds returns the line and character counts at which a paste folds, taken from the kit settings. A count with no valid setting
// keeps alpha's default
func (c *Composer) foldBounds() (int, int) {
	lines, chars := pasted.DefaultFoldLines, pasted.DefaultFoldCharacters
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

// chip keeps a chip for text among the prompt chips and returns its label. It reuses the chip with the same text when there is one. A new
// chip gets a label that no chip with other text uses. The oldest chips past alpha's limits are then dropped
func (c *Composer) chip(text string) string {
	for n := 0; ; n++ {
		if n == 1 {
			continue
		}
		label := pasted.Label(text, n)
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

// trimChips drops chips until the prompt keeps no more than maxChips chips and maxChipBytes bytes of their text. It first drops the
// oldest chip with a label missing from the prompt text, and otherwise the oldest chip. The newest chip is never dropped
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

// pastesIn returns the paste chips with a label that appears in text
func (c *Composer) pastesIn(text string) []Chip {
	var out []Chip
	for _, chip := range c.folded {
		if strings.Contains(text, chip.Label) {
			out = append(out, chip)
		}
	}
	return out
}

// retake adds the paste chips that come with an entry put back into the prompt. Each replaces any chip with the same label, so each
// label in the entry still stands for the paste it had in that entry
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

// Whether a paste folds into a chip at the cursor: it is long enough by the settings, and the cursor is not inside a paste unfolded into
// the prompt, which the new paste joins instead
func (c *Composer) folds(content string) bool {
	lines, chars := c.foldBounds()
	if !pasted.Folds(pasted.Clean(content), lines, chars) {
		return false
	}
	if c.followUnfolded(); c.unfolded != nil {
		if at := c.snap().cursor; at > c.unfolded.start && at <= c.unfolded.end {
			return false
		}
	}
	return true
}

// foldAt puts the chip for a paste at the cursor with a space after it, the way alpha does. The prompt from before the paste is recorded,
// so undo takes the paste back in one edit
func (c *Composer) foldAt(content string, before composerSnap) tea.Cmd {
	text := pasted.Clean(content)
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

// followUnfolded tracks the paste unfolded into the prompt across the edits made since the last look, the way alpha does. Text typed at
// the cursor inside the paste or right at its end becomes part of it, and other edits move it or end it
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

// labelSpans returns, in order, the spans of paste chip labels and image labels in value. The prompt edits each label as one unit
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

// atomic moves over or deletes a paste chip label or an image label as one unit. Backspace at the end of a label or inside it deletes
// the label, and so does delete at its start or inside it. An arrow key next to a label jumps across it. It returns false for other
// keys, while text is selected, and when the cursor is next to no label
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

// TogglePaste handles the paste key on the prompt. A paste unfolded into the prompt folds back into a chip for the text it now contains.
// When no paste is unfolded, the chip at the cursor, or the last chip in the prompt, unfolds into its text so it can be read and edited.
// Undo takes back either change in one step. It returns false while a search is open, or when the prompt has no chip and no unfolded paste, so the owner
// can do what the key does then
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
		count := strings.Count(text, "\n") + 1
		return wm.Notify(lang.N(count,
			"The %s pasted line exceeds the editor limit and stays collapsed. The full text will be sent.",
			"The %s pasted lines exceed the editor limit and stay collapsed. The full text will be sent.",
			lang.Window().Number(count)), wm.Info), true
	}
	end := span.start + utf8.RuneCountInString(text)
	c.restore(composerSnap{value: string(runes[:span.start]) + text + string(runes[span.end:]), cursor: end})
	c.tracked(now)
	c.follow()
	c.unfolded, c.unfoldedAt = &foldSpan{start: span.start, end: end}, c.ta.Value()
	return c.persist(), true
}

// refold folds the paste unfolded into the prompt back into a chip for the text it now contains. A paste that overlaps a label stays
// text, because its chip would carry that label instead of the text behind it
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

// foldStatus says how many folded pastes the prompt has and how many lines they cover, or returns an empty string when there are none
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
