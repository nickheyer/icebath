package acp

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	acpconfig "github.com/nickheyer/icebath/v2/internal/acp/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/pkg/acp"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/lang"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const (
	// Sessions per page when listing.
	listed = 50
	// Timeout for editor-provided MCP servers to connect before proceeding.
	serversWait = 3 * time.Second
	// Timeout for clearing editor MCP settings from the session store on close.
	keepWait = 10 * time.Second
	// Maximum recent editor message IDs retained to avoid echoing user messages back.
	sentKept = 256
	// Maximum parent hops walked when computing session provenance.
	lineage = 64
	// Limits on editor-provided MCP server lists per session.
	handedMost  = 16
	handedLimit = 64 << 10
)

// following tracks a session attached to an editor connection.
type following struct {
	// Editor-facing session ID.
	id string
	// Attached agent window and closed signal.
	window Window
	gone   chan struct{}

	mu sync.Mutex
	// Active session ID, which may differ from id after compaction continuations.
	current string
	// Working directory for the session.
	cwd string
	// Editor-lent MCP servers, active loan, and connection errors already reported.
	handed   []acp.MCPServer
	loan     Loan
	troubled []string
	// In-flight prompts keyed by message ID, plus recently sent message IDs.
	prompts map[string]chan End
	sent    []string
	// Prompts whose content is still being prepared, and whether the editor asked to stop while one was.
	preparing int
	cancelled bool
	// In-flight prompts the editor asked to stop, so a stop that arrives before the session took the prompt is applied after.
	stopped map[string]bool
	// Pending approval and question prompts keyed by prefix and ID.
	asking map[string]context.CancelFunc
	// Streaming state for the active assistant reply.
	streamed, thought bool
	writing           string
	// Open tool call IDs awaiting results.
	calls map[string]bool
	// Last sent config options snapshot.
	options []acp.SessionConfigOption
	// Context window size last reported to the editor, or zero when none was.
	size int
	// True once the editor explicitly closed or disconnected from this session.
	left bool
}

// session returns the current underlying session ID.
func (f *following) session() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.current
}

// over reports whether the underlying session window has closed.
func (f *following) over() bool {
	select {
	case <-f.gone:
		return true
	default:
		return false
	}
}

// editor handles JSON-RPC requests and notifications for a single ACP connection.
type editor struct {
	host *ACP
	cfg  *config.Config
	conn *acp.Conn
	// Cancelled when the editor connection closes.
	ctx context.Context
	// Unique viewer identifier registered with the agent.
	name string
	// Serializes session attach/detach operations so concurrent requests cannot open duplicate windows.
	taking sync.Mutex

	mu sync.Mutex
	// Client capabilities and active followed sessions keyed by editor session ID.
	client   acp.ClientCapabilities
	sessions map[string]*following
}

// handle unmarshals request params and dispatches to the typed handler.
func handle[T any](ctx context.Context, params json.RawMessage, do func(ctx context.Context, request T) (any, error)) (any, error) {
	var request T
	if len(params) > 0 {
		if err := json.Unmarshal(params, &request); err != nil {
			return nil, acp.InvalidParams(err.Error())
		}
	}
	return do(ctx, request)
}

func (e *editor) Request(ctx context.Context, method string, params json.RawMessage) (any, error) {
	switch method {
	case acp.MethodInitialize:
		return handle(ctx, params, e.initialize)
	case acp.MethodAuthenticate:
		// Connection authentication is handled by the transport API key.
		return nil, nil
	case acp.MethodSessionNew:
		return handle(ctx, params, e.create)
	case acp.MethodSessionLoad:
		return handle(ctx, params, func(ctx context.Context, request acp.SessionRequest) (any, error) { return e.open(ctx, request, true) })
	case acp.MethodSessionResume:
		return handle(ctx, params, func(ctx context.Context, request acp.SessionRequest) (any, error) { return e.open(ctx, request, false) })
	case acp.MethodSessionList:
		return handle(ctx, params, e.list)
	case acp.MethodSessionFork:
		return handle(ctx, params, e.fork)
	case acp.MethodSessionClose:
		return handle(ctx, params, e.leave)
	case acp.MethodSessionPrompt:
		return handle(ctx, params, e.prompt)
	case acp.MethodSessionSetMode:
		return handle(ctx, params, e.setMode)
	case acp.MethodSessionSetModel:
		return handle(ctx, params, e.setModel)
	case acp.MethodSessionSetConfigOption:
		return handle(ctx, params, e.setOption)
	}
	return nil, acp.MethodNotFound(method)
}

func (e *editor) Notification(_ context.Context, method string, params json.RawMessage) {
	if method != acp.MethodSessionCancel {
		return
	}
	var named acp.SessionNamed
	if json.Unmarshal(params, &named) != nil {
		return
	}
	// Ignore cancel if the session window has already closed.
	if f, ok := e.followed(named.SessionID); ok && !f.over() {
		e.cancel(f)
	}
}

// cancel stops the prompts this editor has in flight in f. A prompt whose content is still being prepared ends without being sent.
// A reply that another client started is left running: it is not this editor's to stop.
func (e *editor) cancel(f *following) {
	f.mu.Lock()
	if f.preparing > 0 {
		f.cancelled = true
	}
	f.mu.Unlock()
	e.stop(f)
}

// close detaches all followed sessions when the editor disconnects.
func (e *editor) close() {
	e.mu.Lock()
	held := make([]*following, 0, len(e.sessions))
	for _, f := range e.sessions {
		held = append(held, f)
	}
	e.sessions = map[string]*following{}
	e.mu.Unlock()
	for _, f := range held {
		e.drop(f)
	}
}

// drop stops active prompts, clears lent MCP server settings, releases the server loan, and closes the window.
func (e *editor) drop(f *following) {
	f.mu.Lock()
	f.left = true
	f.mu.Unlock()
	e.stop(f)
	f.mu.Lock()
	loan := f.loan
	f.loan = nil
	f.mu.Unlock()
	if loan != nil {
		if servers, lends := capability[Servers](&e.host.Registry); lends {
			ctx, cancel := context.WithTimeout(context.WithoutCancel(e.ctx), keepWait)
			id := f.session()
			_, err := sessions.Resend(ctx, nil, func(ctx context.Context) (*sessionsv1.Session, error) {
				store, err := e.store()
				if err != nil {
					return nil, err
				}
				return store.Get(ctx, id)
			}, func(ctx context.Context, _ *sessionsv1.Session) (struct{}, error) {
				return struct{}{}, e.host.Keep(ctx, id, servers.Settings(e.cfg, "", nil))
			})
			if err != nil {
				log.Warn().Str("session", f.session()).Err(err).
					Msg("Failed to clear editor MCP server settings from session")
			}
			cancel()
		}
		loan.Release()
	}
	f.window.Close()
}

func (e *editor) initialize(_ context.Context, request acp.InitializeRequest) (any, error) {
	if request.ClientCapabilities != nil {
		e.mu.Lock()
		e.client = *request.ClientCapabilities
		e.mu.Unlock()
	}
	_, lends := capability[Servers](&e.host.Registry)
	return &acp.InitializeResponse{
		ProtocolVersion: acp.ProtocolVersion,
		AgentInfo:       &acp.Implementation{Name: "icebath", Title: "icebath", Version: provider.Version()},
		AgentCapabilities: &acp.AgentCapabilities{LoadSession: true,
			PromptCapabilities:  &acp.PromptCapabilities{Image: true, EmbeddedContext: true},
			MCPCapabilities:     &acp.MCPCapabilities{HTTP: lends, SSE: lends},
			SessionCapabilities: &acp.SessionCapabilities{List: &struct{}{}, Fork: &struct{}{}, Resume: &struct{}{}, Close: &struct{}{}}},
		// Connection authentication is handled by the transport API key.
		AuthMethods: []acp.AuthMethod{},
	}, nil
}

// followed returns the followed session by editor ID.
func (e *editor) followed(id string) (*following, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	f, ok := e.sessions[id]
	return f, ok
}

// named returns the followed session or a not-found error.
func (e *editor) named(id string) (*following, error) {
	if f, ok := e.followed(id); ok {
		return f, nil
	}
	return nil, acp.NotFound("session " + id)
}

func (e *editor) store() (sessions.Store, error) {
	return e.host.store(e.cfg)
}

// reread returns a lookup function for sessions.Resend.
func reread(store sessions.Store, id string) func(ctx context.Context) (*sessionsv1.Session, error) {
	return func(ctx context.Context) (*sessionsv1.Session, error) { return store.Get(ctx, id) }
}

// changed retries a session mutation on conflict via sessions.Resend and translates store refusals for ACP.
func changed(ctx context.Context, store sessions.Store, session *sessionsv1.Session, change func(ctx context.Context) error) error {
	_, err := sessions.Resend(ctx, session, reread(store, session.GetId()), func(ctx context.Context, _ *sessionsv1.Session) (struct{}, error) {
		return struct{}{}, change(ctx)
	})
	return refused(ctx, err)
}

// refused maps store refusal errors to localized ACP internal errors.
func refused(ctx context.Context, err error) error {
	if _, ok := fault.Refused(err); ok {
		return acp.InternalError(strs.Full(sessions.Told(lang.Of(ctx), err, nil)))
	}
	return err
}

// resent wraps option.Set with sessions.Resend retry and localized refusal messages.
func resent(store sessions.Store, id string, option Option) Option {
	set := option.Set
	if set == nil {
		return option
	}
	option.Set = func(ctx context.Context, value string) (string, error) {
		note, err := sessions.Resend(ctx, nil, reread(store, id), func(ctx context.Context, _ *sessionsv1.Session) (string, error) {
			return set(ctx, value)
		})
		if _, ok := fault.Refused(err); ok {
			return "", errors.New(sessions.Told(lang.Of(ctx), err, nil))
		}
		return note, err
	}
	return option
}

// folder validates and cleans a session working directory path.
func folder(cwd string) (string, error) {
	cwd = strings.TrimSpace(cwd)
	if file, ok := local(cwd); ok {
		cwd = file
	}
	if !filepath.IsAbs(cwd) {
		return "", acp.InvalidParams("cwd must be an absolute directory path, such as /home/me/project.")
	}
	return filepath.Clean(cwd), nil
}

// servable validates the MCP server definitions provided by an editor.
func servable(handed []acp.MCPServer) error {
	if len(handed) > handedMost {
		return acp.InvalidParams(fmt.Sprintf("A session accepts at most %d MCP servers, but %d were sent.", handedMost, len(handed)))
	}
	if encoded, err := json.Marshal(handed); err == nil && len(encoded) > handedLimit {
		return acp.InvalidParams("The MCP server list exceeds the 64 KB limit.")
	}
	names := map[string]bool{}
	for _, server := range handed {
		name := strings.TrimSpace(server.Name)
		remote := false
		switch kind := strings.ToLower(strings.TrimSpace(server.Type)); kind {
		case "", "stdio":
		case "http", "sse":
			remote = true
		default:
			return acp.InvalidParams("MCP server " + strconv.Quote(name) + " has unsupported type " + strconv.Quote(kind) +
				". Use stdio, http, or sse.")
		}
		switch {
		case name == "":
			return acp.InvalidParams("MCP server is missing a name. Give each server a unique name.")
		case names[name]:
			return acp.InvalidParams("Duplicate MCP server name " + strconv.Quote(name) + ". Give each server a unique name.")
		case remote && strings.TrimSpace(server.URL) == "":
			return acp.InvalidParams("MCP server " + strconv.Quote(name) + " is missing a URL.")
		case !remote && strings.TrimSpace(server.Command) == "":
			return acp.InvalidParams("MCP server " + strconv.Quote(name) + " is missing a command.")
		}
		names[name] = true
	}
	return nil
}

// provenance builds session lineage metadata for icebath-aware editors.
func (e *editor) provenance(ctx context.Context, store sessions.Store, known string, session *sessionsv1.Session) acp.Meta {
	root, depth, kind := session, 0, "root"
	seen := map[string]bool{session.GetId(): true}
	for range lineage {
		parent := root.GetParentId()
		if parent == "" || seen[parent] {
			break
		}
		seen[parent] = true
		before, err := store.Get(ctx, parent)
		if err != nil {
			break
		}
		if before.GetEndReason() == sessions.EndCompression {
			depth++
			if root == session {
				kind = "continuation"
			}
		}
		root = before
	}
	return acp.Meta{"icebath": map[string]any{"sessionProvenance": map[string]any{"acpSessionId": known, "currentIcebathSessionId": session.GetId(),
		"rootIcebathSessionId": root.GetId(), "parentIcebathSessionId": strs.Nullable(session.GetParentId()), "sessionKind": kind,
		"compressionDepth": depth}}}
}

// follow attaches the editor to a session in cwd with lent MCP servers, replays history if requested, and starts streaming updates.
func (e *editor) follow(ctx context.Context, id string, session *sessionsv1.Session, cwd string, handed []acp.MCPServer, made, replayed bool) (
	*acp.SessionState, func(), error) {
	if err := servable(handed); err != nil {
		return nil, nil, err
	}
	agent, err := e.host.agent()
	if err != nil {
		return nil, nil, err
	}
	store, err := e.store()
	if err != nil {
		return nil, nil, err
	}
	e.taking.Lock()
	defer e.taking.Unlock()
	// Reattach if the previous window already closed.
	e.mu.Lock()
	f := e.sessions[id]
	if f != nil && f.over() {
		delete(e.sessions, id)
	}
	e.mu.Unlock()
	if f != nil && f.over() {
		e.drop(f)
		f = nil
	}
	if made {
		for _, option := range e.host.Options(e.cfg, session) {
			if option.Starts == "" || option.Starts == option.Value {
				continue
			}
			if _, err := take(ctx, resent(store, session.GetId(), option), option.Starts); err != nil {
				return nil, nil, err
			}
		}
	}
	if session, err = store.Get(ctx, session.GetId()); err != nil {
		return nil, nil, err
	}
	options := e.host.Options(e.cfg, session)
	fresh := f == nil
	var window Window
	var shown Shown
	if fresh {
		if window, shown, err = agent.Watch(e.ctx, session.GetId(), e.name); err != nil {
			return nil, nil, err
		}
	}
	// A list of MCP servers replaces the ones lent before. An empty list on a session that exists keeps the session's servers, so
	// an editor without MCP settings never takes away the tools another editor lent.
	var loan Loan
	servers, lends := capability[Servers](&e.host.Registry)
	lending := lends && (made || len(handed) > 0)
	if lending {
		loan = servers.Lend(e.cfg, cwd, handed)
		if err := changed(ctx, store, session, func(ctx context.Context) error {
			return agent.Keep(ctx, session.GetId(), servers.Settings(e.cfg, cwd, handed))
		}); err != nil {
			if loan != nil {
				loan.Release()
			}
			if window != nil {
				window.Close()
			}
			return nil, nil, err
		}
	}
	// Servers that differ from the ones this editor lent the session before change its tools from the next reply on.
	var retooled []string
	switch {
	case fresh:
		f = &following{id: id, window: window, gone: make(chan struct{}), current: session.GetId(), cwd: cwd, handed: handed, loan: loan,
			prompts: map[string]chan End{}, stopped: map[string]bool{}, asking: map[string]context.CancelFunc{}, calls: map[string]bool{},
			options: tellable(options)}
		e.mu.Lock()
		e.sessions[id] = f
		e.mu.Unlock()
	case lending:
		// Update directory and MCP server loan on the already-followed session.
		f.mu.Lock()
		was, before := f.loan, f.handed
		f.cwd, f.handed, f.loan, f.troubled, f.options = cwd, handed, loan, nil, tellable(options)
		f.mu.Unlock()
		if was != nil {
			was.Release()
		}
		if !sameServers(before, handed) {
			retooled = []string{}
			for _, server := range handed {
				retooled = append(retooled, strings.TrimSpace(server.Name))
			}
		}
	default:
		f.mu.Lock()
		f.cwd, f.options = cwd, tellable(options)
		f.mu.Unlock()
	}
	if err := e.catchUp(ctx, store, f, session.GetId(), shown, fresh, replayed); err != nil {
		return nil, nil, err
	}
	out := state(options)
	out.Meta = e.provenance(ctx, store, id, session)
	return out, func() {
		e.advertise(f)
		if retooled != nil {
			e.say(f, "Editor MCP tools changed (servers: "+cmp.Or(strings.Join(retooled, ", "), "none")+"). The new tool list applies from the next reply.")
		}
		if fresh {
			go e.watch(f)
		}
	}, nil
}

// sameServers reports whether two lists of editor MCP servers are the same servers with the same settings.
func sameServers(a, b []acp.MCPServer) bool {
	before, err := json.Marshal(a)
	if err != nil {
		return false
	}
	after, err := json.Marshal(b)
	return err == nil && bytes.Equal(before, after)
}

// catchUp replays session history (or only the active turn if not replayed) and in-progress reply text to the editor.
func (e *editor) catchUp(ctx context.Context, store sessions.Store, f *following, session string, shown Shown, fresh, replayed bool) error {
	f.mu.Lock()
	cwd := f.cwd
	f.mu.Unlock()
	var told []*sessionsv1.Message
	running := map[string]bool{}
	switch {
	case fresh:
		last := -1
		for at, message := range shown.Messages {
			if message.GetRole() == sessionsv1.Role_ROLE_ASSISTANT {
				last = at
			}
		}
		// Track tool calls from the latest assistant message if a turn is active.
		if shown.Busy && last >= 0 {
			for _, call := range shown.Messages[last].GetToolCalls() {
				running[call.GetId()] = true
			}
		}
		switch {
		case replayed:
			told = shown.Messages
		case shown.Busy && last >= 0:
			told = shown.Messages[last:]
		}
	case replayed:
		messages, err := store.Messages(ctx, session, sessions.Display)
		if err != nil {
			return err
		}
		told = messages
		f.mu.Lock()
		for id := range f.calls {
			running[id] = true
		}
		f.mu.Unlock()
	}
	updates, left := e.host.replay(e.cfg, told, cwd, e.limit(), running)
	f.mu.Lock()
	for _, id := range left {
		f.calls[id] = true
	}
	f.mu.Unlock()
	for _, update := range updates {
		e.update(f, update)
	}
	if fresh && shown.Thinking != "" {
		e.grows(f, shown.Thinking, true)
	}
	if fresh && shown.Writing != "" {
		e.grows(f, shown.Writing, false)
	}
	return nil
}

// update sends a session update notification to the editor.
func (e *editor) update(f *following, update acp.SessionUpdate) {
	e.conn.Notify(acp.MethodSessionUpdate, acp.SessionNotification{SessionID: f.id, Update: update})
}

// advertise sends the available slash commands for the session's working directory.
func (e *editor) advertise(f *following) {
	told := &acp.AvailableCommands{AvailableCommands: []acp.AvailableCommand{}}
	var own []string
	if actions, ok := capability[Actions](&e.host.Registry); ok {
		own = actions.EditorActions()
	}
	for _, command := range e.host.commands.Commands(e.cfg) {
		// Restrict project-scoped commands to sessions working in that project, and leave out what the editor does itself.
		if command.Name == "" || slices.Contains(command.Off, Source) || !command.Of(f.cwd) || slices.Contains(own, command.Name) {
			continue
		}
		one := acp.AvailableCommand{Name: command.Name, Description: strs.Filled(strings.TrimSpace(command.Help), command.Name)}
		// Extract argument hint from the usage string after the command name.
		if _, hint, takes := strings.Cut(strings.TrimSpace(command.Usage), " "); takes && strings.TrimSpace(hint) != "" {
			one.Input = &acp.CommandInput{Hint: strings.TrimSpace(hint)}
		}
		told.AvailableCommands = append(told.AvailableCommands, one)
	}
	e.update(f, acp.SessionUpdate{Commands: told})
}

func (e *editor) create(ctx context.Context, request acp.SessionRequest) (any, error) {
	cwd, err := folder(request.Cwd)
	if err != nil {
		return nil, err
	}
	store, err := e.store()
	if err != nil {
		return nil, err
	}
	session, err := store.Create(ctx, &sessionsv1.Session{Profile: e.cfg.Profile(), Source: Source, Directory: cwd})
	if err != nil {
		return nil, refused(ctx, err)
	}
	out, after, err := e.follow(ctx, session.GetId(), session, cwd, request.MCPServers, true, false)
	if err != nil {
		return nil, err
	}
	out.SessionID = session.GetId()
	return acp.Then{Result: out, After: after}, nil
}

// resolve finds a session by ID or alias and follows compaction continuations to the active tip.
func (e *editor) resolve(ctx context.Context, store sessions.Store, id string) (*sessionsv1.Session, error) {
	if strings.TrimSpace(id) == "" {
		return nil, acp.InvalidParams("sessionId is required.")
	}
	session, err := store.Resolve(ctx, e.cfg.Profile(), id)
	if err != nil || session == nil || session.GetProfile() != e.cfg.Profile() {
		return nil, acp.NotFound("session " + id)
	}
	tip, err := store.Tip(ctx, session.GetId())
	if err != nil || tip == session.GetId() {
		return session, nil
	}
	if continued, err := store.Get(ctx, tip); err == nil && continued.GetProfile() == e.cfg.Profile() {
		return continued, nil
	}
	return session, nil
}

// open attaches an existing session to the editor in the requested directory, replaying history when replayed is true.
func (e *editor) open(ctx context.Context, request acp.SessionRequest, replayed bool) (any, error) {
	store, err := e.store()
	if err != nil {
		return nil, err
	}
	session, err := e.resolve(ctx, store, request.SessionID)
	if err != nil {
		return nil, err
	}
	cwd := session.GetDirectory()
	surface := Source
	change := sessions.Change{Surface: &surface}
	if strings.TrimSpace(request.Cwd) != "" {
		if cwd, err = folder(request.Cwd); err != nil {
			return nil, err
		}
		// Update the session's working directory and sync terminal state if it changed.
		if cwd != session.GetDirectory() {
			change.Directory = &cwd
		}
	}
	if sessions.Surface(session) != Source || change.Directory != nil {
		if err := changed(ctx, store, session, func(ctx context.Context) error { return store.Update(ctx, session.GetId(), change) }); err != nil {
			return nil, err
		}
	}
	if change.Directory != nil {
		e.host.terminal.Follow(e.cfg, session.GetId(), cwd)
	}
	out, after, err := e.follow(ctx, request.SessionID, session, cwd, request.MCPServers, false, replayed)
	if err != nil {
		return nil, err
	}
	return acp.Then{Result: out, After: after}, nil
}

func (e *editor) list(ctx context.Context, request acp.ListSessionsRequest) (any, error) {
	store, err := e.store()
	if err != nil {
		return nil, err
	}
	offset := 0
	if request.Cursor != "" {
		if offset, err = strconv.Atoi(request.Cursor); err != nil || offset < 0 {
			return nil, acp.InvalidParams("Invalid cursor. List sessions again without a cursor.")
		}
	}
	filter := &sessionsv1.Filter{Profile: e.cfg.Profile(), Source: Source, Limit: listed, Offset: int32(offset)}
	if cwd := strings.TrimSpace(request.Cwd); cwd != "" {
		if filter.Directory, err = folder(cwd); err != nil {
			return nil, err
		}
	}
	found, more, err := store.List(ctx, filter)
	if err != nil {
		return nil, err
	}
	out := &acp.ListSessionsResponse{Sessions: []acp.SessionInfo{}}
	for _, session := range found {
		info := acp.SessionInfo{SessionID: session.GetId(), Cwd: session.GetDirectory(), Title: strs.Filled(session.GetTitle(), session.GetPreview())}
		if at := session.GetUpdated(); at != nil {
			info.UpdatedAt = at.AsTime().UTC().Format(time.RFC3339)
		}
		out.Sessions = append(out.Sessions, info)
	}
	if more {
		out.NextCursor = strconv.Itoa(offset + len(found))
	}
	return out, nil
}

// fork branches a session from its current history, reusing the source session's MCP servers if none are specified.
func (e *editor) fork(ctx context.Context, request acp.SessionRequest) (any, error) {
	store, err := e.store()
	if err != nil {
		return nil, err
	}
	from, handed := request.SessionID, request.MCPServers
	if f, ok := e.followed(from); ok {
		from = f.session()
		if len(handed) == 0 {
			f.mu.Lock()
			handed = f.handed
			f.mu.Unlock()
		}
	}
	source, err := e.resolve(ctx, store, from)
	if err != nil {
		return nil, err
	}
	forked, err := sessions.Resend(ctx, source, reread(store, source.GetId()),
		func(ctx context.Context, _ *sessionsv1.Session) (*sessionsv1.Session, error) {
			return store.Branch(ctx, &sessionsv1.BranchRequest{Id: source.GetId(), Profile: e.cfg.Profile(), Source: Source})
		})
	if err != nil {
		return nil, refused(ctx, err)
	}
	cwd := forked.GetDirectory()
	if strings.TrimSpace(request.Cwd) != "" {
		if cwd, err = folder(request.Cwd); err != nil {
			return nil, err
		}
	}
	surface := Source
	change := sessions.Change{Surface: &surface}
	if cwd != forked.GetDirectory() {
		change.Directory = &cwd
	}
	if err := changed(ctx, store, forked, func(ctx context.Context) error { return store.Update(ctx, forked.GetId(), change) }); err != nil {
		return nil, err
	}
	out, after, err := e.follow(ctx, forked.GetId(), forked, cwd, handed, true, false)
	if err != nil {
		return nil, err
	}
	out.SessionID = forked.GetId()
	return acp.Then{Result: out, After: after}, nil
}

// leave detaches the session from the editor.
func (e *editor) leave(_ context.Context, request acp.SessionNamed) (any, error) {
	e.mu.Lock()
	f := e.sessions[request.SessionID]
	delete(e.sessions, request.SessionID)
	e.mu.Unlock()
	if f != nil {
		e.drop(f)
	}
	return nil, nil
}

// stop cancels the prompts the editor has in flight and withdraws the cards it is showing. A reply that no prompt of this editor
// started goes on.
func (e *editor) stop(f *following) {
	f.mu.Lock()
	window := f.window
	ids := make([]string, 0, len(f.prompts))
	for id := range f.prompts {
		ids = append(ids, id)
		f.stopped[id] = true
	}
	asked := f.asking
	f.asking = map[string]context.CancelFunc{}
	f.mu.Unlock()
	for _, cancel := range asked {
		cancel()
	}
	for _, id := range ids {
		window.Stop(id)
	}
}

// standing returns the current configurable options for a followed session.
func (e *editor) standing(ctx context.Context, f *following) ([]Option, error) {
	store, err := e.store()
	if err != nil {
		return nil, err
	}
	session, err := store.Get(ctx, f.session())
	if err != nil {
		return nil, err
	}
	return e.host.Options(e.cfg, session), nil
}

// refresh sends updated session options and mode changes to the editor when they differ from the last snapshot.
func (e *editor) refresh(ctx context.Context, f *following) {
	options, err := e.standing(ctx, f)
	if err != nil {
		return
	}
	now := tellable(options)
	f.mu.Lock()
	was := f.options
	f.options = now
	f.mu.Unlock()
	if slices.EqualFunc(was, now, same) {
		return
	}
	mode := func(told []acp.SessionConfigOption) string {
		for _, option := range told {
			if option.Category == Mode {
				return option.Value
			}
		}
		return ""
	}
	if at := mode(now); at != "" && at != mode(was) {
		e.update(f, acp.SessionUpdate{Mode: &acp.CurrentMode{CurrentModeID: at}})
	}
	e.update(f, acp.SessionUpdate{Config: &acp.ConfigOptions{ConfigOptions: now}})
}

// same compares two SessionConfigOption values for equality.
func same(a, b acp.SessionConfigOption) bool {
	return a.ID == b.ID && a.Name == b.Name && a.Category == b.Category && a.Value == b.Value &&
		slices.EqualFunc(a.Choices, b.Choices, func(x, y acp.ConfigChoice) bool {
			return x.Value == y.Value && x.Name == y.Name && x.Description == y.Description
		})
}

// set applies a selected option value, refreshes editor config options, and emits any returned confirmation notice.
func (e *editor) set(ctx context.Context, id, value string, pick func(options []Option) (Option, bool), what string) error {
	f, err := e.named(id)
	if err != nil {
		return err
	}
	options, err := e.standing(ctx, f)
	if err != nil {
		return err
	}
	option, ok := pick(options)
	if !ok {
		return acp.InvalidParams("Session does not support " + what + ".")
	}
	store, err := e.store()
	if err != nil {
		return err
	}
	note, err := take(ctx, resent(store, f.session(), option), value)
	if err != nil {
		return err
	}
	e.refresh(ctx, f)
	if note = strings.TrimSpace(note); note != "" {
		e.say(f, note)
	}
	return nil
}

func (e *editor) setMode(ctx context.Context, request acp.SetSessionModeRequest) (any, error) {
	return nil, e.set(ctx, request.SessionID, request.ModeID, func(options []Option) (Option, bool) { return of(options, Mode) }, "modes")
}

func (e *editor) setModel(ctx context.Context, request acp.SetSessionModelRequest) (any, error) {
	return nil, e.set(ctx, request.SessionID, request.ModelID, func(options []Option) (Option, bool) { return of(options, Model) }, "models")
}

func (e *editor) setOption(ctx context.Context, request acp.SetSessionConfigOptionRequest) (any, error) {
	f, err := e.named(request.SessionID)
	if err != nil {
		return nil, err
	}
	options, err := e.standing(ctx, f)
	if err != nil {
		return nil, err
	}
	named := func(option Option) bool { return option.ID == request.ConfigID }
	// An option this agent does not have is the editor's own setting: the write is accepted and changes nothing here, so an editor
	// never fails on a setting it keeps for itself.
	if slices.ContainsFunc(options, named) {
		value, _ := request.Value.(string)
		err := e.set(ctx, request.SessionID, value, func(options []Option) (Option, bool) {
			at := slices.IndexFunc(options, named)
			if at < 0 {
				return Option{}, false
			}
			return options[at], true
		}, "option "+strconv.Quote(request.ConfigID))
		if err != nil {
			return nil, err
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return &acp.SetSessionConfigOptionResponse{ConfigOptions: f.options}, nil
}

// troubles reports any lent MCP server connection failures to the editor once per error.
func (e *editor) troubles(f *following) {
	f.mu.Lock()
	loan, told := f.loan, f.troubled
	f.mu.Unlock()
	if loan == nil {
		return
	}
	var fresh []string
	for _, problem := range loan.Problems(serversWait) {
		if !slices.Contains(told, problem) {
			fresh = append(fresh, problem)
		}
	}
	if len(fresh) == 0 {
		return
	}
	f.mu.Lock()
	f.troubled = append(f.troubled, fresh...)
	f.mu.Unlock()
	lines := []string{"These editor MCP servers are not connected, so their tools are unavailable:"}
	for _, problem := range fresh {
		lines = append(lines, "- "+problem)
	}
	e.say(f, strings.Join(lines, "\n"))
}

// limit returns the maximum character count for tool output sent to editors.
func (e *editor) limit() int {
	return e.cfg.GetInt(acpconfig.ToolOutputLimit)
}

// prompt submits a user prompt to the session, streams updates while waiting for completion, and returns usage and stop reason.
func (e *editor) prompt(ctx context.Context, request acp.PromptRequest) (any, error) {
	f, err := e.named(request.SessionID)
	if err != nil {
		return nil, err
	}
	if f.over() {
		return nil, acp.InternalError("This editor is no longer following the session. Reload it to continue.")
	}
	store, err := e.store()
	if err != nil {
		return nil, err
	}
	// A stop that arrives while the content is prepared, such as during an image download, ends the prompt before it is sent.
	f.mu.Lock()
	f.preparing++
	f.mu.Unlock()
	text, media := e.host.prompted(ctx, e.cfg, request.Prompt)
	empty := strings.TrimSpace(text) == "" && len(media) == 0
	id := cmp.Or(strings.TrimSpace(request.MessageID), strs.Random(16))
	ended := make(chan End, 1)
	// The prompt is counted as in flight in the same step that ends its preparation, so a stop never falls between the two.
	f.mu.Lock()
	f.preparing--
	unsent := f.cancelled
	if f.preparing == 0 {
		f.cancelled = false
	}
	_, answering := f.prompts[id]
	if !unsent && !empty && !answering {
		f.prompts[id] = ended
		if f.sent = append(f.sent, id); len(f.sent) > sentKept {
			f.sent = f.sent[len(f.sent)-sentKept:]
		}
	}
	window, gone, began := f.window, f.gone, f.current
	f.mu.Unlock()
	switch {
	case unsent:
		return &acp.PromptResponse{StopReason: acp.StopCancelled}, nil
	case empty:
		return nil, acp.InvalidParams("Prompt cannot be empty.")
	case answering:
		return nil, acp.InvalidParams("Session is already processing a prompt with this messageId.")
	}
	defer func() {
		f.mu.Lock()
		delete(f.prompts, id)
		delete(f.stopped, id)
		f.mu.Unlock()
	}()
	var before *sessionsv1.Usage
	if session, err := store.Get(ctx, began); err == nil {
		before = session.GetUsage()
	}
	e.troubles(f)
	if _, err := sessions.Resend(ctx, nil, reread(store, began), func(ctx context.Context, _ *sessionsv1.Session) (struct{}, error) {
		return struct{}{}, window.Send(ctx, Said{ID: id, Text: text, Media: media})
	}); err != nil {
		if _, ok := fault.Refused(err); ok {
			return nil, refused(ctx, err)
		}
		return nil, acp.InvalidParams(strs.Full(err.Error()))
	}
	out := &acp.PromptResponse{StopReason: acp.StopEndTurn, UserMessageID: id}
	// A stop the editor sent before the session took the prompt found nothing to stop, so it is applied to the prompt it meant.
	f.mu.Lock()
	early := f.stopped[id]
	f.mu.Unlock()
	if early {
		window.Stop(id)
	}
	stopping := ctx.Done()
	for settled := false; !settled; {
		select {
		case end := <-ended:
			switch {
			case end.Failure != "":
				return nil, acp.InternalError(strs.Full(end.Failure))
			case end.Stopped:
				out.StopReason = acp.StopCancelled
			}
			settled = true
		case <-stopping:
			// Cancel the active prompt on request cancellation or disconnect and keep waiting for the End event.
			stopping = nil
			window.Stop(id)
			out.StopReason = acp.StopCancelled
		case <-gone:
			f.mu.Lock()
			left := f.left
			f.mu.Unlock()
			// Report an unexpected detachment if the editor did not initiate close or cancellation.
			if !left && stopping != nil {
				return nil, acp.InternalError("The editor detached from the session before the reply finished. Reload the session to continue.")
			}
			out.StopReason = acp.StopCancelled
			settled = true
		}
	}
	cleanCtx := context.WithoutCancel(ctx)
	tip := f.session()
	ids := []string{tip}
	if chain, err := store.Lineage(cleanCtx, tip); err == nil && len(chain) > 0 {
		if idx := slices.Index(chain, began); idx >= 0 {
			ids = chain[idx:]
		}
	}
	var total *acp.Usage
	for _, seg := range ids {
		if seg == "" {
			continue
		}
		session, err := store.Get(cleanCtx, seg)
		if err != nil {
			continue
		}
		part := spent(before, session.GetUsage(), seg == began)
		if part == nil {
			continue
		}
		if total == nil {
			total = part
			continue
		}
		read := *total.CachedReadTokens + *part.CachedReadTokens
		wrote := *total.CachedWriteTokens + *part.CachedWriteTokens
		thought := *total.ThoughtTokens + *part.ThoughtTokens
		total.InputTokens += part.InputTokens
		total.OutputTokens += part.OutputTokens
		total.CachedReadTokens = &read
		total.CachedWriteTokens = &wrote
		total.ThoughtTokens = &thought
		total.TotalTokens = total.InputTokens + total.OutputTokens + read + wrote + thought
	}
	out.Usage = total
	return out, nil
}

// spent computes token usage for a turn relative to before, or uses total usage when compaction started a new session.
func spent(before, after *sessionsv1.Usage, same bool) *acp.Usage {
	if after == nil {
		return nil
	}
	count := func(of func(*sessionsv1.Usage) int64) int {
		used := of(after)
		if same && before != nil {
			used -= of(before)
		}
		return int(max(used, 0))
	}
	read := count((*sessionsv1.Usage).GetCacheRead)
	wrote := count((*sessionsv1.Usage).GetCacheWrite)
	thought := count((*sessionsv1.Usage).GetReasoning)
	out := &acp.Usage{InputTokens: count((*sessionsv1.Usage).GetInput), OutputTokens: count((*sessionsv1.Usage).GetOutput), CachedReadTokens: &read,
		CachedWriteTokens: &wrote, ThoughtTokens: &thought}
	out.TotalTokens = out.InputTokens + out.OutputTokens + read + wrote + thought
	return out
}
