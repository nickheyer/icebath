package acp

import (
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
	// Sessions one page of a listing holds
	listed = 50
	// How long the servers an editor handed a session get to connect before a prompt goes on without them
	serversWait = 3 * time.Second
	// How long the store gets to take back what an editor handed a session it left
	keepWait = 10 * time.Second
	// Messages of the editor a session remembers as the editor's own, so the editor is not shown them as another's
	sentKept = 256
	// Sessions walked back from a session to the one its conversation began in
	lineage = 64
	// Most MCP servers an editor hands one session, and the most bytes they take written out
	handedMost  = 16
	handedLimit = 64 << 10
)

// A session an editor follows
type following struct {
	// Id the editor knows the session by
	id string
	// The session as the agent shows it to the editor, and what closes once that window told its last
	window Window
	gone   chan struct{}

	mu sync.Mutex
	// Session the conversation goes on in now, which a compression may have moved on from the one the editor knows
	current string
	// Folder the session works in
	cwd string
	// The MCP servers the editor handed the session, held connected while it is followed, and what of them the editor was told did not
	// connect
	handed   []acp.MCPServer
	loan     Loan
	troubled []string
	// Messages of the editor being answered, each by its id with what is told the end of what it started, and the ids of the last
	// messages the editor sent
	prompts map[string]chan End
	sent    []string
	// What the editor is asked now for the session, each approval prompt and question by its key with what takes the asking back
	asking map[string]context.CancelFunc
	// Whether the reply being written was told as it grew, its text and its thoughts, so the message it ends in is not told again,
	// and the id its parts are told under
	streamed, thought bool
	writing           string
	// The calls of tools told as started and not as ended, by id
	calls map[string]bool
	// The options as the editor was last told them
	options []acp.SessionConfigOption
	// The editor let go of the session, which stopped what it had the session answer
	left bool
}

// The session the conversation goes on in now
func (f *following) session() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.current
}

// Whether the window of the session told its last, such as once the agent let go of the session
func (f *following) over() bool {
	select {
	case <-f.gone:
		return true
	default:
		return false
	}
}

// One editor that reached the agent, for as long as its stream lasts
type editor struct {
	host *ACP
	cfg  *config.Config
	conn *acp.Conn
	// Ends with the stream of the editor
	ctx context.Context
	// Name the editor is counted by among the windows that hold sessions open
	name string
	// One session is taken up at a time, so two requests for one session never open two windows on it
	taking sync.Mutex

	mu sync.Mutex
	// What the editor said it can do, and the sessions it follows by the ids it knows them by
	client   acp.ClientCapabilities
	sessions map[string]*following
}

// Reads what a request was sent with and answers it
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
		// The key the editor reached the agent with is all the signing in there is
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
	// A session whose window told its last has nothing of the editor's left to stop
	if f, ok := e.followed(named.SessionID); ok && !f.over() {
		e.stop(f, true)
	}
}

// Lets go of every session once the editor left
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

// Lets go of a session: what the editor had it answer is stopped, the servers the editor handed it are taken back, which are the
// editor's to hand it again, and its window is closed
func (e *editor) drop(f *following) {
	f.mu.Lock()
	f.left = true
	f.mu.Unlock()
	e.stop(f, false)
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
					Msg("The editor's MCP server list stays in the session's settings")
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
		// The key the editor reached the agent with is all the signing in there is
		AuthMethods: []acp.AuthMethod{},
	}, nil
}

// The session the editor follows under the id
func (e *editor) followed(id string) (*following, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	f, ok := e.sessions[id]
	return f, ok
}

// The session a request names, refused for one the editor does not follow
func (e *editor) named(id string) (*following, error) {
	if f, ok := e.followed(id); ok {
		return f, nil
	}
	return nil, acp.NotFound("session " + id)
}

func (e *editor) store() (sessions.Store, error) {
	return e.host.store(e.cfg)
}

// reread returns the read that sessions.Resend takes for a session of the store
func reread(store sessions.Store, id string) func(ctx context.Context) (*sessionsv1.Session, error) {
	return func(ctx context.Context) (*sessionsv1.Session, error) { return store.Get(ctx, id) }
}

// changed sends a change of the session the way every sender of one does (sessions.Resend): the session is read again from the store
// and the change sent once more when it moved on since it was read. A failure comes back as refused tells it
func changed(ctx context.Context, store sessions.Store, session *sessionsv1.Session, change func(ctx context.Context) error) error {
	_, err := sessions.Resend(ctx, session, reread(store, session.GetId()), func(ctx context.Context, _ *sessionsv1.Session) (struct{}, error) {
		return struct{}{}, change(ctx)
	})
	return refused(ctx, err)
}

// refused returns the failure of a change of a session as the editor is told it: a refusal in the words sessions.Told gives it, any other
// failure as it came
func refused(ctx context.Context, err error) error {
	if _, ok := fault.Refused(err); ok {
		return acp.InternalError(strs.Full(sessions.Told(lang.Of(ctx), err, nil)))
	}
	return err
}

// resent returns the option with its Set sent the way every change of a session is sent (sessions.Resend), the session read again from
// the store and the value set once more when it moved on, and a refusal said in the words sessions.Told gives it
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

// The folder an editor names for a session, refused when it is no whole path
func folder(cwd string) (string, error) {
	cwd = strings.TrimSpace(cwd)
	if file, ok := local(cwd); ok {
		cwd = file
	}
	if !filepath.IsAbs(cwd) {
		return "", acp.InvalidParams("cwd must be an absolute folder path, such as /home/me/project.")
	}
	return filepath.Clean(cwd), nil
}

// Refuses MCP servers an editor can't hand a session: more than a session takes, one of a kind there is none of, one that names nothing
// to reach, and one with no name or the name of another
func servable(handed []acp.MCPServer) error {
	if len(handed) > handedMost {
		return acp.InvalidParams(fmt.Sprintf("A session accepts at most %d MCP servers, but %d were sent.", handedMost, len(handed)))
	}
	if encoded, err := json.Marshal(handed); err == nil && len(encoded) > handedLimit {
		return acp.InvalidParams("The MCP server list is larger than the 64 KB limit.")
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
			return acp.InvalidParams("The MCP server " + strconv.Quote(name) + " has type " + strconv.Quote(kind) +
				". Use stdio, http or sse.")
		}
		switch {
		case name == "":
			return acp.InvalidParams("An MCP server has no name. Give each server a unique name.")
		case names[name]:
			return acp.InvalidParams("Two MCP servers are named " + strconv.Quote(name) + ". Give each server a unique name.")
		case remote && strings.TrimSpace(server.URL) == "":
			return acp.InvalidParams("The MCP server " + strconv.Quote(name) + " has no URL.")
		case !remote && strings.TrimSpace(server.Command) == "":
			return acp.InvalidParams("The MCP server " + strconv.Quote(name) + " has no command.")
		}
		names[name] = true
	}
	return nil
}

// Where a session comes from, which an editor that knows icebath reads beside what the protocol tells it: the id the editor knows
// it by, the session its conversation goes on in now, the one that began it, how many compressions lie between them, and whether
// the session goes on where a compression of the one before it left off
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

// Takes up a session for the editor in the folder it works in, with the MCP servers the editor hands it, and tells the editor everything
// said in it so far when it is replayed: what the editor can set on it, and what is done once the editor was answered, which tells it the
// commands a user can type in the session and from then on what the session does. The servers are lent the session apart from its
// settings, which point its tools at them, and a session the editor made starts each option where the option says such a session starts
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
	// A session whose window told its last is followed again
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
	// The servers the editor hands the session now replace those it handed before
	var loan Loan
	if servers, lends := capability[Servers](&e.host.Registry); lends {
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
	if fresh {
		f = &following{id: id, window: window, gone: make(chan struct{}), current: session.GetId(), cwd: cwd, handed: handed, loan: loan,
			prompts: map[string]chan End{}, asking: map[string]context.CancelFunc{}, calls: map[string]bool{}, options: tellable(options)}
		e.mu.Lock()
		e.sessions[id] = f
		e.mu.Unlock()
	} else {
		// A session the editor asks for again stays the one it follows, in the folder and with the servers it names now
		f.mu.Lock()
		was := f.loan
		f.cwd, f.handed, f.loan, f.troubled, f.options = cwd, handed, loan, nil, tellable(options)
		f.mu.Unlock()
		if was != nil {
			was.Release()
		}
	}
	if err := e.catchUp(ctx, store, f, session.GetId(), shown, fresh, replayed); err != nil {
		return nil, nil, err
	}
	out := state(options)
	out.Meta = e.provenance(ctx, store, id, session)
	return out, func() {
		e.advertise(f)
		if fresh {
			go e.watch(f)
		}
	}, nil
}

// Tells the editor what the session said so far as the editor takes it up: everything when it is replayed, otherwise the step of the reply
// running, whose calls of tools may end yet. Then the reply being written as far as it got. A window that just opened tells what the
// session showed as it opened, which its events follow on from. For one the editor follows already, a replay tells what the store holds
// now, the calls the window still follows left open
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
		// The calls the reply running makes are those of the last message it wrote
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

// Tells the editor something a session did
func (e *editor) update(f *following, update acp.SessionUpdate) {
	e.conn.Notify(acp.MethodSessionUpdate, acp.SessionNotification{SessionID: f.id, Update: update})
}

// Tells the editor the commands a user can type in the session
func (e *editor) advertise(f *following) {
	told := &acp.AvailableCommands{AvailableCommands: []acp.AvailableCommand{}}
	for _, command := range e.host.commands.Commands(e.cfg) {
		// A command of a project is one of the sessions working in it alone
		if command.Name == "" || slices.Contains(command.Off, Source) || !command.Of(f.cwd) {
			continue
		}
		one := acp.AvailableCommand{Name: command.Name, Description: strs.Filled(strings.TrimSpace(command.Help), command.Name)}
		// What a command takes after its name is what its usage shows after it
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

// The session of the profile an editor names, followed to where a compression continued it
func (e *editor) resolve(ctx context.Context, store sessions.Store, id string) (*sessionsv1.Session, error) {
	if strings.TrimSpace(id) == "" {
		return nil, acp.InvalidParams("The request has no sessionId.")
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

// Takes up a session the profile keeps, in the folder the editor names, as the editor's from then on, as a chat app takes up a session it
// goes on in: its turns carry the editor's hints, tools and approvals whatever surface had it, until a user writes to it from another.
// Loaded, the editor is told everything said in it so far, and resumed it is told nothing of what was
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
		// A session taken up in another folder works there from now on, its commands with it wherever the place they run in reaches it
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
			return nil, acp.InvalidParams("The cursor is none this agent gave. List the sessions again without one.")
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

// fork starts a session with the named session's history so far, so the editor can branch from it. When the editor does not give the
// fork any MCP servers, the fork reuses the MCP servers that the editor gave the source session.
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

// Lets go of a session, which the editor is told nothing more of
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

// Stops what the editor had a session answer, and with running the reply running in it when the editor had it answer nothing, and takes
// back what the editor was being asked for it
func (e *editor) stop(f *following, running bool) {
	f.mu.Lock()
	window := f.window
	ids := make([]string, 0, len(f.prompts))
	for id := range f.prompts {
		ids = append(ids, id)
	}
	asked := f.asking
	f.asking = map[string]context.CancelFunc{}
	f.mu.Unlock()
	for _, cancel := range asked {
		cancel()
	}
	if len(ids) == 0 && running {
		window.Stop("")
	}
	for _, id := range ids {
		window.Stop(id)
	}
}

// The options of the session as they stand now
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

// Tells the editor the options of the session where they are not as it was last told them, and the way the session works where
// that changed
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

// Whether two options are told an editor the same way
func same(a, b acp.SessionConfigOption) bool {
	return a.ID == b.ID && a.Name == b.Name && a.Category == b.Category && a.Value == b.Value &&
		slices.EqualFunc(a.Choices, b.Choices, func(x, y acp.ConfigChoice) bool {
			return x.Value == y.Value && x.Name == y.Name && x.Description == y.Description
		})
}

// Has a session take a value for the first of its options the pick finds, and tells the editor how its options stand then, with what
// the option tells of the change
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
		return acp.InvalidParams("The session has no " + what + ".")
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
	value, _ := request.Value.(string)
	err := e.set(ctx, request.SessionID, value, func(options []Option) (Option, bool) {
		at := slices.IndexFunc(options, func(option Option) bool { return option.ID == request.ConfigID })
		if at < 0 {
			return Option{}, false
		}
		return options[at], true
	}, "option "+strconv.Quote(request.ConfigID))
	if err != nil {
		return nil, err
	}
	f, err := e.named(request.SessionID)
	if err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return &acp.SetSessionConfigOptionResponse{ConfigOptions: f.options}, nil
}

// Tells the editor, once for each, which of the servers it handed the session did not connect and why, so their tools are not missed
// without a word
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

// Most characters an editor is shown of one result of a tool
func (e *editor) limit() int {
	return e.cfg.GetInt(acpconfig.ToolOutputLimit)
}

// Has the session answer what a user wrote in the editor, and says how that ended once it has: the editor is told what the session
// does on the way as it is told everything the session does, and a reply that failed is the failure the prompt is answered with
func (e *editor) prompt(ctx context.Context, request acp.PromptRequest) (any, error) {
	f, err := e.named(request.SessionID)
	if err != nil {
		return nil, err
	}
	if f.over() {
		return nil, acp.InternalError("The editor no longer follows this session. Load it again to continue.")
	}
	text, media := e.host.prompted(ctx, e.cfg, request.Prompt)
	if strings.TrimSpace(text) == "" && len(media) == 0 {
		return nil, acp.InvalidParams("The prompt is empty.")
	}
	store, err := e.store()
	if err != nil {
		return nil, err
	}
	id := cmp.Or(strings.TrimSpace(request.MessageID), strs.Random(16))
	ended := make(chan End, 1)
	f.mu.Lock()
	if _, answering := f.prompts[id]; answering {
		f.mu.Unlock()
		return nil, acp.InvalidParams("The session is already answering a prompt with this messageId.")
	}
	f.prompts[id] = ended
	if f.sent = append(f.sent, id); len(f.sent) > sentKept {
		f.sent = f.sent[len(f.sent)-sentKept:]
	}
	window, gone, began := f.window, f.gone, f.current
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		delete(f.prompts, id)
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
			// A request the editor gave up, or an editor that left, stops what the message started, whose end is still waited for
			stopping = nil
			window.Stop(id)
			out.StopReason = acp.StopCancelled
		case <-gone:
			f.mu.Lock()
			left := f.left
			f.mu.Unlock()
			// A session the editor let go of, or a request it gave up, ended with what the message started stopped
			if !left && stopping != nil {
				return nil, acp.InternalError("The editor stopped following the session before its reply ended. Load the session again to follow it.")
			}
			out.StopReason = acp.StopCancelled
			settled = true
		}
	}
	if session, err := store.Get(context.WithoutCancel(ctx), f.session()); err == nil {
		out.Usage = spent(before, session.GetUsage(), f.session() == began)
	}
	return out, nil
}

// What a reply used of its model: what the session used since before it, or all the session it ended in used when a compression
// moved it on to another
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
