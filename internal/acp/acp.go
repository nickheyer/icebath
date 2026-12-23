// Package acp exposes the agent to code editors over the Agent Client Protocol. An editor creates sessions in project directories,
// submits user prompts, and receives streamed output, file edits, and tool approval prompts.
package acp

import (
	"context"
	"errors"
	"io"
	"sync"
	"time"

	acpconfig "github.com/lotekrelay/icebath/v2/internal/acp/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/acp"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Source identifies ACP editor sessions.
const Source = "acp"

// EndDisconnect is the end reason of an editor session whose last editor left it with nothing running or waiting. A later prompt
// opens the session again.
const EndDisconnect = "acp_disconnect"

// Option categories displayed in dedicated editor UI controls.
const (
	Mode    = "mode"
	Model   = "model"
	Thought = "thought_level"
)

// Option is a session setting configurable from an editor, such as the active model.
type Option struct {
	// ID is the protocol identifier and Title is the display label.
	ID, Title string
	// Kind is the UI category (Mode, Model, or Thought), or empty for general options.
	Kind string
	// Choices lists selectable values in display order, and Value is the current selection.
	Choices []Choice
	Value   string
	// Starts is the initial value applied to new editor sessions when it differs from Value.
	Starts string
	// Off says why the option cannot be set at present, such as a model without the feature. An option with Off is not shown to
	// the editor, and a pick of it is refused with this text.
	Off string
	// Set applies a chosen value to the session and returns an optional confirmation message.
	Set func(ctx context.Context, value string) (string, error)
}

// Choice is a selectable option value or approval response.
type Choice struct {
	Value, Title, About string
}

type Registrant interface {
	// Options returns the configurable options for the given session.
	Options(cfg *config.Config, session *sessionsv1.Session) []Option
}

// Agent connects editor windows to running sessions. Registrants that execute turns implement this interface.
type Agent interface {
	// Watch attaches an editor window to a session and returns its current transcript and live event stream.
	Watch(ctx context.Context, session, editor string) (Window, Shown, error)
	// Keep updates per-session configuration overrides, deleting keys with nil values.
	Keep(ctx context.Context, session string, values map[string]any) error
}

// Window represents a session attached to an editor.
type Window interface {
	// Events streams session updates in order until the window closes, the agent detaches, or the editor falls behind.
	Events() <-chan Event
	// Send submits user input or a slash command to the session. Events emits an End event with the message ID on completion.
	Send(ctx context.Context, said Said) error
	// Stop cancels the turn started by the given message ID, or the active turn if id is empty.
	Stop(id string)
	// Approve resolves a pending approval prompt with one of its choices.
	Approve(id, choice string) error
	// Answer submits responses to a pending question set, or empty values to skip a question.
	Answer(set, question string, values []string) error
	// Close detaches the window and releases the session if no other viewers remain.
	Close()
}

// Shown is the initial session state captured when a window opens.
type Shown struct {
	// Messages lists visible transcript entries in chronological order.
	Messages []*sessionsv1.Message
	// Writing and Thinking store in-progress response text and reasoning, and Busy indicates an active turn.
	Writing, Thinking string
	Busy              bool
}

// Said is a prompt submitted from an editor.
type Said struct {
	// ID is the editor-assigned message identifier stored with the turn.
	ID   string
	Text string
	// Media lists images attached to the prompt.
	Media []*sessionsv1.Media
}

// Event describes a single update emitted to an attached window.
type Event struct {
	// Delta and Reasoning append streamed output, and Restart clears partial output before new text.
	Delta, Reasoning string
	Restart          bool
	// Message is a completed transcript message or tool result.
	Message *sessionsv1.Message
	// Progress reports an update from a running tool.
	Progress *Progress
	// Approvals lists pending approval prompts in creation order when Prompted is true.
	Approvals []Approval
	Prompted  bool
	// Questions contains a pending question set when Asked is true, or nil when cleared.
	Questions *Questions
	Asked     bool
	// Continued contains the new session ID when compaction continues the session.
	Continued string
	// Renewed contains the ID of the session that replaced this one when it was ended for a new session. The window goes on with
	// the new session.
	Renewed string
	// Notice is an informational message shown alongside the reply, such as command output.
	Notice string
	// Stopped and Failure report turn interruption or failure, and Sent indicates the message originated from this window.
	Stopped bool
	Failure string
	Sent    bool
	// State reports updated context usage and cost, and Title reports a new session title.
	State *State
	Title string
	// Ended signals completion of a message submitted through Send.
	Ended *End
}

// End reports completion of a message submitted through Send.
type End struct {
	// ID is the editor-assigned message identifier.
	ID string
	// Stopped and Failure indicate whether the turn was cancelled or failed.
	Stopped bool
	Failure string
}

// State reports a session's context window usage and accumulated cost.
type State struct {
	// Used and Window are token counts, or zero when unknown.
	Used, Window int64
	Cost         float64
}

// Progress reports an update for an active tool call.
type Progress struct {
	// Call is the tool call ID and Message is the status text.
	Call, Message string
}

// Approval is a pending permission prompt for a command or edit.
type Approval struct {
	ID string
	// Command is the action, Reason is why approval is required, and Title is the prompt heading.
	Command, Reason, Title string
	// Choices lists available responses, with deny last.
	Choices []Choice
	// Edits lists the action's file changes. It is empty when the action does not change any file.
	Edits []tools.Edit
}

// Questions is a set of questions awaiting user input.
type Questions struct {
	ID        string
	Questions []Question
	// From identifies the sender for display (such as an extension name), or is empty when sent by the agent.
	From string
}

// Question is a single prompt within a Questions set.
type Question struct {
	ID, Text string
	Choices  []string
	Multi    bool
}

// Actions names the commands an editor does with an action of its own, such as forking a session. They are left out of the
// commands an editor is offered, because the agent answers them by pointing at the editor's action.
type Actions interface {
	// EditorActions returns the command names, without the leading slash.
	EditorActions() []string
}

// Servers translates editor-provided MCP servers into session settings and managed connections.
type Servers interface {
	// Settings returns session config keys pointing to the lent MCP servers, or empty values to clear previous entries.
	Settings(cfg *config.Config, cwd string, servers []acp.MCPServer) map[string]any
	// Lend connects the MCP servers for sessions in cwd and returns a Loan, or nil if servers is empty.
	Lend(cfg *config.Config, cwd string, servers []acp.MCPServer) Loan
}

// Planner extracts structured plan steps from a tool result.
type Planner interface {
	// Plan parses plan steps from result in order, returning false if the result is not a plan.
	Plan(result *sessionsv1.Message) ([]Step, bool)
}

// Step is a single item in an agent's execution plan.
type Step struct {
	Text string
	// Doing and Done indicate whether the step is active or completed.
	Doing, Done bool
}

// Loan manages active MCP server connections lent to an editor session.
type Loan interface {
	// Release drops the editor's reference to the lent servers.
	Release()
	// Problems waits up to wait for servers to connect and returns errors for any that failed.
	Problems(wait time.Duration) []string
}

// ErrNoAgent is returned when no registered agent handles editor sessions.
var ErrNoAgent = errors.New("Editor sessions are unavailable here.")

type Registry struct {
	registrants []Registrant
	// Parent ACP host, or nil on the root registry.
	host *ACP
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants = append(r.registrants, registrant)
}

// Options returns unique options from all registrants in registration order, retaining only the first option per ID.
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

// Host returns the parent ACP host through which plugins update session settings.
func (r *Registry) Host() *ACP {
	return r.host
}

// all returns all registrants, flattening nested registries in place.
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

// capability finds the first registrant implementing T, searching nested registries.
func capability[T any](r *Registry) (T, bool) {
	for _, registrant := range r.all() {
		if found, ok := registrant.(T); ok {
			return found, true
		}
	}
	var zero T
	return zero, false
}

// ACP serves editor connections across all configured profiles.
type ACP struct {
	Registry
	sessions *sessions.Registry
	tools    *tools.Registry
	commands *slash.Registry
	// Executes session commands and tracks working directory changes.
	terminal *terminal.Terminal

	mu       sync.Mutex
	attached int
	last     time.Time
}

// New creates an ACP host over the given session stores, toolset, slash commands, and terminal.
func New(cfg *config.Config, stores *sessions.Registry, toolset *tools.Registry, commands *slash.Registry, shells *terminal.Terminal) *ACP {
	acpconfig.Register(cfg)
	a := &ACP{sessions: stores, tools: toolset, commands: commands, terminal: shells}
	a.Registry.host = a
	return a
}

// Register adds a registrant and links nested registries to this host.
func (a *ACP) Register(registrant Registrant) {
	if nested, ok := registrant.(*Registry); ok {
		nested.host = a
	}
	a.Registry.Register(registrant)
}

// agent returns the registered Agent or ErrNoAgent.
func (a *ACP) agent() (Agent, error) {
	agent, ok := capability[Agent](&a.Registry)
	if !ok {
		return nil, ErrNoAgent
	}
	return agent, nil
}

// Keep updates per-session configuration overrides, deleting keys with nil values.
func (a *ACP) Keep(ctx context.Context, session string, values map[string]any) error {
	agent, err := a.agent()
	if err != nil {
		return err
	}
	return agent.Keep(ctx, session, values)
}

// store returns the session store for cfg.
func (a *ACP) store(cfg *config.Config) (sessions.Store, error) {
	return a.sessions.Of(cfg)
}

// Ready reports why an editor could not open a session for cfg: ErrNoAgent when no agent runs editor sessions, or the error of a
// session store that does not open. It returns nil when an editor can be served.
func (a *ACP) Ready(cfg *config.Config) error {
	if _, err := a.agent(); err != nil {
		return err
	}
	_, err := a.store(cfg)
	return err
}

// Attached returns the count of active editor connections and when one was last connected.
func (a *ACP) Attached() (int, time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.attached > 0 {
		return a.attached, time.Now()
	}
	return 0, a.last
}

// Serve handles a single editor connection over the given stream until EOF or context cancellation, detaching all followed sessions on exit.
func (a *ACP) Serve(ctx context.Context, cfg *config.Config, reader io.Reader, writer io.Writer) error {
	a.mu.Lock()
	a.attached++
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		a.attached--
		a.last = time.Now()
		a.mu.Unlock()
	}()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	e := &editor{host: a, cfg: cfg, ctx: ctx, name: "editor-" + strs.Random(8), sessions: map[string]*following{}}
	e.conn = acp.NewConn(reader, writer, e)
	defer e.close()
	return e.conn.Serve(ctx)
}
