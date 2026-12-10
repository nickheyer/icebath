package delegation

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/monitoring"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/transport"
	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const (
	// Longest the start of a turn and its stop may take
	startLimit = 2 * time.Minute
	stopLimit  = 15 * time.Second
	// Longest one ask of what the turn did waits inside the extension for something to happen, and what the call may take beyond it
	followWait  = 10 * time.Second
	followSlack = 20 * time.Second
	// Shortest and longest pause after an ask that came back at once with nothing, as an extension that runs as a module answers
	quietPause = 50 * time.Millisecond
	quietMost  = time.Second
)

// The transport of the turns of the subagents extensions run themselves, which keep the messages of each subagent's session
type carrier struct {
	subagents *subagents
}

func (c carrier) Factories() map[provider.APIMode]provider.Factory {
	return map[provider.APIMode]provider.Factory{mode: func(route provider.Route) (provider.Client, error) {
		extension, key, ok := addressed(route.BaseURL)
		if !ok {
			return nil, fmt.Errorf("The route of the subagent names no extension that runs it: %s", route.Shown())
		}
		return &client{subagents: c.subagents, route: route, extension: extension, key: key}, nil
	}}
}

// Whether the route is of a subagent an extension runs, whose messages the extension keeps
func (c carrier) Holds(route provider.Route) bool {
	return route.Mode == mode
}

// Has the extension compact the messages it keeps for the subagent's session, saying what came of it
func (c carrier) Compact(ctx context.Context, cfg *config.Config, route provider.Route, session string) (transport.Compaction, error) {
	extension, key, ok := addressed(route.BaseURL)
	if !ok {
		return transport.Compaction{}, fmt.Errorf("The route of the subagent names no extension that runs it: %s", route.Shown())
	}
	at := site{extension: extension, key: key, from: route.Address.As}
	var said protocolv1.Text
	if err := c.subagents.call(ctx, cfg, at, &protocolv1.DelegationCompact{Route: key, Session: session}, &said, startLimit); err != nil {
		return transport.Compaction{}, err
	}
	return transport.Compaction{Said: cmp.Or(strings.TrimSpace(said.GetText()), "The extension "+route.Address.As+" compacted the subagent's session.")}, nil
}

// Client of a route of a subagent an extension runs: each turn of the subagent is the extension's, followed as it goes
type client struct {
	subagents      *subagents
	route          provider.Route
	extension, key string
}

func (c *client) Route() provider.Route { return c.route }

// Runs one turn of the subagent on the extension: started with the messages so far, then followed until it ended, what it writes
// streamed, each step it takes stored as it comes, what the user sends meanwhile handed over and what it asks of the user answered
// through the session's approvals and questions. A turn the caller stops is stopped on the extension too
func (c *client) Stream(ctx context.Context, request *provider.Request, fn provider.StreamFunc) (*provider.Response, error) {
	cfg := request.Config
	if cfg == nil {
		cfg = c.subagents.host.Config("")
	}
	at := site{extension: c.extension, key: c.key, from: c.route.Address.As}
	if fn == nil {
		fn = func(provider.StreamEvent) error { return nil }
	}
	asked := &protocolv1.DelegationTurn{Route: c.key, Session: request.SessionID, Model: cmp.Or(request.Model, c.route.Model),
		Messages: request.Messages, MaxTokens: int32(request.MaxTokens)}
	if request.Session != nil {
		asked.Folder = request.Session.Folder
	}
	var started protocolv1.DelegationStarted
	if err := c.subagents.call(ctx, cfg, at, asked, &started, startLimit); err != nil {
		return nil, c.failed(err, "did not start the subagent's turn")
	}
	turn := started.GetTurn()
	c.subagents.counted(cfg.Profile(), 1)
	defer c.subagents.counted(cfg.Profile(), -1)
	f := &following{client: c, cfg: cfg, at: at, request: request, emit: fn, turn: turn}
	response, err := f.follow(ctx)
	if err != nil && ctx.Err() != nil {
		f.stop()
		return nil, ctx.Err()
	}
	return response, err
}

// Failure of a turn as the session reads it: the provider's, never the subagent's, naming the extension
func (c *client) failed(err error, what string) error {
	return &provider.APIError{Model: c.route.Model, Kind: provider.ErrServer, Own: true, Err: err,
		Message: fmt.Sprintf("The extension %s %s: %s", c.route.Address.As, what, strs.Full(err.Error()))}
}

// One turn being followed
type following struct {
	*client
	cfg     *config.Config
	at      site
	request *provider.Request
	emit    provider.StreamFunc
	turn    string
	// Text written and thinking done since the last step, which go with the next step or the answer
	held    string
	thought string
	// Answers to what the turn asked, handed over with the next ask
	answers []*protocolv1.DelegationAnswer
	// Steps stored as they began, by their ids
	begun map[string]bool
}

// Follows the turn until it ended, answering the response it came to
func (f *following) follow(ctx context.Context) (*provider.Response, error) {
	pause := quietPause
	for {
		began := time.Now()
		asked := &protocolv1.DelegationFollow{Turn: f.turn, Answers: f.answers, Wait: durationpb.New(followWait)}
		f.answers = nil
		if session := f.request.Session; session != nil && session.Guidance != nil {
			guidance, err := session.Guidance(ctx)
			if err != nil && ctx.Err() != nil {
				return nil, ctx.Err()
			}
			asked.Guidance = guidance
		}
		var events protocolv1.DelegationEvents
		if err := f.subagents.call(ctx, f.cfg, f.at, asked, &events, followWait+followSlack); err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, f.failed(err, "stopped answering for the subagent's turn")
		}
		for _, event := range events.GetEvents() {
			if err := f.event(event); err != nil {
				return nil, err
			}
		}
		for _, query := range events.GetQueries() {
			f.answers = append(f.answers, f.answer(ctx, query))
		}
		if events.GetDone() {
			return f.ended(&events)
		}
		if len(events.GetEvents()) > 0 || len(events.GetQueries()) > 0 || time.Since(began) >= quietPause {
			pause = quietPause
			continue
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(pause):
		}
		pause = min(pause*2, quietMost)
	}
}

// Hands on one thing the turn did: text and thinking streamed and held for what follows them, a step stored as it began and as it ended,
// and what a step does now and what the turn does shown as they come
func (f *following) event(event *protocolv1.DelegationEvent) error {
	if text := event.GetText(); text != "" {
		f.held += text
		if err := f.emit(provider.StreamEvent{Kind: provider.EventTextDelta, Text: text}); err != nil {
			return err
		}
	}
	if reasoning := event.GetReasoning(); reasoning != "" {
		f.thought += reasoning
		if err := f.emit(provider.StreamEvent{Kind: provider.EventReasoningDelta, Text: reasoning}); err != nil {
			return err
		}
	}
	if step := event.GetStep(); step != nil {
		if err := f.step(step); err != nil {
			return err
		}
	}
	if progress := event.GetProgress(); progress != nil && progress.GetText() != "" {
		if err := f.emit(provider.StreamEvent{Kind: provider.EventProgress, Text: progress.GetText(), Call: progress.GetStep(),
			Tool: progress.GetTool()}); err != nil {
			return err
		}
	}
	if activity := event.GetActivity(); activity != "" {
		return f.emit(provider.StreamEvent{Kind: provider.EventActivity, Text: activity})
	}
	return nil
}

// Stores a step of the turn: as it began, a message of the subagent calling the tool with what it wrote and thought since the last step,
// a call of the subagent's own that counts where the session's calls count; as it ended, what came of it. A step told only as it ended is
// stored as it began first, so its result always follows its call
func (f *following) step(step *protocolv1.DelegationStep) error {
	id := cmp.Or(step.GetId(), "extension_step_"+strs.Random(12))
	tool := cmp.Or(strings.TrimSpace(step.GetTool()), "extension_step")
	if !f.begun[id] {
		if f.begun == nil {
			f.begun = map[string]bool{}
		}
		f.begun[id] = true
		message := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: f.held, Reasoning: strings.TrimSpace(f.thought),
			ToolCalls: []*sessionsv1.ToolCall{{Id: id, Name: tool, Arguments: cmp.Or(step.GetArguments(), "{}")}}}
		f.held, f.thought = "", ""
		if err := f.emit(provider.StreamEvent{Kind: provider.EventStep, Message: message, Ran: true}); err != nil {
			return err
		}
	}
	if !step.GetEnded() {
		return nil
	}
	return f.emit(provider.StreamEvent{Kind: provider.EventStep, Message: &sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, ToolCallId: id,
		ToolName: tool, Text: step.GetResult(), Failed: step.GetFailed()}})
}

// Answers what the turn asks of the user through the session: leave for an action, decided by the session's rules and approvals, or
// answers to questions, which wait for the user. An answer that can't be had says why
func (f *following) answer(ctx context.Context, query *protocolv1.DelegationQuery) *protocolv1.DelegationAnswer {
	out := &protocolv1.DelegationAnswer{Id: query.GetId()}
	session := f.request.Session
	if questions := query.GetQuestions(); len(questions) > 0 {
		if session == nil || session.Ask == nil {
			out.Refusal = "Nobody can answer questions in this session."
			return out
		}
		asked := make([]provider.Question, 0, len(questions))
		for _, q := range questions {
			asked = append(asked, provider.Question{ID: q.GetId(), Header: q.GetHeader(), Text: q.GetText(), Choices: q.GetChoices(),
				Many: q.GetMany(), Secret: q.GetSecret()})
		}
		picked, err := session.Ask(ctx, asked)
		if err != nil {
			out.Refusal = strs.Full(err.Error())
			return out
		}
		out.Picks = map[string]*protocolv1.DelegationPicks{}
		for _, id := range slices.Sorted(maps.Keys(picked)) {
			out.Picks[id] = &protocolv1.DelegationPicks{Values: picked[id]}
		}
		out.Allowed = true
		return out
	}
	if session == nil || session.Approve == nil {
		out.Refusal = "Nobody can approve actions in this session, so the action may not go ahead."
		return out
	}
	action := provider.Action{Key: query.GetKey(), Description: query.GetDescription(), Target: query.GetTarget()}
	for _, edit := range query.GetEdits() {
		action.Edits = append(action.Edits, provider.Edit{Path: edit.GetPath(), Before: edit.Before, After: edit.After})
	}
	if err := session.Approve(ctx, action); err != nil {
		out.Refusal = err.Error()
		return out
	}
	out.Allowed = true
	return out
}

// The response a turn that ended came to: its answer with what was held since the last step, the tokens it took and the model that served
// it, or the failure it ended with
func (f *following) ended(events *protocolv1.DelegationEvents) (*provider.Response, error) {
	if failure := strings.TrimSpace(events.GetFailure()); failure != "" {
		return nil, &provider.APIError{Model: f.route.Model, Kind: provider.ErrServer, Own: true,
			Message: "The subagent the extension " + f.route.Address.As + " runs failed: " + strs.Full(failure)}
	}
	out := &provider.Response{Message: &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: cmp.Or(events.GetAnswer(), f.held),
		Reasoning: strings.TrimSpace(f.thought)}, FinishReason: "stop", Model: strings.TrimSpace(events.GetModel()),
		Compacted: events.GetCompacted()}
	if usage := events.GetUsage(); usage != nil {
		out.Usage = &provider.Usage{Input: usage.GetInput(), CacheRead: usage.GetCacheRead(), CacheWrite: usage.GetCacheWrite(),
			Output: usage.GetOutput(), Reasoning: usage.GetReasoning()}
	}
	return out, nil
}

// Stops the turn on the extension, once its caller stopped waiting for it, never starting the extension for it
func (f *following) stop() {
	ctx, cancel := context.WithTimeout(context.Background(), stopLimit)
	defer cancel()
	guest, ok := f.subagents.host.Runs(f.cfg.Profile(), f.extension)
	if !ok {
		return
	}
	if err := guest.Ask(ctx, kind, f.key, &protocolv1.DelegationStop{Turn: f.turn}, nil, stopLimit); err != nil && !errors.Is(err, context.Canceled) {
		warn(f.cfg.Profile(), f.route.Address.As, err)
	}
}

// What the ways of extensions measure: the turns of the subagents they run themselves running now
type counts struct {
	subagents *subagents
}

func (c counts) Metrics() []monitoring.Metric {
	return []monitoring.Metric{{Name: "icebath.extensions.subagents.turns", About: "Turns of subagents that extensions run themselves, running now",
		Unit: "{turn}", Kind: monitoring.Gauge, Labels: []monitoring.Label{{Name: "profile", Opaque: true}}, Read: c.read}}
}

// Turns running now, one point for each profile that runs any
func (c counts) read(context.Context) []monitoring.Point {
	c.subagents.mu.Lock()
	defer c.subagents.mu.Unlock()
	var out []monitoring.Point
	for _, profile := range slices.Sorted(maps.Keys(c.subagents.running)) {
		out = append(out, monitoring.Point{Labels: map[string]string{"profile": profile}, Value: float64(c.subagents.running[profile])})
	}
	return out
}

// Says in the log that an extension did not stop the turn of a subagent it runs, its words masked as every line of the log is
func warn(profile, from string, err error) {
	log.Warn().Str("profile", profile).Str("extension", from).Err(err).Msg("The extension of a subagent did not stop its turn")
}
