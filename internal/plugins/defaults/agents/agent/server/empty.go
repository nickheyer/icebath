package server

import (
	"context"
	"fmt"
	"math/big"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/contexts"
	"github.com/nickheyer/icebath/v2/internal/models"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/empty"
	agentfailure "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/failure"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/ladder"
	"github.com/nickheyer/icebath/v2/internal/provider"
	runs "github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/transport"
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
	// Why a reply ended with nothing on a notice the model had nothing to add to
	silentExit = "notification_no_reply"
	// Category of a row that holds the model's reasoning as its answer, and of a nudge that lives within its turn, which the model is not
	// sent once a later turn started
	promotedRow = "promoted"
	scaffoldRow = "scaffold"
)

// What becomes of a reply with nothing in it, as Blanked names it
const (
	// Its reasoning stood as the answer, as the route's model answers in its reasoning
	BlankPromoted = "promoted"
	// The text that streamed of it stood as the answer
	BlankStreamed = "streamed"
	// The turn answered a notice the model had nothing to add to, and ended quietly
	BlankSilent = "silent"
	// The words of the reply before it, whose calls all kept the agent's own bookkeeping, stood as the answer
	BlankEarlier = "earlier"
	// The model was told to go on with the results of its tool calls
	BlankNudged = "nudged"
	// The model was reminded to go on from its reasoning to its answer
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
// times the model was reminded to go on from its reasoning, and whether it was told once to go on with its tool results
type blanking struct {
	streak   empty.Streak
	prefills int
	nudged   bool
	// Nudge the next request carries after what the model reads last, which is never stored and is emptied once a call answered
	hint string
	// Why the turn ends when the reply weighed last stands as its answer, and whether that reply is text the windows were already shown.
	// Empty and false for a reply that holds the model's own answer
	exit   string
	reused bool
}

// landed starts the counts over once a reply's tool calls landed: the reminders to go on from reasoning, with the retries of the streak
// when a reminder was sent, and the nudge after tool results, which a later round of tools may need again
func (b *blanking) landed() {
	if b.prefills > 0 {
		b.prefills = 0
		b.streak.Reset()
	}
	b.nudged = false
}

// compacted starts the streak and the reminders over once a compaction made the request smaller, so the smaller request gets retries and
// reminders of its own
func (b *blanking) compacted() {
	b.streak.Reset()
	b.prefills = 0
}

// What the turn does after a reply with no call was weighed for having nothing in it
type blankStep int

const (
	// The reply holds something, its own or what stood in for it, and goes on to the turn's other checks
	blankKept blankStep = iota
	// The step is taken again
	blankAgain
	// A fallback model took over, and the step is taken again on it without counting against the turn's steps
	blankSwitched
	// The reply ended
	blankDone
)

// tailed returns the messages of a request with the hint added after what the model reads of the last message, when that is a user message
// or a tool result. The last message is copied, so the stored rows and the cached prefix stay as they are. Without a hint, or with any
// other last message, the messages come back as they are
func tailed(messages []*sessionsv1.Message, hint string) []*sessionsv1.Message {
	n := len(messages)
	if hint == "" || n == 0 {
		return messages
	}
	if role := messages[n-1].GetRole(); role != sessionsv1.Role_ROLE_USER && role != sessionsv1.Role_ROLE_TOOL {
		return messages
	}
	last := contexts.Copy(messages[n-1])
	last.Text, last.Sent = hint, ""
	if text := contexts.Text(messages[n-1]); text != "" {
		last.Text = text + "\n\n" + hint
	}
	out := slices.Clone(messages)
	out[n-1] = last
	return out
}

// What becomes of a reply with no call and nothing to show, in alpha's order before a retry is spent: its reasoning stands as the answer
// where the route's model answers in its reasoning. The text that streamed of it stands. A notice the model added nothing to ends quietly.
// The words of the reply before, whose calls all kept the agent's own bookkeeping, stand. Right after tool results the model is told once
// to go on with them. A reply of reasoning alone is reminded twice to go on to its answer. The nudge and the reminder go with the next
// request alone and are never stored. Then it is asked again, three times, once alone where one attempt cost Retry cost limit or more, at
// once no more where the same request gave the same nothing twice. Then a fallback model takes over. Then the reply ends saying so,
// storing nothing. A reply with something in it ends the streak
func (a *Agent) blank(ctx context.Context, store sessions.Store, r *run, settings *config.Config, th *turning, b *blanking,
	route provider.Route, response *provider.Response, reply *sessionsv1.Message, history []*sessionsv1.Message) (blankStep, error) {
	b.exit, b.reused = "", false
	if strings.TrimSpace(transport.StripReasoning(reply.GetText())) != "" {
		b.streak.Reset()
		b.prefills = 0
		return blankKept, nil
	}
	reasoning := strings.TrimSpace(reply.GetReasoning())
	if response.FinishReason == "stop" && reasoning != "" && a.answersInReasoning(ctx, settings, route, b.prefills > 0, response.Sealed) {
		log.Warn().Str("session", r.sessionID()).Msgf("Reasoning-only clean stop (%d chars), returning the reasoning as the final response "+
			"(model=%s provider=%s api_calls=%d tool_turns=%d)", len(reasoning), route.Model, route.Provider, th.calls, toolReplies(history))
		reply.Text = terminal.RedactReply(settings, reasoning)
		reply.Reasoning = terminal.RedactReply(settings, reply.GetReasoning())
		reply.Category = promotedRow
		b.streak.Reset()
		b.prefills = 0
		a.blanked(r, BlankPromoted)
		return blankKept, nil
	}
	r.mu.Lock()
	partial := strings.TrimSpace(transport.StripReasoning(r.text.String()))
	r.mu.Unlock()
	if partial != "" {
		log.Info().Str("session", r.sessionID()).Msgf("Partial stream content delivered (%d chars), used as the final response", len(partial))
		a.tell(r, "The final message was empty, so the streamed text is used as the answer.")
		reply.Text = terminal.RedactReply(settings, partial)
		reply.Reasoning = terminal.RedactReply(settings, reply.GetReasoning())
		b.exit = agentfailure.ExitPartial
		b.streak.Reset()
		b.prefills = 0
		a.blanked(r, BlankStreamed)
		return blankKept, nil
	}
	// A notice the model answered with nothing, before it called any tool, means it has nothing to add: no nudge, no paid retry and no
	// other model. The reply closes the turn with the word for silence, so the next message is never read as part of the notice. A reply
	// that announced a call it did not send is a dropped action, which the steps below recover
	if th.notice && response.FinishReason != "tool_calls" && noticeOpen(history, th.row) {
		log.Info().Str("session", r.sessionID()).Msg("Empty response on a notice turn, ending the turn without a reply")
		reply.Text, reply.Display, reply.FinishReason = runs.Silent, "hidden", response.FinishReason
		reply.Reasoning = terminal.RedactReply(settings, reply.GetReasoning())
		if err := a.append(store, r, reply); err != nil {
			return blankKept, err
		}
		th.exit, th.final = silentExit, ""
		a.blanked(r, BlankSilent)
		return blankDone, nil
	}
	if earlier := a.bookkept(history); earlier != "" {
		log.Info().Str("session", r.sessionID()).Msg("Empty follow-up after tool calls, using the prior reply's text as the final response")
		a.tell(r, "The model returned nothing after its tool calls, so its earlier text is used as the answer.")
		reply.Text = earlier
		reply.Reasoning = terminal.RedactReply(settings, reply.GetReasoning())
		// The windows were shown the words with the reply before, so the answer that repeats them is kept from them. A held turn showed
		// none of it, and shows the answer once its hooks rewrote it
		if !th.held {
			reply.Display, b.reused = "hidden", true
		}
		b.exit = agentfailure.ExitPrior
		b.streak.Reset()
		a.blanked(r, BlankEarlier)
		return blankKept, nil
	}
	inline := transport.OpensReasoning(reply.GetText())
	if !b.nudged && !inline && afterTools(history) {
		b.nudged = true
		log.Info().Str("session", r.sessionID()).Msg("Empty response after tool calls, nudging the model to continue")
		a.tell(r, "The model returned nothing after its tool calls, so it is asked to continue with their results.")
		b.hint = emptyToolNudge
		r.restart()
		a.blanked(r, BlankNudged)
		return blankAgain, nil
	}
	structured := reasoning != "" || holdsCarrier(reply) || inline
	if structured && b.prefills < empty.Prefills {
		b.prefills++
		log.Info().Str("session", r.sessionID()).Msgf("Thinking-only response (no visible content), requesting completion (%d/%d)", b.prefills,
			empty.Prefills)
		a.tell(r, fmt.Sprintf("The model returned only reasoning, so it is asked to continue to its answer, %d of %d.", b.prefills, empty.Prefills))
		b.hint = unfinishedNudge
		r.restart()
		a.blanked(r, BlankPrefilled)
		return blankAgain, nil
	}
	return a.retryBlank(ctx, store, r, settings, th, b, route, response, reply, structured)
}

// A reply with nothing in it however it was helped: asked again within the streak's budget after a wait, otherwise handed to a fallback
// model, else ended with what the guard has to say of the streak. The reply that ends is not stored, since a reply with nothing in it is
// one strict providers refuse when it is sent back
func (a *Agent) retryBlank(ctx context.Context, store sessions.Store, r *run, settings *config.Config, th *turning, b *blanking,
	route provider.Route, response *provider.Response, reply *sessionsv1.Message, structured bool) (blankStep, error) {
	on := settings.GetBool(agentconfig.EmptyGuard)
	attempt := empty.Attempt{Model: route.Model, Provider: route.Provider, Finish: response.FinishReason, Seen: structured}
	var cost *big.Rat
	if usage := response.Usage; usage != nil {
		if usage.Prompt() > 0 {
			attempt.Counted, attempt.Nothing = true, usage.Output+usage.Reasoning == 0
		}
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
		seen := "no content or reasoning"
		if structured {
			seen = "reasoning but no visible content"
		}
		log.Warn().Str("session", r.sessionID()).Str("model", route.Model).
			Msgf("Empty response (%s), retry %d/%d in %.1fs", seen, n, budget, wait.Seconds())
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
	if a.fallbackLeft(r, settings) {
		log.Warn().Str("session", r.sessionID()).Str("model", route.Model).Str("provider", route.Provider).
			Msgf("Empty response after %d retries, attempting fallback", b.streak.Retries())
		failed := &provider.APIError{Provider: route.Provider, Model: route.Model, Kind: provider.ErrEmptyResponse, Reason: provider.ReasonEmpty,
			Own: true, Message: "The model answered nothing however often it was asked."}
		a.tell(r, "⚠ The model keeps answering nothing, so a fallback model takes over.")
		if a.failover(ctx, r, settings, route, failed, "the model answered nothing") {
			b.streak.Reset()
			b.prefills, b.nudged = 0, false
			r.restart()
			a.blanked(r, BlankFallback)
			return blankSwitched, nil
		}
	}
	if cost := b.streak.Cost(); cost != nil {
		usd, _ := cost.Float64()
		a.tell(r, fmt.Sprintf("These tries of nothing cost about $%.2f: a request is paid for its prompt even when no answer comes.", usd))
	}
	switch {
	case reply.GetReasoning() != "":
		log.Warn().Str("session", r.sessionID()).Msgf("Reasoning-only response after %d retries, keeping it out of the result (model=%s "+
			"provider=%s)", b.streak.Retries(), route.Model, route.Provider)
		a.tell(r, "⚠ The model gave its reasoning but no answer after every try.")
	case len(a.chain(settings)) > 0:
		log.Warn().Str("session", r.sessionID()).Msgf("Empty response after %d retries and the fallback models (model=%s provider=%s)",
			b.streak.Retries(), route.Model, route.Provider)
		a.tell(r, "The model answered nothing after every try and every fallback model.")
	default:
		log.Warn().Str("session", r.sessionID()).Msgf("Empty response after %d retries, no fallback models (model=%s provider=%s)",
			b.streak.Retries(), route.Model, route.Provider)
		a.tell(r, "The model answered nothing after every try, and no fallback model is set to take over.")
	}
	a.blanked(r, BlankExhausted)
	th.exit, th.final = agentfailure.ExitEmpty, ""
	// What streamed of the reply goes, as nothing of it is kept, and the user is told why the reply ended where they ask for that
	r.restart()
	reply.Text = ""
	// The explanation is the reply the turn ends with, which the model reads as an empty reply. Nothing the model sent is kept
	explained := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, FinishReason: reply.GetFinishReason()}
	a.explain(ctx, r, settings, explained)
	if explained.GetText() != "" {
		if err := a.append(store, r, explained); err != nil {
			return blankDone, err
		}
	}
	return blankDone, nil
}

// Told the model whose reply said it called a tool but carried no call, alpha's words, and how often in a row at most
const (
	droppedNudge = "Your previous turn indicated a tool call but none was included. Do not narrate a plan or restate intent. Issue the " +
		"actual tool call now to continue the task."
	droppedRetries = 3
)

// A reply whose model said it called a tool but that carries no call is kept as interim and the model asked for the call, three times in
// a row at most, both rows scaffolding the model is not sent once a later turn started. true then. Any other reply starts the count over
func (a *Agent) dropped(store sessions.Store, r *run, route provider.Route, response *provider.Response, reply *sessionsv1.Message,
	count *int) (bool, error) {
	if response.FinishReason != "tool_calls" || len(reply.GetToolCalls()) > 0 || *count >= droppedRetries {
		*count = 0
		return false, nil
	}
	*count++
	log.Warn().Str("session", r.sessionID()).Str("model", route.Model).Str("provider", route.Provider).
		Msgf("finish_reason=tool_calls with no tool calls (narration only), asking for the call (retry %d/%d)", *count, droppedRetries)
	a.tell(r, fmt.Sprintf("The model announced a tool call without sending one. Asking again, %d of %d.", *count, droppedRetries))
	reply.FinishReason, reply.Category = sentBack, scaffoldRow
	if reply.GetText() == "" && reply.GetReasoning() == "" {
		reply.Text, reply.Display = emptyKept, "hidden"
	}
	if err := a.append(store, r, reply); err != nil {
		return false, err
	}
	return true, a.append(store, r, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: droppedNudge, Display: "hidden",
		Category: scaffoldRow})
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
			return strings.TrimSpace(transport.StripReasoning(m.GetText()))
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

// Whether the message of the row is the last one the session was sent, with no tool result after it: the model did nothing yet about
// the notice the row holds. A message read as part of another, as the read of the session joins two in a row, counts as that one
func noticeOpen(history []*sessionsv1.Message, row int64) bool {
	if row <= 0 {
		return false
	}
	for _, m := range slices.Backward(history) {
		switch m.GetRole() {
		case sessionsv1.Role_ROLE_TOOL:
			return false
		case sessionsv1.Role_ROLE_USER:
			return m.GetId() == row || slices.Contains(m.GetAbsorbedIds(), row)
		}
	}
	return false
}

// Replies of the model that called tools among the messages
func toolReplies(history []*sessionsv1.Message) int {
	n := 0
	for _, m := range history {
		if m.GetRole() == sessionsv1.Role_ROLE_ASSISTANT && len(m.GetToolCalls()) > 0 {
			n++
		}
	}
	return n
}

// Whether a message holds a provider's record of its own, such as reasoning it keeps encrypted
func holdsCarrier(m *sessionsv1.Message) bool {
	for _, data := range m.GetCarriers() {
		if len(data) > 0 {
			return true
		}
	}
	return false
}

// answersInReasoning reports whether the reasoning of a clean stop on the route may stand as the answer. A field name is no proof of what
// it holds: aggregators and many adapters carry private thinking as reasoning. So only chat completions qualifies, never through an
// aggregator, never on a provider that sets SkipEmptyRetry, and never for sealed reasoning, a summary another model wrote. Then the model's
// stated fact decides. Without one, a model on a local route that did it again right after a reminder to go on to its answer is learned to
// answer in its reasoning, and its facts keep that. again marks a reply that follows such a reminder
func (a *Agent) answersInReasoning(ctx context.Context, settings *config.Config, route provider.Route, again, sealed bool) bool {
	if route.Mode != provider.ModeChatCompletions || sealed {
		return false
	}
	if spec, ok := a.providers.RouteSpec(route); ok && (spec.Aggregator || spec.SkipEmptyRetry) {
		return false
	}
	if answers, known := a.facts(ctx, settings, route).Extra[reasoningCapability].(bool); known {
		return answers
	}
	if !again || !route.Local && !models.Local(route.BaseURL) {
		return false
	}
	a.learn(settings, route, func(learned *provider.Facts) {
		if learned.Extra == nil {
			learned.Extra = map[string]any{}
		}
		learned.Extra[reasoningCapability] = true
	})
	log.Info().Str("model", route.Model).Str("provider", route.Provider).Msg("A model on a local route was learned to give its answer as its reasoning")
	return true
}
