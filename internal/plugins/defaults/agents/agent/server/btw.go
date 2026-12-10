package server

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/auxiliary"
	"github.com/nickheyer/icebath/v2/internal/contexts"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/skills"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/transport"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/lang"
	"github.com/nickheyer/icebath/v2/pkg/rpcerr"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type forkKey struct{}

// Marks ctx as running inside a detached fork (such as a side question) that nobody watches, so approvals refuse before prompting
func withFork(ctx context.Context, kind string) context.Context {
	return context.WithValue(ctx, forkKey{}, kind)
}

func forkOf(ctx context.Context) string {
	fork, _ := ctx.Value(forkKey{}).(string)
	return fork
}

// What detached fork ctx runs in, empty for a normal session turn
func forkContext(ctx context.Context) string {
	if fork := forkOf(ctx); fork != "" {
		return fork
	}
	if skills.Reviewing(ctx) {
		return "a background review"
	}
	return ""
}

// Helper model task that answers a side question when the session's own request can't be reused for it. With no provider, model or
// endpoint set for the task, the session's model answers. The answer never touches the session: it is not streamed into the reply, not
// stored in the session and never fails the session over. Its tokens count toward the session under this name
const sideTask = "btw"

type sides struct{}

func (sides) Tasks() []auxiliary.Task {
	return []auxiliary.Task{{Name: sideTask, Title: "Side questions", About: "The model that answers questions asked with /btw", Order: 62}}
}

// Instructions for the model that answers a side question over a transcript
const sideInstructions = "You are the same AI assistant that is currently working inside the conversation transcribed below. The user " +
	"has asked a quick SIDE question with /btw while the main work continues.\nRules:\n- Answer ONLY the side " +
	"question. Do not continue, redo, or critique the main task.\n- Use the transcript as your primary context. It " +
	"is a snapshot and may not include the very latest activity.\n- If the transcript does not contain enough " +
	"information to answer, say so plainly instead of guessing.\n- Be concise and direct."

// Rules sent to the session's own model after the session's messages, with the side question after them
const forkRules = "The user asked a quick SIDE question with /btw while the main work continues in the original session.\nRules:\n" +
	"- Answer ONLY the side question, using the conversation above as context. Do not continue, redo, or critique the main task.\n" +
	"- Do NOT call any tools. They are disabled for this side question. Answer directly in text.\n" +
	"- If the conversation does not contain enough information to answer, say so plainly instead of guessing.\n- Be concise and direct."

// Answer given to a tool call made during a side question
const sideRefused = "Tools are disabled for this side question. Answer directly from the conversation, in text."

// Limits on a side question: characters kept per message and for the whole transcript it asks over, rounds over the session's own
// request, the token budget for an answer over a transcript, and how long the answer may take
const (
	sidePerMessage = 2000
	sideTranscript = 24000
	sideRounds     = 3
	sideTokens     = 2048
	sideTimeout    = 3 * time.Minute
)

// The last request a session's turn sent, with its route
type sentRequest struct {
	request *provider.Request
	route   provider.Route
}

// Keeps a request and its route just before the session's turn sends them, so a side question can ask over the same request
func (r *run) keepSent(request *provider.Request, route provider.Route) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sent = &sentRequest{request: request, route: route}
}

// Result of a side question
type Side struct {
	Text string
	// It was answered over the session's own last request, which keeps the provider's prompt cache, rather than over a transcript
	Forked bool
	// Tokens it used across all its rounds
	Usage provider.Usage
}

// Answers a side question about the session without tools and without touching it. The answer shows in the session once it comes,
// while the agent's own reply keeps running. The side work outlives the request, so it carries the request's language, or the
// session's own when the request has no language, and a failure reads in that language
func (a *Agent) SideQuestion(ctx context.Context, id, question string) (string, error) {
	if question = strings.TrimSpace(question); question == "" {
		return "", errors.New("Type the question after /btw, such as /btw which file was that?")
	}
	r, err := a.run(id)
	if err != nil {
		return "", err
	}
	shown := strs.Line(question)
	spoken, _ := lang.Spoken(a.speaking(ctx, r))
	started := a.aside(func() {
		ctx, cancel := context.WithTimeout(lang.With(a.ctx, spoken), sideTimeout)
		defer cancel()
		side, err := a.Aside(ctx, id, question, "", 0)
		note := "**/btw** " + shown + "\n\n" + side.Text
		if err != nil {
			log.Warn().Str("session", id).Err(err).Msg("A side question failed")
			note = "**/btw** " + shown + "\n\n" + refusedMark + "The side question failed: " + sideFailure(ctx, r.profileName(), err)
		}
		a.tell(r, note)
	})
	if !started {
		return "", errors.New("icebath is closing, so the side question was not asked.")
	}
	return "Asking on the side: “" + shown + "”. The answer shows here when it comes.", nil
}

// Why a side question asked in the background failed. When its own time ran out or icebath closed, the reason says that in plain words.
// Any other failure is worded in the language the context carries, with anything secret in it masked
func sideFailure(ctx context.Context, profile string, err error) string {
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return "no answer came within " + strs.Span(sideTimeout) + "."
	case ctx.Err() != nil:
		return "icebath closed before the answer came."
	}
	return maskedFailure(profile, rpcerr.Reason(ctx, err))
}

// Answers a side question about the session in its current state, without touching the session or its queue. Its tokens count toward
// the session under the side question task, tagged with the asker (btw:<asker>) when someone other than the user asks. The first try
// asks over the session's own last request with the question after it, which keeps the provider's prompt cache, refuses tool calls and
// takes three rounds at most. When that can't run or gives nothing, the helper model for side questions answers over a transcript, and
// the answer is capped at most tokens, or 2048 when most is zero. A session with no messages yet gets a note that it has no history
func (a *Agent) Aside(ctx context.Context, id, question, asker string, most int) (Side, error) {
	if question = strings.TrimSpace(question); question == "" {
		return Side{}, errors.New("A side question needs text.")
	}
	ctx = withFork(ctx, "a side question")
	tag := sideTask
	if asker != "" {
		tag += ":" + asker
	}
	r, err := a.run(id)
	if err != nil {
		return Side{}, err
	}
	store, err := a.store()
	if err != nil {
		return Side{}, err
	}
	history, err := store.Messages(ctx, id, sessions.Model)
	if err != nil {
		return Side{}, err
	}
	if len(history) == 0 {
		return Side{Text: "This session has no history to ask about yet. Send it as a message instead."}, nil
	}
	side, err := a.sideFork(ctx, r, question, tag)
	switch {
	case err == nil && side.Text != "":
		// The answer is the model's text, which the session shows and keeps, so it is masked as a reply the session keeps
		side.Text = terminal.RedactReply(a.settings(r), side.Text)
		return side, nil
	case ctx.Err() != nil:
		return Side{}, ctx.Err()
	case err != nil && !errors.Is(err, errNoFork):
		log.Warn().Str("session", id).Err(err).Msg("A side question over the session's own request failed, so a transcript of it is asked")
	}
	text, err := a.sideAnswer(ctx, r, question, history, tag, most)
	if err != nil {
		return Side{}, err
	}
	return Side{Text: terminal.RedactReply(a.settings(r), text)}, nil
}

// Refusal for a side question that can't ask over the session's own request, so it asks over a transcript instead
var errNoFork = errors.New("the session's own request can't carry the side question")

// Answers a side question over the session's last request, sent again unchanged: the same system prompt, tools and messages up to the
// last finished reply, then the question, on the same route so the provider's prompt cache still applies. A tool call gets the refusal
// and the model is asked again, three rounds at most. errNoFork when there is no such request, the session moved to another model since,
// or its route runs its own turns
func (a *Agent) sideFork(ctx context.Context, r *run, question, tag string) (Side, error) {
	r.mu.Lock()
	sent := r.sent
	r.mu.Unlock()
	if sent == nil || sent.request.Session != nil || a.transports.Holds(sent.route) {
		return Side{}, errNoFork
	}
	instance, route, err := a.current(r)
	if err != nil || route.Provider != sent.route.Provider || route.Model != sent.route.Model || route.BaseURL != sent.route.BaseURL ||
		route.Mode != sent.route.Mode {
		return Side{}, errNoFork
	}
	messages := settledPrefix(sent.request.Messages)
	if !slices.ContainsFunc(messages, func(m *sessionsv1.Message) bool { return m.GetRole() == sessionsv1.Role_ROLE_ASSISTANT }) {
		return Side{}, errNoFork
	}
	messages = append(messages, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: forkRules + "\n\nSide question: " + question})
	messages = a.routeImages(r, instance.Spec, messages)
	client, err := a.transports.Client(sent.route)
	if err != nil {
		return Side{}, err
	}
	asked := sent.request
	// The side question asks over the same content, so it carries the limits that content puts on its use, those of the request too
	uses := slices.Compact(slices.Sorted(slices.Values(append(slices.Clone(asked.DataUse), contexts.DataUse(messages)...))))
	settings := a.settings(r)
	side := Side{Forked: true}
	for round := 0; round < sideRounds; round++ {
		request := &provider.Request{Model: asked.Model, Messages: a.healRequest(r, settings, messages), Tools: asked.Tools,
			Temperature: asked.Temperature, MaxTokens: asked.MaxTokens, Reasoning: asked.Reasoning, SessionID: asked.SessionID,
			CacheScope: asked.CacheScope, StaticSystemPrefix: asked.StaticSystemPrefix, WebSearch: asked.WebSearch, Extra: asked.Extra,
			Config: asked.Config, Source: asked.Source, SessionSystem: asked.SessionSystem, CacheTier: asked.CacheTier, DataUse: uses}
		started := time.Now()
		response, err := client.Stream(ctx, request, func(provider.StreamEvent) error { return nil })
		if err != nil {
			return Side{}, err
		}
		a.countReply(r, sent.route, tag, response, time.Since(started))
		if response.Usage != nil {
			side.Usage = side.Usage.Add(*response.Usage)
		}
		reply := response.Message
		calls := reply.GetToolCalls()
		if len(calls) == 0 {
			side.Text = strings.TrimSpace(transport.StripReasoning(reply.GetText()))
			return side, nil
		}
		messages = append(messages, reply)
		for _, call := range calls {
			messages = append(messages, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, ToolCallId: call.GetId(), ToolName: call.GetName(),
				Text: sideRefused})
		}
	}
	return side, nil
}

// Cuts a request's messages back to the model's last finished reply with no tool call after it, so a question can follow. Earlier
// messages stay unchanged, which keeps the prefix the provider's prompt cache already has
func settledPrefix(messages []*sessionsv1.Message) []*sessionsv1.Message {
	out := slices.Clone(messages)
	for len(out) > 0 {
		last := out[len(out)-1]
		if last.GetRole() == sessionsv1.Role_ROLE_ASSISTANT && len(last.GetToolCalls()) == 0 && strings.TrimSpace(last.GetText()) != "" {
			break
		}
		out = out[:len(out)-1]
	}
	return out
}

// Asks the helper model a side question about the transcript, on the session's settings and route. Its tokens count toward the session
// under the tag, and the answer is capped at most tokens, or 2048 when most is zero
func (a *Agent) sideAnswer(ctx context.Context, r *run, question string, history []*sessionsv1.Message, tag string, most int) (string,
	error) {
	_, route, err := a.current(r)
	if err != nil {
		return "", err
	}
	settings := a.settings(r)
	helpers := a.helpers(r, settings, route)
	helpers.Used = func(_ string, used provider.Route, usage provider.Usage) {
		a.countUsage(r, used, tag, &usage, 0)
	}
	if most <= 0 {
		most = sideTokens
	}
	ask := "Conversation transcript (snapshot):\n-----\n" + sideTranscriptOf(history, sideTranscript) + "\n-----\n\nSide question: " + question
	text, err := helpers.Complete(ctx, auxiliary.Request{Task: sideTask, Messages: auxiliary.Prompt(sideInstructions, ask), MaxTokens: most,
		DataUse: contexts.DataUse(history)})
	if err != nil {
		return "", err
	}
	if text = strings.TrimSpace(transport.StripReasoning(text)); text == "" {
		return "The model did not answer.", nil
	}
	return text, nil
}

// sideTranscriptOf returns a plain transcript of the session for the side question's helper model, fitted newest first to the budget,
// which keeps the helper's request small: tool calls named, system rows left out, each message cut at sidePerMessage with "..." after the
// cut, and "[earlier conversation omitted]" before a transcript that lost its oldest messages. The helper has no tools, and its rules tell
// it to say so when the transcript does not hold enough to answer.
func sideTranscriptOf(history []*sessionsv1.Message, budget int) string {
	var lines []string
	for _, m := range history {
		text := strings.TrimSpace(sentText(m))
		switch m.GetRole() {
		case sessionsv1.Role_ROLE_USER:
			if text != "" {
				lines = append(lines, "USER: "+strs.Clip(text, sidePerMessage))
			}
		case sessionsv1.Role_ROLE_ASSISTANT:
			if calls := m.GetToolCalls(); len(calls) > 0 {
				var names []string
				for _, call := range calls {
					names = append(names, call.GetName())
				}
				lines = append(lines, "ASSISTANT [called tools: "+strings.Join(names, ", ")+"]")
			}
			if text != "" {
				lines = append(lines, "ASSISTANT: "+strs.Clip(text, sidePerMessage))
			}
		case sessionsv1.Role_ROLE_TOOL:
			if text != "" {
				lines = append(lines, "TOOL RESULT: "+strs.Clip(text, sidePerMessage))
			}
		}
	}
	var kept []string
	used := 0
	for i := len(lines) - 1; i >= 0; i-- {
		size := utf8.RuneCountInString(lines[i]) + 1
		if used+size > budget && len(kept) > 0 {
			break
		}
		kept = append(kept, lines[i])
		used += size
	}
	if len(kept) == 0 {
		return "(no prior conversation)"
	}
	prefix := ""
	if len(kept) < len(lines) {
		prefix = "[earlier conversation omitted]\n"
	}
	for i, j := 0, len(kept)-1; i < j; i, j = i+1, j-1 {
		kept[i], kept[j] = kept[j], kept[i]
	}
	return prefix + strings.Join(kept, "\n")
}
