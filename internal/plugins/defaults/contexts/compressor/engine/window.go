package engine

import (
	"encoding/json"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/contexts"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

const (
	// Number of messages after protectFirst scanned for an existing summary marker.
	headProbeExtra = 4
	// Maximum tail messages protected solely by count.
	maxTailFloor = 8
)

func isTool(m *sessionsv1.Message) bool { return m.GetRole() == sessionsv1.Role_ROLE_TOOL }

func isAssistant(m *sessionsv1.Message) bool { return m.GetRole() == sessionsv1.Role_ROLE_ASSISTANT }

func isUser(m *sessionsv1.Message) bool { return m.GetRole() == sessionsv1.Role_ROLE_USER }

// calls reports whether m is an assistant message with tool calls.
func calls(m *sessionsv1.Message) bool { return isAssistant(m) && len(m.GetToolCalls()) > 0 }

// alignForward advances i past any tool result messages so a boundary does not split tool groups.
func alignForward(messages []*sessionsv1.Message, i int) int {
	for i < len(messages) && isTool(messages[i]) {
		i++
	}
	return i
}

// alignBackward moves i back to the assistant message if messages[i-1] is a tool result.
func alignBackward(messages []*sessionsv1.Message, i int) int {
	if i <= 0 || i >= len(messages) {
		return i
	}
	check := i - 1
	for check >= 0 && isTool(messages[check]) {
		check--
	}
	if check >= 0 && calls(messages[check]) {
		return check
	}
	return i
}

// headSize returns the number of leading messages to preserve, or 0 if the session was previously compacted.
func (c *compressor) headSize(messages []*sessionsv1.Message) int {
	if c.aggressive || c.compressions >= 1 || c.previous != "" || c.s.protectFirst <= 0 {
		return 0
	}
	for _, m := range messages[:min(len(messages), c.s.protectFirst+headProbeExtra)] {
		if contexts.IsSummary(m) {
			return 0
		}
	}
	return min(c.s.protectFirst, len(messages))
}

// lastUser returns the index of the latest real user message at or after headEnd, or -1.
func lastUser(messages []*sessionsv1.Message, headEnd int) int {
	for i := len(messages) - 1; i >= max(headEnd, 0); i-- {
		if contexts.RealUser(messages[i]) {
			return i
		}
	}
	return -1
}

// lastReply returns the latest non-summary assistant message with text at or after headEnd (or any non-summary assistant message), or -1.
func lastReply(messages []*sessionsv1.Message, headEnd int) int {
	found := -1
	for i := len(messages) - 1; i >= max(headEnd, 0); i-- {
		m := messages[i]
		if !isAssistant(m) || contexts.IsSummary(m) {
			continue
		}
		if found < 0 {
			found = i
		}
		if strings.TrimSpace(contexts.Text(m)) != "" {
			return i
		}
	}
	return found
}

// pairEnd returns the index immediately following the user message, assistant reply, and its tool results.
func pairEnd(messages []*sessionsv1.Message, user int) int {
	i := user + 1
	if i >= len(messages) || !isAssistant(messages[i]) {
		return i
	}
	return alignForward(messages, i+1)
}

// keepReply shifts cut backward to retain the latest visible assistant turn and its tool results in the tail.
func (c *compressor) keepReply(messages []*sessionsv1.Message, cut, headEnd int) int {
	last := lastReply(messages, headEnd)
	if last < 0 || last >= cut {
		return cut
	}
	moved := alignBackward(messages, last)
	log.Debug().Msgf("Anchoring tail cut to last assistant message at index %d (was %d, aligned to %d) to keep the previously-visible "+
		"reply out of the compaction summary (#29824)", last, cut, moved)
	return max(moved, headEnd+1)
}

// keepUser shifts cut backward to retain the latest real user message in the tail, or advances past its pair if headEnd blocks it.
func (c *compressor) keepUser(messages []*sessionsv1.Message, cut, headEnd int) int {
	last := lastUser(messages, headEnd)
	if last < 0 || last >= cut {
		return cut
	}
	log.Debug().Msgf("Anchoring tail cut to last user message at index %d (was %d) to prevent active-task loss after compression",
		last, cut)
	if moved := max(last, headEnd+1); moved > last {
		end := pairEnd(messages, last)
		log.Debug().Msgf("Causal Coupling: cut would split turn-pair at user %d; pushing cut forward to pair_end %d so the completed "+
			"pair is summarized together (#22523)", last, end)
		return max(end, headEnd+1)
	}
	return last
}

// keepUsers shifts cut backward to retain at least the latest n real user messages in the tail.
func (c *compressor) keepUsers(messages []*sessionsv1.Message, cut, headEnd, n int) int {
	if n <= 1 {
		return c.keepUser(messages, cut, headEnd)
	}
	var users []int
	for i := len(messages) - 1; i >= headEnd; i-- {
		if contexts.RealUser(messages[i]) {
			users = append(users, i)
		}
	}
	if len(users) == 0 || users[min(n, len(users))-1] >= cut {
		return cut
	}
	return max(users[min(n, len(users))-1], headEnd+1)
}

// thinkingOnWire reports whether the active wire mode sends historical assistant reasoning blocks (e.g. Anthropic).
func (c *compressor) thinkingOnWire() bool {
	return c.route.Mode == provider.ModeAnthropicMessages
}

// budgetTokens estimates the token cost of a single message including tool calls, images, and optional reasoning.
func (c *compressor) budgetTokens(m *sessionsv1.Message, reasoning bool, image int) int {
	tokens := c.textTokens(contexts.Text(m)) + 10
	for _, call := range m.GetToolCalls() {
		data, _ := json.Marshal(map[string]any{"id": call.GetId(), "type": "function",
			"function": map[string]any{"name": call.GetName(), "arguments": call.GetArguments()}})
		tokens += c.textTokens(string(data))
	}
	tokens += max(image, 0) * len(m.GetMedia())
	if reasoning {
		tokens += c.textTokens(m.GetReasoning())
	}
	return tokens
}

// counterHolder bundles the bound session's token counter and learned image cost for lock-free reads.
type counterHolder struct {
	counter contexts.Counter
	image   *contexts.ImageCost
}

// counter returns the active token counter for the bound session, or nil.
func (c *compressor) counter() contexts.Counter {
	held, _ := c.counting.Load().(counterHolder)
	return held.counter
}

// imageCost returns the active learned image token cost holder, or nil.
func (c *compressor) imageCost() *contexts.ImageCost {
	held, _ := c.counting.Load().(counterHolder)
	return held.image
}

// imageTokens returns the current per-image token cost (learned or default).
func (c *compressor) imageTokens() int {
	return c.imageCost().Tokens()
}

// messageTokens estimates total tokens across messages using the session counter and learned image price.
func (c *compressor) messageTokens(messages []*sessionsv1.Message) int {
	n, _ := contexts.Count(c.counter(), messages, c.imageTokens(), nil)
	return n
}

// textTokens counts tokens for text using the session counter if exact, or falls back to estimation.
func (c *compressor) textTokens(text string) int {
	if counter := c.counter(); counter != nil {
		if n, exact := counter.Text(text); exact {
			return n
		}
	}
	return contexts.EstimateText(text)
}

// pricer returns a per-message token pricer using the current image token cost.
func (c *compressor) pricer(messages []*sessionsv1.Message) func(int) int {
	return c.pricerAt(messages, c.imageTokens())
}

// pricerAt returns a per-message token pricer charging reasoning on the latest assistant message (or all on Anthropic wires) and image per attachment.
func (c *compressor) pricerAt(messages []*sessionsv1.Message, image int) func(int) int {
	newest := -1
	for i := len(messages) - 1; i >= 0; i-- {
		if isAssistant(messages[i]) {
			newest = i
			break
		}
	}
	all := c.thinkingOnWire()
	return func(i int) int {
		return c.budgetTokens(messages[i], all || i == newest, image)
	}
}

// newestSummary returns the index of the latest summary message at or after headEnd, or -1.
func newestSummary(messages []*sessionsv1.Message, headEnd int) int {
	for i := len(messages) - 1; i >= max(headEnd, 0); i-- {
		if contexts.IsSummary(messages[i]) {
			return i
		}
	}
	return -1
}

// cutPricer returns a per-message pricer that assigns 0 tokens to messages at or before the latest summary.
func (c *compressor) cutPricer(messages []*sessionsv1.Message, headEnd int) func(int) int {
	price := c.pricer(messages)
	newest := newestSummary(messages, headEnd)
	if newest < 0 {
		return price
	}
	return func(i int) int {
		if i <= newest {
			return 0
		}
		return price(i)
	}
}

// progressFloor returns the minimum cut index that ensures at least one non-summary message enters the compaction window.
func progressFloor(messages []*sessionsv1.Message, headEnd, cut int) int {
	floor := headEnd + 1
	newest := newestSummary(messages, headEnd)
	if newest < 0 {
		return floor
	}
	for _, m := range span(messages, headEnd, max(cut, newest+1)) {
		if !contexts.IsSummary(m) {
			return floor
		}
	}
	raised := alignForward(messages, newest+2)
	user := lastUser(messages, newest+1)
	if raised >= len(messages) || 0 <= user && user < raised {
		return floor
	}
	return raised
}

// span returns messages[lo:hi] clamped to slice bounds, or nil if empty.
func span(messages []*sessionsv1.Message, lo, hi int) []*sessionsv1.Message {
	lo, hi = min(max(lo, 0), len(messages)), min(max(hi, 0), len(messages))
	if lo >= hi {
		return nil
	}
	return messages[lo:hi]
}

// softCeiling returns 1.5x budget capped at tailMaxContextFraction of window, floored at budget.
func (c *compressor) softCeiling(budget int) int {
	ceiling := int(float64(budget) * 1.5)
	if c.window > 0 {
		ceiling = min(ceiling, int(float64(c.window)*tailMaxContextFraction))
	}
	return max(ceiling, budget)
}

// walk accumulates message prices backward from the end until ceiling is exceeded past minTail.
func walk(messages []*sessionsv1.Message, headEnd, ceiling, minTail int, cutAtBreak bool, price func(int) int) (int, int) {
	n := len(messages)
	total, cut := 0, n
	for i := n - 1; i >= headEnd; i-- {
		cost := price(i)
		if total+cost > ceiling && n-i >= minTail {
			if cutAtBreak {
				return i, total
			}
			return cut, total
		}
		total += cost
		cut = i
	}
	return cut, total
}

// tailCut computes the start index of the protected tail, aligning tool groups and preserving recent user/assistant anchors when within budget.
func (c *compressor) tailCut(messages []*sessionsv1.Message, headEnd, budget int, allowSplit bool) int {
	n := len(messages)
	if c.aggressive {
		return n
	}
	available := max(0, n-headEnd-1)
	minTail := 0
	if available > 1 {
		minTail = min(max(3, min(c.s.protectLast, maxTailFloor)), max(3, available-2), available)
	}
	soft := c.softCeiling(budget)
	floor := minTail
	if soft >= minTail*c.budgetTokens(&sessionsv1.Message{}, true, c.imageTokens()) {
		floor = 0
	}
	price := c.cutPricer(messages, headEnd)
	cut, total := walk(messages, headEnd, soft, floor, false, price)
	if cut <= headEnd && total > 0 && total <= soft {
		cut, _ = walk(messages, headEnd, budget, minTail, true, price)
	}
	cut = min(cut, n-max(floor, 1))
	if cut <= headEnd {
		cut = max(n-minTail, headEnd+1)
	}
	cut = alignBackward(messages, cut)
	user := lastUser(messages, headEnd)
	anchored := c.keepUser(messages, cut, headEnd)
	split := false
	if allowSplit && anchored < cut && user >= 0 && len(messages[user].GetMedia()) == 0 &&
		c.budgetTokens(messages[user], true, c.imageTokens()) <= soft && callsBetween(messages, user, cut) {
		if walked, _ := walk(messages, anchored, soft, 0, false, c.pricer(messages)); walked > anchored {
			split = true
			log.Debug().Msgf("Active turn exceeds protected-tail soft ceiling; keeping tool-group-aligned mid-turn cut at index %d "+
				"instead of anchoring user message %d (#80449)", cut, user)
		}
	}
	if !split {
		cut = anchored
		reply := c.keepReply(messages, cut, headEnd)
		over := false
		if reply < cut && allowSplit && callsBetween(messages, reply, cut) {
			price, total := c.pricer(messages), 0
			for i := reply; i < cut; i++ {
				total += price(i)
			}
			over = total > soft
		}
		if over {
			log.Debug().Msgf("Assistant reply anchor would retain an over-ceiling region; keeping tool-group-aligned cut at index %d "+
				"instead of anchoring to %d (#131412)", cut, reply)
		} else {
			cut = reply
		}
	}
	if c.s.minTailUsers > 1 {
		cut = c.keepUsers(messages, cut, headEnd, c.s.minTailUsers)
	}
	return min(n, alignForward(messages, max(cut, progressFloor(messages, headEnd, cut))))
}

// callsBetween reports whether any message in [lo, hi) contains tool calls.
func callsBetween(messages []*sessionsv1.Message, lo, hi int) bool {
	for i := max(lo, 0); i < hi && i < len(messages); i++ {
		if len(messages[i].GetToolCalls()) > 0 {
			return true
		}
	}
	return false
}

// middle returns [start, end) bounds for the compressible middle, backing up before a trailing assistant/tool turn so the latest user
// message is not merged with the summary.
func (c *compressor) middle(messages []*sessionsv1.Message) (int, int) {
	start := alignForward(messages, c.headSize(messages))
	end := c.tailCut(messages, start, c.tailBudget, true)
	latest := lastUser(messages, 0)
	if end == latest && latest >= 0 {
		bridge := latest - 1
		switch {
		case bridge >= 0 && isTool(messages[bridge]):
			bridge = alignBackward(messages, latest)
		case bridge < 0 || !isAssistant(messages[bridge]):
			bridge = -1
		}
		if bridge >= progressFloor(messages, start, bridge) {
			end = bridge
		}
	}
	return start, end
}

// dropBlankEchoes removes blank messages immediately following the latest user message when followed by an assistant reply.
func dropBlankEchoes(messages []*sessionsv1.Message) []*sessionsv1.Message {
	user := lastUser(messages, 0)
	if user < 0 {
		return messages
	}
	i := user + 1
	for i < len(messages) && contexts.Blank(messages[i]) {
		i++
	}
	if i == user+1 || i >= len(messages) || !isAssistant(messages[i]) {
		return messages
	}
	return append(append([]*sessionsv1.Message{}, messages[:user+1]...), messages[i:]...)
}
