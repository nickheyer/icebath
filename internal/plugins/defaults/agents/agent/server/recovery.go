package server

import (
	"cmp"
	"context"
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/contexts"
	agentfailure "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/failure"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// System continuation prompts sent after interrupted or truncated responses.
const (
	continueCut = "[System: The previous response was cut off mid-stream by a transport interruption, NOT a change in your capabilities. " +
		"Your tools are still fully available. Call them as normal and ignore any earlier claim that you lack tool access. Continue the task " +
		"from where you left off. Do not restart or repeat prior text.]"
	continueLimit = "[System: Your previous response was truncated by the output length limit. Continue exactly where you left off. Do not " +
		"restart or repeat prior text. Finish the answer directly.]"
	continueDropped = "[System: Your previous tool call (%s) was too large and the stream timed out before it could be delivered. Do NOT retry " +
		"the same tool call with the same large content. Instead, break the content into multiple smaller tool calls (e.g. use multiple patch " +
		"calls or write smaller files). Each tool call's arguments must be under ~8K tokens to avoid stream timeouts. The cut was a transport " +
		"interruption, not a capability change. Your tools remain fully available.]"
	continueOversized = "[System: Your previous tool call (%s) was cut off by the output length limit before its arguments were complete, " +
		"so it did not run. Do NOT send the same tool call with the same large content again. Instead, break the content into multiple " +
		"smaller tool calls (e.g. use multiple patch calls or write smaller files).%s Your tools remain fully available.]"
)

// Terminal user-facing replies when a truncated response cannot be continued.
const (
	overflowPartial = "The request no longer fits the model's context window, so the reply was not continued. Go on in a new session with " +
		"/new. A chat app moves on to a new session automatically."
	thinkingSpent = "The model spent its whole output limit on reasoning and had nothing left for an answer. Lower the effort with " +
		"/reasoning low, or pick another model with /model."
	loopDropped = "The model fell into a loop of repeated text, so its reply was dropped instead of continued. Pick another model with " +
		"/model, or send your message again."
	loopStopped = "The model fell into a loop of repeated text, so its reply was stopped and dropped. Pick another model with /model, or " +
		"send your message again."
	ceilingNoText = "The model reached its output limit on every try without writing an answer, because its reasoning used all of it. " +
		"Lower the effort with /reasoning low, or raise the model's output limit."
)

const (
	// Max continuation attempts for truncated text or tool calls.
	continueTries = 4
	// Minimum remaining context tokens required to attempt continuation.
	continueHeadroom = 512
	// Minimum character overlap considered duplicate text across broken stream segments.
	minOverlap = 32
	// Max dropped tool names listed in a continuation nudge.
	droppedNames = 3
	// Default and floor output caps when boosting truncated tool-call retries.
	boostBase  = 4096
	boostFloor = 32768
)

// partialStream buffers streamed text and tool names before a stream failure.
type partialStream struct {
	text  strings.Builder
	tools []string
}

// salvage wraps partial stream output into a length-truncated Response so the turn can continue.
func (a *Agent) salvage(r *run, settings *config.Config, failure *provider.APIError, partial *partialStream, err error) *provider.Response {
	if failure != nil && failure.Kind == provider.ErrContentFilter && a.fallbackLeft(r, settings) {
		return nil
	}
	text := strings.TrimSpace(partial.text.String())
	cut := transport.Broken(err, partial.tools)
	if cut.Overflow {
		log.Warn().Msgf("Partial stream ended on a context-overflow error after %d chars, NOT seeding a continuation cut (transcript is "+
			"already over budget): %v", len([]rune(text)), err)
		return &provider.Response{Message: &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT}, FinishReason: "length", Cut: cut}
	}
	if names := partial.tools; len(names) > 0 {
		warn := fmt.Sprintf("\n\nThe reply broke off while the model wrote a call to %s, so it did not run.", strs.And(names))
		text += warn
		r.delta(warn, "")
		log.Warn().Msgf("Partial stream dropped %s %q after %d chars of text, surfaced warning to user: %v",
			strs.Count(len(names), "tool call"), names, len([]rune(text)), err)
	} else {
		log.Warn().Msgf("Partial stream delivered before error, returning length-truncated cut with %d chars of recovered content so the "+
			"loop can continue from where the stream died: %v", len([]rune(text)), err)
	}
	return &provider.Response{Message: &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: text}, FinishReason: "length", Cut: cut}
}

// continuation tracks partial response fragments and retry budgets across mid-turn continuations.
type continuation struct {
	parts []fragment
	tail  []*sessionsv1.Message
	// Count of continuation nudges and tool-call retries.
	nudges, calls int
	// Boosted output token cap (0 uses default) and flag to disable reasoning on the next retry.
	boost      int
	noThinking bool
}

type fragment struct {
	text string
	// True if this segment came from a broken stream and may overlap with the next segment.
	cut bool
}

// effort returns "none" when reasoning is disabled for recovery, or own.
func (c *continuation) effort(own string) string {
	if c.noThinking {
		return "none"
	}
	return own
}

// cap returns the boosted output token cap, or own if unset.
func (c *continuation) cap(own int) int {
	return cmp.Or(c.boost, own)
}

// absorb joins accumulated fragments with final, deduplicating overlapping seams and resetting state.
func (c *continuation) absorb(final string) string {
	if len(c.parts) == 0 {
		return final
	}
	var joined []rune
	cut := false
	for _, p := range append(c.parts, fragment{text: final}) {
		part := []rune(p.text)
		if cut && len(joined) > 0 && len(part) > 0 {
			tail := joined
			if len(part) < len(joined) {
				tail = joined[len(joined)-len(part):]
			}
			part = part[repeated(tail, part):]
		}
		if len(joined) > 0 && !unicode.IsSpace(joined[len(joined)-1]) && len(part) > 0 && !unicode.IsSpace(part[0]) {
			joined = append(joined, '\n')
		}
		joined = append(joined, part...)
		cut = p.cut
	}
	c.parts, c.tail, c.nudges, c.noThinking = nil, nil, 0, false
	return string(joined)
}

// repeated returns the overlap length (at least minOverlap) between the suffix of previous and prefix of next.
func repeated(previous, next []rune) int {
	if len(previous) < minOverlap || len(next) < minOverlap {
		return 0
	}
	prefix := make([]int, len(next))
	matched := 0
	for i := 1; i < len(next); i++ {
		for matched > 0 && next[i] != next[matched] {
			matched = prefix[matched-1]
		}
		if next[i] == next[matched] {
			matched++
			prefix[i] = matched
		}
	}
	matched = 0
	last := len(previous) - 1
	for i, ch := range previous {
		for matched > 0 && ch != next[matched] {
			matched = prefix[matched-1]
		}
		if ch == next[matched] {
			matched++
			if matched == len(next) {
				if i == last {
					return matched
				}
				matched = prefix[matched-1]
			}
		}
	}
	if matched >= minOverlap {
		return matched
	}
	return 0
}

// truncated handles length-truncated or broken-stream responses, retrying with continuations/boosts or ending the turn with a redacted partial reply.
func (a *Agent) truncated(ctx context.Context, store sessions.Store, r *run, settings *config.Config, c *continuation, route provider.Route,
	response *provider.Response, window, asked int) (bool, error) {
	reply, cut := response.Message, response.Cut
	label := a.providerTitle(settings, route.Provider)
	// Finish the turn with the partial reply and exit reason (store errors take precedence).
	end := func(text, exit string) (bool, error) {
		*c = continuation{}
		err := a.answer(ctx, store, r, settings, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: terminal.RedactReply(settings, text),
			FinishReason: "length"})
		if th := turningOf(ctx); th != nil && err == nil {
			th.exit = exit
		}
		return false, err
	}
	if cut != nil && cut.Runaway {
		log.Warn().Str("session", r.sessionID()).Msg("Response dominated by repeated text, stopping the stream mid-loop.")
		return end(loopStopped, agentfailure.ExitTruncated)
	}
	prompt, output := 0, 0
	if response.Usage != nil {
		prompt, output = int(response.Usage.Prompt()), int(response.Usage.Output)
	}
	filled := window > 0 && prompt > 0 && window-prompt < continueHeadroom
	// Non-stream truncations only report tool calls left incomplete by the output limit.
	stream := cut != nil && cut.Stream
	switch {
	case stream && cut.CleanEOF:
		log.Warn().Msg("Response truncated: server ended the stream without ever sending finish_reason (no transport error, the server " +
			"or a proxy closed the stream cleanly)")
	case stream:
		log.Warn().Msg("Response truncated: stream ended before completion")
	case filled:
		log.Warn().Msgf("Response truncated (finish_reason='length'): the prompt filled the context window (%d/%d tokens)", prompt, window)
	default:
		log.Warn().Msg("Response truncated (finish_reason='length'): model hit max output tokens")
	}
	calls := 0
	if th := turningOf(ctx); th != nil {
		calls = th.calls
	}
	log.Info().Str("session", r.sessionID()).Msgf("API call #%d truncated: finish_reason=length out=%d cap=%d model=%s", calls, output, asked,
		route.Model)
	if cut != nil && cut.Overflow {
		*c = continuation{}
		log.Warn().Str("session", r.sessionID()).Msg("Stream ended on a context-overflow error after partial delivery, not continuing (the " +
			"request no longer fits the model's context window).")
		return false, a.overflowEnd(ctx, store, r)
	}
	text := reply.GetText()
	if len(reply.GetToolCalls()) == 0 {
		visible := strings.TrimSpace(transport.StripReasoning(text))
		if text != "" && transport.OpensReasoning(text) && visible == "" {
			log.Warn().Msg("Reasoning exhausted the output token budget, no visible response was produced.")
			return end(thinkingSpent, agentfailure.ExitTruncated)
		}
		if visible != "" && transport.Repetitive(visible) {
			log.Warn().Msg("Response dominated by repeated text, stopping instead of continuing a degenerate response.")
			return end(loopDropped, agentfailure.ExitTruncated)
		}
	}
	if written := reply.GetToolCalls(); len(written) > 0 {
		grown := boosted(asked, a.ownCap(r, route), a.facts(ctx, settings, route).MaxOutput, c.calls+1)
		// Retry broken streams unchanged. Retry output-limited tool calls only when the output cap can increase and context headroom remains.
		if c.calls < continueTries && (stream || grown > asked && !filled) {
			c.calls++
			if stream {
				a.tell(r, fmt.Sprintf("The stream broke off while the model wrote a tool call. Asking again, try %d of %d.", c.calls, continueTries))
			} else {
				a.tell(r, fmt.Sprintf("The model's tool call was cut off at its output limit. Asking again with more room, try %d of %d.", c.calls,
					continueTries))
			}
			c.boost = grown
			r.restart()
			return true, nil
		}
		// Finish with the text written before the cut call ahead of the notice, so no part of the reply is lost.
		ended := func(notice, exit string) (bool, error) {
			return end(strings.TrimSpace(strings.TrimSpace(transport.StripReasoning(c.absorb(text)))+"\n\n"+notice), exit)
		}
		switch {
		case stream && cut.CleanEOF:
			log.Warn().Msgf("Server kept closing the stream mid tool-call after %d retries, the action was not executed.", c.calls)
			return ended(agentfailure.Site(agentfailure.ClosedCall, agentfailure.Fields{Label: label}), agentfailure.ExitTruncated)
		case stream:
			log.Warn().Msgf("Stream kept dropping mid tool-call after %d retries, the action was not executed.", c.calls)
			return ended(agentfailure.Site(agentfailure.DroppedCall, agentfailure.Fields{Label: label}), agentfailure.ExitCallDropped)
		}
		c.nudges++
		if c.nudges < continueTries && !filled {
			// The limit cannot be raised any further, so the model is asked to send the same work as several smaller calls.
			names := cutCalls(written, cut)
			if text != "" {
				// The cut calls leave the kept reply and its carriers: a call without a result cannot be sent back to the provider.
				gone := make(map[string]bool, len(written))
				for _, call := range written {
					gone[call.GetId()] = true
				}
				said := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: terminal.RedactReply(settings, text),
					Reasoning: terminal.RedactReply(settings, reply.GetReasoning()), Carriers: reply.GetCarriers()}
				a.transports.Rewrite(said, gone, nil)
				c.parts = append(c.parts, fragment{text: text})
				c.tail = append(c.tail, said)
			}
			room := ""
			if grown > 0 {
				room = " Everything you write in one reply, reasoning included, has to fit in about " + strs.Thousands(grown) + " tokens."
			}
			c.boost = grown
			c.tail = append(c.tail, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER,
				Text: fmt.Sprintf(continueOversized, strings.Join(names, ", "), room)})
			a.tell(r, fmt.Sprintf("The model's call to %s was cut off at its output limit. It is asked to send it in smaller parts, try %d of %d.",
				strs.And(names), c.nudges, continueTries-1))
			return true, nil
		}
		if filled {
			log.Warn().Msg("Tool call cut off with the context window full, refusing to execute incomplete tool arguments.")
			a.tell(r, "The tool call is not asked for again, since the request fills the model's context window.")
			return ended(windowFull(prompt, window), agentfailure.ExitTruncated)
		}
		log.Warn().Msg("Truncated tool call response detected again, refusing to execute incomplete tool arguments.")
		return ended(agentfailure.Site(agentfailure.Truncated, agentfailure.Fields{}), agentfailure.ExitTruncated)
	}
	c.nudges++
	if text == "" && !stream {
		c.noThinking = true
	}
	if text != "" {
		// Store raw parts for seam deduplication, while keeping redacted fragments for model replay.
		c.parts = append(c.parts, fragment{text: text, cut: stream})
		c.tail = append(c.tail, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: terminal.RedactReply(settings, text),
			Reasoning: terminal.RedactReply(settings, reply.GetReasoning()), Carriers: reply.GetCarriers()})
	}
	if c.nudges < continueTries && !filled {
		var dropped []string
		if cut != nil {
			dropped = cut.Dropped[:min(droppedNames, len(cut.Dropped))]
		}
		nudge := continueLimit
		switch {
		case stream && len(dropped) > 0:
			nudge = fmt.Sprintf(continueDropped, strings.Join(dropped, ", "))
			a.tell(r, fmt.Sprintf("The stream broke off while the model wrote a call to %s. It is asked to send it in smaller parts, try %d of %d.",
				strs.And(dropped), c.nudges, continueTries-1))
		case stream:
			nudge = continueCut
			a.tell(r, fmt.Sprintf("The stream broke off before the reply ended. The model is asked to continue, try %d of %d.", c.nudges, continueTries-1))
		default:
			a.tell(r, fmt.Sprintf("The reply reached the model's output limit. The model is asked to continue, try %d of %d.", c.nudges, continueTries-1))
		}
		c.tail = append(c.tail, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: nudge})
		return true, nil
	}
	tries := c.nudges
	partial := strings.TrimSpace(transport.StripReasoning(c.absorb("")))
	switch {
	case filled:
		a.tell(r, "The reply is not continued, since each try would only make the request larger.")
		return end(strings.TrimSpace(partial+"\n\n"+windowFull(prompt, window)), agentfailure.ExitTruncated)
	case partial != "":
		a.tell(r, fmt.Sprintf("The reply was still cut off after %s to continue, so the partial reply is kept.", strs.Count(tries, "try")))
		return end(partial, agentfailure.ExitTruncated)
	}
	a.tell(r, fmt.Sprintf("The reply was still cut off after %s to continue, and it has no text.", strs.Count(tries, "try")))
	return end(ceilingNoText, agentfailure.ExitTruncated)
}

// windowFull formats the closing notice when a reply is cut off because the prompt fills the context window.
func windowFull(prompt, window int) string {
	return fmt.Sprintf("The context window is full. The request used %s out of the model's %s tokens, with no room for an answer. Run "+
		"/compress, or start a new session with /new.", strs.Thousands(prompt), strs.Thousands(window))
}

// cutCalls lists the tool calls truncated at the output limit: either those reported by the transport, or the final tool call.
func cutCalls(calls []*sessionsv1.ToolCall, cut *provider.Cut) []string {
	if cut != nil && len(cut.Dropped) > 0 {
		return cut.Dropped[:min(droppedNames, len(cut.Dropped))]
	}
	return []string{cmp.Or(calls[len(calls)-1].GetName(), "?")}
}

// overflowEnd closes any trailing tool results on a broken-stream context overflow and returns exhaustedWindow.
func (a *Agent) overflowEnd(ctx context.Context, store sessions.Store, r *run) error {
	ended := &exhaustedWindow{text: overflowPartial}
	history, err := store.Messages(ctx, r.sessionID(), sessions.Model)
	if err != nil {
		log.Warn().Str("session", r.sessionID()).Err(err).Msg("Failed to read session to close tool results before ending turn")
		return ended
	}
	if closing := contexts.Close(history, overflowPartial, false); closing != nil {
		closing.Display = "hidden"
		if err := a.append(store, r, closing); err != nil {
			log.Warn().Str("session", r.sessionID()).Err(err).Msg("Failed to close tool results before ending turn")
		}
	}
	return ended
}

// ownCap returns the route's default output token cap clamped by the run.
func (a *Agent) ownCap(r *run, route provider.Route) int {
	own := 0
	if spec, ok := a.providers.RouteSpec(route); ok {
		own = spec.DefaultMaxTokens
	}
	return r.outputCap(own)
}

// boosted computes the next output cap by doubling base n times, bounded by asked, boostFloor, and limit.
func boosted(asked, base, limit, n int) int {
	base = cmp.Or(base, asked, boostBase)
	anchor := cmp.Or(asked, base)
	if limit > 0 && anchor >= limit {
		return anchor
	}
	boost := min(max(base<<n, asked), max(boostFloor, anchor*2))
	if limit > 0 {
		return min(boost, limit)
	}
	return boost
}

// exhaustedWindow wraps a context-overflow failure message with contexts.ErrExhausted.
type exhaustedWindow struct {
	text string
}

func (e *exhaustedWindow) Error() string { return e.text }

func (e *exhaustedWindow) Unwrap() error { return contexts.ErrExhausted }

// exhausted formats a terminal provider failure with reset time and proxy timeout guidance.
type exhausted struct {
	failure *provider.APIError
	label   string
	tries   int
	// Provider-reported rate limit reset time, or zero.
	resets time.Time
	// True when no fallback models remain.
	alone bool
	// True when the model uses reasoning (proxy idle timeouts may indicate long thinking).
	thinking bool
	// Target model and provider.
	model, provider string
}

func (e *exhausted) Unwrap() error { return e.failure }

func (e *exhausted) Error() string {
	text := agentfailure.Exhausted(e.failure.Reason, e.label, e.tries, e.resets, e.failure, e.alone, "")
	if !e.thinking || !thinkingKilled(e.failure) {
		return text
	}
	// Replace generic drop advice with proxy idle-timeout guidance when a thinking stream drops.
	return strings.TrimSuffix(text, "\n\n"+agentfailure.Dropping) + "\n\n" +
		thinkingGuidance(cmp.Or(e.model, e.failure.Model, "The model"), cmp.Or(e.label, e.provider, "the provider"))
}

// killWords matches transport error substrings indicating an idle proxy connection drop.
var killWords = []string{"broken pipe", "errno 32", "remote protocol", "connection reset", "connection lost", "peer closed", "server disconnected"}

// thinkingKilled reports whether failure is a zero-status transport timeout from an idle connection drop.
func thinkingKilled(failure *provider.APIError) bool {
	if failure == nil || failure.StatusCode != 0 || reasonOf(failure) != provider.ReasonTimeout {
		return false
	}
	said := strings.ToLower(failure.Message + " " + errorText(failure.Err))
	for _, word := range killWords {
		if strings.Contains(said, word) {
			return true
		}
	}
	return false
}

// thinkingGuidance advises lowering reasoning effort or raising the idle timeout when a thinking stream times out.
func thinkingGuidance(model, label string) string {
	return fmt.Sprintf("%[1]s was thinking so long that the connection timed out before it wrote anything, as happens with reasoning models "+
		"behind proxies that cut idle connections. Easiest fixes: /reasoning low, or a faster model with /model. Or set the Idle timeout of "+
		"%[1]s under Model timeouts of %[2]s in /providers to 900 seconds, so icebath waits longer.", model, label)
}
