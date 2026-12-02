// Package acp serves the agent to code editors over the Agent Client Protocol: an editor makes sessions in the folders of its projects,
// sends them what its person writes, and is told what each session does as it happens, the changes to files and the commands the agent
// wants to run among it, which the person answers in the editor. An editor is a window on the sessions it follows, as the app is
package acp

import (
	"context"
	"errors"
	"io"
	"time"

	acpconfig "github.com/nickheyer/icebath/v2/internal/acp/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/acp"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Surface of the sessions editors make
const Source = "acp"

// Kinds of option an editor shows in a place of its own: the way the session works, the model that answers it, and how hard that
// model thinks
const (
	Mode    = "mode"
	Model   = "model"
	Thought = "thought_level"
)

// Something a person sets on a session from their editor, such as the model that answers it
type Option struct {
	// Id editors know the option by, and what a person calls it
	ID, Title string
	// Kind of option an editor shows it as, one of the kinds above; empty for an option listed with the rest
	Kind string
	// What a person picks from, in the order an editor lists it, and what the session is at
	Choices []Choice
	Value   string
	// What a session an editor makes starts at, when that is not what the session is at; empty for an option that starts as it is
	Starts string
	// Has the session take one of the choices, with what the person is told of it beside the choice, empty for nothing
	Set func(ctx context.Context, value string) (string, error)
}

// One thing a person may pick: a choice of an option, or an answer to an approval prompt
type Choice struct {
	Value, Title, About string
}

type Registrant interface {
	// What a person sets on the session from their editor, as it stands for the session now
	Options(cfg *config.Config, session *sessionsv1.Session) []Option
}

// What answers the people who write in editors, the agent, as the host sees it. The registrant that runs sessions says so by having
// this too
type Agent interface {
	// Shows the session to an editor as a window of the app is shown it, with what the session showed as the window opened, which what
	// the window tells follows on from. The session stays open while it is watched, the editor counted by its name among the windows
	// that hold sessions open
	Watch(ctx context.Context, session, editor string) (Window, Shown, error)
	// Keeps the values as the session's own settings over its profile's, a nil value letting go of its key
	Keep(ctx context.Context, session string, values map[string]any) error
}

// A session as an editor is shown it
type Window interface {
	// What the session does from when the window opened, in order: closed once the window is, the agent lets go of the session or
	// the editor falls too far behind
	Events() <-chan Event
	// Sends what a person wrote, as a window's message goes: a command runs, anything else waits its turn, steers the reply or stops
	// it as the session's settings say. Events tells under the id of the message once what it started has ended
	Send(ctx context.Context, said Said) error
	// Stops what the message of the id started, its reply while that runs or the message itself while it waits; with no id, the
	// reply running in the session
	Stop(id string)
	// Answers the approval prompt of the id with one of the choices it takes, deny among them
	Approve(id, choice string) error
	// Answers one question of the set the agent asked: the choices picked or the text typed, none for a question skipped
	Answer(set, question string, values []string) error
	// Closes the window, which lets the session go once nothing else watches it
	Close()
}

// What a session showed as a window opened on it
type Shown struct {
	// Messages a person is shown, in order
	Messages []*sessionsv1.Message
	// What the reply being written said and thought so far, and whether a reply runs, whose calls of tools the last of the messages
	// made may be running still
	Writing, Thinking string
	Busy              bool
}

// What a person wrote in an editor
type Said struct {
	// Id the editor knows the message by, which the session keeps with it
	ID   string
	Text string
	// Images the message hands the model
	Media []*sessionsv1.Media
}

// One thing a session does, as its window is told. Each event holds one of these
type Event struct {
	// Text and reasoning the reply being written grew by, and whether what was written of it so far was dropped first
	Delta, Reasoning string
	Restart          bool
	// A message the session stored: what a person sent, what the agent wrote, with the tools it calls, or what a tool gave back
	Message *sessionsv1.Message
	// How far a tool the agent runs got
	Progress *Progress
	// Approval prompts waiting for a person, oldest first, when they changed: none once nothing waits
	Approvals []Approval
	Prompted  bool
	// Questions the agent waits on a person for, nil once none wait, when they changed
	Questions *Questions
	Asked     bool
	// Session the conversation goes on in from now on, a compression having continued it there
	Continued string
	// Something told beside the reply, such as what a command answered
	Notice string
	// The reply running was stopped, or failed for the reason given; sent when a message the window sent started the reply, whose end
	// tells the failure in place of the reply
	Stopped bool
	Failure string
	Sent    bool
	// How the session stands now, when that changed, and what it is called now, when that changed
	State *State
	Title string
	// What a message the window sent started has ended
	Ended *End
}

// The end of what a message started: its reply, or nothing for a command and for guidance the reply running took
type End struct {
	// Id of the message
	ID string
	// The reply was stopped, or failed for the reason given
	Stopped bool
	Failure string
}

// How a session stands: how full the window of its model is, and what it cost so far
type State struct {
	// Tokens of the window the session fills and how many the window holds, either zero when not known
	Used, Window int64
	Cost         float64
}

// How far a tool got
type Progress struct {
	// Call of the tool, and what it does now
	Call, Message string
}

// A risky command or action waiting for a person's answer
type Approval struct {
	ID string
	// What would run or change, what it was flagged as, and the heading of a prompt that is no approval of a command
	Command, Reason, Title string
	// Answers it takes, deny last
	Choices []Choice
	// Changes to files the action makes, none for an action that changes no file
	Edits []tools.Edit
}

// Questions the agent asks a person at once
type Questions struct {
	ID        string
	Questions []Question
	// Who asks, as a person reads it, such as the extension Foo; empty for the agent
	From string
}

// One question, with the choices to pick from when it has any
type Question struct {
	ID, Text string
	Choices  []string
	Multi    bool
}

// What turns the MCP servers an editor hands a session into servers the session's tools reach: the plugin that connects MCP servers,
// which says so by having this too
type Servers interface {
	// The settings that point a session that works in the folder at the servers lent it, by key, which the session keeps as its own: what
	// the servers are, with the secrets an editor hands them, is held apart and never kept. With no servers, the same keys with nothing
	// under them, which takes back what an editor handed before
	Settings(cfg *config.Config, cwd string, servers []acp.MCPServer) map[string]any
	// Connects the servers for the sessions of the profile that work in the folder and keep the settings that point at them, and holds
	// them connected until they are let go of; nil for no servers
	Lend(cfg *config.Config, cwd string, servers []acp.MCPServer) Loan
}

// What reads the plan the agent works to out of what a tool gave back: the plugin of the tool that keeps the agent's list of things to
// do, which says so by having this too
type Planner interface {
	// The steps of the plan the result of a call tells of, in order; false for a result that tells none, such as one of another tool
	Plan(result *sessionsv1.Message) ([]Step, bool)
}

// One step of the plan the agent works to
type Step struct {
	Text string
	// The agent is on the step now, or done with it
	Doing, Done bool
}

// Servers held connected for a session an editor follows
type Loan interface {
	// Lets go of the servers, which stop once no session holds them
	Release()
	// Why each server that is not connected is not, once the servers had the time given to connect
	Problems(wait time.Duration) []string
}

// Told an editor that asks of a session while nothing answers sessions here
var ErrNoAgent = errors.New("Nothing answers sessions here, so editors have nothing to follow.")

type Registry struct {
	registrants []Registrant
	// Host the registry is nested in, nil for the host's own
	host *ACP
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants = append(r.registrants, registrant)
}

// Every option the registrants bring for the session, in the order they were registered, one whose id an earlier option has left out
func (r *Registry) Options(cfg *config.Config, session *sessionsv1.Session) []Option {
	var options []Option
	taken := map[string]bool{}
	for _, registrant := range r.registrants {
		for _, option := range registrant.Options(cfg, session) {
			if !taken[option.ID] {
				taken[option.ID] = true
				options = append(options, option)
			}
		}
	}
	return options
}

// Host the registry is nested in, through which plugins keep what an editor sets among the settings of a session
func (r *Registry) Host() *ACP {
	return r.host
}

// Every registrant, those of nested registries in their place
func (r *Registry) all() []Registrant {
	var out []Registrant
	for _, registrant := range r.registrants {
		if nested, ok := registrant.(*Registry); ok {
			out = append(out, nested.all()...)
			continue
		}
		out = append(out, registrant)
	}
	return out
}

// First registrant with the capability, looked for in nested registries too
func capability[T any](r *Registry) (T, bool) {
	for _, registrant := range r.all() {
		if found, ok := registrant.(T); ok {
			return found, true
		}
	}
	var zero T
	return zero, false
}

// The agent as the editors of every profile of this icebath reach it
type ACP struct {
	Registry
	sessions *sessions.Registry
	tools    *tools.Registry
	commands *slash.Registry
	// Where the agent's commands run, whose commands of a session follow it into the folder an editor takes it up in
	terminal *terminal.Terminal
}

// Makes the host on the session stores editors make and list sessions in, the tools whose calls an editor is shown and whose guards
// say which files a prompt may attach, the commands a person types in an editor, and the place the commands of its sessions run
func New(cfg *config.Config, stores *sessions.Registry, toolset *tools.Registry, commands *slash.Registry, shells *terminal.Terminal) *ACP {
	acpconfig.Register(cfg)
	a := &ACP{sessions: stores, tools: toolset, commands: commands, terminal: shells}
	a.Registry.host = a
	return a
}

// Adds a registrant; a registry nested in the host reaches it through Host
func (a *ACP) Register(registrant Registrant) {
	if nested, ok := registrant.(*Registry); ok {
		nested.host = a
	}
	a.Registry.Register(registrant)
}

// The agent, ErrNoAgent when nothing answers sessions
func (a *ACP) agent() (Agent, error) {
	agent, ok := capability[Agent](&a.Registry)
	if !ok {
		return nil, ErrNoAgent
	}
	return agent, nil
}

// Keeps the values as the session's own settings over its profile's, a nil value letting go of its key: how an option a plugin
// brings has a session take a choice
func (a *ACP) Keep(ctx context.Context, session string, values map[string]any) error {
	agent, err := a.agent()
	if err != nil {
		return err
	}
	return agent.Keep(ctx, session, values)
}

// The session store of the settings
func (a *ACP) store(cfg *config.Config) (sessions.Store, error) {
	return a.sessions.Of(cfg)
}

// Serves one editor over the stream until the stream ends or the context is done: what the editor asks is answered for the profile of
// the settings. Every session it followed is let go of then, what it had the session answer stopped
func (a *ACP) Serve(ctx context.Context, cfg *config.Config, reader io.Reader, writer io.Writer) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	e := &editor{host: a, cfg: cfg, ctx: ctx, name: "editor-" + strs.Random(8), sessions: map[string]*following{}}
	e.conn = acp.NewConn(reader, writer, e)
	defer e.close()
	return e.conn.Serve(ctx)
}
