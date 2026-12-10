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

	"github.com/nickheyer/icebath/v2/internal/extensions"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/server"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/extensionsdk/wire"
	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// Bounds of what an extension asks the user at once: questions, the characters of a heading, a question, a choice, and choices
const (
	mostQuestions = 10
	mostHeader    = 100
	mostText      = 2000
	mostChoice    = 200
	mostChoices   = 20
	// Characters of a message an extension sends to a session, and of a side question
	mostMessage = 100_000
	mostSide    = 4096
)

type answers struct {
	agent *server.Agent
	// Host of the extensions, which says what each one registered and reaches its code
	host *extensions.Extensions
}

// What the agent answers the code of extensions: the agent's tools run in a session as its own calls run there, messages sent to a session
// as the user's, questions asked of the user of a session, side questions to the agent about a session's conversation, forks of a session
// that run in the background, subagents, and where subagents run. And the session's own environment for what any feature runs there for an
// extension
func Register(registry *extensions.Registry, agent *server.Agent) {
	registry.Register(answers{agent: agent, host: registry.Host()})
}

func (answers) Runtimes() []extensions.Runtime { return nil }
func (answers) Kinds() []extensions.Kind       { return nil }

// The session's own environment for what an extension runs in it, as the agent's own calls run there. With no session and no folder
// named, the extension's data folder
func (a answers) Bind(ctx context.Context, asker extensions.Asker, session, cwd string) (*tools.Env, func(), error) {
	if session == "" && cwd == "" {
		cwd = asker.Data()
	}
	return a.agent.Bind(ctx, asker.Config, session, cwd, from(asker))
}

func (a answers) Answers() []extensions.Answer {
	return []extensions.Answer{
		{Request: &protocolv1.RunTool{}, Name: "run_tool", Grant: "tools", Noun: "the agent's tools",
			Trust:  "Runs the agent's tools in your sessions, your approvals and rules deciding what they may do as for the agent's own calls.",
			Starts: true, Limit: 2 * time.Minute, Most: 10 * time.Minute, Often: 120, Together: 4, Serve: a.tool},
		{Request: &protocolv1.Send{}, Name: "send", Grant: "messages", Noun: "messages to your sessions",
			Trust: "Sends messages to your sessions as if you wrote them, which the agent answers.", Starts: true, Limit: 30 * time.Second, Often: 30,
			Together: 2, Serve: a.send},
		{Request: &protocolv1.AskUser{}, Name: "ask_user", Grant: "questions", Noun: "questions to you",
			Trust: "Asks you questions in your sessions and reads your answers, secrets you type included.", Limit: 5 * time.Minute,
			Most: time.Hour, Often: 30, Together: 2, Serve: a.ask},
		{Request: &protocolv1.SideQuestion{}, Name: "side_question", Grant: "side_questions", Noun: "side questions to your agent",
			Trust:  "Asks your agent questions about your sessions: the model reads the whole conversation and spends your main model's tokens.",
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

// What a user calls the right to start subagents, and what an extension granted it may do
const (
	subagents = "subagents in your sessions"
	spawns    = "Starts subagents in your sessions with the tools the session has, which spend your models' tokens, and steers and stops those it " +
		"started."
)

// Bounds of a subagent an extension starts: characters of its goal and of its context
const (
	mostGoal    = 16_000
	mostContext = 32_000
)

// Who an extension stands as among those who start subagents
func by(asker extensions.Asker) string {
	return "extension:" + asker.Extension.Name
}

// Starts a subagent for a session of the extension's profile, in the background
func (a answers) spawn(ctx context.Context, asker extensions.Asker, request proto.Message) (proto.Message, error) {
	asked := request.(*protocolv1.SubagentStart)
	goal := strings.TrimSpace(asked.GetGoal())
	switch {
	case goal == "":
		return nil, errors.New("A subagent needs a goal.")
	case utf8.RuneCountInString(goal) > mostGoal:
		return nil, fmt.Errorf("A subagent goal has %d characters at most.", mostGoal)
	case utf8.RuneCountInString(asked.GetContext()) > mostContext:
		return nil, fmt.Errorf("A subagent context has %d characters at most.", mostContext)
	}
	role := strings.TrimSpace(asked.GetRole())
	if role != "" && role != "leaf" && role != "orchestrator" {
		return nil, fmt.Errorf("A subagent role is leaf or orchestrator, not %s.", role)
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

// A subagent the extension started in a session, as it stands
func (a answers) look(ctx context.Context, asker extensions.Asker, request proto.Message) (proto.Message, error) {
	asked := request.(*protocolv1.SubagentLook)
	if err := asker.Owned(ctx, asked.GetSession()); err != nil {
		return nil, err
	}
	return known(a.agent.Subagent(asked.GetSession(), by(asker), asked.GetId()))
}

// A subagent the extension started, once it ended or the time ran out
func (a answers) await(ctx context.Context, asker extensions.Asker, request proto.Message) (proto.Message, error) {
	asked := request.(*protocolv1.SubagentWait)
	if err := asker.Owned(ctx, asked.GetSession()); err != nil {
		return nil, err
	}
	return known(a.agent.Await(ctx, asked.GetSession(), by(asker), asked.GetId()))
}

// Guidance to a subagent the extension started
func (a answers) steer(ctx context.Context, asker extensions.Asker, request proto.Message) (proto.Message, error) {
	asked := request.(*protocolv1.SubagentSteer)
	if err := asker.Owned(ctx, asked.GetSession()); err != nil {
		return nil, err
	}
	taken, reason := a.agent.SteerSubagent(asked.GetSession(), by(asker), asked.GetId(), asked.GetText())
	return &protocolv1.SubagentSteered{Taken: taken, Reason: reason}, nil
}

// Stops a subagent the extension started, and gives it as it stands
func (a answers) stop(ctx context.Context, asker extensions.Asker, request proto.Message) (proto.Message, error) {
	asked := request.(*protocolv1.SubagentStop)
	if err := asker.Owned(ctx, asked.GetSession()); err != nil {
		return nil, err
	}
	a.agent.StopSubagent(asked.GetSession(), by(asker), from(asker), asked.GetId())
	return known(a.agent.Subagent(asked.GetSession(), by(asker), asked.GetId()))
}

// The subagent as the extension reads it, or the refusal of an id it did not start
func known(spawned server.Spawned, err error) (proto.Message, error) {
	if errors.Is(err, server.ErrNoSubagent) {
		return nil, wire.Unknown("%s", err.Error())
	}
	if err != nil {
		return nil, err
	}
	return subagent(spawned), nil
}

// A subagent in the protocol's words
func subagent(s server.Spawned) *protocolv1.Subagent {
	out := &protocolv1.Subagent{Id: s.ID, Delegation: s.Delegation, Session: s.Session, Goal: s.Goal, Role: s.Role, Model: s.Model,
		State: s.State, ToolCalls: int32(s.Calls), Tool: s.Tool, Doing: s.Doing, Done: s.Done, Summary: s.Summary, Error: s.Error,
		ApiCalls: int32(s.APICalls), Duration: s.Duration, InputTokens: s.Input, OutputTokens: s.Output, Cost: s.Cost}
	if !s.Started.IsZero() {
		out.Started = s.Started.Unix()
	}
	return out
}

// Asks the agent of a session of the extension's profile a side question about its conversation, which stays as it is
func (a answers) side(ctx context.Context, asker extensions.Asker, request proto.Message) (proto.Message, error) {
	asked := request.(*protocolv1.SideQuestion)
	question := strings.TrimSpace(asked.GetQuestion())
	switch {
	case question == "":
		return nil, errors.New("A side question needs text.")
	case utf8.RuneCountInString(question) > mostSide:
		return nil, fmt.Errorf("A side question has %d characters at most.", mostSide)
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

// What a user calls the right to fork sessions, and what an extension granted it may do
const (
	forks   = "background runs of your agent"
	forking = "Runs your agent in the background on a session with this extension's own tools, approvals denied, which spends your main " +
		"model's tokens."
)

// Longest an extension waits for its tool's notice of a call a fork makes
const heardLimit = 5 * time.Second

// Kind of the tools of extensions, which the notice of a fork's call of a tool is asked of
var toolKind = extensions.KindOf(&protocolv1.Tool{})

// Starts a fork of a session of the extension's profile in the background, with the tools asked for of those the extension may hold, on the
// model of a helper task of its own when it names one
func (a answers) fork(ctx context.Context, asker extensions.Asker, request proto.Message) (proto.Message, error) {
	asked := request.(*protocolv1.SessionFork)
	switch {
	case strings.TrimSpace(asked.GetPrompt()) == "":
		return nil, errors.New("A fork needs a prompt.")
	case utf8.RuneCountInString(asked.GetPrompt()) > server.MostForkPrompt:
		return nil, fmt.Errorf("A fork's prompt has %d characters at most.", server.MostForkPrompt)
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

// A fork the extension started, as it stands
func (a answers) lookFork(ctx context.Context, asker extensions.Asker, request proto.Message) (proto.Message, error) {
	f, err := a.ownFork(ctx, asker, request.(*protocolv1.ForkLook).GetId())
	if err != nil {
		return nil, err
	}
	return forkOf(f), nil
}

// A fork the extension started, once it ended or the time asked for ran out, still running then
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

// Cancels a fork the extension started, and gives it as it stands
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

// The fork with the id when the extension started it for a session of its own profile, which it still reaches, refused as unknown otherwise,
// so another extension's or another profile's fork is never read nor told of
func (a answers) ownFork(ctx context.Context, asker extensions.Asker, id string) (server.Fork, error) {
	f, ok := a.agent.LookFork(id)
	if !ok || f.Extension != asker.Extension.Name || f.Profile != asker.Config.Profile() || asker.Owned(ctx, f.Session) != nil {
		return server.Fork{}, wire.Unknown("%s", server.ErrNoFork.Error())
	}
	return f, nil
}

// Name of the helper task of the extension a fork runs on, by the task's name or its key: one the extension registered and the profile has
// under its name, so a task of icebath's own or of another extension never routes the fork
func (a answers) forkTask(asker extensions.Asker, asked string) (string, error) {
	guest, ok := a.host.Runs(asker.Config.Profile(), asker.Extension.Name)
	if !ok {
		return "", fmt.Errorf("%s is not running, so it has no helper task to run a fork on.", asker.Title())
	}
	for _, item := range extensions.Specs[protocolv1.AuxiliaryTask](guest) {
		name := strings.ToLower(strings.TrimSpace(cmp.Or(item.Spec.GetName(), item.Key)))
		if item.Key != asked && name != strings.ToLower(asked) {
			continue
		}
		task, ok := a.agent.HelperTask(asker.Config, name)
		switch {
		case !ok:
			return "", fmt.Errorf("The helper task %s from %s can't run a fork: its name can't be part of a setting's key. Use only lower "+
				"case letters, digits, - and _ in its name.", asked, asker.Title())
		case task.From != from(asker):
			return "", fmt.Errorf("The helper task %s from %s can't run a fork: %s already has a task with that name. Give the task another "+
				"name.", name, asker.Title(), cmp.Or(task.From, "icebath"))
		}
		return name, nil
	}
	return "", fmt.Errorf("A fork runs on a helper task %s registered, and it has none called %s.", asker.Title(), asked)
}

// What gives the names of the tools the extension registered for its profile, false once it no longer runs there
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

// What has then run once the extension no longer runs for its profile, such as once it was turned off, removed or stopped for good, heard
// each time how the profile's extensions stand changes, and at once when it already does not run. Its answer lets go of the hearing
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

// What tells the extension of each call its forks make of a tool they may call, as the call starts: asked of the registration of the tool
// when the extension registered it, otherwise under the tool's name, which the extension's library hands to the fork that called it. A
// notice that fails is said in the log and the call goes ahead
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
		if err := guest.Ask(ctx, toolKind, key, notice, nil, heardLimit); err != nil && ctx.Err() == nil {
			log.Debug().Str("extension", name).Str("fork", fork).Str("tool", tool).Err(err).Msg("An extension was not told of a call its fork made")
		}
	}
}

// A fork in the protocol's words
func forkOf(f server.Fork) *protocolv1.Fork {
	return &protocolv1.Fork{Id: f.ID, Outcome: f.Outcome, Result: f.Result, Actions: f.Actions}
}

// Length of time of a number of seconds a request gives, at most the most. Zero for none, a negative number or one that is no number
func span(seconds float64, most time.Duration) time.Duration {
	if math.IsNaN(seconds) || seconds <= 0 {
		return 0
	}
	return time.Duration(min(seconds, most.Seconds()) * float64(time.Second))
}

// Runs a tool of the agent for a session of the extension's profile, or for none in the folder it names, its data folder by default
func (a answers) tool(ctx context.Context, asker extensions.Asker, request proto.Message) (proto.Message, error) {
	asked := request.(*protocolv1.RunTool)
	if strings.TrimSpace(asked.GetName()) == "" {
		return nil, errors.New("Give the tool to run.")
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

// Sends text to a session of the extension's profile as the user's next message
func (a answers) send(ctx context.Context, asker extensions.Asker, request proto.Message) (proto.Message, error) {
	asked := request.(*protocolv1.Send)
	text := asked.GetText()
	switch {
	case strings.TrimSpace(text) == "":
		return nil, errors.New("A message needs text.")
	case utf8.RuneCountInString(text) > mostMessage:
		return nil, fmt.Errorf("An extension message has %d characters at most.", mostMessage)
	}
	if err := asker.Owned(ctx, asked.GetSession()); err != nil {
		return nil, err
	}
	return nil, a.agent.Submit(ctx, asked.GetSession(), text, text)
}

// Asks the user of a session of the extension's profile the questions, shown as the extension's, and gives back how they answered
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

// The questions as the agent asks them, a heading put before its question, each id its place from 1 when it names none. Refused in a
// sentence when there are none or too many, an id is taken twice or a text, a choice or the choices are too long
func checked(asked []*protocolv1.UserQuestion) ([]tools.Question, error) {
	if len(asked) == 0 || len(asked) > mostQuestions {
		return nil, fmt.Errorf("Ask from 1 to %d questions at once, not %d.", mostQuestions, len(asked))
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
			return nil, fmt.Errorf("Two questions have the id %s. Give each its own.", id)
		case text == "":
			return nil, fmt.Errorf("The question %s has no text.", id)
		case utf8.RuneCountInString(text) > mostText || utf8.RuneCountInString(header) > mostHeader:
			return nil, fmt.Errorf("The question %s is too long: %d characters at most, and %d for its heading.", id, mostText, mostHeader)
		case len(q.GetChoices()) > mostChoices:
			return nil, fmt.Errorf("The question %s has %d choices, and %d is the most.", id, len(q.GetChoices()), mostChoices)
		case q.GetMany() && len(q.GetChoices()) == 0:
			return nil, fmt.Errorf("The question %s allows multiple choices but has no choices.", id)
		}
		for _, choice := range q.GetChoices() {
			if strings.TrimSpace(choice) == "" || utf8.RuneCountInString(choice) > mostChoice {
				return nil, fmt.Errorf("A choice of the question %s is empty or longer than %d characters.", id, mostChoice)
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

// Who asks, as the user is shown it
func from(asker extensions.Asker) string {
	return "the extension " + asker.Title()
}
