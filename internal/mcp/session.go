package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Sampler handles server-initiated sampling/createMessage requests.
type Sampler interface {
	Capabilities() map[string]any
	CreateMessage(ctx context.Context, params *CreateMessageParams) (any, *RPCError)
}

// Elicitor handles server-initiated elicitation/create requests.
type Elicitor interface {
	Capabilities() map[string]any
	Elicit(ctx context.Context, params *ElicitParams) (*ElicitResult, *RPCError)
}

// URLTracker tracks accepted URL-mode elicitations until the server signals completion.
type URLTracker interface {
	// Complete marks elicitation id as finished.
	Complete(id string)
	// Done returns a channel closed when id finishes, or nil if not tracked.
	Done(id string) <-chan struct{}
	// Wait returns the maximum duration to wait for a browser step.
	Wait() time.Duration
}

type SessionOptions struct {
	// Server name used in log and error messages.
	Name     string
	Sampler  Sampler
	Elicitor Elicitor
	// Invoked on notifications/tools/list_changed.
	OnToolsChanged func()
}

// Session manages one JSON-RPC client session over a Transport.
type Session struct {
	t               Transport
	opts            SessionOptions
	ctx             context.Context
	cancel          context.CancelFunc
	done            chan struct{}
	mu              sync.Mutex
	pending         map[string]chan *Message
	inflight        map[string]context.CancelFunc
	progress        map[string]func(ProgressParams)
	progressQueue   map[string][]ProgressParams
	progressOrder   []string
	progressQueued  int
	progressBusy    string
	progressRunning bool
	progressDone    *sync.Cond
	toolsPending    bool
	toolsRunning    bool
	result          *InitializeResult
	version         string
	err             error
}

// NewSession starts a client session reading from t.
func NewSession(t Transport, opts SessionOptions) *Session {
	ctx, cancel := context.WithCancel(context.Background())
	s := &Session{t: t, opts: opts, ctx: ctx, cancel: cancel, done: make(chan struct{}), pending: map[string]chan *Message{},
		inflight: map[string]context.CancelFunc{}, progress: map[string]func(ProgressParams){}, progressQueue: map[string][]ProgressParams{}}
	s.progressDone = sync.NewCond(&s.mu)
	go s.read()
	return s
}

func (s *Session) Name() string { return s.opts.Name }

// Transport returns the underlying transport.
func (s *Session) Transport() Transport { return s.t }

// InitializeResult returns the negotiated initialize or discover result, or nil before negotiation.
func (s *Session) InitializeResult() *InitializeResult {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.result
}

// ProtocolVersion returns the negotiated protocol revision.
func (s *Session) ProtocolVersion() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.version
}

// Done returns a channel closed after the transport stops and pending requests fail.
func (s *Session) Done() <-chan struct{} { return s.done }

// Err returns the session termination error, or nil while active.
func (s *Session) Err() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}

func (s *Session) read() {
	for msg := range s.t.Receive() {
		switch {
		case msg.IsResponse():
			s.mu.Lock()
			ch := s.pending[IDKey(msg.ID)]
			delete(s.pending, IDKey(msg.ID))
			s.mu.Unlock()
			if ch != nil {
				ch <- msg
			}
		case msg.IsRequest():
			key := IDKey(msg.ID)
			ctx, cancel := context.WithCancel(s.ctx)
			s.mu.Lock()
			if _, exists := s.inflight[key]; exists {
				s.mu.Unlock()
				cancel()
				dup := NewErrorResponse(msg.ID, CodeInvalidRequest, "duplicate in-flight request id")
				go func(method string) {
					if err := s.t.Send(s.ctx, dup); err != nil {
						log.Debug().Str("server", s.opts.Name).Str("method", Redact(method)).Str("error", Redact(err.Error())).Msg("MCP response to server failed")
					}
				}(msg.Method)
				continue
			}
			s.inflight[key] = cancel
			s.mu.Unlock()
			go s.answer(ctx, msg)
		case msg.IsNotification():
			s.notified(msg)
		}
	}
	closed := &RPCError{Code: CodeConnectionClosed, Message: "Connection closed"}
	s.mu.Lock()
	if err := s.t.Err(); err != nil {
		// Redact transport error text before storing, since it may include server-controlled URLs or messages.
		s.err = fmt.Errorf("%w: %s", closed, Redact(err.Error()))
	} else {
		s.err = closed
	}
	pending := s.pending
	s.pending = map[string]chan *Message{}
	s.mu.Unlock()
	for _, ch := range pending {
		close(ch)
	}
	s.cancel()
	close(s.done)
}

// answer dispatches one server-initiated request in its own goroutine.
func (s *Session) answer(ctx context.Context, msg *Message) {
	defer func() {
		s.mu.Lock()
		if cancel := s.inflight[IDKey(msg.ID)]; cancel != nil {
			cancel()
		}
		delete(s.inflight, IDKey(msg.ID))
		s.mu.Unlock()
	}()
	var reply *Message
	switch msg.Method {
	case MethodPing:
		reply, _ = NewResponse(msg.ID, map[string]any{})
	case MethodCreateMessage:
		reply = s.sample(ctx, msg)
	case MethodElicit:
		reply = s.elicit(ctx, msg)
	default:
		reply = NewErrorResponse(msg.ID, CodeMethodNotFound, "Method not found")
	}
	if ctx.Err() != nil {
		return
	}
	if err := s.t.Send(s.ctx, reply); err != nil {
		log.Debug().Str("server", s.opts.Name).Str("method", Redact(msg.Method)).Str("error", Redact(err.Error())).Msg("MCP response to server failed")
	}
}

func (s *Session) sample(ctx context.Context, msg *Message) *Message {
	if s.opts.Sampler == nil {
		return NewErrorResponse(msg.ID, CodeInvalidRequest, "Sampling not supported")
	}
	var params CreateMessageParams
	if json.Unmarshal(msg.Params, &params) != nil {
		return NewErrorResponse(msg.ID, CodeInvalidParams, "Invalid request parameters")
	}
	result, failure := s.opts.Sampler.CreateMessage(ctx, &params)
	return reply(msg.ID, result, failure)
}

func (s *Session) elicit(ctx context.Context, msg *Message) *Message {
	if s.opts.Elicitor == nil {
		return NewErrorResponse(msg.ID, CodeInvalidRequest, "Elicitation not supported")
	}
	var params ElicitParams
	if json.Unmarshal(msg.Params, &params) != nil {
		return NewErrorResponse(msg.ID, CodeInvalidParams, "Invalid request parameters")
	}
	result, failure := s.opts.Elicitor.Elicit(ctx, &params)
	return reply(msg.ID, result, failure)
}

func reply(id json.RawMessage, result any, failure *RPCError) *Message {
	if failure != nil {
		return &Message{JSONRPC: "2.0", ID: id, Error: failure}
	}
	answer, err := NewResponse(id, result)
	if err != nil {
		return NewErrorResponse(id, CodeInternalError, err.Error())
	}
	return answer
}

// Maximum characters logged from a single server log notification.
const logCap = 2000

func (s *Session) notified(msg *Message) {
	switch msg.Method {
	case MethodToolsListChanged:
		log.Info().Str("server", s.opts.Name).Msg("MCP server tools changed")
		s.dispatchToolsChanged()
	case MethodElicitationComplete:
		var p struct {
			ID string `json:"elicitationId"`
		}
		if tracker, ok := s.opts.Elicitor.(URLTracker); ok && json.Unmarshal(msg.Params, &p) == nil && p.ID != "" {
			tracker.Complete(p.ID)
		}
	case MethodLoggingMessage:
		s.logged(msg.Params)
	case MethodProgress:
		var p ProgressParams
		if json.Unmarshal(msg.Params, &p) != nil {
			return
		}
		s.dispatchProgress(IDKey(p.ProgressToken), p)
	case MethodCancelled:
		var p struct {
			ID json.RawMessage `json:"requestId"`
		}
		if json.Unmarshal(msg.Params, &p) == nil && len(p.ID) > 0 {
			s.mu.Lock()
			if cancel := s.inflight[IDKey(p.ID)]; cancel != nil {
				cancel()
			}
			s.mu.Unlock()
		}
	}
}

// dispatchToolsChanged coalesces notifications/tools/list_changed onto a single background worker off Session.read.
func (s *Session) dispatchToolsChanged() {
	if s.opts.OnToolsChanged == nil {
		return
	}
	s.mu.Lock()
	s.toolsPending = true
	if s.toolsRunning {
		s.mu.Unlock()
		return
	}
	s.toolsRunning = true
	s.mu.Unlock()
	go func() {
		for {
			s.mu.Lock()
			if !s.toolsPending || s.ctx.Err() != nil {
				s.toolsPending = false
				s.toolsRunning = false
				s.mu.Unlock()
				return
			}
			s.toolsPending = false
			s.mu.Unlock()
			s.opts.OnToolsChanged()
		}
	}()
}

// Maximum queued progress notifications across active tool calls.
const progressCap = 256

func finalProgress(p ProgressParams) bool {
	return p.Total != nil && p.Progress >= *p.Total
}

// dropProgress discards the oldest non-final queued item for the busiest progress token. Caller must hold s.mu.
func (s *Session) dropProgress() bool {
	busiest, bestLen, dropIdx := "", 0, -1
	for _, key := range s.progressOrder {
		items := s.progressQueue[key]
		if len(items) <= bestLen {
			continue
		}
		if idx := slices.IndexFunc(items, func(p ProgressParams) bool { return !finalProgress(p) }); idx >= 0 {
			busiest, bestLen, dropIdx = key, len(items), idx
		}
	}
	if busiest == "" {
		return false
	}
	items := s.progressQueue[busiest]
	items = append(items[:dropIdx], items[dropIdx+1:]...)
	s.progressQueued--
	if len(items) == 0 {
		delete(s.progressQueue, busiest)
		s.progressOrder = slices.DeleteFunc(s.progressOrder, func(k string) bool { return k == busiest })
	} else {
		s.progressQueue[busiest] = items
	}
	return true
}

// dispatchProgress queues a progress update by token and runs callbacks on a background worker off Session.read.
func (s *Session) dispatchProgress(key string, p ProgressParams) {
	s.mu.Lock()
	if s.progress[key] == nil {
		s.mu.Unlock()
		return
	}
	if s.progressQueued >= progressCap {
		if !s.dropProgress() && !finalProgress(p) {
			s.mu.Unlock()
			return
		}
	}
	if len(s.progressQueue[key]) == 0 {
		s.progressOrder = append(s.progressOrder, key)
	}
	s.progressQueue[key] = append(s.progressQueue[key], p)
	s.progressQueued++
	if s.progressRunning {
		s.mu.Unlock()
		return
	}
	s.progressRunning = true
	s.mu.Unlock()
	go s.runProgress()
}

func (s *Session) runProgress() {
	for {
		s.mu.Lock()
		if len(s.progressOrder) == 0 || s.ctx.Err() != nil {
			clear(s.progressQueue)
			s.progressOrder = nil
			s.progressQueued = 0
			s.progressRunning = false
			s.mu.Unlock()
			return
		}
		key := s.progressOrder[0]
		items := s.progressQueue[key]
		p := items[0]
		items = items[1:]
		s.progressQueued--
		if len(items) == 0 {
			delete(s.progressQueue, key)
			s.progressOrder = s.progressOrder[1:]
		} else {
			s.progressQueue[key] = items
			s.progressOrder = append(s.progressOrder[1:], key)
		}
		sink := s.progress[key]
		if sink == nil {
			s.mu.Unlock()
			continue
		}
		s.progressBusy = key
		s.mu.Unlock()
		sink(p)
		s.mu.Lock()
		s.progressBusy = ""
		s.progressDone.Broadcast()
		s.mu.Unlock()
	}
}

// logged forwards a server log notification to zerolog with redacted logger and data.
func (s *Session) logged(raw json.RawMessage) {
	var p struct {
		Level  string          `json:"level"`
		Logger string          `json:"logger"`
		Data   json.RawMessage `json:"data"`
	}
	if json.Unmarshal(raw, &p) != nil {
		return
	}
	level := zerolog.InfoLevel
	switch strings.ToLower(p.Level) {
	case "debug":
		level = zerolog.DebugLevel
	case "warning":
		level = zerolog.WarnLevel
	case "error", "critical", "alert", "emergency":
		level = zerolog.ErrorLevel
	}
	var data string
	if json.Unmarshal(p.Data, &data) != nil {
		data = string(p.Data)
	}
	// Redact before truncating so partial secrets at the boundary are masked.
	data = Redact(data)
	if head := strs.Head(data, logCap); len(head) < len(data) {
		data = head + "... [truncated]"
	}
	origin := s.opts.Name
	if p.Logger != "" {
		origin += "/" + Redact(p.Logger)
	}
	log.WithLevel(level).Msg("MCP server log [" + origin + "]: " + data)
}

// request sends msg and waits for its response. When ctx ends after the request may have reached the server, or the transport fails the
// request after the server accepted it, the server is sent notifications/cancelled so it stops work for an answer that cannot arrive, unless
// the session or the credentials the notice would carry are what failed. Every error says whether the server may have acted on the
// request: an UnsentError when it certainly did not, an UnansweredError when it may have and its answer could not be received or read.
// An answer that arrives as ctx ends is kept, since the server has acted on the request by then.
func (s *Session) request(ctx context.Context, msg *Message, out any) error {
	if version, modern := s.modern(); modern {
		if err := s.stamp(msg, version); err != nil {
			return &UnsentError{Err: err}
		}
	}
	ch := make(chan *Message, 1)
	key := IDKey(msg.ID)
	s.mu.Lock()
	if s.err != nil {
		err := s.err
		s.mu.Unlock()
		return &UnsentError{Err: err}
	}
	s.pending[key] = ch
	s.mu.Unlock()
	if err := s.t.Send(ctx, msg); err != nil {
		s.mu.Lock()
		delete(s.pending, key)
		s.mu.Unlock()
		if _, unsent := errors.AsType[*UnsentError](err); ctx.Err() != nil && !unsent {
			s.cancelled(msg, ctx.Err().Error())
		}
		return err
	}
	select {
	case resp, ok := <-ch:
		return s.answered(msg, resp, ok, out)
	case <-ctx.Done():
		s.mu.Lock()
		_, waiting := s.pending[key]
		delete(s.pending, key)
		s.mu.Unlock()
		if !waiting {
			// The read loop already took the channel, so its answer is in the buffer, or the session ended and closes the channel.
			resp, ok := <-ch
			return s.answered(msg, resp, ok, out)
		}
		s.cancelled(msg, ctx.Err().Error())
		return &UnansweredError{Err: ctx.Err()}
	}
}

// answered turns resp, what the request msg received, into its result in out or its error. ok is false when the session ended before an
// answer arrived. A transport failure after the server accepted the request cancels it on the server (request).
func (s *Session) answered(msg *Message, resp *Message, ok bool, out any) error {
	if !ok {
		return &UnansweredError{Err: s.Err()}
	}
	if resp.cause != nil {
		if !errors.Is(resp.cause, ErrSessionExpired) && !AuthFailure(resp.cause) {
			s.cancelled(msg, resp.cause.Error())
		}
		return resp.cause
	}
	if resp.Error != nil {
		return resp.Error
	}
	if out == nil || len(resp.Result) == 0 {
		return nil
	}
	if err := json.Unmarshal(resp.Result, out); err != nil {
		return &UnansweredError{Err: fmt.Errorf("invalid server response for %s: %w", msg.Method, err)}
	}
	return nil
}

// cancelled sends notifications/cancelled for the request msg with reason, waiting at most 5 s. An initialize request is never cancelled,
// as the protocol requires.
func (s *Session) cancelled(msg *Message, reason string) {
	if msg.Method == MethodInitialize {
		return
	}
	note, err := NewNotification(MethodCancelled, map[string]any{"requestId": msg.ID, "reason": reason})
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	s.t.Send(ctx, note)
}

func (s *Session) call(ctx context.Context, method string, params, out any) error {
	msg, err := NewRequest(method, params)
	if err != nil {
		return err
	}
	return s.request(ctx, msg, out)
}

func (s *Session) notify(ctx context.Context, method string, params any) error {
	msg, err := NewNotification(method, params)
	if err != nil {
		return err
	}
	return s.t.Send(ctx, msg)
}

// capabilities builds ClientCapabilities advertising sampling and elicitation only when handlers exist.
func (s *Session) capabilities() ClientCapabilities {
	var caps ClientCapabilities
	if s.opts.Sampler != nil {
		caps.Sampling = s.opts.Sampler.Capabilities()
		if caps.Sampling == nil {
			caps.Sampling = map[string]any{}
		}
	}
	if s.opts.Elicitor != nil {
		caps.Elicitation = s.opts.Elicitor.Capabilities()
		if caps.Elicitation == nil {
			caps.Elicitation = map[string]any{}
		}
	}
	return caps
}

func (s *Session) initializeParams() InitializeParams {
	return InitializeParams{ProtocolVersion: HandshakeVersion, Capabilities: s.capabilities(), ClientInfo: Implementation{Name: ClientName, Version: provider.Version()}}
}

// UnsupportedVersionError indicates the server returned an unrecognized initialize protocol version.
type UnsupportedVersionError struct {
	Version string
}

// Error formats the redacted excerpt of the server's version while keeping the raw value in Version.
func (e *UnsupportedVersionError) Error() string {
	return "Unsupported protocol version from the server: " + excerpt(e.Version)
}

// adopt stores the negotiated result and pins subsequent transport requests to version.
func (s *Session) adopt(result *InitializeResult, version string) {
	s.mu.Lock()
	s.result, s.version = result, version
	s.mu.Unlock()
	if pinned, ok := s.t.(interface{ SetProtocolVersion(string) }); ok {
		pinned.SetProtocolVersion(version)
	}
}

// Initialize runs the initialize handshake and sends notifications/initialized.
func (s *Session) Initialize(ctx context.Context) (*InitializeResult, error) {
	var result InitializeResult
	if err := s.call(ctx, MethodInitialize, s.initializeParams(), &result); err != nil {
		return nil, err
	}
	if !handshakeVersion(result.ProtocolVersion) {
		return nil, &UnsupportedVersionError{Version: result.ProtocolVersion}
	}
	s.adopt(&result, result.ProtocolVersion)
	if err := s.notify(ctx, MethodInitialized, nil); err != nil {
		return nil, err
	}
	return &result, nil
}

// Discover sends a stateless server/discover probe and adopts its capabilities and version.
func (s *Session) Discover(ctx context.Context) (*InitializeResult, error) {
	msg, err := NewRequest(MethodDiscover, nil)
	if err != nil {
		return nil, err
	}
	if err := s.stamp(msg, LatestVersion); err != nil {
		return nil, err
	}
	var result InitializeResult
	if err := s.request(ctx, msg, &result); err != nil {
		return nil, err
	}
	version := result.ProtocolVersion
	if version == "" {
		version = LatestVersion
	}
	s.adopt(&result, version)
	return &result, nil
}

// handshakeAtOffered re-runs initialize and pins the session to HandshakeVersion.
func (s *Session) handshakeAtOffered(ctx context.Context) (*InitializeResult, error) {
	var result InitializeResult
	if err := s.call(ctx, MethodInitialize, s.initializeParams(), &result); err != nil {
		return nil, err
	}
	pinned := result
	pinned.ProtocolVersion = HandshakeVersion
	s.adopt(&pinned, HandshakeVersion)
	if err := s.notify(ctx, MethodInitialized, nil); err != nil {
		return nil, err
	}
	return &result, nil
}

// rpcMatches reports whether err matches any given RPC code or substring marker.
func rpcMatches(err error, codes []int, markers []string) bool {
	if code := RPCCode(err); code != 0 {
		for _, c := range codes {
			if code == c {
				return true
			}
		}
	}
	text := strings.ToLower(err.Error())
	for _, m := range markers {
		if strings.Contains(text, m) {
			return true
		}
	}
	return false
}

// MethodNotFound reports whether err indicates an unsupported JSON-RPC method.
func MethodNotFound(err error) bool {
	return err != nil && rpcMatches(err, []int{CodeMethodNotFound}, []string{strconv.Itoa(CodeMethodNotFound), "method not found", "unknown method", "not found: ping"})
}

// rejectedAsModern reports whether an initialize failure indicates a stateless-only server.
func rejectedAsModern(err error) bool {
	return rpcMatches(err, []int{CodeUnsupportedProtocolVersion}, []string{"unsupported protocol version", strconv.Itoa(CodeUnsupportedProtocolVersion)}) ||
		MethodNotFound(err)
}

// Timeout reports whether err is a deadline or timeout error.
func Timeout(err error) bool {
	var timeout interface{ Timeout() bool }
	return errors.Is(err, context.DeadlineExceeded) || errors.As(err, &timeout) && timeout.Timeout()
}

// Protocol negotiation modes.
const (
	ModeAuto      = "auto"
	ModeStateless = "stateless"
	ModeLegacy    = "legacy"
)

// Negotiate initializes the session according to mode within connectTimeout (auto tries initialize first, stateless tries discover first, legacy runs initialize only).
func (s *Session) Negotiate(ctx context.Context, mode string, connectTimeout time.Duration) (*InitializeResult, error) {
	call := func(step func(context.Context) (*InitializeResult, error)) (*InitializeResult, error) {
		c, cancel := context.WithTimeout(ctx, connectTimeout)
		defer cancel()
		return step(c)
	}
	attempt := func(primary, fallback func(context.Context) (*InitializeResult, error), handshakeFirst bool, fall func(error) bool, note string) (*InitializeResult, error) {
		result, err := call(primary)
		if err == nil {
			return result, nil
		}
		if Timeout(err) || !fall(err) {
			return nil, err
		}
		log.Info().Str("server", s.opts.Name).Str("error", Redact(err.Error())).Msg(note)
		result, fallbackErr := call(fallback)
		if fallbackErr == nil {
			return result, nil
		}
		if _, unsupported := errors.AsType[*UnsupportedVersionError](err); Timeout(fallbackErr) || !handshakeFirst || !unsupported {
			return nil, fallbackErr
		}
		log.Info().Str("server", s.opts.Name).Str("error", Redact(fallbackErr.Error())).Str("version", HandshakeVersion).
			Msg("MCP server/discover failed; falling back to offered handshake version")
		return call(s.handshakeAtOffered)
	}
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case ModeStateless, "modern", LatestVersion:
		return attempt(s.Discover, s.Initialize, false, func(error) bool { return true },
			"MCP server/discover rejected in stateless mode; falling back to initialize handshake")
	case ModeLegacy, "handshake":
		return call(s.Initialize)
	case ModeAuto, "":
	default:
		log.Warn().Str("server", s.opts.Name).Str("protocol", mode).
			Msg("unknown MCP protocol mode, defaulting to auto (valid: auto, stateless, legacy)")
	}
	return attempt(s.Initialize, s.Discover, true, func(err error) bool {
		_, unsupported := errors.AsType[*UnsupportedVersionError](err)
		return rejectedAsModern(err) || unsupported
	}, "MCP initialize handshake rejected; trying stateless server/discover")
}

func (s *Session) Ping(ctx context.Context) error {
	return s.call(ctx, MethodPing, nil, nil)
}

// Maximum pages followed during list pagination to prevent infinite cursor loops.
const listPages = 50

// CacheHints stores optional list caching metadata from the first page.
type CacheHints struct {
	TTLMs      *float64
	CacheScope string
}

func paginate[T any](ctx context.Context, s *Session, method string, items func(*listPage) []T, hints *CacheHints) ([]T, error) {
	var out []T
	cursor := ""
	for page := 0; ; page++ {
		if page == listPages {
			log.Warn().Str("server", s.opts.Name).Str("method", method).Int("items", len(out)).
				Msg("MCP list pagination exceeded page limit, truncating")
			return out, nil
		}
		var params any
		if cursor != "" {
			params = map[string]any{"cursor": cursor}
		}
		var result listPage
		if err := s.call(ctx, method, params, &result); err != nil {
			return nil, err
		}
		if hints != nil && page == 0 {
			hints.TTLMs, hints.CacheScope = result.TTLMs, result.CacheScope
		}
		out = append(out, items(&result)...)
		if cursor = result.NextCursor; cursor == "" {
			return out, nil
		}
	}
}

// ListTools returns all server tools across paginated responses, recording first-page cache hints if non-nil.
func (s *Session) ListTools(ctx context.Context, hints *CacheHints) ([]*Tool, error) {
	return paginate(ctx, s, MethodToolsList, func(p *listPage) []*Tool { return p.Tools }, hints)
}

func (s *Session) ListResources(ctx context.Context) ([]*Resource, error) {
	return paginate(ctx, s, MethodResourcesList, func(p *listPage) []*Resource { return p.Resources }, nil)
}

func (s *Session) ListPrompts(ctx context.Context) ([]*Prompt, error) {
	return paginate(ctx, s, MethodPromptsList, func(p *listPage) []*Prompt { return p.Prompts }, nil)
}

func (s *Session) ReadResource(ctx context.Context, uri string) (*ReadResourceResult, error) {
	var out ReadResourceResult
	if err := s.callWithInputs(ctx, MethodResourcesRead, map[string]any{"uri": uri}, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (s *Session) GetPrompt(ctx context.Context, name string, args map[string]string) (*GetPromptResult, error) {
	params := map[string]any{"name": name}
	if args != nil {
		params["arguments"] = args
	}
	var out GetPromptResult
	if err := s.callWithInputs(ctx, MethodPromptsGet, params, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ProgressFunc receives progress updates for an active tool call.
type ProgressFunc func(progress float64, total *float64, message string)

// CallTool invokes a tool and converts unresolved URLElicitationError values into tool errors.
func (s *Session) CallTool(ctx context.Context, name string, args map[string]any, progress ProgressFunc) (*CallToolResult, error) {
	if args == nil {
		args = map[string]any{}
	}
	var out CallToolResult
	err := s.callWithInputs(ctx, MethodToolsCall, map[string]any{"name": name, "arguments": args}, progress, &out)
	if step, ok := errors.AsType[*URLElicitationError](err); ok {
		return &CallToolResult{Content: []*ContentBlock{{Type: "text", Text: step.Error()}}, IsError: true}, nil
	}
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// OpenStream starts opening the transport's optional server-initiated event stream, which lives as long as the session.
func (s *Session) OpenStream() {
	if opener, ok := s.t.(interface{ OpenStream(context.Context) }); ok {
		opener.OpenStream(s.ctx)
	}
}

// Close closes the transport and waits for the session read loop to finish.
func (s *Session) Close() error {
	err := s.t.Close()
	<-s.done
	return err
}
