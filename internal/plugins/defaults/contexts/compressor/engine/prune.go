package engine

import (
	"bytes"
	"cmp"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/contexts"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/tools"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const (
	// Placeholder replacing cleared old tool outputs.
	prunedPlaceholder = "[Old tool output cleared to save context space]"
	// Placeholders replacing stripped tool and user images.
	screenshotPlaceholder = "[screenshot removed to save context]"
	attachedPlaceholder   = "[Attached image stripped after compression]"
	// Minimum rune length for a tool result to be eligible for pruning.
	pruneMinChars = 200
	// Number of recent image-bearing tool results to preserve.
	keepToolImages = 3
	// Minimum trailing messages never pruned under pressure.
	pressureKeep = 3
	// Trailing message window within which loaded skill content is preserved.
	skillRecentWindow = 10
	// Maximum skill reload markers preserved in a summary.
	maxSkillMarkers = 20
	// Lean tail preserves the latest 6 tool rounds intact and demotes older results >= leanDemoteChars.
	leanKeepRounds   = 6
	leanDemoteChars  = 1_500
	prunedSkillsHead = "## Pruned Skills"
	skillSafetyHead  = "## Skill Safety Rule"
	skillSafetyRule  = skillSafetyHead + "\n" +
		"A skill that shows only a `[SKILL_PRUNED]` note lost its content in context compression and is inaccessible. " +
		"Reload it with skill_view(name='...') before acting on anything that depends on it. After reloading, ignore any " +
		"remaining `[SKILL_PRUNED]` markers for that same skill; they are historical artifacts of earlier compactions."
	skillSafetySuffix = "\n\n" + skillSafetyRule
)

var (
	demotedLine  = regexp.MustCompile(`^\[[^\s\]]* output demoted at compaction: [\d,]+ chars preserved in session history\.`)
	invokedSkill = regexp.MustCompile(`^\[IMPORTANT: The user has invoked the "([^"]*)"`)
	bundleSkills = regexp.MustCompile(`(?m)^Skills loaded: (.+)$`)
	autoSkill    = regexp.MustCompile(`\[IMPORTANT: The "([^"]*)" skill is auto-loaded`)
)

// loadedSkills extracts skill names loaded by a user message (invoked, bundle, or auto-loaded).
func loadedSkills(text string) []string {
	if strings.HasPrefix(text, `[IMPORTANT: The "`) {
		var out []string
		for _, m := range autoSkill.FindAllStringSubmatch(text, -1) {
			out = append(out, m[1])
		}
		return out
	}
	header, _, _ := strings.Cut(text, "\n")
	if strings.Contains(header, " skill bundle,") {
		m := bundleSkills.FindStringSubmatch(text)
		if m == nil {
			return nil
		}
		var out []string
		for _, name := range strings.Split(m[1], ",") {
			if name = strings.TrimSpace(name); name != "" {
				out = append(out, name)
			}
		}
		return out
	}
	if m := invokedSkill.FindStringSubmatch(text); m != nil && m[1] != "" && strings.HasSuffix(header, "The full skill content is loaded below.]") {
		return []string{m[1]}
	}
	return nil
}

// typed returns user text with loaded skill payloads replaced by their command invocation.
func typed(text string) string {
	if len(loadedSkills(text)) > 0 {
		described, _ := sessions.DescribeSkill(text, " ")
		return described
	}
	return text
}

// demoted reports whether text is a lean-tail demotion marker.
func demoted(text string) bool {
	return utf8.RuneCountInString(text) < 1_000 && demotedLine.MatchString(text)
}

// summaryLine reports whether text is already a short one-line tool summary or demotion marker.
func summaryLine(text string) bool {
	s := strings.ReplaceAll(text, skillSafetySuffix, "")
	return strings.HasPrefix(s, "[") && (strings.Contains(s, " chars)") || strings.Contains(s, " chars result)")) && utf8.RuneCountInString(s) < 400 ||
		demoted(s)
}

// demotable reports whether content is eligible for pruning (exceeds minChars and is not already a placeholder, summary, or archive pointer).
func demotable(content string, minChars int) bool {
	return utf8.RuneCountInString(content) > minChars && content != prunedPlaceholder && !strings.HasPrefix(content, "[Duplicate tool output") &&
		!strings.HasPrefix(content, "[screenshot removed") && !summaryLine(content) && !tools.ArchivePointer(content)
}

// envelopeTools wraps tool output inside JSON fields rather than plain text.
var envelopeTools = []string{"terminal", "execute_code"}

// outputText extracts human-readable output fields from JSON envelope tool results for line counting.
func outputText(name, content string) string {
	if !slices.Contains(envelopeTools, name) || !strings.HasPrefix(strings.TrimLeftFunc(content, unicode.IsSpace), "{") {
		return content
	}
	var payload map[string]any
	if json.Unmarshal([]byte(content), &payload) != nil || payload == nil {
		return content
	}
	var parts []string
	for _, key := range []string{"output", "stdout", "result", "text"} {
		if part, ok := payload[key].(string); ok {
			parts = append(parts, part)
		}
	}
	if len(parts) == 0 {
		return content
	}
	return strings.Join(parts, "\n")
}

// splitLines splits text across Unicode line boundaries matching Python's str.splitlines behavior.
func splitLines(text string) []string {
	var lines []string
	start := 0
	for i := 0; i < len(text); {
		r, size := utf8.DecodeRuneInString(text[i:])
		switch r {
		case '\n', '\v', '\f', '\x1c', '\x1d', '\x1e', '\u0085', 0x2028, 0x2029:
			lines = append(lines, text[start:i])
			start = i + size
		case '\r':
			lines = append(lines, text[start:i])
			if strings.HasPrefix(text[i+size:], "\n") {
				size++
			}
			start = i + size
		}
		i += size
	}
	if start < len(text) {
		lines = append(lines, text[start:])
	}
	return lines
}

// oneLine joins all lines of text with single spaces.
func oneLine(text string) string {
	return strings.Join(splitLines(text), " ")
}

// unreadExcerptChars is the head/tail character budget retained when demoting an unread tool result.
const unreadExcerptChars = 600

// unreadExcerpt preserves a summary plus head/tail excerpts of an unread tool output when it exceeds 2*unreadExcerptChars.
func unreadExcerpt(summary, name, content string) string {
	output := outputText(name, content)
	if utf8.RuneCountInString(output) <= unreadExcerptChars*2 {
		return summary
	}
	return fmt.Sprintf("%s: the full output was demoted unread; its first %s and last %s chars follow. Re-read the rest from the source "+
		"(or page it with a narrower command) rather than re-running this call.\n--- begin excerpt ---\n%s\n--- end of head / start of tail "+
		"---\n%s\n--- end excerpt ---", summary, strs.Thousands(unreadExcerptChars), strs.Thousands(unreadExcerptChars),
		strs.Head(output, unreadExcerptChars), strs.Tail(output, unreadExcerptChars))
}

// orderedArguments parses a JSON object into ordered key/value pairs (last value wins on duplicate keys).
func orderedArguments(raw string) [][2]string {
	decoder := json.NewDecoder(strings.NewReader(raw))
	if open, err := decoder.Token(); err != nil || open != json.Delim('{') {
		return nil
	}
	var out [][2]string
	at := map[string]int{}
	for decoder.More() {
		token, err := decoder.Token()
		key, ok := token.(string)
		if err != nil || !ok {
			return nil
		}
		var value json.RawMessage
		if decoder.Decode(&value) != nil {
			return nil
		}
		text := string(value)
		var s string
		if json.Unmarshal(value, &s) == nil {
			text = s
		} else if compact := new(bytes.Buffer); json.Compact(compact, value) == nil {
			text = compact.String()
		}
		if i, seen := at[key]; seen {
			out[i][1] = text
			continue
		}
		at[key] = len(out)
		out = append(out, [2]string{key, text})
	}
	return out
}

// shownArguments formats up to 120 runes of key=value previews for generic tool summaries.
func shownArguments(raw string) string {
	var out strings.Builder
	for _, arg := range orderedArguments(raw) {
		out.WriteString(" " + arg[0] + "=" + strs.Head(oneLine(arg[1]), 40))
		if utf8.RuneCountInString(out.String()) >= 120 {
			return strs.Head(out.String(), 120)
		}
	}
	return out.String()
}

// argumentsOf decodes raw JSON arguments into a map, returning an empty map on invalid input.
func argumentsOf(raw string) map[string]any {
	var args map[string]any
	if json.Unmarshal([]byte(raw), &args) != nil || args == nil {
		return map[string]any{}
	}
	return args
}

// skillViewFailed reports whether a skill_view tool output represents an error rather than a loaded skill.
func skillViewFailed(content string) bool {
	head, _, _ := strings.Cut(content, " (")
	return tools.SummaryFailure(content) != "" || strings.HasPrefix(content, "[skill_view] ") && strings.Contains(head, " FAILED")
}

// refusedSummary formats a compact summary for approval-pending or guard-blocked tool calls.
func refusedSummary(name string, args map[string]any, content string) (string, bool) {
	var payload map[string]any
	_ = json.Unmarshal([]byte(content), &payload)
	status := payload["status"]
	failure, _ := payload["error"].(string)
	if failure == "" && strings.HasPrefix(strings.TrimLeftFunc(content, unicode.IsSpace), "BLOCKED") {
		failure = strings.TrimSpace(content)
	}
	var outcome string
	switch {
	case status == "pending_approval":
		outcome = "awaiting the user's approval, not run"
	case failure != "" && (status == "blocked" || strings.HasPrefix(strings.TrimLeftFunc(failure, unicode.IsSpace), "BLOCKED")):
		outcome = "BLOCKED, not run"
		if strings.Contains(failure, "NOT consented") {
			outcome += "; the user did NOT consent, do not retry or reach the same outcome another way"
		}
	default:
		return "", false
	}
	target := tools.SummaryText(args, "command", "")
	if target == "" {
		target = tools.SummaryText(args, "path", "")
	}
	if target != "" {
		target = " `" + tools.SummaryClip(target, 60, 57) + "`"
	}
	line := "[" + name + "]" + target + " " + outcome
	return strs.Head(line, pruneMinChars-1), true
}

// line formats a one-line summary for a tool call and result, preferring custom tool summary formatters.
func (c *compressor) line(name, rawArgs, content string) string {
	var own func(tool string, args map[string]any, content string, length, lines int) (string, bool)
	if c.env != nil {
		own = c.env.Summary
	}
	return describe(name, rawArgs, content, own)
}

// describe builds a one-line summary for a tool invocation using refusedSummary, own, or a generic fallback.
func describe(name, rawArgs, content string, own func(tool string, args map[string]any, content string, length, lines int) (string,
	bool)) string {
	args := argumentsOf(rawArgs)
	if refused, ok := refusedSummary(name, args, content); ok {
		return refused
	}
	length, lines := utf8.RuneCountInString(content), 0
	if output := outputText(name, content); strings.TrimSpace(output) != "" {
		lines = strings.Count(output, "\n") + 1
	}
	if own != nil {
		if line, ok := own(name, args, content, length, lines); ok {
			return line
		}
	}
	return "[" + name + "]" + shownArguments(rawArgs) + " (" + strs.Thousands(length) + " chars result)" + tools.SummaryFailure(content)
}

// callsByID indexes assistant tool calls by call ID.
func callsByID(messages []*sessionsv1.Message) map[string]*sessionsv1.ToolCall {
	out := map[string]*sessionsv1.ToolCall{}
	for _, m := range messages {
		if isAssistant(m) {
			for _, call := range m.GetToolCalls() {
				out[call.GetId()] = call
			}
		}
	}
	return out
}

// skillViews maps skill_view call IDs to the requested skill name.
func skillViews(messages []*sessionsv1.Message) map[string]string {
	out := map[string]string{}
	for _, m := range messages {
		for _, call := range m.GetToolCalls() {
			if call.GetName() != "skill_view" {
				continue
			}
			if name := tools.SummaryText(argumentsOf(call.GetArguments()), "name", ""); name != "" {
				out[call.GetId()] = name
			}
		}
	}
	return out
}

// ghostedSkills collects unique skill names previously loaded in messages so reload markers survive compaction.
func ghostedSkills(messages []*sessionsv1.Message) []string {
	views := skillViews(messages)
	var names []string
	for _, m := range messages {
		body := contexts.Text(m)
		names = append(names, contexts.PrunedSkills(body)...)
		switch {
		case isUser(m):
			names = append(names, loadedSkills(body)...)
		case isTool(m) && !skillViewFailed(body) && !demoted(body):
			names = append(names, views[m.GetToolCallId()])
		}
	}
	var out []string
	for _, name := range names {
		if name != "" && !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	return out
}

// withSkillMarkers appends a masked Pruned Skills section listing any missing skill reload markers.
func withSkillMarkers(profile, summary string, names []string) string {
	var missing []string
	for _, name := range names {
		if marker := contexts.SkillPrunedMarker(name); !strings.Contains(summary, marker) {
			missing = append(missing, marker)
		}
	}
	if len(missing) == 0 {
		return summary
	}
	return summary + masked(profile, "\n\n"+prunedSkillsHead+"\n"+strings.Join(missing, "\n"))
}

// protectedSkills returns lowercase names of skills loaded near the tail or mentioned in recent tail user messages.
func protectedSkills(messages []*sessionsv1.Message, boundary int) map[string]bool {
	out := map[string]bool{}
	if len(messages) == 0 {
		return out
	}
	recent := max(0, len(messages)-skillRecentWindow)
	tail := max(0, boundary)
	var said []string
	for _, m := range messages[min(tail, len(messages)):] {
		if isUser(m) && contexts.Text(m) != "" {
			said = append(said, strings.ToLower(contexts.Text(m)))
		}
	}
	for i, m := range messages {
		for _, call := range m.GetToolCalls() {
			if call.GetName() != "skill_view" {
				continue
			}
			name := strings.ToLower(tools.SummaryText(argumentsOf(call.GetArguments()), "name", ""))
			if name == "" {
				continue
			}
			if i >= min(recent, tail) || slices.ContainsFunc(said, func(t string) bool { return strings.Contains(t, name) }) {
				out[name] = true
			}
		}
	}
	return out
}

// stripToolImages removes media attachments from a tool message, appending screenshotPlaceholder.
func stripToolImages(m *sessionsv1.Message) *sessionsv1.Message {
	if !isTool(m) || len(m.GetMedia()) == 0 {
		return nil
	}
	out := contexts.Rewritten(m, strings.TrimSpace(contexts.Text(m)+"\n"+screenshotPlaceholder))
	out.Media = nil
	return out
}

// callOf returns the tool name and raw arguments for a tool result message.
func callOf(m *sessionsv1.Message, byID map[string]*sessionsv1.ToolCall) (string, string) {
	if call := byID[m.GetToolCallId()]; call != nil {
		return call.GetName(), call.GetArguments()
	}
	return "unknown", ""
}

// protectedSkill reports whether a tool result belongs to a protected skill_view invocation.
func protectedSkill(name, args string, protected map[string]bool) bool {
	return len(protected) > 0 && name == "skill_view" && protected[strings.ToLower(tools.SummaryText(argumentsOf(args), "name", ""))]
}

// demote replaces messages[i] with a one-line summary or strips its images if eligible, returning true if modified.
func (c *compressor) demote(messages []*sessionsv1.Message, i int, byID map[string]*sessionsv1.ToolCall, minChars int, protected map[string]bool) bool {
	m := messages[i]
	if !isTool(m) {
		return false
	}
	if len(m.GetMedia()) > 0 {
		if stripped := stripToolImages(m); stripped != nil {
			messages[i] = stripped
			return true
		}
		return false
	}
	content := contexts.Text(m)
	if !demotable(content, minChars) {
		return false
	}
	name, args := callOf(m, byID)
	if protectedSkill(name, args, protected) {
		return false
	}
	messages[i] = contexts.Rewritten(m, c.line(name, args, content))
	return true
}

// demoteUnread shrinks an unread tool result using head/tail excerpts once, falling back to demote if an excerpt is not shorter.
func (c *compressor) demoteUnread(messages []*sessionsv1.Message, i int, byID map[string]*sessionsv1.ToolCall, minChars int,
	protected map[string]bool) bool {
	m := messages[i]
	if m.GetUnreadExcerpt() {
		return false
	}
	content := contexts.Text(m)
	name, args := callOf(m, byID)
	if isTool(m) && len(m.GetMedia()) == 0 && demotable(content, minChars) && !protectedSkill(name, args, protected) {
		if excerpt := unreadExcerpt(c.line(name, args, content), name, content); utf8.RuneCountInString(excerpt) < utf8.RuneCountInString(content) {
			out := contexts.Rewritten(m, excerpt)
			out.UnreadExcerpt = true
			messages[i] = out
			return true
		}
	}
	return c.demote(messages, i, byID, minChars, protected)
}

// dedupeResults replaces older duplicate tool outputs with a short reference note and returns the count changed.
func dedupeResults(messages []*sessionsv1.Message) int {
	pruned, seen := 0, map[string]bool{}
	for i := len(messages) - 1; i >= 0; i-- {
		m := messages[i]
		content := contexts.Text(m)
		if !isTool(m) || utf8.RuneCountInString(content) < pruneMinChars {
			continue
		}
		sum := md5.Sum([]byte(content))
		key := hex.EncodeToString(sum[:])[:12]
		if seen[key] {
			messages[i] = contexts.Rewritten(m, "[Duplicate tool output: same content as a more recent call]")
			pruned++
		}
		seen[key] = true
	}
	return pruned
}

// retireImages strips media from older tool results beyond keepToolImages (excluding sparedStart..sparedEnd).
func retireImages(messages []*sessionsv1.Message, keep, sparedStart, sparedEnd int) int {
	seen, pruned := 0, 0
	for i := len(messages) - 1; i >= 0; i-- {
		m := messages[i]
		if !isTool(m) || len(m.GetMedia()) == 0 {
			continue
		}
		seen++
		if seen <= max(keep, 0) || i >= sparedStart && i < sparedEnd {
			continue
		}
		if stripped := stripToolImages(m); stripped != nil {
			messages[i] = stripped
			pruned++
		}
	}
	return pruned
}

// pruneBoundary computes the start index of the protected tail for pruning.
func (c *compressor) pruneBoundary(messages []*sessionsv1.Message, keepCount, keepTokens int) int {
	if keepTokens <= 0 {
		return len(messages) - keepCount
	}
	floor := min(keepCount, len(messages), maxTailFloor)
	boundary, _ := walk(messages, 0, keepTokens, floor, true, c.pricer(messages))
	return min(boundary, len(messages)-floor)
}

// pendingRound returns the [start, end) slice of trailing tool results awaiting a model response before any steer messages.
func pendingRound(messages []*sessionsv1.Message) (int, int) {
	end := len(messages)
	for end > 0 && messages[end-1].GetDisplay() == "steer" {
		end--
	}
	start := end
	for start > 0 && isTool(messages[start-1]) {
		start--
	}
	return start, end
}

// sparedRound returns the pending tool round plus its calling assistant message if it fits within tailMaxContextFraction.
func (c *compressor) sparedRound(messages []*sessionsv1.Message) (int, int) {
	start, end := pendingRound(messages)
	if end > start && start > 0 && calls(messages[start-1]) {
		start--
	}
	share := int(float64(inputWindow(c.window, c.reserve)) * tailMaxContextFraction)
	total, image := 0, c.imageTokens()
	for i := start; i < end; i++ {
		total += c.budgetTokens(messages[i], true, image)
	}
	if total <= share {
		return start, end
	}
	return 0, 0
}

// pressureDemote shrinks protected-tail tool outputs when the tail exceeds its soft ceiling, sparing recent messages and the pending round.
func (c *compressor) pressureDemote(messages []*sessionsv1.Message, boundary, keepTokens int, byID map[string]*sessionsv1.ToolCall, minChars, sparedStart,
	sparedEnd int) int {
	soft := c.softCeiling(keepTokens)
	end := len(messages) - min(pressureKeep, len(messages))
	start, image := max(0, boundary), c.imageTokens()
	region := func() int {
		total := 0
		for i := start; i < len(messages); i++ {
			total += c.budgetTokens(messages[i], true, image)
		}
		return total
	}
	spared := func(i int) bool { return i >= sparedStart && i < sparedEnd }
	// Keep head/tail excerpts when demoting unread tool outputs.
	unreadStart, unreadEnd := pendingRound(messages)
	demoted := 0
	shrink := func(i int) {
		if spared(i) {
			return
		}
		if i >= unreadStart && i < unreadEnd {
			if c.demoteUnread(messages, i, byID, minChars, nil) {
				demoted++
			}
		} else if c.demote(messages, i, byID, minChars, nil) {
			demoted++
		}
	}
	if end <= boundary || region() <= soft {
		return 0
	}
	for i := start; i < end; i++ {
		shrink(i)
		if region() <= soft {
			break
		}
	}
	if region() > soft {
		last := -1
		for i := len(messages) - 1; i >= 0; i-- {
			if isTool(messages[i]) {
				last = i
				break
			}
		}
		for i := start; i < len(messages); i++ {
			if i != last {
				shrink(i)
			}
		}
		if last >= 0 && last >= boundary && region() > soft {
			shrink(last)
		}
	}
	if demoted > 0 {
		log.Info().Msgf("Pre-compression pressure demotion: reclaimed protected-tail tool output (%s; protected region now ~%s tokens, "+
			"soft ceiling %s)", strs.Count(demoted, "change"), strs.Thousands(region()), strs.Thousands(soft))
	}
	return demoted
}

// pruneResults returns a copy of messages with old/duplicate tool outputs, old images, and oversized tail outputs pruned, plus change count.
func (c *compressor) pruneResults(messages []*sessionsv1.Message, keepCount, keepTokens, minChars int) ([]*sessionsv1.Message, int) {
	if len(messages) == 0 {
		return messages, 0
	}
	result := slices.Clone(messages)
	byID := callsByID(result)
	boundary := c.pruneBoundary(result, keepCount, keepTokens)
	sparedStart, sparedEnd := c.sparedRound(result)
	if sparedEnd > sparedStart {
		boundary = min(boundary, sparedStart)
	}
	pruned := dedupeResults(result)
	protected := protectedSkills(result, boundary)
	// Use excerpt demotion for any unread results that fall before boundary.
	unreadStart, unreadEnd := pendingRound(result)
	for i := 0; i < max(0, boundary); i++ {
		demote := c.demote
		if i >= unreadStart && i < unreadEnd {
			demote = c.demoteUnread
		}
		if demote(result, i, byID, minChars, protected) {
			pruned++
		}
	}
	pruned += retireImages(result, keepToolImages, sparedStart, sparedEnd)
	if keepTokens > 0 {
		pruned += c.pressureDemote(result, boundary, keepTokens, byID, minChars, sparedStart, sparedEnd)
	}
	return result, pruned
}

// recoveryLine formats a lean-tail demotion marker pointing to session_search.
func recoveryLine(name string, length int, session string) string {
	hint := ""
	if session != "" {
		hint = " Recover with session_search(query=..., session_id='" + session + "')"
	}
	return "[" + cmp.Or(name, "tool") + " output demoted at compaction: " + strs.Thousands(length) + " chars preserved in session history." + hint + "]"
}

// demoteStaleTail replaces tail tool outputs older than leanKeepRounds with recoveryLine markers and returns the count modified.
func demoteStaleTail(messages []*sessionsv1.Message, tailStart int, session string) ([]*sessionsv1.Message, int) {
	rounds, previous := 0, -1
	protected := map[int]bool{}
	for i := len(messages) - 1; i >= tailStart; i-- {
		if !isTool(messages[i]) {
			continue
		}
		if previous < 0 || previous-i > 1 {
			rounds++
		}
		previous = i
		if rounds > leanKeepRounds {
			break
		}
		protected[i] = true
	}
	result := slices.Clone(messages)
	views := skillViews(messages)
	count := 0
	for i := max(tailStart, 0); i < len(messages); i++ {
		m := messages[i]
		content := contexts.Text(m)
		if !isTool(m) || protected[i] || len(m.GetMedia()) > 0 {
			continue
		}
		length := utf8.RuneCountInString(content)
		if length < leanDemoteChars || strings.Contains(content, contexts.SkillMarkerStart) || summaryLine(content) {
			continue
		}
		line := recoveryLine(m.GetToolName(), length, session)
		if skill := views[m.GetToolCallId()]; skill != "" && tools.SummaryFailure(content) == "" {
			line += " " + contexts.SkillPrunedMarker(skill)
		}
		result[i] = contexts.Rewritten(m, line)
		count++
	}
	if count > 0 {
		log.Info().Msg("Lean tail: demoted " + strs.Count(count, "stale tool result"))
	}
	return result, count
}

// withSkillSafety attaches skillSafetyRule once on summary whenever any section contains a skill reload marker.
func withSkillSafety(summary string, head, tail []*sessionsv1.Message) (string, []*sessionsv1.Message, []*sessionsv1.Message) {
	unruled := func(rows []*sessionsv1.Message) []*sessionsv1.Message {
		out := make([]*sessionsv1.Message, len(rows))
		for i, m := range rows {
			out[i] = m
			if body := contexts.Text(m); strings.Contains(body, skillSafetyRule) {
				out[i] = contexts.Rewritten(m, strings.ReplaceAll(body, skillSafetySuffix, ""))
			}
		}
		return out
	}
	head, tail = unruled(head), unruled(tail)
	ruled, marked := strings.Contains(summary, skillSafetyRule), strings.Contains(summary, contexts.SkillMarkerStart)
	for _, m := range append(slices.Clone(head), tail...) {
		body := contexts.Text(m)
		ruled = ruled || strings.Contains(body, skillSafetyRule)
		marked = marked || strings.Contains(body, contexts.SkillMarkerStart)
	}
	if ruled || !marked {
		return summary, head, tail
	}
	return summary + skillSafetySuffix, head, tail
}

// elideKeepingRule truncates content to limit while preserving any trailing skillSafetyRule intact.
func elideKeepingRule(content string, limit int) string {
	if !strings.Contains(content, skillSafetyRule) {
		return contexts.Elide(content, limit)
	}
	return contexts.Elide(strings.ReplaceAll(content, skillSafetySuffix, ""), limit-utf8.RuneCountInString(skillSafetySuffix)) + skillSafetySuffix
}

// withPrunedSkillSafety appends skillSafetyRule to the first pruned message containing a skill marker if not already present.
func withPrunedSkillSafety(original, pruned []*sessionsv1.Message) []*sessionsv1.Message {
	for _, m := range pruned {
		if strings.Contains(contexts.Text(m), skillSafetyRule) {
			return pruned
		}
	}
	for i := 0; i < min(len(original), len(pruned)); i++ {
		after := contexts.Text(pruned[i])
		if strings.Contains(after, contexts.SkillMarkerStart) && after != contexts.Text(original[i]) {
			out := slices.Clone(pruned)
			out[i] = contexts.Rewritten(pruned[i], after+skillSafetySuffix)
			return out
		}
	}
	return pruned
}
