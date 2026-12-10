// Package extensionsdk is what the code of an icebath extension is written with. A Go program, or a WebAssembly module built with
// GOOS=wasip1, names the function icebath runs as it loads it with Register, and that function registers tools, hooks, slash commands,
// widgets, prompt sections, skills, event subscriptions, services, chat apps, helper tasks, video services, job schedulers, request
// middlewares, language packs, redaction patterns, and through Kind any other kind icebath takes, on the Host it is handed. Through the same Host the extension asks icebath for what the grants of its manifest allow: its settings, variables,
// files, the web, the agent's tools and sessions of its profile, the profile's helper models, questions to the user and side questions
// to the agent, the tools of MCP servers, subagents and where they run, what it does in chats, and the folders sessions work in
package extensionsdk

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/nickheyer/icebath/v2/pkg/extensionsdk/wire"
	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// Version of the protocol this library speaks
const Protocol = wire.Version

// Names the function icebath runs as it loads the extension, which registers what the extension adds. Call it from an init function, which
// a module runs too, and call Main from main
func Register(fn func(Host) error) {
	self.mu.Lock()
	defer self.mu.Unlock()
	self.register = fn
}

// Something an extension registers on icebath, such as a Tool or a Widget
type Registration interface {
	bind() (*binding, error)
}

// What the extension keeps of one registration as it is registered: its spec as icebath reads it, its key among those of its kind, and the
// code that serves its requests
type binding struct {
	// What a user calls one, for the failures of registering it
	noun string
	key  string
	// A second registration of the key is numbered, as a second hook on one point is
	numbered bool
	spec     proto.Message
	serve    func(ctx context.Context, request proto.Message) (proto.Message, error)
	// Lets go of what it holds as it is disposed or the extension unloads, nil for nothing
	release func()
}

// What the extension is, as icebath loaded it
type Info struct {
	Name    string
	Version string
	// Folder it is installed in, its own data folder, and the profile it runs for
	Dir     string
	Data    string
	Profile string
}

// What the code of an extension registers on icebath and asks of it
type Host interface {
	Info() Info

	// Adds a registration, such as a Tool, which icebath is told of at once after it loaded the extension
	Register(r Registration) (*Handle, error)
	// Runs fn as the extension unloads, the last added first
	OnUnload(fn func() error)
	// Publishes an event as <extension>:<event> for the extensions of the profile that subscribed to it, answering how many it went to. The
	// payload goes as JSON
	Emit(ctx context.Context, event string, payload any) (int, error)

	// Value of one setting of the extension read into the type of def, def when it is not set. A length of time is kept in seconds, as
	// SetSetting keeps one
	Setting(ctx context.Context, key string, def any) (any, error)
	// Keeps one setting of the extension, a nil value clearing it
	SetSetting(ctx context.Context, key string, value any) error
	// Value of a variable the manifest grants or names as one it needs, ok false when it is not set
	Env(ctx context.Context, name string) (value string, ok bool, err error)
	// Files and folders the grants of the manifest allow, its own folder read and its data folder read and written besides
	ReadFile(ctx context.Context, path string) ([]byte, error)
	WriteFile(ctx context.Context, path string, data []byte) error
	ListFolder(ctx context.Context, path string) ([]FolderEntry, error)
	Remove(ctx context.Context, path string) error
	// HTTP request to a host the grants name, made by icebath
	Fetch(ctx context.Context, request Request) (*Response, error)
	// Runs a tool of the agent for a session of the profile, none when the id is empty, and answers its text, for a manifest whose requests
	// name tools. The session's approvals and rules decide as for the agent's own call, a command they would ask about refused where nobody
	// can answer. The folder is the session's working folder as a ToolCall, CommandCall or Turn tells it, the session's own when empty, the
	// extension's data folder with no session
	RunTool(ctx context.Context, sessionID, cwd, name string, args map[string]any) (string, error)
	// Sends text to a session of the profile as the user's next message, for a manifest whose requests name messages
	Send(ctx context.Context, sessionID, text string) error
	// Answer of a helper model of the profile, for a manifest whose requests name models, as long as the model allows when maxTokens is zero
	Complete(ctx context.Context, system, prompt string, maxTokens int) (string, error)
	// Answer of a helper model of the profile to a question as Completion takes it, for a manifest whose requests name models: with a schema
	// the answer is one JSON value that follows it, asked of the model by its provider's own structured output where the route takes one and
	// in words where not, checked against the schema before it is answered, a refusal of the model or an answer cut before its JSON ended
	// an error in words. With images it goes to the helper model of Extensions with images, one that sees them, and is refused with an
	// error Unavailable tells when none is set up. Its tokens count to the extension and to the session named, never a key held:
	//
	//	screenshot, err := host.ReadFile(ctx, "$EXTENSION_DATA/screen.png")
	//	if err != nil {
	//		return "", err
	//	}
	//	reply, err := host.Completion(ctx, extensionsdk.CompleteCall{SessionID: call.SessionID,
	//		Prompt: "Is there an error dialog on this screen? Say what it says.",
	//		Images: []extensionsdk.CompleteImage{{Mime: "image/png", Data: screenshot}},
	//		Schema: map[string]any{"type": "object", "required": []any{"dialog", "text"}, "properties": map[string]any{
	//			"dialog": map[string]any{"type": "boolean"}, "text": map[string]any{"type": "string"}}}})
	//	switch {
	//	case extensionsdk.Unavailable(err):
	//		return "No helper model that sees images is set up.", nil
	//	case err != nil:
	//		return "", err
	//	}
	//	seen := reply.JSON.(map[string]any)
	//	if seen["dialog"] == true {
	//		return "The screen shows an error: " + seen["text"].(string), nil
	//	}
	//	return "No error is shown.", nil
	Completion(ctx context.Context, call CompleteCall) (CompleteReply, error)
	// Runs a helper task the extension registered, by its name, on the helper models of the profile as the task's settings route it, for a
	// manifest whose requests name models: the extension hands the messages and gets the answer with what it took, never a key, and the
	// tokens count to the task and to the session named:
	//
	//	reply, err := host.RunTask(ctx, "triage", extensionsdk.TaskCall{SessionID: call.SessionID, Messages: []extensionsdk.TaskMessage{
	//		{Role: extensionsdk.TaskSystem, Text: "Sort the issue into bug, feature or question. Answer with the word alone."},
	//		{Text: issue},
	//	}, MaxTokens: 16})
	//	if err != nil {
	//		return "", err
	//	}
	//	return strings.TrimSpace(reply.Text), nil
	RunTask(ctx context.Context, task string, call TaskCall) (TaskReply, error)
	// Asks the user of a session of the profile the questions at once, for a manifest whose requests name questions, and waits for the
	// answers at most the timeout, 5 minutes when zero and an hour at most. They are shown as asked by the extension wherever the session
	// is: the terminal app, a chat app, an editor or a run of the HTTP API. A secret's answer comes back to the extension alone. Where
	// nobody can answer, such as a run nobody watches, the error is one Unavailable tells:
	//
	//	answers, err := host.AskUser(ctx, call.Session, []extensionsdk.Question{
	//		{ID: "target", Header: "Deploy", Text: "Deploy to which environment?", Choices: []string{"staging", "production"}},
	//		{ID: "token", Text: "The deploy token", Secret: true},
	//	}, 10*time.Minute)
	//	switch {
	//	case extensionsdk.Unavailable(err):
	//		return "Nobody can answer here, so nothing was deployed.", nil
	//	case err != nil:
	//		return "", err
	//	case answers.Outcome != extensionsdk.Submitted:
	//		return "The deploy was left for later.", nil
	//	}
	//	deploy(answers.Values["target"][0], answers.Values["token"][0])
	AskUser(ctx context.Context, sessionID string, questions []Question, timeout time.Duration) (Answers, error)
	// Asks the agent of a session of the profile a question about the session as it stands, for a manifest whose requests name
	// side_questions, the session and what waits to be sent to it left as they are: over the session's own last request, which keeps
	// the provider's prompt cache, tools refused, otherwise by the helper model of side questions over a transcript of it, whose answer is
	// maxTokens long at most (2048 when zero). It waits at most the timeout, a minute when zero and 3 minutes at most, and its tokens count to
	// the session as a side question of the extension:
	//
	//	answer, err := host.SideQuestion(ctx, turn.SessionID, "Which files did we change, and is anything left undone?", 0, 0)
	//	if err != nil {
	//		return err
	//	}
	//	host.Log(extensionsdk.LevelInfo, "Session summary: "+answer.Text)
	SideQuestion(ctx context.Context, sessionID, question string, maxTokens int, timeout time.Duration) (SideAnswer, error)
	// Calls a tool of an MCP server of the profile, by the tool's own name, as the agent calls it, for a manifest whose requests name mcp and
	// only for a server, or a server/tool, the user allows the extension under Allowed in its settings. The server's trust and spending
	// limit ask the user of the session named. With no session nobody is asked, so a call that needs asking is refused. It waits at most
	// the timeout, 30 seconds when zero, from 1 second to 10 minutes. A tool that failed answers with Failed and why in Text:
	//
	//	result, err := host.CallMCP(ctx, call.SessionID, "github", "search_issues", map[string]any{"query": "is:open label:bug"}, 0)
	//	switch {
	//	case extensionsdk.Denied(err):
	//		return "Allow the github server for this extension under Allowed in /extensions.", nil
	//	case err != nil:
	//		return "", err
	//	case result.Failed:
	//		return "The search failed: " + result.Text, nil
	//	}
	//	return result.Text, nil
	CallMCP(ctx context.Context, sessionID, server, tool string, args map[string]any, timeout time.Duration) (MCPResult, error)
	// The tools of the MCP servers the user allows the extension, as the servers offer them now, for a manifest whose requests name mcp:
	//
	//	tools, err := host.MCPTools(ctx)
	//	for _, tool := range tools {
	//		host.Log(extensionsdk.LevelDebug, tool.Server+"/"+tool.Name+": "+tool.About)
	//	}
	MCPTools(ctx context.Context) ([]MCPTool, error)
	// Starts a subagent for a session of the profile in the background, for a manifest whose requests name subagents, through the agent's own
	// delegation: its limits, the session's approvals and rules, never a tool the session is not offered. Its result stays with the extension,
	// and goes into the session too when Report asks. The extension follows it with SubagentStatus, AwaitSubagent, SteerSubagent and
	// StopSubagent by its id. The life of every subagent of a session is heard by a Hook on subagent_start, subagent_progress and
	// subagent_stop:
	//
	//	sub, err := host.SpawnSubagent(ctx, call.SessionID, extensionsdk.Spawn{Goal: "Find every deprecated function in the repository and group them by file",
	//		Toolsets: []string{"files"}})
	//	if err != nil {
	//		return "", err
	//	}
	//	done, err := host.AwaitSubagent(ctx, call.SessionID, sub.ID, 10*time.Minute)
	//	switch {
	//	case err != nil:
	//		return "", err
	//	case !done.Done:
	//		host.StopSubagent(ctx, call.SessionID, sub.ID)
	//		return "The search took too long and was stopped.", nil
	//	}
	//	return done.Summary, nil
	SpawnSubagent(ctx context.Context, sessionID string, spawn Spawn) (Spawned, error)
	// A subagent the extension started in the session, as it stands
	SubagentStatus(ctx context.Context, sessionID, id string) (Spawned, error)
	// Waits until a subagent the extension started ended, at most the timeout, a minute when zero and an hour at most. Done false when the
	// time ran out first
	AwaitSubagent(ctx context.Context, sessionID, id string, timeout time.Duration) (Spawned, error)
	// Guidance a subagent the extension started reads at its next step. false and why when it was not taken
	SteerSubagent(ctx context.Context, sessionID, id, text string) (bool, string, error)
	// Stops a subagent the extension started, what it did so far kept as its result
	StopSubagent(ctx context.Context, sessionID, id string) (Spawned, error)
	// Every method the subagents of the profile may run with, as /delegation lists them, for a manifest whose requests name delegation:
	// the built-in one first, the rest by name, those that can't run here with why
	DelegationMethods(ctx context.Context) ([]DelegationMethod, error)
	// Sets the method the subagents of the profile's new sessions run with, by its name, for a manifest whose requests name delegation. With
	// now the session named takes it as well from its next message, which builds its delegate_task tool again once. A method that can't run
	// here is refused with why, before anything changes:
	//
	//	methods, err := host.DelegationMethods(ctx)
	//	if err != nil {
	//		return "", err
	//	}
	//	for _, method := range methods {
	//		if method.Name == "fleet" && method.Available {
	//			if err := host.SetDelegationMethod(ctx, "fleet", call.SessionID, true); err != nil {
	//				return "", err
	//			}
	//			return "Subagents of this session run on the fleet from its next message.", nil
	//		}
	//	}
	//	return "The fleet can't run subagents here.", nil
	SetDelegationMethod(ctx context.Context, name, session string, now bool) error
	// Runs the agent of a session of the profile in the background, for a manifest whose requests name session_forks: over the session's
	// last request, which keeps the provider's prompt cache, with the tools named of those the extension registered and those the user
	// grants it under Background run tools, every approval denied, bounded by rounds, input tokens and a wall clock, its tokens counted to
	// the session as the extension's. On a local model it waits while the session replies, and the session's next message cancels it. A
	// tool the fork may not hold, or one the session is not offered, refuses it at once:
	//
	//	fork, err := host.ForkSession(ctx, turn.SessionID, extensionsdk.ForkSpec{Prompt: "Is anything here worth keeping as a note?",
	//		Tools: []string{"save_note"}, MaxIterations: 4})
	//	if err != nil {
	//		return err
	//	}
	//	done, err := host.AwaitFork(ctx, fork.ID, 5*time.Minute)
	//	if err == nil && done.Outcome == extensionsdk.ForkOK {
	//		host.Log(extensionsdk.LevelInfo, "The fork said: "+done.Result)
	//	}
	ForkSession(ctx context.Context, sessionID string, spec ForkSpec) (Forked, error)
	// A fork the extension started, as it stands
	ForkStatus(ctx context.Context, id string) (Forked, error)
	// Waits until a fork the extension started ended, at most the timeout, an hour when zero. Still running when the time ran out first
	AwaitFork(ctx context.Context, id string, timeout time.Duration) (Forked, error)
	// Cancels a fork the extension started, and gives it as it stands
	CancelFork(ctx context.Context, id string) (Forked, error)
	// Acts in a chat of a chat app the profile is connected to, as the bot, for a manifest whose requests name chats and only in the chats
	// the user allows the extension under Allowed in its settings: post (text, files the grants let it read, a voice message), edit,
	// delete, react, unreact, typing, pin, unpin, thread, rename, topic, describe, history. Abilities says which of them the app of the
	// chat has, places lists the chats it may act in. An app with no way to do it is refused with an error Unknown tells, naming the app:
	//
	//	done, err := host.PlatformAct(ctx, extensionsdk.PlatformAct{Place: "telegram", Action: "post", Text: "The deploy finished."})
	//	if err != nil {
	//		return err
	//	}
	//	_, err = host.PlatformAct(ctx, extensionsdk.PlatformAct{Place: done.Place.Place, Action: "pin", Message: done.Messages[0]})
	//	if extensionsdk.Unknown(err) {
	//		host.Log(extensionsdk.LevelInfo, "This chat app has no pins: "+err.Error())
	//	}
	PlatformAct(ctx context.Context, act PlatformAct) (PlatformActed, error)
	// Puts a message into the session of a chat as if the user who last wrote there had sent it, so the agent answers it there, for a
	// manifest whose requests name inject, only in the chats the user allows the extension. A strong right the user is warned of:
	//
	//	place, err := host.InjectMessage(ctx, "slack:C0123ABC", "The nightly build failed. Look at the log and tell the channel what broke.")
	InjectMessage(ctx context.Context, place, text string) (PlatformPlace, error)
	// Where a session of the profile works, for a manifest whose requests name folders: its folder, the git repository and branch there,
	// the worktree it is and the project the folder lies in. A Hook on on_session_move hears each move of a session's folder:
	//
	//	where, err := host.SessionFolder(ctx, turn.SessionID)
	//	if err == nil && where.Worktree {
	//		host.Log(extensionsdk.LevelInfo, "Working in a "+where.Repository+" worktree on "+where.GitBranch)
	//	}
	SessionFolder(ctx context.Context, sessionID string) (SessionWhere, error)
	// Moves a session of the profile to work in another folder, whole or relative to its own, for a manifest whose requests name cd, under
	// the rules of a user's /cd from a chat app: inside the folder the session works in or a folder of a project, one the profile's guard
	// of the tools lets be read. Its commands follow:
	//
	//	where, err := host.MoveSession(ctx, call.SessionID, "web")
	//	if err != nil {
	//		return "", err
	//	}
	//	return strings.Join(where.Lines, "\n"), nil
	MoveSession(ctx context.Context, sessionID, folder string) (SessionWhere, error)
	// Whether another extension of the name is installed and on in the profile
	On(ctx context.Context, name string) (bool, error)
	// Writes a line to icebath's log
	Log(level Level, message string)
}

// Denied reports whether icebath refused the extension's request because its manifest's grants do not allow it, so retrying does not help
func Denied(err error) bool {
	answered, ok := errors.AsType[*wire.Error](err)
	return ok && answered.Code == protocolv1.Code_CODE_DENIED
}

// Whether icebath serves no such request, such as an icebath older than the extensionsdk the extension was built with, so the extension
// goes on without it
func Unknown(err error) bool {
	answered, ok := errors.AsType[*wire.Error](err)
	return ok && answered.Code == protocolv1.Code_CODE_UNKNOWN
}

// Whether icebath refused what the extension asked because it asked it more often, or more at once, than icebath answers it, so asking
// again a little later may do
func Limited(err error) bool {
	answered, ok := errors.AsType[*wire.Error](err)
	return ok && answered.Code == protocolv1.Code_CODE_LIMITED
}

// Whether nothing can answer what the extension asked now, such as a question in a session nobody watches, so asking again may do once
// that changed
func Unavailable(err error) bool {
	answered, ok := errors.AsType[*wire.Error](err)
	return ok && answered.Code == protocolv1.Code_CODE_UNAVAILABLE
}

// Level of a line of the log
type Level = protocolv1.Level

const (
	LevelDebug = protocolv1.Level_LEVEL_DEBUG
	LevelInfo  = protocolv1.Level_LEVEL_INFO
	LevelWarn  = protocolv1.Level_LEVEL_WARN
	LevelError = protocolv1.Level_LEVEL_ERROR
)

// One entry of a listed folder
type FolderEntry struct {
	Name string
	Dir  bool
	Size int64
}

// HTTP request icebath makes for the extension
type Request struct {
	// GET when empty
	Method  string
	URL     string
	Headers map[string]string
	Body    []byte
	// Longest it may take, 30 seconds when zero
	Timeout time.Duration
}

type Response struct {
	Status  int
	Headers map[string]string
	Body    []byte
}

// Registration icebath holds for the extension, removable before it unloads
type Handle struct {
	peer  *peer
	entry *entry
}

// Removes the registration, icebath told at once
func (h *Handle) Dispose(context.Context) error {
	if h == nil || h.peer == nil {
		return nil
	}
	h.peer.dispose(h.entry)
	return nil
}

// Value as encoding/json reads it, so whatever Go value it takes becomes one a protocol value holds
func plain(value any) (any, error) {
	data, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	var out any
	err = json.Unmarshal(data, &out)
	return out, err
}

// Protocol form of an object of JSON, nil for none
func structOf(object map[string]any) (*structpb.Struct, error) {
	if object == nil {
		return nil, nil
	}
	value, err := plain(object)
	if err != nil {
		return nil, err
	}
	fields, _ := value.(map[string]any)
	return structpb.NewStruct(fields)
}

// Protocol form of a value, a length of time in seconds as the settings of icebath keep one
func valueOf(value any) (*structpb.Value, error) {
	if length, ok := value.(time.Duration); ok {
		value = length.Seconds()
	}
	value, err := plain(value)
	if err != nil {
		return nil, err
	}
	return structpb.NewValue(value)
}

// Value a setting holds read into the type of def, so it is of one type whether it is set or not: a length of time from its seconds as
// valueOf keeps one or from text such as 90s, any other type as encoding/json reads it, and the value as it came when def is nil
func typed(value, def any) (any, error) {
	if def == nil || reflect.TypeOf(value) == reflect.TypeOf(def) {
		return value, nil
	}
	if _, ok := def.(time.Duration); ok {
		switch held := value.(type) {
		case float64:
			return time.Duration(held * float64(time.Second)), nil
		case string:
			return time.ParseDuration(held)
		}
		return nil, fmt.Errorf("%v is not a duration", value)
	}
	data, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	into := reflect.New(reflect.TypeOf(def))
	if err := json.Unmarshal(data, into.Interface()); err != nil {
		return nil, err
	}
	return into.Elem().Interface(), nil
}

// Count as the protocol holds one, none below zero and the most it holds above it
func count(n int) int32 {
	return int32(min(max(n, 0), math.MaxInt32))
}
