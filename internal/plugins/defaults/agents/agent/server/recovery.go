package server

import (
	"cmp"
	"context"
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/contexts"
	agentfailure "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/failure"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/transport"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Continuation nudges the model is sent after a reply was cut short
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
)

// Replies a turn ends with when a cut reply can't be continued, as the user reads them
const (
	overflowPartial = "The request no longer fits the model's context window, so the reply was not continued. Go on in a new session with " +
		"/new. A chat app moves on to a new session by itself."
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
	// Tries a cut reply is continued, and a cut tool call asked for again
	continueTries = 4
	// Room a prompt must leave in the context window for a continuation to be worth asking for
	continueHeadroom = 512
	// Shortest seam between two fragments of a cut stream that counts as text sent twice
	minOverlap = 32
	// Tools a nudge about calls a broken stream dropped names at most
	droppedNames = 3
	// Output cap a boost starts from when neither the settings nor the request set one, and the room a boost may always reach
	boostBase  = 4096
	boostFloor = 32768
)

// What a stream delivered before it broke: its text and the tools whose calls it started
type partialStream struct {
	text  strings.Builder
	tools []string
}

// Reply of a stream that broke or closed early after it delivered part of the reply, cut at its length so the turn continues from where it
// stopped, as the transport cuts every wire's. nil to fail the request, for a content filter a fallback model not tried yet takes over from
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
		warn := fmt.Sprintf("\n\n⚠ The reply broke off while the model wrote a call to %s, so it did not run.", strs.And(names))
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

// Fragments of a reply cut short and continued within one turn: what the model is sent after the history to go on from them, the output
// cap and reasoning of the next request, and the tries so far
type continuation struct {
	parts []fragment
	tail  []*sessionsv1.Message
	// Continuations asked for, and retries of a cut tool call
	nudges, calls int
	// Output tokens the next request asks for, 0 for the turn's own. The next request asks for no reasoning
	boost      int
	noThinking bool
}

type fragment struct {
	text string
	// A broken stream cut it, so the next fragment may repeat its end
	cut bool
}

// Effort the next request asks for
func (c *continuation) effort(own string) string {
	if c.noThinking {
		return "none"
	}
	return own
}

// Output cap the next request asks for
func (c *continuation) cap(own int) int {
	return cmp.Or(c.boost, own)
}

// The fragments so far with the final text after them, each seam a line break unless whitespace is there, what a cut stream sent twice
// taken out once. The fragments then let go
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

// Longest start of the continuation that repeats the end of what came before, 0 under the shortest seam that counts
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

// Answers a reply cut at its length: continued, its tool calls asked for again with more room, or the turn ended with what came and why.
// What the model wrote is kept and sent back to it as the session keeps a reply, the profile's secrets and phone numbers masked as it says.
// True when the turn asks the model again
func (a *Agent) truncated(ctx context.Context, store sessions.Store, r *run, settings *config.Config, c *continuation, route provider.Route,
	response *provider.Response, window, asked int) (bool, error) {
	reply, cut := response.Message, response.Cut
	label := a.providerTitle(settings, route.Provider)
	// The turn ends unfinished with what came, under the exit that says why (upstream _Trunc.end_turn through partial_result). A reply the
	// store could not keep ends as that failure instead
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
	switch {
	case cut != nil && cut.CleanEOF:
		log.Warn().Msg("Response truncated: server ended the stream without ever sending finish_reason (no transport error, the server " +
			"or a proxy closed the stream cleanly)")
	case cut != nil:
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
	stream := cut != nil && cut.Stream
	if len(reply.GetToolCalls()) > 0 {
		if c.calls < continueTries {
			c.calls++
			if stream {
				a.tell(r, fmt.Sprintf("The stream broke off while the model wrote a tool call. Asking again, try %d of %d.", c.calls, continueTries))
			} else {
				a.tell(r, fmt.Sprintf("The model's tool call was cut off at its output limit. Asking again with more room, try %d of %d.", c.calls,
					continueTries))
			}
			c.boost = boosted(asked, a.ownCap(r, route), a.facts(ctx, settings, route).MaxOutput, c.calls)
			r.restart()
			return true, nil
		}
		switch {
		case stream && cut.CleanEOF:
			log.Warn().Msg("Server kept closing the stream mid tool-call after 4 retries, the action was not executed.")
			return end(agentfailure.Site(agentfailure.ClosedCall, agentfailure.Fields{Label: label}), agentfailure.ExitTruncated)
		case stream:
			log.Warn().Msg("Stream kept dropping mid tool-call after 4 retries, the action was not executed.")
			return end(agentfailure.Site(agentfailure.DroppedCall, agentfailure.Fields{Label: label}), agentfailure.ExitCallDropped)
		}
		log.Warn().Msg("Truncated tool call response detected again, refusing to execute incomplete tool arguments.")
		return end(agentfailure.Site(agentfailure.Truncated, agentfailure.Fields{}), agentfailure.ExitTruncated)
	}
	c.nudges++
	if text == "" && !stream {
		c.noThinking = true
	}
	if text != "" {
		// The fragment is joined as written with what follows it, so text a cut stream sent twice is found at the seam, and the joined reply
		// is masked where it is kept. The model is sent the fragment masked with its reasoning and the provider's record of it, as the
		// session keeps a reply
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
		notice := fmt.Sprintf("The context window is full. The request used %s out of the model's %s tokens, with no room for an answer. Run "+
			"/compress, or start a new session with /new.", strs.Thousands(prompt), strs.Thousands(window))
		return end(strings.TrimSpace(partial+"\n\n"+notice), agentfailure.ExitTruncated)
	case partial != "":
		a.tell(r, fmt.Sprintf("The reply was still cut off after %s to continue, so the partial reply is kept.", strs.Count(tries, "try")))
		return end(partial, agentfailure.ExitTruncated)
	}
	a.tell(r, fmt.Sprintf("The reply was still cut off after %s to continue, and it has no text.", strs.Count(tries, "try")))
	return end(ceilingNoText, agentfailure.ExitTruncated)
}

// Ends a turn whose stream broke on a context overflow after part of the reply came: a session that ends on a tool result is closed first
// with a reply the windows do not show, which the model reads as why the turn ended, and the turn fails with the window spent, so what the
// session is sent next goes to a new session
func (a *Agent) overflowEnd(ctx context.Context, store sessions.Store, r *run) error {
	ended := &exhaustedWindow{text: overflowPartial}
	history, err := store.Messages(ctx, r.sessionID(), sessions.Model)
	if err != nil {
		log.Warn().Str("session", r.sessionID()).Err(err).Msg("Could not read the session to close its tool results before the turn ended")
		return ended
	}
	if closing := contexts.Close(history, overflowPartial, false); closing != nil {
		closing.Display = "hidden"
		if err := a.append(store, r, closing); err != nil {
			log.Warn().Str("session", r.sessionID()).Err(err).Msg("Could not close the session's tool results before the turn ended")
		}
	}
	return ended
}

// Output cap the settings give the route's requests, 0 for none
func (a *Agent) ownCap(r *run, route provider.Route) int {
	own := 0
	if spec, ok := a.providers.RouteSpec(route); ok {
		own = spec.DefaultMaxTokens
	}
	return r.outputCap(own)
}

// Output cap of try n to get past an output limit: base doubled n times, at least the cap the request asked and at most 32,768 or twice
// that cap, never past the model's limit. base is the cap the settings give, else the one asked, else 4,096. A request whose cap already
// reaches the limit keeps it, since doubling can't help. 0 for the cap asked, the base or the limit is none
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

// Turn that ended because its session no longer fits the model's context window: the words the user is told, which unwrap to
// contexts.ErrExhausted, so what the session is sent next goes to a new session
type exhaustedWindow struct {
	text string
}

func (e *exhaustedWindow) Error() string { return e.text }

func (e *exhaustedWindow) Unwrap() error { return contexts.ErrExhausted }

// Request that failed after every retry, or whose limit lifts later than retries could wait: what it is told as is the failure in the
// user's words, with when the limit lifts and what to do
type exhausted struct {
	failure *provider.APIError
	label   string
	tries   int
	// When the provider says its limit lifts, zero when it said nothing
	resets time.Time
	// The session has no fallback model to take over
	alone bool
	// The request went to a model that reasons, so a connection cut before anything came is its thinking outlasting the wait of a proxy
	thinking bool
	// Model and provider the request went to
	model, provider string
}

func (e *exhausted) Unwrap() error { return e.failure }

func (e *exhausted) Error() string {
	text := agentfailure.Exhausted(e.failure.Reason, e.label, e.tries, e.resets, e.failure, e.alone, "")
	if !e.thinking || !thinkingKilled(e.failure) {
		return text
	}
	// A model whose thinking outlasted the idle wait of a proxy is told so, in place of the advice for a stream that kept dropping
	return strings.TrimSuffix(text, "\n\n"+agentfailure.Dropping) + "\n\n" +
		thinkingGuidance(cmp.Or(e.model, e.failure.Model, "The model"), cmp.Or(e.label, e.provider, "the provider"))
}

// Words of a connection the transport lost, as a proxy that cuts an idle connection leaves it
var killWords = []string{"broken pipe", "errno 32", "remote protocol", "connection reset", "connection lost", "peer closed", "server disconnected"}

// thinkingKilled reports whether a failure is a connection the transport lost on a timeout with no status, as when a proxy cuts the idle
// connection of a model that is still thinking before it wrote anything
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

// What to do about a model whose thinking outlasted the connection: less reasoning first, the model's own idle timeout at the provider of
// the label last
func thinkingGuidance(model, label string) string {
	return fmt.Sprintf("%[1]s was thinking so long that the connection timed out before it wrote anything, as happens with reasoning models "+
		"behind proxies that cut idle connections. Easiest fixes: /reasoning low, or a faster model with /model. Or set the Idle timeout of "+
		"%[1]s under Model timeouts of %[2]s in /providers to 900 seconds, so icebath waits longer.", model, label)
}
