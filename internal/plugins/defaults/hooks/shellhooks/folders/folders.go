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
	"sync"
	"unicode/utf8"

	"go.yaml.in/yaml/v3"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Manifest filename and folder name for hook folders.
const (
	Manifest = "HOOK.yaml"
	Root     = "hooks"
)

// Default and maximum command timeout in seconds.
const (
	Timeout    = 60
	MaxTimeout = 300
)

// Hook folder event names recognized in HOOK.yaml.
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
	// Prefix for slash-command hook events.
	CommandOf = "command:"
	// Wildcard suffix matching all events under a namespace.
	every = ":*"
)

// Internal hook point names mapped from hook folder events.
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

// heard maps hook folder events to internal hook points, built on first use.
var heard = sync.OnceValue(func() map[string]string {
	return map[string]string{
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
})

// Events returns supported hook folder event names in display order.
func Events() []string {
	return []string{GatewayStartup, SessionStart, SessionEnd, SessionReset, AgentStart, AgentStep, AgentEnd, CommandOf + "<name>", ReactionAdded,
		ReactionRemoved, SessionCompress, AccountExhausted}
}

// Event describes a configured hook folder event and its mapped icebath hook points.
type Event struct {
	// Event name as written in HOOK.yaml (folder event, wildcard, or raw hook point).
	Name string
	// Mapped icebath hook point names.
	Points []string
	// True for hook-folder event schemas, false for raw icebath hook points.
	Folder bool
}

// Folder represents a parsed HOOK.yaml manifest and its sealed content digest.
type Folder struct {
	// Folder path and display name (manifest name or folder basename).
	Dir, Name   string
	Description string
	Events      []Event
	// Raw command string and parsed argv with local script paths resolved.
	Command string
	Argv    []string
	// Command timeout in seconds.
	Timeout int
	// Files covered by the approval digest: HOOK.yaml followed by referenced script files.
	Files  []string
	Digest string
	// Non-fatal warnings recorded while parsing HOOK.yaml.
	Notes []string
}

// ErrNone indicates that a folder contains no HOOK.yaml manifest.
var ErrNone = errors.New("Folder does not contain " + Manifest + ".")

// Read parses and validates the HOOK.yaml manifest in dir.
func Read(dir string, known func(point string) bool) (Folder, error) {
	base := filepath.Base(dir)
	manifest := filepath.Join(dir, Manifest)
	data, err := os.ReadFile(manifest)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return Folder{}, ErrNone
	case err != nil:
		return Folder{}, fmt.Errorf("%s in %s cannot be read: %s", Manifest, base, strs.Sentence(reason(err)))
	}
	data = bytes.TrimPrefix(data, []byte{0xef, 0xbb, 0xbf})
	if !utf8.Valid(data) {
		return Folder{}, fmt.Errorf("%s in %s is not UTF-8 text.", Manifest, base)
	}
	var doc any
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return Folder{}, fmt.Errorf("%s in %s is not valid YAML: %s", Manifest, base, strs.Sentence(strings.TrimPrefix(err.Error(), "yaml: ")))
	}
	var entry map[string]any
	switch held := doc.(type) {
	case nil:
		return Folder{}, fmt.Errorf("%s in %s is empty and does not declare a hook.", Manifest, base)
	case map[string]any:
		if len(held) == 0 {
			return Folder{}, fmt.Errorf("%s in %s is empty and does not declare a hook.", Manifest, base)
		}
		entry = held
	case map[any]any:
		return Folder{}, fmt.Errorf("%s in %s has a non-string key. Use keys such as events and command.", Manifest, base)
	default:
		return Folder{}, fmt.Errorf("%s in %s must be a mapping with keys such as events and command, not %s.", Manifest, base, kindOf(doc))
	}
	f := Folder{Dir: dir, Name: base, Timeout: Timeout}
	if name, given := entry["name"]; given && name != nil {
		text, ok := scalar(name)
		if !ok || strings.TrimSpace(text) == "" {
			return Folder{}, fmt.Errorf("The name field in %s (%s) must be text, not %s.", Manifest, base, kindOf(name))
		}
		f.Name = strings.TrimSpace(text)
	}
	if description, given := entry["description"]; given && description != nil {
		text, ok := scalar(description)
		if !ok {
			return Folder{}, fmt.Errorf("The description field in %s (%s) must be text, not %s.", Manifest, base, kindOf(description))
		}
		f.Description = strings.TrimSpace(text)
	}
	names, err := eventNames(entry["events"], base)
	if err != nil {
		return Folder{}, err
	}
	if len(names) == 0 {
		return Folder{}, fmt.Errorf("%s in %s has no events configured.", Manifest, base)
	}
	for _, name := range names {
		event, ok := eventOf(name, known)
		if !ok {
			return Folder{}, fmt.Errorf("%s in %s contains unknown event %s. Valid events are %s, or an icebath hook point such as pre_tool_call.",
				Manifest, base, name, strs.And(Events()))
		}
		if !slices.ContainsFunc(f.Events, func(e Event) bool { return e.Name == event.Name }) {
			f.Events = append(f.Events, event)
		}
	}
	command, given := entry["command"]
	text, isText := command.(string)
	switch {
	case given && command != nil && !isText:
		return Folder{}, fmt.Errorf("The command field in %s (%s) must be text, not %s.", Manifest, base, kindOf(command))
	case strings.TrimSpace(text) == "" && fsx.IsFile(filepath.Join(dir, "handler.py")):
		return Folder{}, fmt.Errorf("%s in %s is missing a command. icebath does not load handler.py directly. Set command: to a program "+
			"that reads event JSON on standard input.", Manifest, base)
	case strings.TrimSpace(text) == "":
		return Folder{}, fmt.Errorf("%s in %s has no command configured.", Manifest, base)
	}
	f.Command = strings.TrimSpace(text)
	argv, err := strs.Shell(fsx.ExpandHome(f.Command))
	if err != nil || len(argv) == 0 {
		return Folder{}, fmt.Errorf("The command in %s (%s) has unclosed quotes or escapes.", Manifest, base)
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
			f.Notes = append(f.Notes, fmt.Sprintf("%s in %s has unknown key %s (ignored).", Manifest, base, key))
		}
	}
	f.Files, f.Digest = sealed(manifest, data, dir, argv)
	return f, nil
}

// scalar converts a YAML scalar value to a string.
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

// eventNames parses the events field as a single string or a list of strings.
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
				return nil, fmt.Errorf("An event in %s (%s) must be an event name, not %s.", Manifest, base, kindOf(item))
			}
			if text = strings.TrimSpace(text); text != "" {
				out = append(out, text)
			}
		}
		return out, nil
	}
	return nil, fmt.Errorf("The events field in %s (%s) must be a list, not %s.", Manifest, base, kindOf(value))
}

// eventOf resolves a manifest event name or wildcard to icebath hook points.
func eventOf(name string, known func(point string) bool) (Event, bool) {
	if point, ok := heard()[name]; ok {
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

// partPoints returns the hook points matching a namespace wildcard such as agent.
func partPoints(part string) []string {
	var out []string
	if part == strings.TrimSuffix(CommandOf, ":") {
		return []string{preCommand}
	}
	points := heard()
	for _, event := range Events() {
		if before, _, _ := strings.Cut(event, ":"); before == part {
			if point := points[event]; !slices.Contains(out, point) {
				out = append(out, point)
			}
		}
	}
	return out
}

// seconds parses the manifest timeout value, clamping or defaulting invalid values with a warning note.
func seconds(value any, base string) (int, string) {
	if value == nil {
		return Timeout, ""
	}
	var n float64
	switch v := value.(type) {
	case bool:
		return Timeout, fmt.Sprintf("The timeout in %s (%s) is %s instead of seconds, so the hook gets %d seconds.", Manifest, base,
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
			return Timeout, fmt.Sprintf("The timeout in %s (%s) is %q instead of seconds, so the hook gets %d seconds.", Manifest, base, v,
				Timeout)
		}
		n = math.Trunc(parsed)
	default:
		return Timeout, fmt.Sprintf("The timeout in %s (%s) is %s instead of seconds, so the hook gets %d seconds.", Manifest, base,
			kindOf(value), Timeout)
	}
	switch {
	case n < 1:
		return Timeout, fmt.Sprintf("The timeout in %s (%s) is less than 1 second, so the hook gets %d seconds.", Manifest, base, Timeout)
	case n > MaxTimeout:
		return MaxTimeout, fmt.Sprintf("The timeout in %s (%s) exceeds the %d second maximum, so the hook gets %d seconds.", Manifest, base,
			MaxTimeout, MaxTimeout)
	}
	return int(n), ""
}

// sealed hashes HOOK.yaml and existing script files referenced by argv, using relative paths inside dir so moving keeps the digest.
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
		name := path
		if rel, err := filepath.Rel(dir, path); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel) {
			name = filepath.ToSlash(rel)
		}
		files = append(files, path)
		sum.Write([]byte("\x00" + name + "\x00"))
		sum.Write(held)
	}
	return files, hex.EncodeToString(sum.Sum(nil))
}

// reason extracts the underlying OS error message without the file path.
func reason(err error) string {
	var failure *fs.PathError
	if errors.As(err, &failure) {
		return failure.Err.Error()
	}
	return err.Error()
}

// kindOf returns a human-readable type name for a YAML value.
func kindOf(value any) string {
	switch value.(type) {
	case nil:
		return "nothing"
	case string:
		return "text"
	case bool:
		return "a boolean"
	case int, int64, uint64, float64:
		return "a number"
	case []any:
		return "a list"
	case map[string]any, map[any]any:
		return "a mapping"
	}
	return fmt.Sprintf("%T", value)
}

// Found represents a discovered hook folder and its parse result.
type Found struct {
	// Folder path and folder basename.
	Dir, Base string
	Folder    Folder
	// Manifest parse error, or nil if valid.
	Err error
}

// Scan reads all hook folders containing a HOOK.yaml under root.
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

// Fired maps an icebath hook point firing and payload to a hook folder event.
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
	for event, heardOn := range heard() {
		if heardOn == point && !strings.HasPrefix(event, "reaction:") {
			return event, true
		}
	}
	return "", false
}

// Runs reports whether event e matches fired.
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

// Chat stores chat metadata attached to a hook folder event.
type Chat struct {
	Platform, User, ID, Thread string
	// Chat kind: Direct, Group, or Channel.
	Kind string
}

// kind maps icebath chat kind values to hook folder chat_type strings.
func (c Chat) kind() string {
	switch c.Kind {
	case "Direct":
		return "dm"
	case "":
		return ""
	}
	return strings.ToLower(c.Kind)
}

// user returns the user ID or nil when absent.
func (c Chat) user() any {
	if c.User == "" {
		return nil
	}
	return c.User
}

// Context builds the hook-folder JSON payload from an icebath hook event.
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
		out["response"] = text("assistant_response")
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

// started builds common context fields for agent start and end events.
func started(platform, session string, chat Chat, message string) map[string]any {
	return map[string]any{"platform": platform, "user_id": chat.user(), "chat_id": chat.ID, "thread_id": chat.Thread, "chat_type": chat.kind(),
		"session_id": session, "message": message}
}

// listOf returns value as a slice, or an empty slice if not a list.
func listOf(value any) []any {
	if list, ok := value.([]any); ok {
		return list
	}
	return []any{}
}

// round extracts tool call names, arguments, and results from the latest assistant message.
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

// Decision represents a parsed slash-command hook response.
type Decision struct {
	// Deny, Handled, or Rewrite, or empty when no decision applies.
	Verb string
	// Optional user-facing message.
	Message string
	// Target command (without leading slash) and raw args for Rewrite.
	Command, Args string
}

// Valid slash-command hook decision verbs.
const (
	Deny    = "deny"
	Handled = "handled"
	Rewrite = "rewrite"
)

// Decide parses a slash-command hook JSON response into a Decision.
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
