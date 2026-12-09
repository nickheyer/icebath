package server

import (
	"context"
	"fmt"
	"math/big"
	"regexp"
	"strings"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/empty"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/ladder"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const (
	// Told the model that came back with nothing right after the results of its tool calls, alpha's words
	emptyToolNudge = "You just executed tool calls but returned an empty response. Please process the tool results above and continue with " +
		"the task."
	// Text a reply with nothing in it is kept as, so the model sees what it sent before the nudge that follows
	emptyKept = "(empty)"
	// Results the post-tool nudge looks back over for a tool's
	emptyLookback = 5
	// The Facts.Extra key under which a listing states, or a session learns, that a model may give its whole answer as its reasoning on a
	// clean stop
	reasoningCapability = "answer_in_reasoning"
	// Why a reply ended once every way to get something from the model was spent
	emptyExhausted = "empty_response_exhausted"
)

// Openings of thinking some models write into their text
var inlineThinking = regexp.MustCompile(`(?i)<think>|<thinking>|<reasoning>`)

// What becomes of a reply with nothing in it, as Blanked names it
const (
	// Its reasoning stood as the answer, as the route's model answers in its reasoning
	BlankPromoted = "promoted"
	// The text that streamed of it stood as the answer
	BlankStreamed = "streamed"
	// The words of the reply before it, whose calls all kept the agent's own bookkeeping, stood as the answer
	BlankEarlier = "earlier"
	// The model was told to go on with the results of its tool calls
	BlankNudged = "nudged"
	// Its reasoning went back to the model to go on to its answer
	BlankPrefilled = "prefilled"
	// It was asked again
	BlankRetried = "retried"
	// The same request gave the same nothing twice, so no retry was spent
	BlankRepeated = "repeated"
	// A fallback model took over
	BlankFallback = "fallback"
	// Every way was spent and the reply ended with nothing
	BlankExhausted = "exhausted"
)

// What became of a reply with nothing in it
type Blanked struct {
	Profile, Kind string
}

// Hands over what hears of what became of each reply with nothing in it, such as what measures the agent
func (a *Agent) Blanking(tell func(Blanked)) {
	a.hearing.mu.Lock()
	defer a.hearing.mu.Unlock()
	a.hearing.blanked = tell
}

// Tells what hears of it what became of a reply of the session with nothing in it
func (a *Agent) blanked(r *run, kind string) {
	a.hearing.mu.Lock()
	tell := a.hearing.blanked
	a.hearing.mu.Unlock()
	if tell != nil {
		tell(Blanked{Profile: r.profileName(), Kind: kind})
	}
}

// What the reply running did so far with the replies of the model that came back with nothing in them: the streak and its cost, the
// times one was sent back to go on from its reasoning, and whether the model was told once to go on with its tool results
type blanking struct {
	streak   empty.Streak
	prefills int
	nudged   bool
}

// What the turn does after a reply with no call was weighed for having nothing in it
type blankStep int

const (
	// The reply holds something, its own or what stood in for it, and goes on to the turn's other checks
	blankKept blankStep = iota
	// The step is taken again
	blankAgain
	// The reply ended
	blankDone
)

// What becomes of a reply with no call and nothing to show, in alpha's order before a retry is spent: its reasoning stands as the answer
// where the route's model answers in its reasoning. The text that streamed of it stands. The words of the reply before, whose calls all
// kept the agent's own bookkeeping, stand. Right after tool results the model is told once to go on with them. A reply of reasoning alone
// goes back to the model twice to go on to its answer. Then it is asked again, three times, once alone where one attempt cost Retry cost
// limit or more, at once no more where the same request gave the same nothing twice. Then a fallback model takes over. Then the reply ends
// saying so. A reply with something in it ends the streak
func (a *Agent) blank(ctx context.Context, store sessions.Store, r *run, settings *config.Config, th *turning, b *blanking,
	route provider.Route, response *provider.Response, reply *sessionsv1.Message, history []*sessionsv1.Message) (blankStep, error) {
	if strings.TrimSpace(thinkBlocks.ReplaceAllString(reply.GetText(), "")) != "" {
		b.streak.Reset()
		b.prefills = 0
		return blankKept, nil
	}
	reasoning := strings.TrimSpace(reply.GetReasoning())
	if response.FinishReason == "stop" && reasoning != "" && a.answersInReasoning(ctx, settings, route, b.prefills > 0) {
		log.Warn().Str("session", r.sessionID()).Str("model", route.Model).
			Msgf("Reasoning-only clean stop (%d chars), returning the reasoning as the final response", len(reasoning))
		reply.Text = terminal.RedactReply(settings, reasoning)
		a.blanked(r, BlankPromoted)
		return blankKept, nil
	}
	r.mu.Lock()
	partial := strings.TrimSpace(thinkBlocks.ReplaceAllString(r.text.String(), ""))
	r.mu.Unlock()
	if partial != "" {
		log.Info().Str("session", r.sessionID()).Msgf("Partial stream content delivered (%d chars), used as the final response", len(partial))
		a.tell(r, "The final message was empty, so the streamed text is used as the answer.")
		reply.Text = terminal.RedactReply(settings, partial)
		a.blanked(r, BlankStreamed)
		return blankKept, nil
	}
	if earlier := a.bookkept(history); earlier != "" {
		log.Info().Str("session", r.sessionID()).Msg("Empty follow-up after tool calls, using the prior reply's text as the final response")
		a.tell(r, "The model returned nothing after its tool calls, so its earlier text is used as the answer.")
		reply.Text = earlier
		b.streak.Reset()
		a.blanked(r, BlankEarlier)
		return blankKept, nil
	}
	inline := inlineThinking.MatchString(reply.GetText())
	if !b.nudged && !inline && afterTools(history) {
		b.nudged = true
		log.Info().Str("session", r.sessionID()).Msg("Empty response after tool calls, nudging the model to continue")
		a.tell(r, "The model returned nothing after its tool calls, so it is asked to continue with their results.")
		reply.Text, reply.Display, reply.FinishReason = emptyKept, "hidden", sentBack
		if err := a.append(store, r, reply); err != nil {
			return blankKept, err
		}
		if err := a.append(store, r, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: emptyToolNudge, Display: "hidden"}); err != nil {
			return blankKept, err
		}
		a.blanked(r, BlankNudged)
		return blankAgain, nil
	}
	structured := reasoning != "" || len(reply.GetCarriers()) > 0 || inline
	if structured && b.prefills < empty.Prefills {
		b.prefills++
		log.Info().Str("session", r.sessionID()).Msgf("Thinking-only response, prefilling to continue (%d/%d)", b.prefills, empty.Prefills)
		a.tell(r, fmt.Sprintf("The model returned only reasoning, so it is asked to continue to its answer, %d of %d.", b.prefills, empty.Prefills))
		reply.FinishReason = sentBack
		if err := a.append(store, r, reply); err != nil {
			return blankKept, err
		}
		a.blanked(r, BlankPrefilled)
		return blankAgain, nil
	}
	return a.retryBlank(ctx, store, r, settings, th, b, route, response, reply, structured)
}

// A reply with nothing in it however it was helped: asked again within the streak's budget after a wait, otherwise handed to a fallback
// model, else ended with what the guard has to say of the streak
func (a *Agent) retryBlank(ctx context.Context, store sessions.Store, r *run, settings *config.Config, th *turning, b *blanking,
	route provider.Route, response *provider.Response, reply *sessionsv1.Message, structured bool) (blankStep, error) {
	on := settings.GetBool(agentconfig.EmptyGuard)
	attempt := empty.Attempt{Model: route.Model, Provider: route.Provider, Finish: response.FinishReason, Seen: structured}
	var cost *big.Rat
	if usage := response.Usage; usage != nil && usage.Prompt() > 0 {
		attempt.Counted, attempt.Nothing = true, usage.Output+usage.Reasoning == 0
		cost = a.models.Host().Cost(ctx, settings, route, *usage).USD
	}
	b.streak.Record(attempt, cost)
	budget := empty.Budget(on, cost, empty.Limit(cast.ToFloat64(settings.Get(agentconfig.EmptyThreshold))))
	repeated := b.streak.Deterministic(on)
	if !repeated && b.streak.Retries() < budget {
		n := b.streak.Retried()
		wait := empty.Wait(n)
		costly := ""
		if budget < empty.Retries {
			costly = " One try costs Retry cost limit or more, so it is asked again once alone."
		}
		log.Warn().Str("session", r.sessionID()).Str("model", route.Model).
			Msgf("Empty response (no content or reasoning), retry %d/%d in %.1fs", n, budget, wait.Seconds())
		a.tell(r, fmt.Sprintf("The model answered nothing, so it is asked again, %d of %d.%s", n, budget, costly))
		if _, err := ladder.Wait(ctx, wait, func(left time.Duration) bool {
			r.waiting(fmt.Sprintf("⏳ The model answered nothing. Asking again in %s, %d of %d.", strs.Span(left.Round(time.Second)), n, budget))
			return true
		}); err != nil {
			r.waiting("")
			return blankKept, err
		}
		r.waiting("")
		r.restart()
		a.blanked(r, BlankRetried)
		return blankAgain, nil
	}
	if repeated {
		log.Warn().Str("session", r.sessionID()).Str("model", route.Model).Str("provider", route.Provider).Str("finish", response.FinishReason).
			Msg("Repeated empty response detected, skipping the remaining retries")
		a.tell(r, "⚠ The model keeps answering nothing to the same request, so it is not asked again, to spare paying for more of the same.")
		a.blanked(r, BlankRepeated)
	}
	if len(a.chain(settings)) > 0 {
		failed := &provider.APIError{Provider: route.Provider, Model: route.Model, Kind: provider.ErrEmptyResponse, Own: true,
			Message: "The model answered nothing however often it was asked."}
		a.tell(r, "⚠ The model keeps answering nothing, so a fallback model takes over.")
		if a.failover(ctx, r, settings, route, failed, "the model answered nothing") {
			b.streak.Reset()
			b.prefills, b.nudged = 0, false
			r.restart()
			a.blanked(r, BlankFallback)
			return blankAgain, nil
		}
	}
	if cost := b.streak.Cost(); cost != nil {
		usd, _ := cost.Float64()
		a.tell(r, fmt.Sprintf("These tries of nothing cost about $%.2f: a request is paid for its prompt even when no answer comes.", usd))
	}
	switch {
	case reply.GetReasoning() != "":
		log.Warn().Str("session", r.sessionID()).Msgf("Reasoning-only response after %d retries", b.streak.Retries())
		a.tell(r, "⚠ The model gave its reasoning but no answer after every try.")
	case len(a.chain(settings)) > 0:
		log.Warn().Str("session", r.sessionID()).Msgf("Empty response after %d retries and the fallback models", b.streak.Retries())
		a.tell(r, "The model answered nothing after every try and every fallback model.")
	default:
		log.Warn().Str("session", r.sessionID()).Msgf("Empty response after %d retries, no fallback models", b.streak.Retries())
		a.tell(r, "The model answered nothing after every try, and no fallback model is set to take over.")
	}
	a.blanked(r, BlankExhausted)
	th.exit = emptyExhausted
	reply.Text = ""
	return blankDone, a.answer(ctx, store, r, settings, reply)
}

// Told the model whose reply said it called a tool but carried no call, alpha's words, and how often in one reply at most
const (
	droppedNudge = "Your previous turn indicated a tool call but none was included. Do not narrate a plan or restate intent. Issue the " +
		"actual tool call now to continue the task."
	droppedRetries = 3
)

// A reply whose model said it called a tool but that carries no call is kept as interim and the model asked for the call, three times
// at most in one reply. true then
func (a *Agent) dropped(store sessions.Store, r *run, route provider.Route, response *provider.Response, reply *sessionsv1.Message,
	count *int) (bool, error) {
	if response.FinishReason != "tool_calls" || len(reply.GetToolCalls()) > 0 || *count >= droppedRetries {
		return false, nil
	}
	*count++
	log.Warn().Str("session", r.sessionID()).Str("model", route.Model).
		Msgf("finish_reason=tool_calls with no tool calls, asking for the call (retry %d/%d)", *count, droppedRetries)
	a.tell(r, fmt.Sprintf("The model announced a tool call without sending one. Asking again, %d of %d.", *count, droppedRetries))
	reply.FinishReason = sentBack
	if reply.GetText() == "" && reply.GetReasoning() == "" {
		reply.Text, reply.Display = emptyKept, "hidden"
	}
	if err := a.append(store, r, reply); err != nil {
		return false, err
	}
	return true, a.append(store, r, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: droppedNudge, Display: "hidden"})
}

// Words the reply before the one that came back with nothing wrote beside its calls, where every call of it kept the agent's own bookkeeping,
// such as its notes or its task list. Empty for none
func (a *Agent) bookkept(history []*sessionsv1.Message) string {
	for i := len(history) - 1; i >= 0; i-- {
		m := history[i]
		switch m.GetRole() {
		case sessionsv1.Role_ROLE_USER:
			return ""
		case sessionsv1.Role_ROLE_ASSISTANT:
			if len(m.GetToolCalls()) == 0 {
				return ""
			}
			for _, call := range m.GetToolCalls() {
				if def, ok := a.tools.Def(call.GetName()); !ok || !def.Housekeeping {
					return ""
				}
			}
			return strings.TrimSpace(thinkBlocks.ReplaceAllString(m.GetText(), ""))
		}
	}
	return ""
}

// Whether a tool's result is among the last few messages of the session
func afterTools(history []*sessionsv1.Message) bool {
	for _, m := range history[max(len(history)-emptyLookback, 0):] {
		if m.GetRole() == sessionsv1.Role_ROLE_TOOL {
			return true
		}
	}
	return false
}

// answersInReasoning reports whether the route's model gives its answer only as its reasoning on a clean stop, over chat completions when
// the provider does not set SkipEmptyRetry. It is true when the model's facts state it, and when the model did it again right after a
// request to continue to its answer, and the model's facts then keep it. The parameter again marks a reply that follows such a request.
func (a *Agent) answersInReasoning(ctx context.Context, settings *config.Config, route provider.Route, again bool) bool {
	if spec, ok := a.providers.RouteSpec(route); route.Mode != provider.ModeChatCompletions || ok && spec.SkipEmptyRetry {
		return false
	}
	if answers, known := a.facts(ctx, settings, route).Extra[reasoningCapability].(bool); known {
		return answers
	}
	if !again {
		return false
	}
	a.learn(settings, route, func(learned *provider.Facts) {
		if learned.Extra == nil {
			learned.Extra = map[string]any{}
		}
		learned.Extra[reasoningCapability] = true
	})
	log.Info().Str("model", route.Model).Str("provider", route.Provider).Msg("A model was learned to give its answer as its reasoning")
	return true
}
