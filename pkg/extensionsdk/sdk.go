// Package extensionsdk provides the Go SDK for writing icebath extensions.
// Native binaries and GOOS=wasip1 WebAssembly modules call Register to provide
// an initialization callback that registers tools, hooks, commands, widgets,
// prompt sections, skills, event subscriptions, services, chat apps, helper
// tasks, video/image/speech services, job schedulers, middleware, language
// packs, redaction patterns, and custom kinds on the provided Host.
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

	"github.com/lotekrelay/icebath/v2/pkg/extensionsdk/wire"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// Protocol is the extensionsdk wire protocol version.
const Protocol = wire.Version

// Register sets the initialization callback executed when icebath loads the extension.
// Call Register from an init function, and call Main from main.
func Register(fn func(Host) error) {
	self.mu.Lock()
	defer self.mu.Unlock()
	self.register = fn
}

// Registration represents an extension capability that can be registered with icebath.
type Registration interface {
	bind() (*binding, error)
}

type binding struct {
	noun     string
	key      string
	numbered bool
	spec     proto.Message
	serve    func(ctx context.Context, request proto.Message) (proto.Message, error)
	release  func()
}

// Info describes the loaded extension and its environment.
type Info struct {
	Name    string
	Version string
	Dir     string
	Data    string
	Profile string
}

// Host provides extension registration and host API access.
type Host interface {
	Info() Info

	// Register adds a capability registration, notifying icebath immediately if already loaded.
	Register(r Registration) (*Handle, error)
	// OnUnload registers a cleanup callback run in LIFO order when the extension unloads.
	OnUnload(fn func() error)
	// Emit publishes a JSON event as <extension>:<event> to subscribed extensions and returns the delivery count.
	Emit(ctx context.Context, event string, payload any) (int, error)

	// Setting reads an extension setting into the type of def, returning def if unset.
	// Durations are stored in seconds, matching SetSetting.
	Setting(ctx context.Context, key string, def any) (any, error)
	// SetSetting updates an extension setting, or clears it when value is nil.
	SetSetting(ctx context.Context, key string, value any) error
	// Env reads an environment variable allowed by the manifest grants or needs.
	Env(ctx context.Context, name string) (value string, ok bool, err error)
	// ReadFile, WriteFile, ListFolder, and Remove access files permitted by manifest grants,
	// including read access to the extension directory and read/write access to its data directory.
	ReadFile(ctx context.Context, path string) ([]byte, error)
	WriteFile(ctx context.Context, path string, data []byte) error
	ListFolder(ctx context.Context, path string) ([]FolderEntry, error)
	Remove(ctx context.Context, path string) error
	// Fetch performs an HTTP request through icebath to a host permitted by manifest grants.
	Fetch(ctx context.Context, request Request) (*Response, error)
	// RunTool executes a session tool allowed by the manifest's tools request grant.
	// Session rules and approvals apply. Interactive prompts fail if no UI is attached.
	// Empty cwd defaults to the session's working directory (or data directory without a session).
	RunTool(ctx context.Context, sessionID, cwd, name string, args map[string]any) (string, error)
	// Send posts text to a session as the next user message (requires the messages request grant).
	Send(ctx context.Context, sessionID, text string) error
	// Complete runs a helper model prompt (requires the models request grant).
	// A zero maxTokens uses the model's default limit.
	Complete(ctx context.Context, system, prompt string, maxTokens int) (string, error)
	// Completion runs a structured or multimodal helper model request (requires the models request grant).
	// When Schema is set, the response is validated against it. Requests with images route to the
	// vision helper model and fail with Unavailable if none is configured.
	//
	//	screenshot, err := host.ReadFile(ctx, "$EXTENSION_DATA/screen.png")
	//	if err != nil {
	//		return "", err
	//	}
	//	reply, err := host.Completion(ctx, extensionsdk.CompleteCall{SessionID: call.SessionID,
	//		Prompt: "Is there an error dialog on this screen? Return its text.",
	//		Images: []extensionsdk.CompleteImage{{Mime: "image/png", Data: screenshot}},
	//		Schema: map[string]any{"type": "object", "required": []any{"dialog", "text"}, "properties": map[string]any{
	//			"dialog": map[string]any{"type": "boolean"}, "text": map[string]any{"type": "string"}}}})
	//	switch {
	//	case extensionsdk.Unavailable(err):
	//		return "No vision helper model is configured.", nil
	//	case err != nil:
	//		return "", err
	//	}
	//	seen := reply.JSON.(map[string]any)
	//	if seen["dialog"] == true {
	//		return "The screen shows an error: " + seen["text"].(string), nil
	//	}
	//	return "No error dialog is visible.", nil
	Completion(ctx context.Context, call CompleteCall) (CompleteReply, error)
	// RunTask runs a registered auxiliary task on the profile's helper models (requires the models request grant).
	//
	//	reply, err := host.RunTask(ctx, "triage", extensionsdk.TaskCall{SessionID: call.SessionID, Messages: []extensionsdk.TaskMessage{
	//		{Role: extensionsdk.TaskSystem, Text: "Classify the issue as bug, feature, or question. Reply with one word."},
	//		{Text: issue},
	//	}, MaxTokens: 16})
	//	if err != nil {
	//		return "", err
	//	}
	//	return strings.TrimSpace(reply.Text), nil
	RunTask(ctx context.Context, task string, call TaskCall) (TaskReply, error)
	// AskUser prompts the session user with questions and waits up to timeout (default 5m, max 1h).
	// Requires the questions request grant. Fails with Unavailable if no interactive client is attached.
	//
	//	answers, err := host.AskUser(ctx, call.Session, []extensionsdk.Question{
	//		{ID: "target", Header: "Deploy", Text: "Deploy to which environment?", Choices: []string{"staging", "production"}},
	//		{ID: "token", Text: "Deploy token", Secret: true},
	//	}, 10*time.Minute)
	//	switch {
	//	case extensionsdk.Unavailable(err):
	//		return "No interactive user is available to answer, so deployment was skipped.", nil
	//	case err != nil:
	//		return "", err
	//	case answers.Outcome != extensionsdk.Submitted:
	//		return "Deployment deferred.", nil
	//	}
	//	deploy(answers.Values["target"][0], answers.Values["token"][0])
	AskUser(ctx context.Context, sessionID string, questions []Question, timeout time.Duration) (Answers, error)
	// SideQuestion asks a side question about the current session without modifying its state
	// (requires the side_questions request grant). Defaults: maxTokens 2048, timeout 1m (max 3m).
	//
	//	answer, err := host.SideQuestion(ctx, turn.SessionID, "Which files did we change, and is anything incomplete?", 0, 0)
	//	if err != nil {
	//		return err
	//	}
	//	host.Log(extensionsdk.LevelInfo, "Session summary: "+answer.Text)
	SideQuestion(ctx context.Context, sessionID, question string, maxTokens int, timeout time.Duration) (SideAnswer, error)
	// CallMCP invokes a tool on an allowed MCP server (requires the mcp request grant).
	// Timeout defaults to 30s (1s to 10m). Tool execution errors are returned with Failed=true in MCPResult.
	//
	//	result, err := host.CallMCP(ctx, call.SessionID, "github", "search_issues", map[string]any{"query": "is:open label:bug"}, 0)
	//	switch {
	//	case extensionsdk.Denied(err):
	//		return "Allow the github server under this extension's Allowed settings, with /settings extensions.<name>.allowed.", nil
	//	case err != nil:
	//		return "", err
	//	case result.Failed:
	//		return "Search failed: " + result.Text, nil
	//	}
	//	return result.Text, nil
	CallMCP(ctx context.Context, sessionID, server, tool string, args map[string]any, timeout time.Duration) (MCPResult, error)
	// MCPTools lists tools currently offered by MCP servers allowed for this extension (requires the mcp request grant).
	//
	//	tools, err := host.MCPTools(ctx)
	//	for _, tool := range tools {
	//		host.Log(extensionsdk.LevelDebug, tool.Server+"/"+tool.Name+": "+tool.About)
	//	}
	MCPTools(ctx context.Context) ([]MCPTool, error)
	// SpawnSubagent starts a background subagent in the session (requires the subagents request grant).
	//
	//	sub, err := host.SpawnSubagent(ctx, call.SessionID, extensionsdk.Spawn{Goal: "Find all deprecated functions and group them by file",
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
	//		return "Search timed out and was stopped.", nil
	//	}
	//	return done.Summary, nil
	SpawnSubagent(ctx context.Context, sessionID string, spawn Spawn) (Spawned, error)
	// SubagentStatus returns the current status of a subagent started by this extension.
	SubagentStatus(ctx context.Context, sessionID, id string) (Spawned, error)
	// AwaitSubagent waits up to timeout (default 1m, max 1h) for a subagent to finish.
	AwaitSubagent(ctx context.Context, sessionID, id string, timeout time.Duration) (Spawned, error)
	// SteerSubagent sends steering guidance to a running subagent, returning whether it was accepted.
	SteerSubagent(ctx context.Context, sessionID, id, text string) (bool, string, error)
	// StopSubagent stops a running subagent and returns its partial result.
	StopSubagent(ctx context.Context, sessionID, id string) (Spawned, error)
	// DelegationMethods lists available delegation backends for the profile (requires the delegation request grant).
	DelegationMethods(ctx context.Context) ([]DelegationMethod, error)
	// SetDelegationMethod sets the default delegation method for new sessions (requires the delegation request grant).
	// When now is true, the specified session also switches starting with its next message.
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
	//			return "Subagents in this session will run on fleet starting with the next message.", nil
	//		}
	//	}
	//	return "Fleet delegation is unavailable here.", nil
	SetDelegationMethod(ctx context.Context, name, session string, now bool) error
	// ForkSession starts a background fork of a session using its prompt cache (requires the session_forks request grant).
	//
	//	fork, err := host.ForkSession(ctx, turn.SessionID, extensionsdk.ForkSpec{Prompt: "Is anything here worth saving as a note?",
	//		Tools: []string{"save_note"}, MaxIterations: 4})
	//	if err != nil {
	//		return err
	//	}
	//	done, err := host.AwaitFork(ctx, fork.ID, 5*time.Minute)
	//	if err == nil && done.Outcome == extensionsdk.ForkOK {
	//		host.Log(extensionsdk.LevelInfo, "Fork result: "+done.Result)
	//	}
	ForkSession(ctx context.Context, sessionID string, spec ForkSpec) (Forked, error)
	// ForkStatus returns the current status of a session fork.
	ForkStatus(ctx context.Context, id string) (Forked, error)
	// AwaitFork waits up to timeout (default 1h) for a session fork to finish.
	AwaitFork(ctx context.Context, id string, timeout time.Duration) (Forked, error)
	// CancelFork cancels a running session fork and returns its current status.
	CancelFork(ctx context.Context, id string) (Forked, error)
	// PlatformAct performs an action in an allowed chat platform (requires the chats request grant).
	// Unsupported actions return an error matching Unknown.
	//
	//	done, err := host.PlatformAct(ctx, extensionsdk.PlatformAct{Place: "telegram", Action: "post", Text: "Deploy finished."})
	//	if err != nil {
	//		return err
	//	}
	//	_, err = host.PlatformAct(ctx, extensionsdk.PlatformAct{Place: done.Place.Place, Action: "pin", Message: done.Messages[0]})
	//	if extensionsdk.Unknown(err) {
	//		host.Log(extensionsdk.LevelInfo, "This chat app does not support pins: "+err.Error())
	//	}
	PlatformAct(ctx context.Context, act PlatformAct) (PlatformActed, error)
	// InjectMessage inserts a message into a session, which starts an agent reply there (requires the inject request grant). The
	// place names an allowed chat ("slack:C0123ABC"), or a session of the extension's profile by its ID ("session:<id>"), which
	// goes through the chat linked to that session when there is one. An empty place means the session the current call serves,
	// or else the one local session a window has open. The agent reads the message under the extension's name, never as the
	// person's own words.
	//
	//	place, err := host.InjectMessage(ctx, "slack:C0123ABC", "Nightly build failed. Check the log and report what broke.")
	InjectMessage(ctx context.Context, place, text string) (PlatformPlace, error)
	// SessionFolder returns the working directory, git info, and project info for a session (requires the folders request grant).
	//
	//	where, err := host.SessionFolder(ctx, turn.SessionID)
	//	if err == nil && where.Worktree {
	//		host.Log(extensionsdk.LevelInfo, "Working in "+where.Repository+" worktree on "+where.GitBranch)
	//	}
	SessionFolder(ctx context.Context, sessionID string) (SessionWhere, error)
	// MoveSession changes a session's working directory (requires the cd request grant).
	//
	//	where, err := host.MoveSession(ctx, call.SessionID, "web")
	//	if err != nil {
	//		return "", err
	//	}
	//	return strings.Join(where.Lines, "\n"), nil
	MoveSession(ctx context.Context, sessionID, folder string) (SessionWhere, error)
	// PostCard posts a display-only card into a conversation without starting an agent reply (requires the cards request grant).
	PostCard(ctx context.Context, card Card) CardResult
	// PostMessage posts a message into the conversation of the session the current call serves, returning a handle that edits it.
	PostMessage(ctx context.Context, text string) *PostedMessage
	// EmitToSession pushes an event to the clients watching a session; Broadcast pushes one to every connected client.
	EmitToSession(ctx context.Context, sessionID, event string, payload map[string]any) (bool, error)
	Broadcast(ctx context.Context, event string, payload map[string]any) (int, error)
	// AskChoice asks the session user to pick one option and returns the picked value (requires the questions request grant).
	AskChoice(ctx context.Context, sessionID, question string, choices []Choice, timeout time.Duration) (string, bool, error)
	// EnsureJob, JobDeliveries, and JobSchedulingAllowed reach the job scheduler (require the jobs request grant).
	EnsureJob(ctx context.Context, spec JobSpec) (NamedJob, error)
	JobDeliveries(ctx context.Context, job string) (apps []string, found bool, err error)
	JobSchedulingAllowed(ctx context.Context) (bool, error)
	// CurrentRun returns the unattended run, such as a scheduled job's run, that the call being handled acts for, or found false.
	CurrentRun(ctx context.Context) (run ServedRun, found bool, err error)
	// On reports whether another extension is installed and enabled in the active profile.
	On(ctx context.Context, name string) (bool, error)
	// Log writes a log entry to icebath.
	Log(level Level, message string)
}

// Denied reports whether icebath refused the request due to missing manifest grants.
func Denied(err error) bool {
	answered, ok := errors.AsType[*wire.Error](err)
	return ok && answered.Code == protocolv1.Code_CODE_DENIED
}

// Unknown reports whether icebath does not recognize the requested method or target.
func Unknown(err error) bool {
	answered, ok := errors.AsType[*wire.Error](err)
	return ok && answered.Code == protocolv1.Code_CODE_UNKNOWN
}

// Limited reports whether icebath rejected the request due to rate or concurrency limits.
func Limited(err error) bool {
	answered, ok := errors.AsType[*wire.Error](err)
	return ok && answered.Code == protocolv1.Code_CODE_LIMITED
}

// Unavailable reports whether no handler or UI is currently available to fulfill the request.
func Unavailable(err error) bool {
	answered, ok := errors.AsType[*wire.Error](err)
	return ok && answered.Code == protocolv1.Code_CODE_UNAVAILABLE
}

// Level defines the severity of a log message.
type Level = protocolv1.Level

const (
	LevelDebug = protocolv1.Level_LEVEL_DEBUG
	LevelInfo  = protocolv1.Level_LEVEL_INFO
	LevelWarn  = protocolv1.Level_LEVEL_WARN
	LevelError = protocolv1.Level_LEVEL_ERROR
)

// FolderEntry describes an entry returned by Host.ListFolder.
type FolderEntry struct {
	Name string
	Dir  bool
	Size int64
}

// Request describes an HTTP request executed via Host.Fetch.
type Request struct {
	// Method defaults to GET when empty.
	Method  string
	URL     string
	Headers map[string]string
	Body    []byte
	// Timeout defaults to 30s when zero.
	Timeout time.Duration
	// SignIn names a sign-in whose credential icebath attaches: an OAuth client the manifest declares under oauth, or a provider it lists
	// under requires_auth. The request goes only to that sign-in's hosts, a redirect comes back unfollowed, and the extension never sees
	// the credential.
	//
	//	resp, err := host.Fetch(ctx, extensionsdk.Request{URL: "https://www.googleapis.com/calendar/v3/users/me/calendarList",
	//		SignIn: "google"})
	SignIn string
}

// Response contains the HTTP response returned by Host.Fetch.
type Response struct {
	Status  int
	Headers map[string]string
	Body    []byte
}

// Handle references an active registration and allows removing it before unload.
type Handle struct {
	peer  *peer
	entry *entry
}

// Dispose unregisters the capability and notifies icebath.
func (h *Handle) Dispose(context.Context) error {
	if h == nil || h.peer == nil {
		return nil
	}
	h.peer.dispose(h.entry)
	return nil
}

// plain round-trips Go values through JSON so they convert cleanly to protobuf Values.
func plain(value any) (any, error) {
	data, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	var out any
	err = json.Unmarshal(data, &out)
	return out, err
}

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

func count(n int) int32 {
	return int32(min(max(n, 0), math.MaxInt32))
}
