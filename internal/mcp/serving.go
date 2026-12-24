package mcp

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Header names of the Streamable HTTP transport.
const (
	// SessionHeader names the session a request belongs to. The answer to initialize carries it, and the client sends it with every later
	// request of the session.
	SessionHeader = "Mcp-Session-Id"
	// VersionHeader carries the protocol revision the session agreed on, on every request after initialize.
	VersionHeader = "MCP-Protocol-Version"
	// LastEventHeader names the last event a reopened event stream received, so the stream replays the ones after it.
	LastEventHeader = "Last-Event-ID"
)

// Limits of a Serving.
const (
	// Largest body a POST may carry.
	bodyMost = 4 << 20
	// Most sessions kept at once.
	sessionsMost = 256
	// How long a session with no request under way, no open event stream and no request stays.
	sessionIdle = time.Hour
	// Notifications a session keeps for an event stream that reopens with Last-Event-ID.
	keptEvents = 64
)

// Serving serves MCP sessions over the Streamable HTTP transport of the MCP specification, on one address. A POST carries one
// JSON-RPC message or a batch and is answered with application/json: the answers to the requests in it, or 202 Accepted when none of
// its messages is a request or the client cancelled every request in it. The POST of initialize starts a session and names it in the
// Mcp-Session-Id header of its answer, and every later request of the session sends that header (400 without it). A refused initialize
// does not start a session. A GET opens the session's event stream (text/event-stream), which carries
// notifications/tools/list_changed and replays what a stream that reopens with Last-Event-ID missed. A DELETE ends the session. A
// request for an unknown, ended or expired session is answered 404, so the client starts a new session, and so is a POST when its
// session ended before any request it carries was answered. In a batch that has other answers, a request stopped by the end of the
// session is answered with -32001. A request runs until it ends, the client cancels it with notifications/cancelled, the session ends or
// the Serving closes: a client that hangs up does not cancel it.
type Serving struct {
	mu       sync.Mutex
	sessions map[string]*served
	closed   bool
}

// served is one session of a Serving.
type served struct {
	id string
	// Who opened the session. A request of anyone else never reaches it.
	owner  string
	server *Server
	// ctx ends when the session ends: on DELETE, when it expires and when the Serving closes.
	ctx context.Context
	end context.CancelFunc
	mu  sync.Mutex
	// When a request last reached the session, and how many of its requests are under way.
	used time.Time
	busy int
	// Requests under way by IDKey, so notifications/cancelled can stop them.
	inflight map[string]context.CancelFunc
	// Notifications of the event stream with their IDs, the ID the next one takes, and a channel closed and replaced when one is added.
	told  []told
	next  int64
	added chan struct{}
	// Closed to end the event stream open now, nil while none is.
	viewing chan struct{}
}

// errEnded is the cause a request's context ends with when its session ends while the request runs, and the words its answer gets.
var errEnded = errors.New("The MCP session ended before it answered. Start a new one with initialize.")

// told is one notification of a session's event stream.
type told struct {
	id   int64
	data []byte
}

// Serve answers one request for the sessions of owner, who makes the request: a session answers only the owner that opened it. open
// makes the Server of a session a POST of initialize starts, or says why it cannot start.
func (h *Serving) Serve(w http.ResponseWriter, r *http.Request, owner string, open func() (*Server, error)) {
	switch r.Method {
	case http.MethodPost:
		h.post(w, r, owner, open)
	case http.MethodGet:
		h.get(w, r, owner)
	case http.MethodDelete:
		s, ok := h.find(w, r, owner)
		if !ok {
			return
		}
		h.drop(s)
		w.WriteHeader(http.StatusNoContent)
	default:
		w.Header().Set("Allow", "GET, POST, DELETE")
		Refuse(w, http.StatusMethodNotAllowed, CodeInvalidRequest, "The MCP address takes POST, GET and DELETE, not "+r.Method+".")
	}
}

// Close ends every session and refuses new ones.
func (h *Serving) Close() {
	h.mu.Lock()
	sessions := h.sessions
	h.sessions, h.closed = nil, true
	h.mu.Unlock()
	for _, s := range sessions {
		s.end()
	}
}

// Count reports how many open sessions have an owner of reports true. It ends the sessions that expired first, so a session that would
// answer 404 is never counted.
func (h *Serving) Count(of func(owner string) bool) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.sweep(time.Now())
	n := 0
	for _, s := range h.sessions {
		if s.ctx.Err() == nil && of(s.owner) {
			n++
		}
	}
	return n
}

// Attended reports how many open sessions have a running request or an open event stream, and when a request last reached an open
// session, so the server stays up while an MCP client works through the address.
func (h *Serving) Attended() (int, time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	n, last := 0, time.Time{}
	for _, s := range h.sessions {
		if s.ctx.Err() != nil {
			continue
		}
		idle, used := s.idle()
		if !idle {
			n++
		}
		if used.After(last) {
			last = used
		}
	}
	return n, last
}

// Refuse answers status with a JSON-RPC error that answers no request, as a Serving refuses a request.
func Refuse(w http.ResponseWriter, status, code int, message string) {
	answer(w, status, NewErrorResponse(json.RawMessage("null"), code, message))
}

// answer writes body as JSON with status.
func answer(w http.ResponseWriter, status int, body any) {
	data, err := json.Marshal(body)
	if err != nil {
		status = http.StatusInternalServerError
		data = []byte(`{"jsonrpc":"2.0","id":null,"error":{"code":-32603,"message":"The answer could not be encoded."}}`)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	w.Write(data)
}

// accepts reports whether an Accept header lets the client take kind (such as "application/json"). No header takes anything.
func accepts(header, kind string) bool {
	if strings.TrimSpace(header) == "" {
		return true
	}
	major, _, _ := strings.Cut(kind, "/")
	for part := range strings.SplitSeq(header, ",") {
		media, _, _ := strings.Cut(part, ";")
		switch strings.ToLower(strings.TrimSpace(media)) {
		case kind, major + "/*", "*/*":
			return true
		}
	}
	return false
}

// versioned refuses a request whose MCP-Protocol-Version names a revision this server does not speak, and reports whether it went on.
func versioned(w http.ResponseWriter, r *http.Request) bool {
	version := strings.TrimSpace(r.Header.Get(VersionHeader))
	if version == "" || handshakeVersion(version) {
		return true
	}
	Refuse(w, http.StatusBadRequest, CodeInvalidRequest, "MCP-Protocol-Version "+version+" is not a revision this server speaks. It speaks "+
		strings.Join(HandshakeVersions, ", ")+".")
	return false
}

// post answers a POST: it starts a session with initialize, or hands the messages to the session the request names.
func (h *Serving) post(w http.ResponseWriter, r *http.Request, owner string, open func() (*Server, error)) {
	if media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || media != "application/json" {
		Refuse(w, http.StatusUnsupportedMediaType, CodeInvalidRequest, "Send the message as application/json.")
		return
	}
	if !accepts(r.Header.Get("Accept"), "application/json") {
		Refuse(w, http.StatusNotAcceptable, CodeInvalidRequest, "This server answers with application/json, which the Accept header leaves out.")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, bodyMost))
	if err != nil {
		if _, large := errors.AsType[*http.MaxBytesError](err); large {
			Refuse(w, http.StatusRequestEntityTooLarge, CodeInvalidRequest, "The message is larger than 4 MB.")
			return
		}
		Refuse(w, http.StatusBadRequest, CodeParseError, "The message could not be read.")
		return
	}
	msgs, err := DecodeMessages(body)
	if err != nil || len(msgs) == 0 {
		code, message := malformed(body, err)
		Refuse(w, http.StatusBadRequest, code, message)
		return
	}
	batch := trimSpace(body)[0] == '['
	if slices.ContainsFunc(msgs, func(msg *Message) bool { return msg.Method == MethodInitialize }) {
		h.initialize(w, r, owner, open, msgs, batch)
		return
	}
	s, ok := h.find(w, r, owner)
	if !ok || !versioned(w, r) {
		return
	}
	var requests []*Message
	for _, msg := range msgs {
		if id, cancelled := Cancelled(msg); cancelled {
			s.cancel(id)
			continue
		}
		if msg.IsRequest() {
			requests = append(requests, msg)
		}
	}
	if len(requests) == 0 {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	answers := make([]*Message, len(requests))
	// Whether the end of the session stopped the request at the same index. Its answer then says the session ended.
	stopped := make([]bool, len(requests))
	var calls sync.WaitGroup
	for i, msg := range requests {
		call, done, ok := s.call(r, msg.ID)
		if !ok {
			answers[i] = NewErrorResponse(msg.ID, CodeInvalidRequest, "A request with this id is already under way in the session.")
			continue
		}
		calls.Go(func() {
			defer done()
			reply := s.server.Answer(call, msg)
			// A request cancelled by the client is not answered, and one stopped by the end of the session gets an answer saying the
			// session ended.
			switch {
			case call.Err() == nil:
				answers[i] = reply
			case errors.Is(context.Cause(call), errEnded):
				answers[i], stopped[i] = NewErrorResponse(msg.ID, CodeSessionNotFound, errEnded.Error()), true
			}
		})
	}
	finished := make(chan struct{})
	go func() {
		calls.Wait()
		close(finished)
	}()
	select {
	case <-finished:
	case <-r.Context().Done():
		// The client hung up. Its requests go on under the session until they end or are cancelled, and their answers reach no one.
		return
	}
	replied := 0
	for i, msg := range answers {
		if msg != nil && !stopped[i] {
			replied++
		}
	}
	answered := slices.DeleteFunc(answers, func(msg *Message) bool { return msg == nil })
	switch {
	case len(answered) == 0:
		w.WriteHeader(http.StatusAccepted)
	case replied == 0:
		// The session ended before it answered any of these requests. The client then starts a new session, the same as after a 404 for
		// any other request.
		Refuse(w, http.StatusNotFound, CodeSessionNotFound, errEnded.Error())
	case batch:
		answer(w, http.StatusOK, answered)
	default:
		answer(w, http.StatusOK, answered[0])
	}
}

// initialize starts a session with the initialize request msgs holds alone, and answers it with the session's ID. A refused initialize
// gets only the refusal for an answer, and does not start a session or get an ID.
func (h *Serving) initialize(w http.ResponseWriter, r *http.Request, owner string, open func() (*Server, error), msgs []*Message, batch bool) {
	switch {
	case batch || len(msgs) != 1 || !msgs[0].IsRequest():
		Refuse(w, http.StatusBadRequest, CodeInvalidRequest, "Send initialize as a request of its own, not in a batch.")
		return
	case r.Header.Get(SessionHeader) != "":
		Refuse(w, http.StatusBadRequest, CodeInvalidRequest, "initialize starts a new session, so send it without Mcp-Session-Id.")
		return
	}
	server, err := open()
	if err != nil {
		answer(w, http.StatusOK, NewErrorResponse(msgs[0].ID, CodeInternalError, err.Error()))
		return
	}
	// The server answers initialize before the session starts, so a refused initialize takes no room among the sessions and ends none to
	// make room.
	reply := server.Answer(r.Context(), msgs[0])
	if reply.Error != nil {
		answer(w, http.StatusOK, reply)
		return
	}
	s, err := h.start(owner, server)
	if err != nil {
		Refuse(w, http.StatusServiceUnavailable, CodeInternalError, err.Error())
		return
	}
	w.Header().Set(SessionHeader, s.id)
	answer(w, http.StatusOK, reply)
}

// get opens the event stream of the session the request names, and keeps it open until the client leaves, another stream of the session
// replaces it, or the session ends.
func (h *Serving) get(w http.ResponseWriter, r *http.Request, owner string) {
	if !accepts(r.Header.Get("Accept"), "text/event-stream") {
		Refuse(w, http.StatusNotAcceptable, CodeInvalidRequest, "The event stream is text/event-stream, which the Accept header leaves out.")
		return
	}
	s, ok := h.find(w, r, owner)
	if !ok || !versioned(w, r) {
		return
	}
	flush := http.NewResponseController(w).Flush
	viewing := s.view()
	defer s.unview(viewing)
	after := s.last()
	if since, err := strconv.ParseInt(strings.TrimSpace(r.Header.Get(LastEventHeader)), 10, 64); err == nil {
		after = since
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	if flush() != nil {
		return
	}
	nudged := make(chan struct{}, 1)
	if s.server.Follow != nil {
		stop := s.server.Follow(func() {
			select {
			case nudged <- struct{}{}:
			default:
			}
		})
		defer stop()
	}
	// A change made while no stream was open is told as the stream opens.
	if note := s.server.Changed(r.Context()); note != nil {
		s.queue(note)
	}
	for {
		events, added := s.since(after)
		for _, event := range events {
			if _, err := io.WriteString(w, "id: "+strconv.FormatInt(event.id, 10)+"\nevent: message\ndata: "+string(event.data)+"\n\n"); err != nil {
				return
			}
			after = event.id
		}
		if len(events) > 0 && flush() != nil {
			return
		}
		select {
		case <-added:
		case <-nudged:
			if note := s.server.Changed(r.Context()); note != nil {
				s.queue(note)
			}
		case <-viewing:
			return
		case <-s.ctx.Done():
			return
		case <-r.Context().Done():
			return
		}
	}
}

// start opens a session for owner with server, after it lets the sessions that expired go and makes room by ending the session unused
// the longest when the Serving is full.
func (h *Serving) start(owner string, server *Server) (*served, error) {
	raw := make([]byte, 24)
	rand.Read(raw)
	ctx, end := context.WithCancel(context.Background())
	s := &served{id: base64.RawURLEncoding.EncodeToString(raw), owner: owner, server: server, ctx: ctx, end: end, used: time.Now(),
		inflight: map[string]context.CancelFunc{}, added: make(chan struct{})}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		end()
		return nil, errors.New("The server is stopping, so it starts no MCP session. Connect again once it restarts.")
	}
	h.sweep(time.Now())
	var idlest *served
	for _, kept := range h.sessions {
		if idle, since := kept.idle(); idle && (idlest == nil || since.Before(idlest.usedAt())) {
			idlest = kept
		}
	}
	if len(h.sessions) >= sessionsMost {
		if idlest == nil {
			end()
			return nil, errors.New("Too many MCP sessions are under way on this server. End one with DELETE, or try again once one ends.")
		}
		idlest.end()
		delete(h.sessions, idlest.id)
	}
	if h.sessions == nil {
		h.sessions = map[string]*served{}
	}
	h.sessions[s.id] = s
	return s, nil
}

// find returns the session the request names for owner, or answers why there is none: 400 when the request names none, 404 when it is
// unknown, ended, expired or another owner's.
func (h *Serving) find(w http.ResponseWriter, r *http.Request, owner string) (*served, bool) {
	id := strings.TrimSpace(r.Header.Get(SessionHeader))
	if id == "" {
		Refuse(w, http.StatusBadRequest, CodeInvalidRequest, "Send the Mcp-Session-Id the answer to initialize gave, or start a session with "+
			"initialize.")
		return nil, false
	}
	h.mu.Lock()
	s := h.sessions[id]
	if s != nil && s.expired(time.Now()) {
		s.end()
		delete(h.sessions, id)
		s = nil
	}
	h.mu.Unlock()
	if s == nil || s.owner != owner || s.ctx.Err() != nil {
		Refuse(w, http.StatusNotFound, CodeSessionNotFound, "The MCP session ended or was never started here. Start a new one with initialize.")
		return nil, false
	}
	s.mu.Lock()
	s.used = time.Now()
	s.mu.Unlock()
	return s, true
}

// drop ends the session s and forgets it.
func (h *Serving) drop(s *served) {
	h.mu.Lock()
	if h.sessions[s.id] == s {
		delete(h.sessions, s.id)
	}
	h.mu.Unlock()
	s.end()
}

// sweep ends and forgets every session that expired by now. The caller holds h.mu.
func (h *Serving) sweep(now time.Time) {
	for id, kept := range h.sessions {
		if kept.expired(now) {
			kept.end()
			delete(h.sessions, id)
		}
	}
}

// idle reports whether the session has no request under way and no open event stream, and when a request last reached it.
func (s *served) idle() (bool, time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.busy == 0 && s.viewing == nil, s.used
}

// expired reports whether the session stayed idle for longer than sessionIdle by now, which ends it.
func (s *served) expired(now time.Time) bool {
	idle, since := s.idle()
	return idle && now.Sub(since) > sessionIdle
}

// usedAt returns when a request last reached the session.
func (s *served) usedAt() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.used
}

// call starts the request id of r in the session: its context keeps r's values and ends when the client cancels the request, the session
// ends, or done runs, which the caller does once the request was answered. The end of the session leaves errEnded as the context's
// cause. It reports false when a request with that id still runs in the session.
func (s *served) call(r *http.Request, id json.RawMessage) (context.Context, func(), bool) {
	key := IDKey(id)
	ctx, stop := context.WithCancelCause(context.WithoutCancel(r.Context()))
	cancel := func() { stop(nil) }
	ended := context.AfterFunc(s.ctx, func() { stop(errEnded) })
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, taken := s.inflight[key]; taken {
		ended()
		cancel()
		return nil, func() {}, false
	}
	s.inflight[key] = cancel
	s.busy++
	return ctx, func() {
		ended()
		cancel()
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(s.inflight, key)
		s.busy--
		s.used = time.Now()
	}, true
}

// cancel cancels the request under way whose ID is key.
func (s *served) cancel(key string) {
	s.mu.Lock()
	stop := s.inflight[key]
	s.mu.Unlock()
	if stop != nil {
		stop()
	}
}

// view makes a new event stream the session's open one, ending the one open before, and returns the channel that ends it.
func (s *served) view() chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.viewing != nil {
		close(s.viewing)
	}
	s.viewing = make(chan struct{})
	return s.viewing
}

// unview records that the event stream viewing closed, when no other stream replaced it.
func (s *served) unview(viewing chan struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.viewing == viewing {
		s.viewing = nil
	}
	s.used = time.Now()
}

// last returns the ID of the last notification of the event stream, 0 before the first.
func (s *served) last() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.next
}

// queue adds msg to the event stream and wakes the stream open now.
func (s *served) queue(msg *Message) {
	data, err := json.Marshal(msg)
	if err != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.next++
	s.told = append(s.told, told{id: s.next, data: data})
	if len(s.told) > keptEvents {
		s.told = slices.Delete(s.told, 0, len(s.told)-keptEvents)
	}
	close(s.added)
	s.added = make(chan struct{})
}

// since returns the notifications after the one with ID after, and the channel closed when the next one is added.
func (s *served) since(after int64) ([]told, chan struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []told
	for _, event := range s.told {
		if event.id > after {
			out = append(out, event)
		}
	}
	return out, s.added
}
