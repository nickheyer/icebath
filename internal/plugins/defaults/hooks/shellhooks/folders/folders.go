package folders

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"go.yaml.in/yaml/v3"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// File a hook folder declares its hook in, and the folder of hook folders inside a profile's folder and inside the folder every profile
// shares
const (
	Manifest = "HOOK.yaml"
	Root     = "hooks"
)

// Seconds the command of a folder may take when its HOOK.yaml gives none, and the most it may take
const (
	Timeout    = 60
	MaxTimeout = 300
)

// Characters of a message and of a reply the events of a folder carry
const clip = 500

// Events of a hook folder as its HOOK.yaml names them
const (
	GatewayStartup   = "gateway:startup"
	SessionStart     = "session:start"
	SessionEnd       = "session:end"
	SessionReset     = "session:reset"
	AgentStart       = "agent:start"
	AgentStep        = "agent:step"
	AgentEnd         = "agent:end"
	ReactionAdded    = "reaction:added"
	ReactionRemoved  = "reaction:removed"
	SessionCompress  = "session:compress"
	AccountExhausted = "account:exhausted"
	// Start of the event of a slash command, the command's name after it
	CommandOf = "command:"
	// End of an event that stands for every event of the part before it, such as agent:*
	every = ":*"
)

// Hook points of icebath the events of a folder are heard on, by the names the hooks host gives them
const (
	onGatewayStartup   = "on_gateway_startup"
	onSessionStart     = "on_session_start"
	onSessionEnd       = "on_session_finalize"
	onSessionReset     = "on_session_reset"
	preLLMCall         = "pre_llm_call"
	preAPIRequest      = "pre_api_request"
	postLLMCall        = "post_llm_call"
	preCommand         = "pre_command"
	platformEvent      = "gateway_platform_event"
	postCompaction     = "post_compaction"
	onAccountExhausted = "on_account_exhausted"
)

// Point each event of a folder is heard on
var heard = map[string]string{
	GatewayStartup:   onGatewayStartup,
	SessionStart:     onSessionStart,
	SessionEnd:       onSessionEnd,
	SessionReset:     onSessionReset,
	AgentStart:       preLLMCall,
	AgentStep:        preAPIRequest,
	AgentEnd:         postLLMCall,
	ReactionAdded:    platformEvent,
	ReactionRemoved:  platformEvent,
	SessionCompress:  postCompaction,
	AccountExhausted: onAccountExhausted,
}

// Every event of a folder, in the order a person is shown them, the command of a slash command written with an example name
func Events() []string {
	return []string{GatewayStartup, SessionStart, SessionEnd, SessionReset, AgentStart, AgentStep, AgentEnd, CommandOf + "<name>", ReactionAdded,
		ReactionRemoved, SessionCompress, AccountExhausted}
}

// One event a folder's hook runs on
type Event struct {
	// As its HOOK.yaml names it: an event of hook folders, one that stands for every event of a part such as agent:*, or a hook point of
	// icebath by its own name
	Name string
	// Hook points it is heard on
	Points []string
	// An event of hook folders, whose command reads the event as hook folders write it and answers as they do; false for a hook point named
	// by its own name, whose command reads and answers as a shell hook of the settings does
	Folder bool
}

// A hook folder as its HOOK.yaml declares it: what runs, on which events, for how long
type Folder struct {
	// The folder, and the name it goes by: HOOK.yaml's name, else the folder's
	Dir, Name   string
	Description string
	Events      []Event
	// Command as HOOK.yaml writes it, and the words that run, the first a file of the folder made whole where the command names one
	Command string
	Argv    []string
	// Seconds the command may take
	Timeout int
	// Files whose change asks for consent again: HOOK.yaml, then each file the command names; and the digest of them all, which consent is
	// given to
	Files  []string
	Digest string
	// What was read otherwise than written, such as a time limit out of bounds, each a sentence
	Notes []string
}

// A folder of hook folders holds no HOOK.yaml there, so it is no hook folder
var ErrNone = errors.New("The folder holds no " + Manifest + ".")

// Reads a hook folder: its HOOK.yaml, the events it names, each heard on the hook points it stands for, and the command that runs, a file of
// the folder named by its own name taken from the folder. Known says whether a name is a hook point a shell hook may run on. ErrNone for a
// folder with no HOOK.yaml; any other error says in a sentence why HOOK.yaml declares no hook a person can use
func Read(dir string, known func(point string) bool) (Folder, error) {
	base := filepath.Base(dir)
	manifest := filepath.Join(dir, Manifest)
	data, err := os.ReadFile(manifest)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return Folder{}, ErrNone
	case err != nil:
		return Folder{}, fmt.Errorf("%s of %s can't be read: %s", Manifest, base, strs.Sentence(reason(err)))
	}
	data = bytes.TrimPrefix(data, []byte{0xef, 0xbb, 0xbf})
	if !utf8.Valid(data) {
		return Folder{}, fmt.Errorf("%s of %s is not text in UTF-8.", Manifest, base)
	}
	var doc any
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return Folder{}, fmt.Errorf("%s of %s does not read as YAML: %s", Manifest, base, strs.Sentence(strings.TrimPrefix(err.Error(), "yaml: ")))
	}
	var entry map[string]any
	switch held := doc.(type) {
	case nil:
		return Folder{}, fmt.Errorf("%s of %s is empty, so it declares no hook.", Manifest, base)
	case map[string]any:
		if len(held) == 0 {
			return Folder{}, fmt.Errorf("%s of %s is empty, so it declares no hook.", Manifest, base)
		}
		entry = held
	case map[any]any:
		return Folder{}, fmt.Errorf("%s of %s has a key that is no name, where keys such as events and command were expected.", Manifest, base)
	default:
		return Folder{}, fmt.Errorf("%s of %s is %s, where keys such as events and command were expected.", Manifest, base, kindOf(doc))
	}
	f := Folder{Dir: dir, Name: base, Timeout: Timeout}
	if name, given := entry["name"]; given && name != nil {
		text, ok := scalar(name)
		if !ok || strings.TrimSpace(text) == "" {
			return Folder{}, fmt.Errorf("The name in %s of %s is %s, where text was expected.", Manifest, base, kindOf(name))
		}
		f.Name = strings.TrimSpace(text)
	}
	if description, given := entry["description"]; given && description != nil {
		text, ok := scalar(description)
		if !ok {
			return Folder{}, fmt.Errorf("The description in %s of %s is %s, where text was expected.", Manifest, base, kindOf(description))
		}
		f.Description = strings.TrimSpace(text)
	}
	names, err := eventNames(entry["events"], base)
	if err != nil {
		return Folder{}, err
	}
	if len(names) == 0 {
		return Folder{}, fmt.Errorf("%s of %s names no events, so its command never runs.", Manifest, base)
	}
	for _, name := range names {
		event, ok := eventOf(name, known)
		if !ok {
			return Folder{}, fmt.Errorf("%s of %s names the event %s, which is no event a hook runs on. Its events are %s, or a hook point of icebath "+
				"by its name, such as pre_tool_call.", Manifest, base, name, strs.And(Events()))
		}
		if !slices.ContainsFunc(f.Events, func(e Event) bool { return e.Name == event.Name }) {
			f.Events = append(f.Events, event)
		}
	}
	command, given := entry["command"]
	text, isText := command.(string)
	switch {
	case given && command != nil && !isText:
		return Folder{}, fmt.Errorf("The command in %s of %s is %s, where text was expected.", Manifest, base, kindOf(command))
	case strings.TrimSpace(text) == "" && fsx.IsFile(filepath.Join(dir, "handler.py")):
		return Folder{}, fmt.Errorf("%s of %s names no command. Its handler.py is Python source, which icebath does not load: name the program "+
			"that handles the events in %s as command:, which reads each event as JSON on its input.", Manifest, base, Manifest)
	case strings.TrimSpace(text) == "":
		return Folder{}, fmt.Errorf("%s of %s names no command, so nothing runs on its events.", Manifest, base)
	}
	f.Command = strings.TrimSpace(text)
	argv, err := strs.Shell(fsx.ExpandHome(f.Command))
	if err != nil || len(argv) == 0 {
		return Folder{}, fmt.Errorf("The command in %s of %s can't be read, because its quotes or escapes are not closed.", Manifest, base)
	}
	if !filepath.IsAbs(argv[0]) {
		if local := filepath.Join(dir, filepath.FromSlash(argv[0])); fsx.IsFile(local) {
			argv[0] = local
		}
	}
	f.Argv = argv
	var note string
	if f.Timeout, note = seconds(entry["timeout"], base); note != "" {
		f.Notes = append(f.Notes, note)
	}
	for _, key := range slices.Sorted(maps.Keys(entry)) {
		if !slices.Contains([]string{"name", "description", "events", "command", "timeout"}, key) {
			f.Notes = append(f.Notes, fmt.Sprintf("%s of %s has the key %s, which icebath does not read.", Manifest, base, key))
		}
	}
	f.Files, f.Digest = sealed(manifest, data, dir, argv)
	return f, nil
}

// Text of a value YAML read as a word, a number or a yes or no; false for a list, a mapping or nothing
func scalar(value any) (string, bool) {
	switch v := value.(type) {
	case string:
		return v, true
	case int:
		return strconv.Itoa(v), true
	case int64:
		return strconv.FormatInt(v, 10), true
	case uint64:
		return strconv.FormatUint(v, 10), true
	case float64:
		return strconv.FormatFloat(v, 'g', -1, 64), true
	case bool:
		return strconv.FormatBool(v), true
	}
	return "", false
}

// Events HOOK.yaml names: a list of them, or one; an error for a value of any other kind
func eventNames(value any, base string) ([]string, error) {
	switch v := value.(type) {
	case nil:
		return nil, nil
	case string:
		if strings.TrimSpace(v) == "" {
			return nil, nil
		}
		return []string{strings.TrimSpace(v)}, nil
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			text, ok := scalar(item)
			if !ok {
				return nil, fmt.Errorf("An event in %s of %s is %s, where the name of an event was expected.", Manifest, base, kindOf(item))
			}
			if text = strings.TrimSpace(text); text != "" {
				out = append(out, text)
			}
		}
		return out, nil
	}
	return nil, fmt.Errorf("The events in %s of %s are %s, where a list was expected.", Manifest, base, kindOf(value))
}

// The event of the name, and the points it is heard on; false for a name that is no event a hook runs on
func eventOf(name string, known func(point string) bool) (Event, bool) {
	if point, ok := heard[name]; ok {
		return Event{Name: name, Points: []string{point}, Folder: true}, true
	}
	if command, ok := strings.CutPrefix(name, CommandOf); ok && command != "*" {
		if command == "" || strings.ContainsAny(command, " \t/") {
			return Event{}, false
		}
		return Event{Name: name, Points: []string{preCommand}, Folder: true}, true
	}
	if part, ok := strings.CutSuffix(name, every); ok {
		points := partPoints(part)
		return Event{Name: name, Points: points, Folder: true}, len(points) > 0
	}
	if known != nil && known(name) {
		return Event{Name: name, Points: []string{name}}, true
	}
	return Event{}, false
}

// Points the events of a part are heard on, such as those of agent, in the order of the events; none for a part no event has
func partPoints(part string) []string {
	var out []string
	if part == strings.TrimSuffix(CommandOf, ":") {
		return []string{preCommand}
	}
	for _, event := range Events() {
		if before, _, _ := strings.Cut(event, ":"); before == part {
			if point := heard[event]; !slices.Contains(out, point) {
				out = append(out, point)
			}
		}
	}
	return out
}

// Seconds a value of timeout gives, and what was read otherwise than written: whole seconds or a number in text, the default for nothing,
// for a yes or no or for less than a second, and the most for more than it
func seconds(value any, base string) (int, string) {
	if value == nil {
		return Timeout, ""
	}
	var n float64
	switch v := value.(type) {
	case bool:
		return Timeout, fmt.Sprintf("The timeout in %s of %s is %s, where seconds were expected, so it may take %d seconds.", Manifest, base,
			strconv.FormatBool(v), Timeout)
	case int:
		n = float64(v)
	case int64:
		n = float64(v)
	case uint64:
		n = float64(v)
	case float64:
		n = math.Trunc(v)
	case string:
		parsed, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		if err != nil {
			return Timeout, fmt.Sprintf("The timeout in %s of %s is %q, where seconds were expected, so it may take %d seconds.", Manifest, base, v,
				Timeout)
		}
		n = math.Trunc(parsed)
	default:
		return Timeout, fmt.Sprintf("The timeout in %s of %s is %s, where seconds were expected, so it may take %d seconds.", Manifest, base,
			kindOf(value), Timeout)
	}
	switch {
	case n < 1:
		return Timeout, fmt.Sprintf("The timeout in %s of %s is less than a second, so it may take %d seconds.", Manifest, base, Timeout)
	case n > MaxTimeout:
		return MaxTimeout, fmt.Sprintf("The timeout in %s of %s is over the most of %d seconds, so it may take %d.", Manifest, base, MaxTimeout,
			MaxTimeout)
	}
	return int(n), ""
}

// Files whose change asks for consent again, HOOK.yaml first, then each word of the command that names a file, as the command finds it: in
// the folder for a name that is no path of its own; and the digest of what they all hold
func sealed(manifest string, data []byte, dir string, argv []string) ([]string, string) {
	sum := sha256.New()
	sum.Write([]byte(Manifest + "\x00"))
	sum.Write(data)
	files := []string{manifest}
	for _, word := range argv {
		path := word
		if !filepath.IsAbs(path) {
			path = filepath.Join(dir, filepath.FromSlash(word))
		}
		if !fsx.IsFile(path) || slices.Contains(files, path) {
			continue
		}
		held, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		files = append(files, path)
		sum.Write([]byte("\x00" + path + "\x00"))
		sum.Write(held)
	}
	return files, hex.EncodeToString(sum.Sum(nil))
}

// Why a file could not be read, the path it names left out
func reason(err error) string {
	var failure *fs.PathError
	if errors.As(err, &failure) {
		return failure.Err.Error()
	}
	return err.Error()
}

// Kind of a value YAML read, as a refusal names it
func kindOf(value any) string {
	switch value.(type) {
	case nil:
		return "nothing"
	case string:
		return "text"
	case bool:
		return "a yes or no"
	case int, int64, uint64, float64:
		return "a number"
	case []any:
		return "a list"
	case map[string]any, map[any]any:
		return "a mapping"
	}
	return fmt.Sprintf("%T", value)
}

// One folder of a folder of hook folders, read or refused
type Found struct {
	// The folder, and the name it is found under
	Dir, Base string
	Folder    Folder
	// Why its HOOK.yaml declares no hook a person can use, nil when it does
	Err error
}

// Reads every folder of the folder of hook folders that holds a HOOK.yaml, by the name of the folder; none when the folder is not there
func Scan(root string, known func(point string) bool) []Found {
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil
	}
	var out []Found
	for _, entry := range entries {
		dir := filepath.Join(root, entry.Name())
		if !fsx.IsDir(dir) {
			continue
		}
		folder, err := Read(dir, known)
		if errors.Is(err, ErrNone) {
			continue
		}
		out = append(out, Found{Dir: dir, Base: entry.Name(), Folder: folder, Err: err})
	}
	return out
}

// Event of hook folders a firing of the point is, by the fields the point's event holds as JSON: none for a firing that is none of theirs,
// such as a model request sent again or something a chat app told that is no reaction
func Fired(point string, fields map[string]any) (string, bool) {
	switch point {
	case preAPIRequest:
		if n, _ := fields["retry_count"].(float64); n > 0 {
			return "", false
		}
		return AgentStep, true
	case preCommand:
		if name, _ := fields["command"].(string); name != "" {
			return CommandOf + name, true
		}
		return "", false
	case platformEvent:
		if kind, _ := fields["event_type"].(string); kind != "reaction" {
			return "", false
		}
		payload, _ := fields["payload"].(map[string]any)
		if removed, _ := payload["removed"].(bool); removed {
			return ReactionRemoved, true
		}
		return ReactionAdded, true
	}
	for event, heardOn := range heard {
		if heardOn == point && !strings.HasPrefix(event, "reaction:") {
			return event, true
		}
	}
	return "", false
}

// Whether a firing of the event is one the event a folder names runs on: the event itself, or one of the part it stands for
func (e Event) Runs(fired string) bool {
	if !e.Folder {
		return false
	}
	if part, ok := strings.CutSuffix(e.Name, every); ok {
		before, _, _ := strings.Cut(fired, ":")
		return before == part
	}
	return e.Name == fired
}

// Where the session a firing names talks, as the events of hook folders tell it: the app, who last wrote there, the chat and its thread and
// kind; empty for a session no chat talks to
type Chat struct {
	Platform, User, ID, Thread string
	// Direct, Group or Channel, as icebath names the kinds of chats
	Kind string
}

// Kind of a chat as the events of hook folders name it
func (c Chat) kind() string {
	switch c.Kind {
	case "Direct":
		return "dm"
	case "":
		return ""
	}
	return strings.ToLower(c.Kind)
}

// Who wrote, as the events of hook folders hold it: nothing outside a chat
func (c Chat) user() any {
	if c.User == "" {
		return nil
	}
	return c.User
}

// The context the event of hook folders carries, made from the fields of the point's event as JSON and the chat the session talks in
func Context(fired string, fields map[string]any, chat Chat) map[string]any {
	text := func(key string) string {
		value, _ := fields[key].(string)
		return value
	}
	platform := text("platform")
	if platform == "" {
		platform = chat.Platform
	}
	session := text("session_id")
	switch fired {
	case GatewayStartup:
		return map[string]any{"platforms": listOf(fields["platforms"])}
	case SessionStart:
		return map[string]any{"platform": platform, "user_id": chat.user(), "session_id": session, "session_key": session}
	case SessionEnd:
		return map[string]any{"platform": platform, "user_id": chat.user(), "session_key": session}
	case SessionReset:
		key := text("new_session_id")
		if key == "" {
			key = session
		}
		return map[string]any{"platform": platform, "user_id": chat.user(), "session_key": key}
	case AgentStart:
		return started(platform, session, chat, text("user_message"))
	case AgentStep:
		names, tools := round(fields["request_messages"])
		return map[string]any{"platform": platform, "user_id": chat.user(), "session_id": session, "iteration": fields["api_call_count"],
			"tool_names": names, "tools": tools}
	case AgentEnd:
		out := started(platform, session, chat, text("user_message"))
		out["response"] = strs.Head(text("assistant_response"), clip)
		out["model"] = text("model")
		out["provider"] = text("provider")
		return out
	case ReactionAdded, ReactionRemoved:
		payload, _ := fields["payload"].(map[string]any)
		emoji := ""
		if listed := listOf(payload["emojis"]); len(listed) > 0 {
			emoji, _ = listed[0].(string)
		}
		return map[string]any{"platform": platform, "event_name": fired, "reaction": emoji, "user_id": payload["user_id"],
			"chat_id": payload["chat_id"], "thread_id": payload["thread_id"], "message_id": payload["message_id"]}
	case SessionCompress:
		old := text("old_session_id")
		inPlace := old == ""
		if inPlace {
			old = session
		}
		return map[string]any{"platform": platform, "session_id": session, "old_session_id": old, "in_place": inPlace,
			"compression_count": fields["compression_count"], "kind": text("kind")}
	case AccountExhausted:
		return map[string]any{"provider": fields["provider"], "account": fields["account"], "resets_at": fields["resets_at"], "reason": fields["reason"],
			"ready": listOf(fields["ready"])}
	}
	if name, ok := strings.CutPrefix(fired, CommandOf); ok {
		args := text("args_raw")
		typed := text("alias_used")
		if typed == "" {
			typed = name
		}
		return map[string]any{"platform": platform, "user_id": chat.user(), "command": name, "raw_command": typed, "args": args, "raw_args": args}
	}
	return map[string]any{}
}

// Context of a turn that starts: where, who, and the message, cut to 500 characters
func started(platform, session string, chat Chat, message string) map[string]any {
	return map[string]any{"platform": platform, "user_id": chat.user(), "chat_id": chat.ID, "thread_id": chat.Thread, "chat_type": chat.kind(),
		"session_id": session, "message": strs.Head(message, clip)}
}

// A value read as a list, an empty one for anything else, so a list is never written as nothing
func listOf(value any) []any {
	if list, ok := value.([]any); ok {
		return list
	}
	return []any{}
}

// Tools of the round before a model call, from the messages it sends as hooks read them: the names of the calls of the last answer that
// called tools, and each with its result and arguments
func round(value any) ([]any, []any) {
	messages := listOf(value)
	names, tools := []any{}, []any{}
	for i := len(messages) - 1; i >= 0; i-- {
		message, _ := messages[i].(map[string]any)
		calls := listOf(message["tool_calls"])
		if message["role"] != "assistant" || len(calls) == 0 {
			continue
		}
		results := map[string]any{}
		for _, later := range messages[i+1:] {
			result, _ := later.(map[string]any)
			if result["role"] != "tool" {
				break
			}
			if id, _ := result["tool_call_id"].(string); id != "" {
				results[id] = result["content"]
			}
		}
		for _, item := range calls {
			call, _ := item.(map[string]any)
			function, _ := call["function"].(map[string]any)
			id, _ := call["id"].(string)
			names = append(names, function["name"])
			tools = append(tools, map[string]any{"name": function["name"], "result": results[id], "arguments": function["arguments"]})
		}
		break
	}
	return names, tools
}

// What the hook of a slash command answered, as hook folders answer it
type Decision struct {
	// Deny, Handled or Rewrite; empty for an answer that decides nothing
	Verb string
	// What the person is told, empty when the hook said nothing
	Message string
	// Command and the words after it a rewrite turns the command into, the command without its slash
	Command, Args string
}

// What the hook of a slash command may answer
const (
	Deny    = "deny"
	Handled = "handled"
	Rewrite = "rewrite"
)

// What the answer of the hook of a slash command decides: deny, handled or rewrite by its decision, a rewrite naming no command deciding
// nothing
func Decide(answer map[string]any) Decision {
	word, _ := scalar(answer["decision"])
	d := Decision{Verb: strings.ToLower(strings.TrimSpace(word))}
	if message, _ := answer["message"].(string); message != "" {
		d.Message = message
	}
	switch d.Verb {
	case Deny, Handled:
		return d
	case Rewrite:
		command, _ := scalar(answer["command_name"])
		d.Command = strings.TrimLeft(strings.TrimSpace(command), "/")
		args, _ := scalar(answer["raw_args"])
		d.Args = strings.TrimSpace(args)
		if d.Command != "" {
			return d
		}
	}
	return Decision{}
}
