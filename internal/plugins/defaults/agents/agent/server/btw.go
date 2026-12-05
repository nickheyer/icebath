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
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
)

// Helper model task a side question is answered on when the session's own request can't carry it, its own provider, model or endpoint
// unset leaving it on the session's model. The answer never touches the session: it is not streamed into the reply, not stored in the
// session and never fails the session over. Its tokens are counted to the session under this name
const sideTask = "btw"

type sides struct{}

func (sides) Tasks() []auxiliary.Task {
	return []auxiliary.Task{{Name: sideTask, Title: "Side questions", About: "The model that answers questions asked with /btw", Order: 62}}
}

// What the model answering a side question over a transcript is told
const sideInstructions = "You are the same AI assistant that is currently working inside the conversation transcribed below. The user " +
	"has asked a quick SIDE question with /btw while the main work continues.\nRules:\n- Answer ONLY the side " +
	"question. Do not continue, redo, or critique the main task.\n- Use the transcript as your primary context. It " +
	"is a snapshot and may not include the very latest activity.\n- If the transcript does not contain enough " +
	"information to answer, say so plainly instead of guessing.\n- Be concise and direct."

// What the session's own model is told after the session's messages, with the side question after it
const forkRules = "The user asked a quick SIDE question with /btw while the main work continues in the original session.\nRules:\n" +
	"- Answer ONLY the side question, using the conversation above as context. Do not continue, redo, or critique the main task.\n" +
	"- Do NOT call any tools. They are disabled for this side question. Answer directly in text.\n" +
	"- If the conversation does not contain enough information to answer, say so plainly instead of guessing.\n- Be concise and direct."

// What a tool call of a side question is answered with
const sideRefused = "Tools are disabled for this side question. Answer directly from the conversation, in text."

// Bounds of a side question: characters of one message and of the whole transcript sent over a transcript, the rounds over the session's
// own request, the tokens of an answer over a transcript, and how long a user's waits
const (
	sidePerMessage = 2000
	sideTranscript = 24000
	sideRounds     = 3
	sideTokens     = 2048
	sideTimeout    = 3 * time.Minute
)

// The last request a session's turn sent and the route it went on
type sentRequest struct {
	request *provider.Request
	route   provider.Route
}

// Keeps the request the session's turn is about to send, which a side question asks over
func (r *run) keepSent(request *provider.Request, route provider.Route) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sent = &sentRequest{request: request, route: route}
}

// What a side question came to
type Side struct {
	Text string
	// It was answered over the session's own last request, which keeps the provider's prompt cache, rather than over a transcript
	Forked bool
	// Tokens it took, every round of it
	Usage provider.Usage
}

// Answers a side question about the session without tools and without touching it: the answer is shown in the session once it comes,
// while the agent's own reply goes on
func (a *Agent) SideQuestion(ctx context.Context, id, question string) (string, error) {
	if question = strings.TrimSpace(question); question == "" {
		return "", errors.New("Type the question after /btw, such as /btw which file was that?")
	}
	r, err := a.run(id)
	if err != nil {
		return "", err
	}
	shown := strs.Line(question)
	started := a.aside(func() {
		ctx, cancel := context.WithTimeout(a.ctx, sideTimeout)
		defer cancel()
		side, err := a.Aside(ctx, id, question, "", 0)
		note := "**/btw** " + shown + "\n\n" + side.Text
		if err != nil {
			log.Warn().Str("session", id).Err(err).Msg("A side question failed")
			note = "**/btw** " + shown + "\n\n" + refusedMark + "The side question failed: " + maskedFailure(tui.Reason(err))
		}
		a.tell(r, note)
	})
	if !started {
		return "", errors.New("icebath is closing, so the side question was not asked.")
	}
	return "Asking on the side: “" + shown + "”. The answer shows here when it comes.", nil
}

// Answers a side question about the session as it stands, without touching it or what waits to be sent to it, its tokens
// counted to the session as a side question, of the asker when another than the user asks (btw:<asker>): first over the session's own
// last request with the question after it, which keeps the provider's prompt cache, tool calls refused and at most three rounds; else, or
// when that gives nothing, by the helper model of side questions over a transcript of it, its answer most tokens long (2048 for none). A
// session with no messages yet says so as the answer
func (a *Agent) Aside(ctx context.Context, id, question, asker string, most int) (Side, error) {
	if question = strings.TrimSpace(question); question == "" {
		return Side{}, errors.New("A side question needs text.")
	}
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
	return Side{Text: text}, nil
}

// Why a side question can't ask over the session's own request, which a transcript of it then stands in for
var errNoFork = errors.New("the session's own request can't carry the side question")

// The answer of a side question over the session's last request as it went: its system prompt, its tools and its messages up to the
// last reply that ended, then the question, on the route it went on so the provider's prompt cache holds. A tool call is answered with the
// refusal and the model asked again, at most three rounds. errNoFork when there is no such request, the session moved to another model since
// or its route runs turns of its own
func (a *Agent) sideFork(ctx context.Context, r *run, question, tag string) (Side, error) {
	r.mu.Lock()
	sent := r.sent
	r.mu.Unlock()
	if sent == nil || sent.request.Session != nil || a.transports.Holds(sent.route) {
		return Side{}, errNoFork
	}
	if _, route, err := a.current(r); err != nil || route.Provider != sent.route.Provider || route.Model != sent.route.Model ||
		route.BaseURL != sent.route.BaseURL || route.Mode != sent.route.Mode {
		return Side{}, errNoFork
	}
	messages := settledPrefix(sent.request.Messages)
	if !slices.ContainsFunc(messages, func(m *sessionsv1.Message) bool { return m.GetRole() == sessionsv1.Role_ROLE_ASSISTANT }) {
		return Side{}, errNoFork
	}
	messages = append(messages, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: forkRules + "\n\nSide question: " + question})
	client, err := a.transports.Client(sent.route)
	if err != nil {
		return Side{}, err
	}
	asked := sent.request
	side := Side{Forked: true}
	for round := 0; round < sideRounds; round++ {
		request := &provider.Request{Model: asked.Model, Messages: messages, Tools: asked.Tools, Temperature: asked.Temperature,
			MaxTokens: asked.MaxTokens, Reasoning: asked.Reasoning, SessionID: asked.SessionID, CacheScope: asked.CacheScope,
			StaticSystemPrefix: asked.StaticSystemPrefix, Extra: asked.Extra, Config: asked.Config, Source: asked.Source}
		started := time.Now()
		response, err := client.Stream(ctx, request, func(provider.StreamEvent) error { return nil })
		if err != nil {
			return Side{}, err
		}
		a.countUsage(r, sent.route, tag, response.Usage, time.Since(started))
		if response.Usage != nil {
			side.Usage = side.Usage.Add(*response.Usage)
		}
		reply := response.Message
		calls := reply.GetToolCalls()
		if len(calls) == 0 {
			side.Text = strings.TrimSpace(thinkBlocks.ReplaceAllString(reply.GetText(), ""))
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

// The messages of a request cut back to the last reply of the model that ended, with no tool call after it, so a question can follow
// them. Those before it kept as they went, which is the prefix the provider's prompt cache holds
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

// The helper model's answer to a side question about the transcript, on the session's settings and route, its tokens counted to the
// session under the tag and its answer most tokens long, 2048 for none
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
	text, err := helpers.Complete(ctx, auxiliary.Request{Task: sideTask, Messages: auxiliary.Prompt(sideInstructions, ask), MaxTokens: most})
	if err != nil {
		return "", err
	}
	if text = strings.TrimSpace(thinkBlocks.ReplaceAllString(text, "")); text == "" {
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
