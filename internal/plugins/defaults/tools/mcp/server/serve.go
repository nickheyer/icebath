package server

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/approvals"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	mcptools "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/mcp/tools"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	mcpv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/mcp/v1"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// What an MCP client is told about the chat app tools, and about the agent's tools when it gets them too.
const (
	bridgeInstructions = "icebath's chat app bridge. Use these tools to read and send messages in the conversations of Telegram, Discord, " +
		"Slack, WhatsApp, Signal, Matrix and the other chat apps icebath is connected to, follow their events, and answer approvals."
	toolsInstructions = " The agent's own tools are offered too: web search and extraction, the browser, image analysis and generation, " +
		"skills and text to speech."
)

// Name icebath gives itself to MCP clients.
const serverName = "icebath"

// Maximum client event cursor and in-memory bridge event queue capacity.
const (
	maxCursor   = int64(1_000_000_000_000_000_000)
	queueLength = 1000
)

// Tool arguments stripped from MCP client calls because they write outside icebath's cache, built on first use.
var droppedArgs = sync.OnceValue(func() map[string][]string { return map[string][]string{"text_to_speech": {"output_path"}} })

// urlArg returns the argument of tool restricted to web URLs, or "" for a tool without one, and whether data: URLs are permitted in it.
func urlArg(tool string) (string, bool) {
	switch tool {
	case "browser_navigate":
		return "url", false
	case "web_extract":
		return "urls", false
	case "vision_analyze":
		return "image_url", true
	}
	return "", false
}

// schemeRE takes the URL scheme after any leading space, when a colon follows it and no digit follows the colon.
var schemeRE = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`^[\s\v\x{85}\p{Z}]*([a-zA-Z][a-zA-Z0-9+.-]*):(?:\P{Nd}|$)`)
})

// webURL reports whether value is an HTTP(S) URL, a bare hostname, or an allowed data: URL.
func webURL(value any, allowData bool) bool {
	text, _ := value.(string)
	m := schemeRE().FindStringSubmatch(text)
	if m == nil {
		rest := strings.TrimLeftFunc(text, unicode.IsSpace)
		return strings.TrimSpace(text) != "" && !strings.HasPrefix(rest, "/") && !strings.HasPrefix(rest, "~") && !strings.HasPrefix(rest, "\\") &&
			!strings.HasPrefix(rest, ".")
	}
	scheme := strings.ToLower(m[1])
	return scheme == "http" || scheme == "https" || allowData && scheme == "data"
}

// refusal returns an error message if args violate MCP client restrictions, or "" if allowed.
func refusal(tool string, args map[string]any) string {
	arg, allowData := urlArg(tool)
	if arg == "" || args[arg] == nil {
		return ""
	}
	values, isList := args[arg].([]any)
	if !isList {
		values = []any{args[arg]}
	}
	for _, v := range values {
		if !webURL(v, allowData) {
			kinds := "http(s) URLs"
			if allowData {
				kinds = "http(s) or data: URLs"
			}
			quoted, _ := json.Marshal(v)
			return fmt.Sprintf("%s over MCP accepts only %s, not local files: %s", tool, kinds, quoted)
		}
	}
	return ""
}

// serveEnv builds a non-interactive tool environment for MCP client calls that denies approval and clarification prompts.
func serveEnv(cfg *config.Config, directory string) *tools.Env {
	return &tools.Env{
		Config:   cfg,
		Cwd:      directory,
		Platform: "mcp",
		Approve: func(context.Context, string, string) error {
			return errors.New("no one can approve this over MCP")
		},
		Gate: func(context.Context, tools.Gate) error {
			return &tools.Refusal{Message: "BLOCKED: this needs approval and no one can approve it over MCP.", Outcome: "blocked"}
		},
		Command: func(context.Context, string, string, bool, string) tools.Verdict {
			return tools.Verdict{Refusal: &tools.Refusal{Message: "BLOCKED: commands need approval and no one can approve them over MCP.", Outcome: "blocked"}}
		},
		Clarify: func(context.Context, []tools.Question) (tools.Reply, error) {
			return tools.Reply{Outcome: tools.Undelivered, Notice: "Interactive questions are not supported over MCP."}, nil
		},
		Notify: func(tools.Notice) error { return nil },
		Yield:  func() bool { return false },
	}
}

// CallTool runs one of the agent's tools served over MCP once per request ID.
func (s *service) CallTool(ctx context.Context, request *mcpv1.CallToolRequest) (*mcpv1.CallToolResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	id := request.GetRequestId()
	return s.toolCalls.Once(ctx, scoped(cfg.Profile(), request.GetName()), id, func() (*mcpv1.CallToolResponse, error) {
		var args map[string]any
		if err := json.Unmarshal([]byte(cmp.Or(request.GetArguments(), "{}")), &args); err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, "The tool arguments are not a JSON object: "+err.Error()+".")
		}
		directory, err := s.folder(cfg, request.GetDirectory())
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
		}
		result, err := s.callTool(detached(ctx, id), cfg, request.GetName(), args, directory)
		if err != nil {
			return nil, err
		}
		return &mcpv1.CallToolResponse{Result: result, Failed: tools.Failed(result)}, nil
	})
}

// callTool runs name, one of the agent's tools icebath serves over MCP, with args in directory for cfg's profile, where no one can approve
// anything. Arguments that would write outside icebath's cache are dropped, and a tool kept to web addresses refuses a local file.
func (s *service) callTool(ctx context.Context, cfg *config.Config, name string, args map[string]any, directory string) (string, error) {
	if !slices.Contains(mcptools.Exposed, name) {
		return "", connect.NewError(connect.CodePermissionDenied, name+" is not one of the tools icebath serves over MCP.")
	}
	if args == nil {
		args = map[string]any{}
	}
	for _, arg := range droppedArgs()[name] {
		delete(args, arg)
	}
	if reason := refusal(name, args); reason != "" {
		return tools.JSON(map[string]any{"error": reason, "tool": name}), nil
	}
	data, _ := json.Marshal(args)
	return s.tools.Dispatch(ctx, &tools.Call{Name: name, RawArgs: string(data), Env: serveEnv(cfg, directory)}), nil
}

// folder returns the folder the agent's tools work in for a caller that asked for dir: dir when it is a folder on the server's computer,
// and the profile's folder for new sessions when dir is empty.
func (s *service) folder(cfg *config.Config, dir string) (string, error) {
	if dir = strings.TrimSpace(dir); dir == "" {
		return s.sessions.Folder(cfg)
	}
	if !filepath.IsAbs(dir) {
		return "", fmt.Errorf("The folder %s is not a whole path. Give the whole path of a folder on the server's computer.", dir)
	}
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		return "", fmt.Errorf("The folder %s does not exist on the server's computer. Give a folder that does.", dir)
	}
	return dir, nil
}

// schema builds a JSON Schema object string for a bridge tool from its parameter definitions.
func schema(params ...param) string {
	properties := map[string]any{}
	required := []string{}
	for _, p := range params {
		property := map[string]any{"type": p.kind}
		if p.def != nil {
			property["default"] = p.def
		}
		properties[p.name] = property
		if p.required {
			required = append(required, p.name)
		}
	}
	out := map[string]any{"type": "object", "properties": properties}
	if len(required) > 0 {
		out["required"] = required
	}
	data, _ := json.Marshal(out)
	return string(data)
}

type param struct {
	name, kind string
	required   bool
	def        any
}

func str(name string) param              { return param{name: name, kind: "string", required: true} }
func optional(name string) param         { return param{name: name, kind: "string"} }
func integer(name string, def int) param { return param{name: name, kind: "integer", def: def} }

// Ordered definitions of built-in MCP bridge tools, built on first use.
var bridgeTools = sync.OnceValue(func() []*mcpv1.ServeTool {
	return []*mcpv1.ServeTool{
		{Name: "conversations_list", Description: "List active messaging conversations across connected platforms.\n\nReturns conversations with their session " +
			"keys (needed for messages_read),\nplatform, chat type, display name, and last activity time.\n\nArgs:\n    platform: Filter by platform name " +
			"(telegram, discord, slack, etc.)\n    limit: Maximum number of conversations to return (default 50)\n    search: Optional text to filter " +
			"conversations by name\n", Schema: schema(optional("platform"), integer("limit", 50), optional("search"))},
		{Name: "conversation_get", Description: "Get detailed info about one conversation by its session key.\n\nArgs:\n    session_key: The session key " +
			"from conversations_list\n", Schema: schema(str("session_key"))},
		{Name: "messages_read", Description: "Read recent messages from a conversation.\n\nReturns the message history in chronological order with role, " +
			"content,\nand timestamp for each message.\n\nArgs:\n    session_key: The session key from conversations_list\n    limit: Maximum number of " +
			"messages to return (default 50, most recent)\n", Schema: schema(str("session_key"), integer("limit", 50))},
		{Name: "attachments_fetch", Description: "List non-text attachments for a message in a conversation.\n\nExtracts images, media files, and other " +
			"non-text content blocks\nfrom the specified message.\n\nArgs:\n    session_key: The session key from conversations_list\n    message_id: The " +
			"message ID from messages_read\n", Schema: schema(str("session_key"), str("message_id"))},
		{Name: "events_poll", Description: "Poll for new conversation events since a cursor position.\n\nReturns events that have occurred since the given " +
			"cursor. Use the\nreturned next_cursor value for subsequent polls.\n\nEvent types: message, approval_requested, approval_resolved\n\nArgs:\n    " +
			"after_cursor: Return events after this cursor (0 for all)\n    session_key: Optional filter to one conversation\n    limit: Maximum events to " +
			"return (default 20)\n", Schema: schema(integer("after_cursor", 0), optional("session_key"), integer("limit", 20))},
		{Name: "events_wait", Description: "Wait for the next conversation event (long-poll).\n\nBlocks until a matching event arrives or the timeout " +
			"expires.\nUse this for near-real-time event delivery without polling.\n\nArgs:\n    after_cursor: Wait for events after this cursor\n    " +
			"session_key: Optional filter to one conversation\n    timeout_ms: Maximum wait time in milliseconds (default 30000)\n",
			Schema: schema(integer("after_cursor", 0), optional("session_key"), integer("timeout_ms", 30000))},
		{Name: "messages_send", Description: "Send a message to a platform conversation.\n\nThe target format is \"platform:chat_id\", the same format used by " +
			"the\nchannels_list tool. You can also use human-friendly channel names\nthat will be resolved automatically.\n\nExamples:\n    " +
			"target=\"telegram:6308981865\"\n    target=\"discord:#general\"\n    target=\"slack:#engineering\"\n\nArgs:\n    target: Platform target in " +
			"\"platform:identifier\" format\n    message: The message text to send\n", Schema: schema(str("target"), str("message"))},
		{Name: "channels_list", Description: "List available messaging channels and targets across platforms.\n\nReturns channels that can receive your " +
			"messages. The target strings\nreturned here can be used directly with the messages_send tool.\n\nArgs:\n    platform: Filter by platform name " +
			"(telegram, discord, slack, etc.)\n", Schema: schema(optional("platform"))},
		{Name: "permissions_list_open", Description: "List pending approval requests observed during this bridge session.\n\nReturns exec and plugin " +
			"approval requests that the bridge has seen\nsince it started. Approvals cover the live session only, so older approvals\nfrom before the bridge " +
			"connected are not included.\n", Schema: schema()},
		{Name: "permissions_respond", Description: "Respond to a pending approval request.\n\nArgs:\n    id: The approval ID from permissions_list_open\n    " +
			"decision: One of \"allow-once\", \"allow-always\", or \"deny\"\n", Schema: schema(str("id"), str("decision"))},
	}
})

func (s *service) ServeTools(ctx context.Context, request *mcpv1.ServeToolsRequest) (*mcpv1.ServeToolsResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	if request.GetTools() && request.GetAcceptHooks() {
		if err := s.acceptHooks(ctx, cfg, true); err != nil {
			return nil, err
		}
	}
	return &mcpv1.ServeToolsResponse{Tools: s.offered(cfg, request.GetTools()), Instructions: instructions(request.GetTools())}, nil
}

// acceptHooks approves every hook of cfg's profile, so they run without asking during the agent's tool calls an MCP client makes. guarded
// holds the caller to what HooksService.Accept needs, as the RPCs do: a request the MCP endpoint let through is the profile owner's.
func (s *service) acceptHooks(ctx context.Context, cfg *config.Config, guarded bool) error {
	if guarded {
		// Approving every hook needs what HooksService.Accept needs, its guard applied here because only this choice of the caller
		// lowers a protection.
		if err := server.Demand(ctx, server.CanLower, "Approving every hook with accept_hooks"); err != nil {
			return err
		}
	}
	return s.hooks.Accept(ctx, cfg)
}

// instructions returns what an MCP client is told about the tools it gets, the agent's tools among them when agent is true.
func instructions(agent bool) string {
	if agent {
		return bridgeInstructions + toolsInstructions
	}
	return bridgeInstructions
}

// offered returns the tools icebath serves over MCP for cfg's profile: the chat app tools, and with agent those of the agent's tools
// served over MCP that the profile has, each without the arguments a client may not give.
func (s *service) offered(cfg *config.Config, agent bool) []*mcpv1.ServeTool {
	var out []*mcpv1.ServeTool
	reserved := map[string]bool{}
	for _, t := range bridgeTools() {
		out = append(out, &mcpv1.ServeTool{Name: t.GetName(), Description: t.GetDescription(), Schema: t.GetSchema()})
		reserved[t.GetName()] = true
	}
	if !agent {
		return out
	}
	definitions, dropped := map[string]map[string]any{}, droppedArgs()
	for _, definition := range s.tools.Definitions(serveEnv(cfg, "")) {
		if function, ok := definition["function"].(map[string]any); ok {
			name, _ := function["name"].(string)
			definitions[name] = function
		}
	}
	for _, name := range mcptools.Exposed {
		function, ok := definitions[name]
		if !ok || reserved[name] {
			continue
		}
		parameters, _ := function["parameters"].(map[string]any)
		parameters = maps.Clone(parameters)
		if parameters == nil {
			parameters = map[string]any{"type": "object", "properties": map[string]any{}}
		}
		if properties, ok := parameters["properties"].(map[string]any); ok {
			properties = maps.Clone(properties)
			for _, arg := range dropped[name] {
				delete(properties, arg)
			}
			parameters["properties"] = properties
		}
		if required := requiredOf(parameters["required"]); required != nil {
			parameters["required"] = slices.DeleteFunc(required, func(arg string) bool { return slices.Contains(dropped[name], arg) })
		}
		description, _ := function["description"].(string)
		data, _ := json.Marshal(parameters)
		out = append(out, &mcpv1.ServeTool{Name: name, Description: cmp.Or(description, "The agent's "+name+" tool."), Schema: string(data),
			Agent: true})
	}
	return out
}

func requiredOf(v any) []string {
	switch list := v.(type) {
	case []string:
		return slices.Clone(list)
	case []any:
		var out []string
		for _, item := range list {
			if name, ok := item.(string); ok {
				out = append(out, name)
			}
		}
		return out
	}
	return nil
}

// event represents a queued bridge event.
type event struct {
	cursor int64
	key    string
	// message, approval_requested or approval_resolved
	kind string
	data map[string]any
}

func (e event) dict() map[string]any {
	out := map[string]any{"cursor": e.cursor, "type": e.kind, "session_key": e.key}
	maps.Copy(out, e.data)
	return out
}

// seenApproval tracks an open approval prompt observed by the bridge.
type seenApproval struct {
	approvals.Prompt
	session string
	key     string
}

// decisionChoice returns the approval choice of a permissions_respond decision string and whether the string is a valid decision.
func decisionChoice(said string) (string, bool) {
	switch said {
	case "allow-once":
		return approvals.Once, true
	case "allow-always":
		return approvals.Always, true
	case "deny":
		return approvals.Deny, true
	}
	return "", false
}

// bridge streams conversation messages and approval prompts for a single profile.
type bridge struct {
	store   sessions.Store
	profile string
	started time.Time
	mu      sync.Mutex
	queue   []event
	cursor  int64
	// Highest seen message ID per session.
	seen map[string]int64
	// Closed and replaced whenever a new event is queued.
	arrived chan struct{}
	stop    func()
	// Pending approval prompts keyed by approval ID.
	approvals  *approvals.Approvals
	pending    map[string]seenApproval
	decisions  map[string]string
	drainMu    sync.Mutex
	dirtyMu    sync.Mutex
	dirty      map[string]bool
	dirtyOrder []string
	notify     chan struct{}
	// Optional gateway registry for listing targets and sending messages.
	chats *gateway.Registry
}

// bridge returns the messaging bridge for cfg's profile, starting it on first use.
func (s *service) bridge(cfg *config.Config) (*bridge, error) {
	store, err := s.sessions.Of(cfg)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if b := s.bridges[cfg.Profile()]; b != nil {
		return b, nil
	}
	b := &bridge{store: store, profile: cfg.Profile(), started: time.Now(), seen: map[string]int64{}, arrived: make(chan struct{}), approvals: s.approvals,
		pending: map[string]seenApproval{}, decisions: map[string]string{}, dirty: map[string]bool{}, notify: make(chan struct{}, 1), chats: s.chats}
	changes, stop := store.Subscribe()
	ctx, cancel := context.WithCancel(context.Background())
	unobserve := func() {}
	if s.approvals != nil {
		unobserve = s.approvals.Observe(func(session string, _ []approvals.Prompt) { b.markDirty(session) })
		for session := range s.approvals.Waiting() {
			b.markDirty(session)
		}
		go b.watchApprovals(ctx)
		select {
		case b.notify <- struct{}{}:
		default:
		}
	}
	b.stop = func() {
		cancel()
		stop()
		unobserve()
	}
	go b.watch(ctx, changes)
	s.bridges[cfg.Profile()] = b
	return b, nil
}

// conversations returns the latest platform-originated session for each conversation key.
func (b *bridge) conversations(ctx context.Context) (map[string]*sessionsv1.Session, []string, error) {
	list, _, err := sessions.ListBare(ctx, b.store, &sessionsv1.Filter{Profile: b.profile, IncludeArchived: true, IncludeHidden: true})
	if err != nil {
		return nil, nil, err
	}
	out := map[string]*sessionsv1.Session{}
	var keys []string
	for _, session := range list {
		peer := session.GetPeer()
		if peer == nil {
			continue
		}
		key := cmp.Or(peer.GetSessionKey(), session.GetId())
		if have, ok := out[key]; ok && have.GetUpdated().AsTime().After(session.GetUpdated().AsTime()) {
			continue
		}
		if _, ok := out[key]; !ok {
			keys = append(keys, key)
		}
		out[key] = session
	}
	return out, keys, nil
}

// watch listens for session store changes and queues new conversation messages.
func (b *bridge) watch(ctx context.Context, changes <-chan []string) {
	for {
		select {
		case <-ctx.Done():
			return
		case ids, ok := <-changes:
			if !ok {
				return
			}
			b.poll(ctx, ids)
		}
	}
}

func (b *bridge) poll(ctx context.Context, ids []string) {
	conversations, _, err := b.conversations(ctx)
	if err != nil {
		return
	}
	for key, session := range conversations {
		if len(ids) > 0 && !slices.Contains(ids, session.GetId()) {
			continue
		}
		messages, err := b.store.Messages(ctx, session.GetId(), sessions.Display)
		if err != nil {
			continue
		}
		b.mu.Lock()
		last, known := b.seen[session.GetId()]
		for _, message := range messages {
			newer := message.GetId() > last
			if !known {
				newer = message.GetTime().AsTime().After(b.started)
			}
			if !newer {
				continue
			}
			if message.GetId() > b.seen[session.GetId()] {
				b.seen[session.GetId()] = message.GetId()
			}
			role, text := roleOf(message), content(message)
			if role == "" || text == "" {
				continue
			}
			// Truncate event message previews to 500 characters to limit client context usage; messages_read returns up to 2000.
			b.enqueue("message", key, map[string]any{"role": role, "content": strs.Clip(text, 500), "timestamp": stamp(message),
				"message_id": strconv.FormatInt(message.GetId(), 10)})
		}
		if !known {
			for _, message := range messages {
				b.seen[session.GetId()] = max(b.seen[session.GetId()], message.GetId())
			}
		}
		b.mu.Unlock()
	}
}

// enqueue appends an event and wakes waiting long-poll clients. Caller must hold b.mu.
func (b *bridge) enqueue(kind, key string, data map[string]any) {
	b.cursor++
	b.queue = append(b.queue, event{cursor: b.cursor, key: key, kind: kind, data: data})
	if len(b.queue) > queueLength {
		b.queue = b.queue[len(b.queue)-queueLength:]
	}
	close(b.arrived)
	b.arrived = make(chan struct{})
}

// markDirty schedules asynchronous approval reconciliation for session without blocking approval broadcasts.
func (b *bridge) markDirty(id string) {
	if id == "" {
		return
	}
	b.dirtyMu.Lock()
	if !b.dirty[id] {
		b.dirty[id] = true
		b.dirtyOrder = append(b.dirtyOrder, id)
	}
	b.dirtyMu.Unlock()
	select {
	case b.notify <- struct{}{}:
	default:
	}
}

func (b *bridge) popDirty() (string, bool) {
	b.dirtyMu.Lock()
	defer b.dirtyMu.Unlock()
	if len(b.dirtyOrder) == 0 {
		return "", false
	}
	id := b.dirtyOrder[0]
	b.dirtyOrder = b.dirtyOrder[1:]
	delete(b.dirty, id)
	return id, true
}

func (b *bridge) watchApprovals(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-b.notify:
			b.drainApprovals(ctx)
		}
	}
}

func (b *bridge) drainApprovals(ctx context.Context) {
	b.drainMu.Lock()
	defer b.drainMu.Unlock()
	for ctx.Err() == nil {
		id, ok := b.popDirty()
		if !ok {
			return
		}
		b.reconcileSession(ctx, id)
	}
}

// reconcileSession reconciles active approval prompts for a session and queues approval_requested or approval_resolved events.
func (b *bridge) reconcileSession(ctx context.Context, id string) {
	session, err := b.store.Get(ctx, id)
	hasSession := err == nil && session.GetProfile() == b.profile
	key := id
	if hasSession {
		key = cmp.Or(session.GetPeer().GetSessionKey(), id)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	var prompts []approvals.Prompt
	if hasSession {
		prompts = b.approvals.Pending(id)
	}
	waiting := map[string]bool{}
	for _, p := range prompts {
		waiting[p.ID] = true
		if _, known := b.pending[p.ID]; known {
			continue
		}
		b.pending[p.ID] = seenApproval{Prompt: p, session: id, key: key}
		b.enqueue("approval_requested", key, map[string]any{"approval_id": p.ID, "session_id": id, "command": p.Command, "description": p.Description,
			"created_at": p.Created.UTC().Format(time.RFC3339Nano)})
	}
	for approvalID, seen := range b.pending {
		if seen.session == id && !waiting[approvalID] {
			delete(b.pending, approvalID)
			payload := map[string]any{"approval_id": approvalID}
			if decision, ok := b.decisions[approvalID]; ok {
				delete(b.decisions, approvalID)
				payload["decision"] = decision
			}
			b.enqueue("approval_resolved", seen.key, payload)
		}
	}
}

// open drains pending approval updates and returns open prompts ordered oldest first.
func (b *bridge) open(ctx context.Context) []map[string]any {
	b.drainApprovals(ctx)
	b.mu.Lock()
	defer b.mu.Unlock()
	seen := slices.Collect(maps.Values(b.pending))
	slices.SortFunc(seen, func(x, y seenApproval) int { return x.Created.Compare(y.Created) })
	out := []map[string]any{}
	for _, a := range seen {
		out = append(out, map[string]any{"id": a.ID, "session_id": a.session, "session_key": a.key, "command": a.Command, "description": a.Description,
			"created_at": a.Created.UTC().Format(time.RFC3339Nano), "expires_at": a.Deadline.UTC().Format(time.RFC3339Nano)})
	}
	return out
}

// respond resolves a pending approval prompt and queues an approval_resolved event.
func (b *bridge) respond(id, decision string) map[string]any {
	choice, valid := decisionChoice(decision)
	if !valid {
		return map[string]any{"error": fmt.Sprintf("Invalid decision: %s. Must be allow-once, allow-always, or deny", decision)}
	}
	b.mu.Lock()
	seen, ok := b.pending[id]
	if ok {
		b.decisions[id] = decision
	}
	b.mu.Unlock()
	if !ok {
		return map[string]any{"error": "Approval not found: " + id}
	}
	if b.approvals.Resolve(seen.session, approvals.Answer{ID: id, Choice: choice}) == 0 {
		b.mu.Lock()
		delete(b.decisions, id)
		b.mu.Unlock()
		return map[string]any{"error": "Approval not found: " + id}
	}
	b.mu.Lock()
	if _, still := b.pending[id]; still {
		delete(b.pending, id)
		delete(b.decisions, id)
		b.enqueue("approval_resolved", seen.key, map[string]any{"approval_id": id, "decision": decision})
	}
	b.mu.Unlock()
	return map[string]any{"resolved": true, "approval_id": id, "decision": decision}
}

// matching returns up to limit events after after, optionally filtered by conversation key, plus the arrival signal channel.
func (b *bridge) matching(after int64, key string, limit int) ([]map[string]any, chan struct{}) {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := []map[string]any{}
	for _, e := range b.queue {
		if e.cursor > after && (key == "" || e.key == key) && len(out) < limit {
			out = append(out, e.dict())
		}
	}
	return out, b.arrived
}

func roleOf(message *sessionsv1.Message) string {
	switch message.GetRole() {
	case sessionsv1.Role_ROLE_USER:
		return "user"
	case sessionsv1.Role_ROLE_ASSISTANT:
		return "assistant"
	}
	return ""
}

// content returns trimmed visible message text, or "" if the message is removed, model-only, or hidden.
func content(message *sessionsv1.Message) string {
	if message.GetRemoved() || message.GetModelOnly() || message.GetDisplay() == "hidden" {
		return ""
	}
	return strings.TrimSpace(message.GetText())
}

func stamp(message *sessionsv1.Message) string {
	if message.GetTime() == nil {
		return ""
	}
	return message.GetTime().AsTime().UTC().Format(time.RFC3339Nano)
}

func iso(session *sessionsv1.Session, created bool) string {
	at := session.GetUpdated()
	if created {
		at = session.GetCreated()
	}
	if at == nil {
		return ""
	}
	return at.AsTime().UTC().Format(time.RFC3339Nano)
}

// origin returns a field from the session peer's origin JSON metadata.
func origin(session *sessionsv1.Session, key string) any {
	var fields map[string]any
	json.Unmarshal([]byte(session.GetPeer().GetOrigin()), &fields)
	return fields[key]
}

func text(v any) string {
	s, _ := v.(string)
	return s
}

// chatApp returns the messaging platform name from session origin metadata or the active session surface.
func chatApp(session *sessionsv1.Session) string {
	return cmp.Or(text(origin(session, "platform")), sessions.Surface(session))
}

// bounded parses an integer argument clamped to [least, most], falling back to def.
func bounded(args map[string]any, key string, def, least, most int64) int64 {
	n := def
	switch v := args[key].(type) {
	case float64:
		n = int64(v)
	case string:
		if parsed, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64); err == nil {
			n = parsed
		}
	}
	return min(max(n, least), most)
}

func platformMatches(wanted, actual string) bool {
	return wanted == "" || strings.EqualFold(wanted, actual)
}

func dump(v any) string {
	data, _ := json.MarshalIndent(v, "", "  ")
	return string(data)
}

func failure(message string) string {
	data, _ := json.Marshal(map[string]any{"error": message})
	return string(data)
}

// Bridge runs one of the chat app tools served over MCP once per request ID.
func (s *service) Bridge(ctx context.Context, request *mcpv1.BridgeRequest) (*mcpv1.BridgeResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	id := request.GetRequestId()
	return s.bridgeCalls.Once(ctx, scoped(cfg.Profile(), request.GetName()), id, func() (*mcpv1.BridgeResponse, error) {
		var args map[string]any
		if err := json.Unmarshal([]byte(cmp.Or(request.GetArguments(), "{}")), &args); err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, "The tool arguments are not a JSON object: "+err.Error()+".")
		}
		result, err := s.bridged(detached(ctx, id), cfg, request.GetName(), args, true)
		if err != nil {
			return nil, err
		}
		return &mcpv1.BridgeResponse{Result: result, Failed: tools.Failed(result)}, nil
	})
}

// bridged runs the chat app tool name with args for cfg's profile. guarded holds an answer to an approval to what AgentService.Approve
// needs, as the RPCs do: a request the MCP endpoint let through is the profile owner's.
func (s *service) bridged(ctx context.Context, cfg *config.Config, name string, args map[string]any, guarded bool) (string, error) {
	if args == nil {
		args = map[string]any{}
	}
	if name == "messages_send" {
		// A profile a plugin runs elsewhere sends from there, and a caller on another computer may attach only web links.
		if why := profile.RunsElsewhere(cfg); why != "" {
			return failure("Send failed: " + strs.Full(why)), nil
		}
		if !server.Local(ctx) && gateway.LocalFiles(text(args["message"])) {
			return "", connect.NewError(connect.CodePermissionDenied, "Files on the server's computer can be sent only from a client on "+
				"that computer. Send a link to the file instead.")
		}
	}
	b, err := s.bridge(cfg)
	if err != nil {
		return "", err
	}
	return b.run(ctx, name, args, guarded)
}

// apps returns the active gateway host, or nil if no chat registry is configured.
func (b *bridge) apps() *gateway.Gateway {
	if b.chats == nil {
		return nil
	}
	return b.chats.Host()
}

// places returns available outbound chat targets for the profile.
func (b *bridge) places(ctx context.Context) []gateway.Place {
	apps := b.apps()
	if apps == nil {
		return nil
	}
	return apps.Places(ctx, b.profile)
}

// send delivers an outbound message to target (an app name or "app:chat[:thread]") via the profile's chat gateway and returns the JSON result.
func (b *bridge) send(ctx context.Context, target, message string) string {
	apps := b.apps()
	if apps == nil {
		return failure("Send failed: no chat gateway is configured.")
	}
	posted, err := apps.Post(ctx, b.profile, "", target, message)
	if err != nil {
		if ctx.Err() != nil {
			return failure("Send failed: Interrupted")
		}
		return failure("Send failed: " + strs.Full(err.Error()))
	}
	place := posted.Place
	out := map[string]any{"success": true, "target": place.Target, "platform": place.App, "chat_id": place.Chat.ID, "message_id": posted.Sent.ID()}
	if place.Home {
		out["note"] = fmt.Sprintf("Sent to %s home channel (chat_id: %s)", place.App, place.Chat.ID)
	}
	if posted.Told {
		out["mirrored"] = true
	}
	// The text went out but an attachment did not, so the send is not reported as a success.
	if len(posted.Dropped) > 0 {
		out["success"], out["partial_success"], out["media_dropped"] = false, true, posted.Dropped
		out["error"] = fmt.Sprintf("Delivery incomplete: the text was sent, but not %s (see media_dropped).",
			strs.Count(len(posted.Dropped), "requested attachment"))
	}
	return dump(out)
}

// run runs the chat app tool name with args. guarded holds an answer to an approval to what AgentService.Approve needs.
func (b *bridge) run(ctx context.Context, name string, args map[string]any, guarded bool) (string, error) {
	switch name {
	case "events_poll":
		events, _ := b.matching(bounded(args, "after_cursor", 0, 0, maxCursor), text(args["session_key"]), int(bounded(args, "limit", 20, 1, 200)))
		var next any = bounded(args, "after_cursor", 0, 0, maxCursor)
		if len(events) > 0 {
			next = events[len(events)-1]["cursor"]
		}
		return dump(map[string]any{"events": events, "next_cursor": next}), nil
	case "events_wait":
		after, key := bounded(args, "after_cursor", 0, 0, maxCursor), text(args["session_key"])
		timer := time.NewTimer(time.Duration(bounded(args, "timeout_ms", 30000, 0, 300000)) * time.Millisecond)
		defer timer.Stop()
		for {
			found, arrived := b.matching(after, key, 1)
			if len(found) > 0 {
				return dump(map[string]any{"event": found[0]}), nil
			}
			select {
			case <-arrived:
			case <-timer.C:
				return dump(map[string]any{"event": nil, "reason": "timeout"}), nil
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}
	case "messages_send":
		target, message := text(args["target"]), text(args["message"])
		if strings.TrimSpace(target) == "" || strings.TrimSpace(message) == "" {
			return failure("Both target and message are required"), nil
		}
		return b.send(ctx, target, message), nil
	case "permissions_list_open":
		open := b.open(ctx)
		return dump(map[string]any{"count": len(open), "approvals": open}), nil
	case "permissions_respond":
		decision := text(args["decision"])
		if _, ok := decisionChoice(decision); !ok {
			return failure(fmt.Sprintf("Invalid decision: %s. Must be allow-once, allow-always, or deny", decision)), nil
		}
		// Answering an approval prompt needs what AgentService.Approve and Deny need, so a client nothing shows the user started cannot
		// answer the prompts of the agent that may have started it.
		if guarded {
			if err := server.Demand(ctx, server.CanApprove, "Answering an approval with permissions_respond"); err != nil {
				return "", err
			}
		}
		return dump(b.respond(text(args["id"]), decision)), nil
	}
	conversations, keys, err := b.conversations(ctx)
	if err != nil {
		return "", err
	}
	switch name {
	case "conversations_list":
		platform, search := text(args["platform"]), strings.ToLower(text(args["search"]))
		var out []map[string]any
		for _, key := range keys {
			session := conversations[key]
			peer := session.GetPeer()
			if !platformMatches(platform, chatApp(session)) {
				continue
			}
			display, chat := peer.GetDisplayName(), text(origin(session, "chat_name"))
			if search != "" && !slices.ContainsFunc([]string{display, chat, key}, func(s string) bool { return strings.Contains(strings.ToLower(s), search) }) {
				continue
			}
			out = append(out, map[string]any{"session_key": key, "session_id": session.GetId(), "platform": chatApp(session),
				"chat_type": peer.GetChatType(), "display_name": display, "chat_name": chat, "user_name": text(origin(session, "user_name")),
				"updated_at": iso(session, false)})
		}
		slices.SortStableFunc(out, func(a, b map[string]any) int { return strings.Compare(text(b["updated_at"]), text(a["updated_at"])) })
		if limit := int(bounded(args, "limit", 50, 1, 200)); len(out) > limit {
			out = out[:limit]
		}
		if out == nil {
			out = []map[string]any{}
		}
		return dump(map[string]any{"count": len(out), "conversations": out}), nil
	case "channels_list":
		platform := text(args["platform"])
		out := []map[string]any{}
		seen := map[string]bool{}
		// List configured gateway targets first (home channels first), followed by any remaining conversation chats.
		for _, place := range b.places(ctx) {
			if place.Target == "" || !platformMatches(platform, place.App) || seen[place.Target] {
				continue
			}
			seen[place.Target] = true
			listed := map[string]any{"target": place.Target, "platform": place.App, "name": place.Chat.Title, "chat_type": place.Chat.Kind}
			if place.Home {
				listed["home"] = true
			}
			out = append(out, listed)
		}
		for _, key := range keys {
			session := conversations[key]
			peer, app := session.GetPeer(), chatApp(session)
			target := app + ":" + peer.GetChatId()
			if app == "" || peer.GetChatId() == "" || !platformMatches(platform, app) || seen[target] {
				continue
			}
			seen[target] = true
			out = append(out, map[string]any{"target": target, "platform": app,
				"name": cmp.Or(peer.GetDisplayName(), text(origin(session, "chat_name"))), "chat_type": peer.GetChatType()})
		}
		return dump(map[string]any{"count": len(out), "channels": out}), nil
	}
	key := text(args["session_key"])
	session, ok := conversations[key]
	if !ok {
		return failure("Conversation not found: " + key), nil
	}
	if name == "conversation_get" {
		peer, usage := session.GetPeer(), session.GetUsage()
		return dump(map[string]any{"session_key": key, "session_id": session.GetId(), "platform": chatApp(session), "chat_type": peer.GetChatType(),
			"display_name": peer.GetDisplayName(), "user_name": text(origin(session, "user_name")), "chat_name": text(origin(session, "chat_name")),
			"chat_id": peer.GetChatId(), "thread_id": strs.Nullable(peer.GetThreadId()), "updated_at": iso(session, false), "created_at": iso(session, true),
			"input_tokens": usage.GetInput(), "output_tokens": usage.GetOutput(), "total_tokens": usage.GetInput() + usage.GetOutput()}), nil
	}
	messages, err := b.store.Messages(ctx, session.GetId(), sessions.Display)
	if err != nil {
		return failure(err.Error()), nil
	}
	switch name {
	case "messages_read":
		var shown []map[string]any
		for _, message := range messages {
			if role, body := roleOf(message), content(message); role != "" && body != "" {
				shown = append(shown, map[string]any{"id": strconv.FormatInt(message.GetId(), 10), "role": role, "content": strs.Clip(body, 2000),
					"timestamp": stamp(message)})
			}
		}
		total := len(shown)
		shown = shown[max(total-int(bounded(args, "limit", 50, 1, 200)), 0):]
		if shown == nil {
			shown = []map[string]any{}
		}
		return dump(map[string]any{"session_key": key, "count": len(shown), "total_in_session": total, "messages": shown}), nil
	case "attachments_fetch":
		id := text(args["message_id"])
		for _, message := range messages {
			if strconv.FormatInt(message.GetId(), 10) != id {
				continue
			}
			attachments := []map[string]any{}
			for _, media := range message.GetMedia() {
				kind := "media"
				switch {
				case strings.HasPrefix(media.GetMimeType(), "image/"):
					kind = "image"
				case strings.HasPrefix(media.GetMimeType(), "video/"):
					kind = "video"
				}
				attachments = append(attachments, map[string]any{"type": kind, "mime_type": media.GetMimeType(), "size": len(media.GetData()),
					"url": "data:" + media.GetMimeType() + ";base64," + base64.StdEncoding.EncodeToString(media.GetData())})
			}
			return dump(map[string]any{"message_id": id, "count": len(attachments), "attachments": attachments}), nil
		}
		return failure("Message not found: " + id), nil
	}
	return "", connect.NewError(connect.CodeNotFound, "Unknown bridge tool: "+name+".")
}
