package extensions

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog/log"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/extensions"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/server"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/extensionsdk/wire"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// Validation limits for extension prompts, messages, and side questions.
const (
	mostQuestions = 10
	mostHeader    = 100
	mostText      = 2000
	mostChoice    = 200
	mostChoices   = 20
	mostMessage   = 100_000
	mostSide      = 4096
)

type answers struct {
	agent *server.Agent
	// host manages loaded extensions and dispatches calls to them.
	host *extensions.Extensions
}

// Register exposes agent tools, messaging, prompts, side questions, background forks, subagents, and delegation methods to extensions.
func Register(registry *extensions.Registry, agent *server.Agent) {
	asked := answers{agent: agent, host: registry.Host()}
	registry.Register(asked)
	// Clients call the methods extensions register through the agent's service.
	agent.Calling(asked)
}

func (answers) Runtimes() []extensions.Runtime { return nil }

// Bind returns the tool execution environment for a session or the extension's data folder.
func (a answers) Bind(ctx context.Context, asker extensions.Asker, session, cwd string) (*tools.Env, func(), error) {
	if session == "" && cwd == "" {
		cwd = asker.Data()
	}
	return a.agent.Bind(ctx, asker.Config, session, cwd, from(asker))
}

func (a answers) Answers() []extensions.Answer {
	return []extensions.Answer{
		{Request: &protocolv1.RunTool{}, Name: "run_tool", Grant: "tools", Noun: "the agent's tools",
			Trust:  "Runs the agent's tools in your sessions, subject to your approvals and rules.",
			Starts: true, Limit: 2 * time.Minute, Most: 10 * time.Minute, Often: 120, Together: 4, Serve: a.tool},
		{Request: &protocolv1.Send{}, Name: "send", Grant: "messages", Noun: "messages to your sessions",
			Trust: "Sends messages to your sessions as if you wrote them, triggering agent replies.", Starts: true, Limit: 30 * time.Second, Often: 30,
			Together: 2, Serve: a.send},
		{Request: &protocolv1.AskUser{}, Name: "ask_user", Grant: "questions", Noun: "questions to you",
			Trust: "Asks you questions in your sessions and reads your answers, including secrets.", Limit: 5 * time.Minute,
			Most: time.Hour, Often: 30, Together: 2, Serve: a.ask},
		{Request: &protocolv1.SideQuestion{}, Name: "side_question", Grant: "side_questions", Noun: "side questions to your agent",
			Trust:  "Asks your agent questions about your sessions. The model reads the full conversation and spends main-model tokens.",
			Starts: true, Limit: time.Minute, Most: 3 * time.Minute, Often: 10, Together: 1, Serve: a.side},
		{Request: &protocolv1.SessionFork{}, Name: "session_fork", Grant: "session_forks", Noun: forks, Trust: forking, Starts: true,
			Limit: time.Minute, Often: 10, Together: 1, Serve: a.fork},
		{Request: &protocolv1.ForkLook{}, Name: "fork_look", Grant: "session_forks", Noun: forks, Trust: forking, Often: 600, Serve: a.lookFork},
		{Request: &protocolv1.ForkWait{}, Name: "fork_wait", Grant: "session_forks", Noun: forks, Trust: forking, Limit: time.Hour, Together: 8,
			Serve: a.awaitFork},
		{Request: &protocolv1.ForkCancel{}, Name: "fork_cancel", Grant: "session_forks", Noun: forks, Trust: forking, Often: 60,
			Serve: a.cancelFork},
		{Request: &protocolv1.SubagentStart{}, Name: "subagent_start", Grant: "subagents", Noun: subagents, Trust: spawns,
			Starts: true, Limit: 30 * time.Second, Often: 10, Together: 2, Serve: a.spawn},
		{Request: &protocolv1.SubagentLook{}, Name: "subagent_look", Grant: "subagents", Noun: subagents, Trust: spawns, Often: 600,
			Serve: a.look},
		{Request: &protocolv1.SubagentWait{}, Name: "subagent_wait", Grant: "subagents", Noun: subagents, Trust: spawns, Limit: time.Minute,
			Most: time.Hour, Together: 8, Serve: a.await},
		{Request: &protocolv1.SubagentSteer{}, Name: "subagent_steer", Grant: "subagents", Noun: subagents, Trust: spawns, Often: 60,
			Serve: a.steer},
		{Request: &protocolv1.SubagentStop{}, Name: "subagent_stop", Grant: "subagents", Noun: subagents, Trust: spawns, Often: 60,
			Serve: a.stop},
		{Request: &protocolv1.DelegationMethods{}, Name: "delegation_methods", Grant: "delegation", Noun: places, Trust: switches, Often: 60,
			Serve: a.methods},
		{Request: &protocolv1.SetDelegationMethod{}, Name: "set_delegation_method", Grant: "delegation", Noun: places, Trust: switches,
			Often: 10, Together: 1, Serve: a.setMethod},
	}
}

// Grant label and trust description for subagent permissions.
const (
	subagents = "subagents in your sessions"
	spawns    = "Starts subagents in your sessions using session tools and tokens, and steers or stops subagents it started."
)

// Character limits for extension-started subagent goals and context.
const (
	mostGoal    = 16_000
	mostContext = 32_000
)

// by returns the caller identifier used for extension-owned subagents.
func by(asker extensions.Asker) string {
	return "extension:" + asker.Extension.Name
}

// spawn starts a background subagent for an extension-owned session.
func (a answers) spawn(ctx context.Context, asker extensions.Asker, request proto.Message) (proto.Message, error) {
	asked := request.(*protocolv1.SubagentStart)
	goal := strings.TrimSpace(asked.GetGoal())
	switch {
	case goal == "":
		return nil, errors.New("Subagent goal is required.")
	case utf8.RuneCountInString(goal) > mostGoal:
		return nil, fmt.Errorf("Subagent goal cannot exceed %d characters.", mostGoal)
	case utf8.RuneCountInString(asked.GetContext()) > mostContext:
		return nil, fmt.Errorf("Subagent context cannot exceed %d characters.", mostContext)
	}
	role := strings.TrimSpace(asked.GetRole())
	if role != "" && role != "leaf" && role != "orchestrator" {
		return nil, fmt.Errorf("Subagent role must be leaf or orchestrator, not %s.", role)
	}
	if err := asker.Owned(ctx, asked.GetSession()); err != nil {
		return nil, err
	}
	spawning := server.Spawning{Goal: goal, Context: asked.GetContext(), Toolsets: asked.GetToolsets(), Provider: asked.GetProvider(),
		Model: asked.GetModel(), Role: role, Report: asked.GetReport()}
	if schema := asked.GetOutputSchema(); schema != nil {
		spawning.Schema = schema.AsMap()
	}
	spawned, err := a.agent.Spawn(ctx, asker.Config, asked.GetSession(), by(asker), from(asker), spawning)
	if err != nil {
		return nil, err
	}
	return subagent(spawned), nil
}

// look returns the current state of an extension-started subagent.
func (a answers) look(ctx context.Context, asker extensions.Asker, request proto.Message) (proto.Message, error) {
	asked := request.(*protocolv1.SubagentLook)
	if err := asker.Owned(ctx, asked.GetSession()); err != nil {
		return nil, err
	}
	return known(a.agent.Subagent(asked.GetSession(), by(asker), asked.GetId()))
}

// await waits for an extension-started subagent to finish or time out.
func (a answers) await(ctx context.Context, asker extensions.Asker, request proto.Message) (proto.Message, error) {
	asked := request.(*protocolv1.SubagentWait)
	if err := asker.Owned(ctx, asked.GetSession()); err != nil {
		return nil, err
	}
	return known(a.agent.Await(ctx, asked.GetSession(), by(asker), asked.GetId()))
}

// steer sends steering input to an extension-started subagent.
func (a answers) steer(ctx context.Context, asker extensions.Asker, request proto.Message) (proto.Message, error) {
	asked := request.(*protocolv1.SubagentSteer)
	if err := asker.Owned(ctx, asked.GetSession()); err != nil {
		return nil, err
	}
	taken, reason := a.agent.SteerSubagent(asked.GetSession(), by(asker), asked.GetId(), asked.GetText())
	return &protocolv1.SubagentSteered{Taken: taken, Reason: reason}, nil
}

// stop cancels an extension-started subagent and returns its latest state.
func (a answers) stop(ctx context.Context, asker extensions.Asker, request proto.Message) (proto.Message, error) {
	asked := request.(*protocolv1.SubagentStop)
	if err := asker.Owned(ctx, asked.GetSession()); err != nil {
		return nil, err
	}
	a.agent.StopSubagent(asked.GetSession(), by(asker), from(asker), asked.GetId())
	return known(a.agent.Subagent(asked.GetSession(), by(asker), asked.GetId()))
}

// known maps server subagent lookup errors to protocol unknown errors.
func known(spawned server.Spawned, err error) (proto.Message, error) {
	if errors.Is(err, server.ErrNoSubagent) {
		return nil, wire.Unknown("%s", err.Error())
	}
	if err != nil {
		return nil, err
	}
	return subagent(spawned), nil
}

// subagent converts server.Spawned to the extension protocol representation.
func subagent(s server.Spawned) *protocolv1.Subagent {
	out := &protocolv1.Subagent{Id: s.ID, Delegation: s.Delegation, Session: s.Session, Goal: s.Goal, Role: s.Role, Model: s.Model,
		State: s.State, ToolCalls: int32(s.Calls), Tool: s.Tool, Doing: s.Doing, Done: s.Done, Summary: s.Summary, Error: s.Error,
		ApiCalls: int32(s.APICalls), Duration: s.Duration, InputTokens: s.Input, OutputTokens: s.Output, Cost: s.Cost}
	if !s.Started.IsZero() {
		out.Started = s.Started.Unix()
	}
	return out
}

// side answers an extension's side question about a session without mutating session history.
func (a answers) side(ctx context.Context, asker extensions.Asker, request proto.Message) (proto.Message, error) {
	asked := request.(*protocolv1.SideQuestion)
	question := strings.TrimSpace(asked.GetQuestion())
	switch {
	case question == "":
		return nil, errors.New("Side question text is required.")
	case utf8.RuneCountInString(question) > mostSide:
		return nil, fmt.Errorf("Side question cannot exceed %d characters.", mostSide)
	}
	if err := asker.Owned(ctx, asked.GetSession()); err != nil {
		return nil, err
	}
	side, err := a.agent.Aside(ctx, asked.GetSession(), question, asker.Extension.Name, int(max(asked.GetMaxTokens(), 0)))
	if err != nil {
		return nil, err
	}
	return &protocolv1.SideAnswer{Text: side.Text, Forked: side.Forked, Input: side.Usage.Input, Output: side.Usage.Output,
		CacheRead: side.Usage.CacheRead, CacheWrite: side.Usage.CacheWrite}, nil
}

// Grant label and trust description for background session forks.
const (
	forks   = "background runs of your agent"
	forking = "Runs your agent in the background on a session with this extension's tools (approvals denied), spending main-model tokens."
)

// heardLimit is the timeout for notifying an extension of a fork tool invocation.
const heardLimit = 5 * time.Second

// toolKind identifies registered extension tools for fork tool-call notifications, read from the message descriptor on first use.
var toolKind = sync.OnceValue(func() string { return extensions.KindOf(&protocolv1.Tool{}) })

// fork starts a background session fork scoped to the extension's tools and optional helper task.
func (a answers) fork(ctx context.Context, asker extensions.Asker, request proto.Message) (proto.Message, error) {
	asked := request.(*protocolv1.SessionFork)
	switch {
	case strings.TrimSpace(asked.GetPrompt()) == "":
		return nil, errors.New("Fork prompt is required.")
	case utf8.RuneCountInString(asked.GetPrompt()) > server.MostForkPrompt:
		return nil, fmt.Errorf("Fork prompt cannot exceed %d characters.", server.MostForkPrompt)
	}
	if err := asker.Owned(ctx, asked.GetSession()); err != nil {
		return nil, err
	}
	task := ""
	if named := strings.TrimSpace(asked.GetTask()); named != "" {
		owned, err := a.forkTask(asker, named)
		if err != nil {
			return nil, err
		}
		task = owned
	}
	spec := server.ForkSpec{Prompt: asked.GetPrompt(), Tools: asked.GetTools(), Iterations: int(asked.GetMaxIterations()),
		Budget: asked.GetInputBudget(), Task: task, Timeout: span(asked.GetTimeoutSeconds(), server.MostForkTimeout), Hears: a.heard(asker),
		Gone: a.gone(asker)}
	started, err := a.agent.StartFork(ctx, asker.Config, asked.GetSession(), asker.Extension.Name, a.own(asker), spec)
	if err != nil {
		return nil, err
	}
	return forkOf(started), nil
}

// lookFork returns the current state of an extension-owned fork.
func (a answers) lookFork(ctx context.Context, asker extensions.Asker, request proto.Message) (proto.Message, error) {
	f, err := a.ownFork(ctx, asker, request.(*protocolv1.ForkLook).GetId())
	if err != nil {
		return nil, err
	}
	return forkOf(f), nil
}

// awaitFork waits for an extension-owned fork to finish or time out.
func (a answers) awaitFork(ctx context.Context, asker extensions.Asker, request proto.Message) (proto.Message, error) {
	asked := request.(*protocolv1.ForkWait)
	if _, err := a.ownFork(ctx, asker, asked.GetId()); err != nil {
		return nil, err
	}
	if wait := span(asked.GetTimeoutSeconds(), time.Hour); wait > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, wait)
		defer cancel()
	}
	f, err := a.agent.WaitFork(ctx, asked.GetId())
	if errors.Is(err, server.ErrNoFork) {
		return nil, wire.Unknown("%s", err.Error())
	}
	if err != nil {
		return nil, err
	}
	return forkOf(f), nil
}

// cancelFork cancels an extension-owned fork and returns its latest state.
func (a answers) cancelFork(ctx context.Context, asker extensions.Asker, request proto.Message) (proto.Message, error) {
	id := request.(*protocolv1.ForkCancel).GetId()
	if _, err := a.ownFork(ctx, asker, id); err != nil {
		return nil, err
	}
	a.agent.CancelFork(id)
	f, ok := a.agent.LookFork(id)
	if !ok {
		return nil, wire.Unknown("%s", server.ErrNoFork.Error())
	}
	return forkOf(f), nil
}

// ownFork looks up a fork owned by asker's extension and profile, returning ErrNoFork otherwise.
func (a answers) ownFork(ctx context.Context, asker extensions.Asker, id string) (server.Fork, error) {
	f, ok := a.agent.LookFork(id)
	if !ok || f.Extension != asker.Extension.Name || f.Profile != asker.Config.Profile() || asker.Owned(ctx, f.Session) != nil {
		return server.Fork{}, wire.Unknown("%s", server.ErrNoFork.Error())
	}
	return f, nil
}

// forkTask resolves an extension-registered helper task by name or key, rejecting conflicts.
func (a answers) forkTask(asker extensions.Asker, asked string) (string, error) {
	guest, ok := a.host.Runs(asker.Config.Profile(), asker.Extension.Name)
	if !ok {
		return "", fmt.Errorf("%s is not running, so its helper tasks are unavailable for forks.", asker.Title())
	}
	for _, item := range extensions.Specs[protocolv1.AuxiliaryTask](guest) {
		name := strings.ToLower(strings.TrimSpace(cmp.Or(item.Spec.GetName(), item.Key)))
		if item.Key != asked && name != strings.ToLower(asked) {
			continue
		}
		task, ok := a.agent.HelperTask(asker.Config, name)
		switch {
		case !ok:
			return "", fmt.Errorf("Helper task %s from %s cannot run a fork: use only lowercase letters, digits, - and _ in its name.", asked, asker.Title())
		case task.From != from(asker):
			return "", fmt.Errorf("Helper task %s from %s cannot run a fork: %s already defines a task with that name.", name, asker.Title(), cmp.Or(task.From, "icebath"))
		}
		return name, nil
	}
	return "", fmt.Errorf("Extension %s has no registered helper task named %s.", asker.Title(), asked)
}

// own returns a callback listing tool names currently registered by asker's extension.
func (a answers) own(asker extensions.Asker) func() ([]string, bool) {
	profile, name := asker.Config.Profile(), asker.Extension.Name
	return func() ([]string, bool) {
		guest, ok := a.host.Runs(profile, name)
		if !ok {
			return nil, false
		}
		items := extensions.Specs[protocolv1.Tool](guest)
		names := make([]string, 0, len(items))
		for _, item := range items {
			names = append(names, cmp.Or(item.Spec.GetName(), item.Key))
		}
		return names, true
	}
}

// gone returns a watcher that invokes then once when asker's extension stops running in its profile.
func (a answers) gone(asker extensions.Asker) func(then func()) func() {
	profile, name := asker.Config.Profile(), asker.Extension.Name
	return func(then func()) func() {
		var once sync.Once
		check := func() {
			if _, ok := a.host.Runs(profile, name); !ok {
				once.Do(then)
			}
		}
		stop := a.host.Listen(func(changed string) {
			if changed == profile {
				check()
			}
		})
		check()
		return stop
	}
}

// heard returns a callback notifying the extension of each tool call made by its forks, logging and ignoring failures.
func (a answers) heard(asker extensions.Asker) func(ctx context.Context, fork, tool, arguments string) {
	profile, name := asker.Config.Profile(), asker.Extension.Name
	return func(ctx context.Context, fork, tool, arguments string) {
		guest, ok := a.host.Runs(profile, name)
		if !ok {
			return
		}
		key := tool
		for _, item := range extensions.Specs[protocolv1.Tool](guest) {
			if cmp.Or(item.Spec.GetName(), item.Key) == tool {
				key = item.Key
				break
			}
		}
		notice := &protocolv1.ForkTool{Fork: fork, Tool: tool, Arguments: arguments}
		if err := guest.Ask(ctx, toolKind(), key, notice, nil, heardLimit); err != nil && ctx.Err() == nil {
			log.Debug().Str("extension", name).Str("fork", fork).Str("tool", tool).Err(err).Msg("Failed to notify extension of fork tool call")
		}
	}
}

// forkOf converts server.Fork to the extension protocol representation.
func forkOf(f server.Fork) *protocolv1.Fork {
	return &protocolv1.Fork{Id: f.ID, Outcome: f.Outcome, Result: f.Result, Actions: f.Actions}
}

// span converts seconds to a duration capped at most, returning 0 for non-positive or NaN values.
func span(seconds float64, most time.Duration) time.Duration {
	if math.IsNaN(seconds) || seconds <= 0 {
		return 0
	}
	return time.Duration(min(seconds, most.Seconds()) * float64(time.Second))
}

// tool executes an agent tool in the requested session or working directory (defaulting to the extension's data folder).
func (a answers) tool(ctx context.Context, asker extensions.Asker, request proto.Message) (proto.Message, error) {
	asked := request.(*protocolv1.RunTool)
	if strings.TrimSpace(asked.GetName()) == "" {
		return nil, errors.New("Tool name is required.")
	}
	session, cwd := asked.GetSession(), asked.GetCwd()
	if session != "" {
		if err := asker.Owned(ctx, session); err != nil {
			return nil, err
		}
	} else if cwd == "" {
		cwd = asker.Data()
	}
	args, err := json.Marshal(asked.GetArgs().AsMap())
	if err != nil {
		return nil, err
	}
	return &protocolv1.Text{Text: a.agent.Tool(ctx, asker.Config, session, cwd, from(asker), asked.GetName(), string(args))}, nil
}

// send submits text as a user message to an extension-owned session.
func (a answers) send(ctx context.Context, asker extensions.Asker, request proto.Message) (proto.Message, error) {
	asked := request.(*protocolv1.Send)
	text := asked.GetText()
	switch {
	case strings.TrimSpace(text) == "":
		return nil, errors.New("Message text is required.")
	case utf8.RuneCountInString(text) > mostMessage:
		return nil, fmt.Errorf("Extension message cannot exceed %d characters.", mostMessage)
	}
	if err := asker.Owned(ctx, asked.GetSession()); err != nil {
		return nil, err
	}
	return nil, a.agent.Submit(ctx, asked.GetSession(), text, text)
}

// ask prompts the user in an extension-owned session and returns their answers.
func (a answers) ask(ctx context.Context, asker extensions.Asker, request proto.Message) (proto.Message, error) {
	asked := request.(*protocolv1.AskUser)
	questions, err := checked(asked.GetQuestions())
	if err != nil {
		return nil, err
	}
	if err := asker.Owned(ctx, asked.GetSession()); err != nil {
		return nil, err
	}
	reply, err := a.agent.Ask(ctx, asked.GetSession(), from(asker), questions)
	if why, ok := errors.AsType[server.Unanswerable](err); ok {
		return nil, wire.Unavailable("%s", why.Error())
	}
	if err != nil {
		return nil, err
	}
	out := &protocolv1.UserAnswers{Answers: map[string]*protocolv1.UserAnswer{}, Outcome: reply.Outcome}
	for id, values := range reply.Answers {
		out.Answers[id] = &protocolv1.UserAnswer{Values: values}
	}
	return out, nil
}

// checked validates and converts extension user questions into tools.Question slices.
func checked(asked []*protocolv1.UserQuestion) ([]tools.Question, error) {
	if len(asked) == 0 || len(asked) > mostQuestions {
		return nil, fmt.Errorf("Ask between 1 and %d questions at once, not %d.", mostQuestions, len(asked))
	}
	out := make([]tools.Question, 0, len(asked))
	seen := map[string]bool{}
	for i, q := range asked {
		id := strings.TrimSpace(q.GetId())
		if id == "" {
			id = strconv.Itoa(i + 1)
		}
		text, header := strings.TrimSpace(q.GetText()), strings.TrimSpace(q.GetHeader())
		switch {
		case seen[id]:
			return nil, fmt.Errorf("Duplicate question id %s.", id)
		case text == "":
			return nil, fmt.Errorf("Question %s has empty text.", id)
		case utf8.RuneCountInString(text) > mostText || utf8.RuneCountInString(header) > mostHeader:
			return nil, fmt.Errorf("Question %s exceeds limits (%d chars text, %d chars header).", id, mostText, mostHeader)
		case len(q.GetChoices()) > mostChoices:
			return nil, fmt.Errorf("Question %s has %d choices (maximum %d).", id, len(q.GetChoices()), mostChoices)
		case q.GetMany() && len(q.GetChoices()) == 0:
			return nil, fmt.Errorf("Question %s allows multiple selections but has no choices.", id)
		}
		for _, choice := range q.GetChoices() {
			if strings.TrimSpace(choice) == "" || utf8.RuneCountInString(choice) > mostChoice {
				return nil, fmt.Errorf("Question %s has a choice that is empty or exceeds %d characters.", id, mostChoice)
			}
		}
		seen[id] = true
		if header != "" && !strings.HasPrefix(text, header) {
			text = header + ": " + text
		}
		out = append(out, tools.Question{ID: id, Text: text, Choices: q.GetChoices(), MultiSelect: q.GetMany(), Secret: q.GetSecret()})
	}
	return out, nil
}

// from returns the display attribution string for an extension caller.
func from(asker extensions.Asker) string {
	return "the extension " + asker.Title()
}

// PostCard admits a card into a session the agent runs (extensions.Carder).
func (a answers) PostCard(ctx context.Context, cfg *config.Config, card extensions.Card) (bool, error) {
	return a.agent.PostCard(ctx, cfg, card)
}

// SessionEvent publishes an extension event to the watchers of a session the agent runs (extensions.Viewers).
func (a answers) SessionEvent(ctx context.Context, cfg *config.Config, session, extension, name string, payload *structpb.Struct) (bool,
	error) {
	return a.agent.SessionEvent(ctx, cfg, session, extension, name, payload)
}

// NoteOpen queues an activation note for the open sessions of a profile (extensions.Noter).
func (a answers) NoteOpen(ctx context.Context, cfg *config.Config, text string) int {
	return a.agent.NoteOpen(ctx, cfg, text)
}

// PostMessage shows an extension message in a session with no chat link (extensions.Poster). From is the posting extension's name.
func (a answers) PostMessage(ctx context.Context, cfg *config.Config, session, from, text string) (extensions.Post, bool, error) {
	return a.agent.PostMessage(ctx, cfg, session, from, text)
}

// EditMessage replaces a message PostMessage showed (extensions.Poster). From is the posting extension's name.
func (a answers) EditMessage(ctx context.Context, cfg *config.Config, session, from, message, text string) (extensions.Post, error) {
	return a.agent.EditMessage(ctx, cfg, session, from, message, text)
}
