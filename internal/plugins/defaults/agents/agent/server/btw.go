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
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/lang"
	"github.com/nickheyer/icebath/v2/pkg/rpcerr"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type forkKey struct{}

// withFork marks ctx as running inside an unattended detached fork (such as a side question) so approval prompts are rejected immediately.
func withFork(ctx context.Context, kind string) context.Context {
	return context.WithValue(ctx, forkKey{}, kind)
}

func forkOf(ctx context.Context) string {
	fork, _ := ctx.Value(forkKey{}).(string)
	return fork
}

// forkContext returns the detached fork description for ctx, or "" for a normal session turn.
func forkContext(ctx context.Context) string {
	if fork := forkOf(ctx); fork != "" {
		return fork
	}
	if skills.Reviewing(ctx) {
		return "a background review"
	}
	return ""
}

// sideTask is the auxiliary task for side questions when the session request cannot be reused, falling back to the session model.
// Answers are never streamed into the reply, stored in history, or trigger failover, and tokens are billed to the session under this task.
const sideTask = "btw"

type sides struct{}

func (sides) Tasks() []auxiliary.Task {
	return []auxiliary.Task{{Name: sideTask, Title: "Side questions", About: "The model that answers questions asked with /btw", Order: 62}}
}

// sideInstructions prompts the auxiliary model when answering a side question from a transcript.
const sideInstructions = "You are the same AI assistant that is currently working inside the conversation transcribed below. The user " +
	"has asked a quick SIDE question with /btw while the main work continues.\nRules:\n- Answer ONLY the side " +
	"question. Do not continue, redo, or critique the main task.\n- Use the transcript as your primary context. It " +
	"is a snapshot and may not include the very latest activity.\n- If the transcript does not contain enough " +
	"information to answer, say so plainly instead of guessing.\n- Be concise and direct."

// forkRules is appended after the session messages when reusing the session model for a side question.
const forkRules = "The user asked a quick SIDE question with /btw while the main work continues in the original session.\nRules:\n" +
	"- Answer ONLY the side question, using the conversation above as context. Do not continue, redo, or critique the main task.\n" +
	"- Do NOT call any tools. They are disabled for this side question. Answer directly in text.\n" +
	"- If the conversation does not contain enough information to answer, say so plainly instead of guessing.\n- Be concise and direct."

// sideRefused is returned for any tool call attempted during a side question.
const sideRefused = "Tools are disabled for this side question. Answer directly from the conversation, in text."

// Side question limits: per-message and full-transcript character caps, max fork rounds, transcript-answer token budget, and timeout.
const (
	sidePerMessage = 2000
	sideTranscript = 24000
	sideRounds     = 3
	sideTokens     = 2048
	sideTimeout    = 3 * time.Minute
)

// sentRequest stores the last provider request and route sent by a session turn.
type sentRequest struct {
	request *provider.Request
	route   provider.Route
}

// keepSent records the request and route before sending so side questions can reuse them.
func (r *run) keepSent(request *provider.Request, route provider.Route) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sent = &sentRequest{request: request, route: route}
}

// Side contains the result of a side question.
type Side struct {
	Text string
	// Forked is true when answered by reusing the last session request (preserving the provider prompt cache) rather than a transcript.
	Forked bool
	// Usage is the total tokens consumed across all rounds.
	Usage provider.Usage
}

// SideQuestion runs a tool-free side question asynchronously and posts the answer to the session without interrupting the active turn.
// The background task preserves the request or session locale so failures are formatted in that language.
func (a *Agent) SideQuestion(ctx context.Context, id, question string) (string, error) {
	shown, _, err := a.askSide(ctx, id, question)
	if err != nil {
		return "", err
	}
	return "Asking on the side: “" + shown + "”. The answer will appear here when ready.", nil
}

// askSide starts a side question in the background and returns the question as shown and the task ID its answer carries. The
// answer is noted in the session and sent to its watchers as a side event (sides.go).
func (a *Agent) askSide(ctx context.Context, id, question string) (string, string, error) {
	if question = strings.TrimSpace(question); question == "" {
		return "", "", errors.New("Type the question after /btw, such as /btw which file was that?")
	}
	r, err := a.run(id)
	if err != nil {
		return "", "", err
	}
	// Each side question is a model call someone pays for, so a session and a profile have only so many being answered at once.
	if err := a.takeSide(r, sideBtw); err != nil {
		return "", "", err
	}
	shown, task := strs.Line(question), sideTaskID(sideBtw)
	spoken, _ := lang.Spoken(a.speaking(ctx, r))
	started := a.aside(func() {
		defer a.sideDone(r)
		ctx, cancel := context.WithTimeout(lang.With(a.ctx, spoken), sideTimeout)
		defer cancel()
		side, err := a.Aside(ctx, id, question, "", 0)
		result := &agentv1.SideResult{TaskId: task, Kind: sideBtw, Question: question, Text: side.Text}
		note := "**/btw** " + shown + "\n\n" + side.Text
		if err != nil {
			log.Warn().Str("session", id).Err(err).Msg("Side question failed")
			result.Text, result.Failed = "Side question failed: "+sideFailure(ctx, r.profileName(), err), true
			note = "**/btw** " + shown + "\n\n" + refusedMark + result.Text
		}
		a.sided(r, result, note)
	})
	if !started {
		a.sideDone(r)
		return "", "", errors.New("icebath is closing, so the side question was not sent.")
	}
	return shown, task, nil
}

// sideFailure formats a background side question error in the active locale with secrets redacted.
func sideFailure(ctx context.Context, profile string, err error) string {
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return "timed out after " + strs.Span(sideTimeout) + "."
	case ctx.Err() != nil:
		return "icebath closed before an answer arrived."
	}
	return maskedFailure(profile, rpcerr.Reason(ctx, err))
}

// Aside answers a side question against the current session without modifying history or the queue, billing tokens under sideTask
// (or btw:<asker>). It tries reusing the last session request (up to 3 rounds, no tools) to preserve the prompt cache, falling back
// to a transcript summary capped at most tokens (default 2048).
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
		// Redact secrets from the model response before displaying it in the session.
		side.Text = terminal.RedactReply(a.settings(r), side.Text)
		return side, nil
	case ctx.Err() != nil:
		return Side{}, ctx.Err()
	case err != nil && !errors.Is(err, errNoFork):
		log.Warn().Str("session", id).Err(err).Msg("Side question over session request failed, falling back to transcript")
	}
	text, err := a.sideAnswer(ctx, r, question, history, tag, most)
	if err != nil {
		return Side{}, err
	}
	return Side{Text: terminal.RedactReply(a.settings(r), text)}, nil
}

// errNoFork indicates the side question cannot reuse the session request and must fall back to a transcript.
var errNoFork = errors.New("session request cannot carry the side question")

// sideFork answers a side question by replaying the last request up to the last completed assistant message, preserving prompt caching.
// Tool calls are rejected with sideRefused for up to three rounds. It returns errNoFork if no request exists, the model changed, or the route is hosted.
func (a *Agent) sideFork(ctx context.Context, r *run, question, tag string) (Side, error) {
	r.mu.Lock()
	sent := r.sent
	r.mu.Unlock()
	if sent == nil || sent.request.Session != nil || a.transports.Holds(sent.route) {
		return Side{}, errNoFork
	}
	_, route, err := a.current(r)
	if err != nil || route.Provider != sent.route.Provider || route.Model != sent.route.Model || route.BaseURL != sent.route.BaseURL ||
		route.Mode != sent.route.Mode {
		return Side{}, errNoFork
	}
	messages := settledPrefix(sent.request.Messages)
	if !slices.ContainsFunc(messages, func(m *sessionsv1.Message) bool { return m.GetRole() == sessionsv1.Role_ROLE_ASSISTANT }) {
		return Side{}, errNoFork
	}
	messages = append(messages, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: forkRules + "\n\nSide question: " + question})
	messages = a.routeImages(r, sent.route, messages)
	client, err := a.transports.Client(sent.route)
	if err != nil {
		return Side{}, err
	}
	asked := sent.request
	// Combine data-use restrictions from both the original request and the side-question messages.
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

// settledPrefix trims messages back to the last completed assistant reply without pending tool calls, preserving the cached prefix.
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

// sideAnswer asks the auxiliary model a side question over a formatted transcript, billing tokens under tag with max tokens capped at most (default 2048).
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

// sideTranscriptOf builds a newest-first plain transcript within the character budget, omitting system messages and clipping long
// entries at sidePerMessage with a leading "[earlier conversation omitted]" marker if older messages do not fit.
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
