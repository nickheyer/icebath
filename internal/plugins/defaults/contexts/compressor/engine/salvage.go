package engine

import (
	"strings"
	"unicode"

	"github.com/lotekrelay/icebath/v2/internal/contexts"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const (
	// Number of recent tool outputs preserved and max character length for retained summaries during salvage.
	salvageKeepTools  = 2
	salvageSummaryMax = 8_000
)

// Salvage shrinks candidate toward budget by clearing older tool results, truncating oversized summaries, and stripping old reasoning carriers.
func (c *compressor) Salvage(original, candidate []*sessionsv1.Message, budget int) []*sessionsv1.Message {
	if len(candidate) == 0 || len(original) == 0 || budget <= 0 {
		return nil
	}
	out := make([]*sessionsv1.Message, len(candidate))
	copy(out, candidate)
	var toolsAt []int
	for i, m := range out {
		if isTool(m) {
			toolsAt = append(toolsAt, i)
		}
	}
	keep := map[int]bool{}
	for _, i := range toolsAt[max(len(toolsAt)-salvageKeepTools, 0):] {
		keep[i] = true
	}
	lastUser := -1
	for i, m := range out {
		if isUser(m) {
			lastUser = i
		}
	}
	for i, m := range out {
		text := contexts.Text(m)
		if isTool(m) && !keep[i] && len([]rune(text)) > pruneMinChars {
			out[i] = contexts.Rewritten(m, prunedPlaceholder)
			continue
		}
		if len([]rune(text)) > salvageSummaryMax && summaryLike(m, text) {
			out[i] = contexts.Rewritten(m, elideKeepingRule(text, salvageSummaryMax)+"\n\n"+contexts.EndMarker)
			continue
		}
		if i < lastUser && isAssistant(m) && len(m.GetCarriers()) > 0 {
			stripped := contexts.Copy(m)
			stripped.Carriers = nil
			out[i] = stripped
		}
	}
	return out
}

// summaryLike reports whether m appears to be a prior compaction summary message.
func summaryLike(m *sessionsv1.Message, text string) bool {
	if !strings.HasSuffix(strings.TrimRightFunc(text, unicode.IsSpace), contexts.EndMarker) || strings.HasPrefix(text, contexts.PriorHeader) || isTool(m) ||
		(isUser(m) || isAssistant(m)) && !m.GetSummary() {
		return false
	}
	head := strs.Head(text, 280)
	return m.GetSummary() || strings.Contains(head, "CONTEXT COMPACTION") || strings.Contains(head, "Conversation Summary")
}
