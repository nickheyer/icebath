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

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/contexts"
	"github.com/lotekrelay/icebath/v2/internal/models"
	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/empty"
	agentfailure "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/failure"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/ladder"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	runs "github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const (
	// Nudge sent when a model returns an empty response right after tool results.
	emptyToolNudge = "You just executed tool calls but returned an empty response. Please process the tool results above and continue with " +
		"the task."
	// Placeholder stored in hidden empty assistant messages before a nudge.
	emptyKept = "(empty)"
	// Number of recent messages checked for a preceding tool result.
	emptyLookback = 5
	// Facts.Extra key indicating that a model outputs its final answer inside its reasoning field.
	reasoningCapability = "answer_in_reasoning"
	// Turn exit reason when a model omits a reply to a notification.
	silentExit = "notification_no_reply"
	// Message categories for promoted reasoning answers and temporary turn-scoped nudges.
	promotedRow = "promoted"
	scaffoldRow = "scaffold"
)

// Outcome classifications passed to the Blanked observer callback.
const (
	// Reasoning text was promoted to the final answer.
	BlankPromoted = "promoted"
	// Streamed text became the final answer.
	BlankStreamed = "streamed"
	// Notification turn ended silently with no reply.
	BlankSilent = "silent"
	// Earlier reply text from a housekeeping-only turn was reused.
	BlankEarlier = "earlier"
	// Model was nudged to continue after tool results.
	BlankNudged = "nudged"
	// Model was nudged to finish its answer after reasoning-only output.
	BlankPrefilled = "prefilled"
	// Empty response was retried.
	BlankRetried = "retried"
	// Remaining retries were skipped after repeated identical empty responses.
	BlankRepeated = "repeated"
	// Failed over to a fallback model.
	BlankFallback = "fallback"
	// All retries and fallbacks were exhausted with an empty response.
	BlankExhausted = "exhausted"
)

// Blanked reports how an empty model response was handled for a profile.
type Blanked struct {
	Profile, Kind string
}

// Blanking registers a callback to observe empty-response handling outcomes.
func (a *Agent) Blanking(tell func(Blanked)) {
	a.hearing.mu.Lock()
	defer a.hearing.mu.Unlock()
	a.hearing.blanked = tell
}

// blanked emits a Blanked event to the registered observer.
func (a *Agent) blanked(r *run, kind string) {
	a.hearing.mu.Lock()
	tell := a.hearing.blanked
	a.hearing.mu.Unlock()
	if tell != nil {
		tell(Blanked{Profile: r.profileName(), Kind: kind})
	}
}

// blanking tracks retry streaks, reasoning prefills, and post-tool nudges within a turn.
type blanking struct {
	streak   empty.Streak
	prefills int
	nudged   bool
	// Ephemeral nudge appended to the next request and cleared after a response.
	hint string
	// Turn exit reason and reuse flag when the final reply reuses prior text.
	exit   string
	reused bool
}

// landed resets reasoning prefill counts and post-tool nudges after a tool call executes.
func (b *blanking) landed() {
	if b.prefills > 0 {
		b.prefills = 0
		b.streak.Reset()
	}
	b.nudged = false
}

// compacted resets retry and prefill counters after context compaction shrinks the prompt.
func (b *blanking) compacted() {
	b.streak.Reset()
	b.prefills = 0
}

// blankStep directs the turn loop after evaluating an empty response.
type blankStep int

const (
	// Reply has usable content, so proceed with turn checks.
	blankKept blankStep = iota
	// This retries the model request.
	blankAgain
	// Switched to a fallback model, retrying without counting against turn steps.
	blankSwitched
	// Turn finished.
	blankDone
)

// tailed appends hint to a cloned copy of the last user or tool message so stored history and cached prefixes stay unchanged.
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

// blank handles an empty model response by promoting reasoning, reusing streamed or prior text, ending silent notices, nudging/prefilling, or
// delegating to retryBlank.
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
	// A notification turn with no prior tool calls and an empty non-tool-call reply ends silently.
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
		a.tell(r, "The model returned an empty response after its tool calls, so its earlier text is used as the answer.")
		reply.Text = earlier
		reply.Reasoning = terminal.RedactReply(settings, reply.GetReasoning())
		// This hides the reused message if windows already saw the earlier text, while held turns reveal it after hooks run.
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
		a.tell(r, "The model returned an empty response after its tool calls, prompting it to continue.")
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
		a.tell(r, fmt.Sprintf("The model returned only reasoning, prompting it to finish its answer (%d of %d).", b.prefills, empty.Prefills))
		b.hint = unfinishedNudge
		r.restart()
		a.blanked(r, BlankPrefilled)
		return blankAgain, nil
	}
	return a.retryBlank(ctx, store, r, settings, th, b, route, response, reply, structured)
}

// retryBlank retries an empty response within budget, fails over to a fallback model, or records an empty-response failure without persisting
// the empty message.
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
			costly = " Single-retry budget applied because one attempt reached the retry cost limit."
		}
		seen := "no content or reasoning"
		if structured {
			seen = "reasoning but no visible content"
		}
		log.Warn().Str("session", r.sessionID()).Str("model", route.Model).
			Msgf("Empty response (%s), retry %d/%d in %.1fs", seen, n, budget, wait.Seconds())
		a.tell(r, fmt.Sprintf("The model returned an empty response. Retrying (%d of %d).%s", n, budget, costly))
		if _, err := ladder.Wait(ctx, wait, func(left time.Duration) bool {
			r.waiting(fmt.Sprintf("Empty model response. Retrying in %s (%d of %d).", strs.Span(left.Round(time.Second)), n, budget))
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
		a.warn(r, "Repeated empty responses to the same request, so the remaining retries are skipped.")
		a.blanked(r, BlankRepeated)
	}
	if a.fallbackLeft(r, settings) {
		log.Warn().Str("session", r.sessionID()).Str("model", route.Model).Str("provider", route.Provider).
			Msgf("Empty response after %d retries, attempting fallback", b.streak.Retries())
		failed := &provider.APIError{Provider: route.Provider, Model: route.Model, Kind: provider.ErrEmptyResponse, Reason: provider.ReasonEmpty,
			Own: true, Message: "The model repeatedly returned empty responses."}
		a.warn(r, "Repeated empty responses, so a fallback model takes over.")
		if a.failover(ctx, r, settings, route, failed, "empty model response") {
			b.streak.Reset()
			b.prefills, b.nudged = 0, false
			r.restart()
			a.blanked(r, BlankFallback)
			return blankSwitched, nil
		}
	}
	if cost := b.streak.Cost(); cost != nil {
		usd, _ := cost.Float64()
		a.tell(r, fmt.Sprintf("These empty retries cost about $%.2f (prompts are billed even when no reply is returned).", usd))
	}
	switch {
	case reply.GetReasoning() != "":
		log.Warn().Str("session", r.sessionID()).Msgf("Reasoning-only response after %d retries, keeping it out of the result (model=%s "+
			"provider=%s)", b.streak.Retries(), route.Model, route.Provider)
		a.warn(r, "The model returned reasoning without a final answer after all retries.")
	case len(a.chain(settings)) > 0:
		log.Warn().Str("session", r.sessionID()).Msgf("Empty response after %d retries and the fallback models (model=%s provider=%s)",
			b.streak.Retries(), route.Model, route.Provider)
		a.tell(r, "The model returned empty responses after all retries and fallback models.")
	default:
		log.Warn().Str("session", r.sessionID()).Msgf("Empty response after %d retries, no fallback models (model=%s provider=%s)",
			b.streak.Retries(), route.Model, route.Provider)
		a.tell(r, "The model returned empty responses after all retries, and no fallback models are configured.")
	}
	a.blanked(r, BlankExhausted)
	th.exit, th.final = agentfailure.ExitEmpty, ""
	// Clear streamed text since nothing is kept, then append an explanation if configured.
	r.restart()
	reply.Text = ""
	// The explanation message is appended without saving the empty model response.
	explained := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, FinishReason: reply.GetFinishReason()}
	a.explain(ctx, r, settings, explained)
	if explained.GetText() != "" {
		if err := a.append(store, r, explained); err != nil {
			return blankDone, err
		}
	}
	return blankDone, nil
}

// Nudge and retry limit when a model signals tool_calls without emitting any calls.
const (
	droppedNudge = "Your previous turn indicated a tool call but none was included. Do not narrate a plan or restate intent. Issue the " +
		"actual tool call now to continue the task."
	droppedRetries = 3
)

// dropped handles finish_reason=tool_calls without actual tool calls by saving an interim scaffold and prompting up to droppedRetries times.
func (a *Agent) dropped(store sessions.Store, r *run, route provider.Route, response *provider.Response, reply *sessionsv1.Message,
	count *int) (bool, error) {
	if response.FinishReason != "tool_calls" || len(reply.GetToolCalls()) > 0 || *count >= droppedRetries {
		*count = 0
		return false, nil
	}
	*count++
	log.Warn().Str("session", r.sessionID()).Str("model", route.Model).Str("provider", route.Provider).
		Msgf("finish_reason=tool_calls with no tool calls (narration only), asking for the call (retry %d/%d)", *count, droppedRetries)
	a.tell(r, fmt.Sprintf("The model indicated a tool call without sending one. Retrying (%d of %d).", *count, droppedRetries))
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

// bookkept returns earlier text from the preceding assistant message if all its tool calls were housekeeping tools.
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

// afterTools reports whether any of the last emptyLookback messages is a tool result.
func afterTools(history []*sessionsv1.Message) bool {
	for _, m := range history[max(len(history)-emptyLookback, 0):] {
		if m.GetRole() == sessionsv1.Role_ROLE_TOOL {
			return true
		}
	}
	return false
}

// noticeOpen reports whether row (or a message absorbing it) is the latest user message with no subsequent tool results.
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

// toolReplies counts assistant messages that include tool calls.
func toolReplies(history []*sessionsv1.Message) int {
	n := 0
	for _, m := range history {
		if m.GetRole() == sessionsv1.Role_ROLE_ASSISTANT && len(m.GetToolCalls()) > 0 {
			n++
		}
	}
	return n
}

// holdsCarrier reports whether m contains opaque provider carrier data.
func holdsCarrier(m *sessionsv1.Message) bool {
	for _, data := range m.GetCarriers() {
		if len(data) > 0 {
			return true
		}
	}
	return false
}

// answersInReasoning reports whether reasoning text on a clean stop can be promoted to the final answer, learning the capability for
// local chat-completion routes after a completion nudge.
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
	log.Info().Str("model", route.Model).Str("provider", route.Provider).Msg("Learned that this local model outputs its answer in reasoning")
	return true
}
