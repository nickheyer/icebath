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
	// PasteChip is the chip kind for collapsed pasted text.
	PasteChip = "paste"
	// Limits on retained paste chips (count and total bytes); the newest chip is always preserved.
	maxChips     = 32
	maxChipBytes = 4 << 20
	// Line limit for unfolded pastes, kept below the text area's 10,000-line truncation limit.
	maxUnfolded = 9000
)

// expanded returns the message with paste chips expanded, plus the display text with labels if it differs.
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

// foldSpan tracks rune offsets [start, end) of a chip label or unfolded paste.
type foldSpan struct {
	start, end int
}

// shiftSpan adjusts span across an edit from prev to next, returning nil if deleted or overwritten.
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

// foldBounds returns line and character collapse thresholds from kit settings or defaults.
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

// chip stores text as a paste chip and returns its unique label, evicting oldest excess chips.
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

// trimChips drops excess chips beyond maxChips or maxChipBytes, preferring unreferenced chips before older ones.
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

// pastesIn returns paste chips whose labels appear in text.
func (c *Composer) pastesIn(text string) []Chip {
	var out []Chip
	for _, chip := range c.folded {
		if strings.Contains(text, chip.Label) {
			out = append(out, chip)
		}
	}
	return out
}

// retake merges paste chips from a recalled entry, replacing existing chips with matching labels.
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

// foldKey returns the shortcut string for toggling paste folding, or empty if unbound.
func (c *Composer) foldKey() string {
	if key := c.keys.Display("composer.fold"); key != "" {
		return key
	}
	return c.keys.Sequence(keys.LeaderID + ".composer.fold")
}

// folds reports whether content meets collapse thresholds and the cursor is not inside an unfolded paste.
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

// foldAt inserts a paste chip at the cursor as a single undoable edit and notifies the user.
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

// followUnfolded updates the unfolded paste span across prompt edits.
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

// labelSpans returns sorted, non-overlapping rune spans of paste and image labels in value.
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
	for _, span := range imageLabel().FindAllStringIndex(value, -1) {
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

// atomic moves across or deletes a paste or image label as a single unit, returning false if unhandled.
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

// TogglePaste unfolds a selected or trailing paste chip, or collapses an unfolded paste back into a chip.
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
	// Keep pastes exceeding the text area's 10,000-line limit collapsed to prevent truncation.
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

// refold collapses the unfolded paste back into a chip unless it overlaps an existing label.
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

// foldStatus returns a status summary of folded paste chips and total collapsed lines.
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
