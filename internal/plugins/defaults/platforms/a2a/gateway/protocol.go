package gateway

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
)

// protocolVersion is the supported A2A protocol version.
const protocolVersion = "1.0"

// A2A task states and agent message role.
const (
	submitted     = "TASK_STATE_SUBMITTED"
	working       = "TASK_STATE_WORKING"
	inputRequired = "TASK_STATE_INPUT_REQUIRED"
	completed     = "TASK_STATE_COMPLETED"
	failed        = "TASK_STATE_FAILED"
	canceled      = "TASK_STATE_CANCELED"
	rejected      = "TASK_STATE_REJECTED"
	byAgent       = "ROLE_AGENT"
)

// inputMarker prefixes agent replies that pause a task for further peer input.
const inputMarker = "[INPUT_REQUIRED]"

// JSON-RPC error codes returned by A2A handlers.
const (
	errParse         = -32700
	errInternal      = -32603
	errParams        = -32602
	errMethod        = -32601
	errNoTask        = -32001
	errNotCancelable = -32002
	errUnauthorized  = -32050
	errRateLimited   = -32051
	errUntrusted     = -32052
)

// Turn-tracking TTL, completed task retention cap, and rate-limiter window.
const (
	turnsFor   = time.Hour
	endedTasks = 500
	rateWindow = time.Minute
)

// ended reports whether state is a terminal A2A task state.
func ended(state string) bool {
	switch state {
	case completed, failed, canceled, rejected:
		return true
	}
	return false
}

// stamp formats at as an RFC3339 millisecond UTC timestamp.
func stamp(at time.Time) string {
	return at.UTC().Format("2006-01-02T15:04:05.000") + "Z"
}

// fresh generates a random prefixed identifier (e.g., task-..., ctx-...).
func fresh(kind string) string {
	raw := make([]byte, 8)
	rand.Read(raw)
	return kind + "-" + hex.EncodeToString(raw)
}

// conversation derives a deterministic context ID when a peer message omits one.
func conversation(scope, message string) string {
	sum := sha256.Sum256([]byte(scope + "\x00" + message))
	return "ctx-" + hex.EncodeToString(sum[:])[:16]
}

// object aliases a JSON object map.
type object = map[string]any

func result(id, value any) object {
	return object{"jsonrpc": "2.0", "id": id, "result": value}
}

func failure(id any, code int, message string) object {
	return object{"jsonrpc": "2.0", "id": id, "error": object{"code": code, "message": message}}
}

func textPart(text string) object {
	return object{"text": text, "mediaType": "text/plain"}
}

func textMessage(text, context string) object {
	message := object{"role": byAgent, "parts": []any{textPart(text)}, "messageId": strings.TrimPrefix(fresh("m"), "m-")}
	if context != "" {
		message["contextId"] = context
	}
	return message
}

// shown formats a task object for A2A JSON-RPC responses.
func shown(id, context, state, text string, at time.Time, artifacts bool) object {
	status := object{"state": state, "timestamp": stamp(at)}
	task := object{"id": id, "contextId": context, "status": status}
	if text != "" {
		status["message"] = textMessage(text, context)
		if state == completed && artifacts {
			task["artifacts"] = []any{object{"artifactId": strings.TrimPrefix(fresh("a"), "a-"), "parts": []any{textPart(text)}}}
		}
	}
	return task
}

func statusUpdate(id, context, state, text string) object {
	status := object{"state": state, "timestamp": stamp(time.Now())}
	if text != "" {
		status["message"] = textMessage(text, context)
	}
	return object{"statusUpdate": object{"taskId": id, "contextId": context, "status": status}}
}

func artifactUpdate(id, context, text string) object {
	return object{"artifactUpdate": object{"taskId": id, "contextId": context,
		"artifact": object{"artifactId": strings.TrimPrefix(fresh("a"), "a-"), "parts": []any{textPart(text)}}}}
}

func text(value any) string {
	said, _ := value.(string)
	return said
}

func first(values ...any) any {
	for _, value := range values {
		switch held := value.(type) {
		case nil:
		case string:
			if held != "" {
				return held
			}
		default:
			return value
		}
	}
	return nil
}

// fileNote formats a file or URI attachment as a readable text line.
func fileNote(name any, body string, kind any) string {
	label := "[file]"
	if named := text(name); named != "" {
		label = "[file: " + named + "]"
	}
	out := label + " " + body
	if media := text(kind); media != "" {
		out += " (" + media + ")"
	}
	return out
}

// said extracts text, file links, and JSON data parts from a task or message payload across A2A versions.
func said(params object) string {
	message, ok := params["message"].(object)
	if !ok {
		message = params
	}
	parts, _ := message["parts"].([]any)
	var chunks []string
	for _, one := range parts {
		part, ok := one.(object)
		if !ok {
			continue
		}
		if words, ok := part["text"].(string); ok {
			chunks = append(chunks, words)
		} else if address := text(part["url"]); address != "" {
			chunks = append(chunks, fileNote(first(part["filename"], part["name"]), address, first(part["mediaType"], part["mimeType"])))
		} else if file, ok := part["file"].(object); ok && text(file["fileWithUri"]) != "" {
			chunks = append(chunks, fileNote(file["name"], text(file["fileWithUri"]), file["mimeType"]))
		} else if raw, ok := part["raw"].(string); ok {
			chunks = append(chunks, fileNote(part["filename"], fmt.Sprintf("%d bytes base64-encoded", len(raw)), part["mediaType"]))
		} else if data := part["data"]; data != nil {
			encoded, _ := json.Marshal(data)
			kind := text(part["mediaType"])
			if kind == "" {
				kind = "application/json"
			}
			chunks = append(chunks, fmt.Sprintf("[data (%s)]\n%s", kind, encoded))
		}
	}
	return strings.TrimSpace(strings.Join(chunks, "\n"))
}

func messageID(params object) string {
	message, _ := params["message"].(object)
	return text(message["messageId"])
}

func contextOf(params object) string {
	message, _ := params["message"].(object)
	if id := text(message["contextId"]); id != "" {
		return id
	}
	return text(params["contextId"])
}

// turns tracks per-context exchange counts with hourly expiration.
type turns struct {
	mu    sync.Mutex
	taken map[string]turn
}

type turn struct {
	count int
	last  time.Time
}

// track increments and returns the turn count for context.
func (t *turns) track(context string) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := time.Now()
	for id, held := range t.taken {
		if now.Sub(held.last) > turnsFor {
			delete(t.taken, id)
		}
	}
	count := t.taken[context].count + 1
	t.taken[context] = turn{count: count, last: now}
	return count
}

func (t *turns) reset(context string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.taken, context)
}

// limiter enforces a per-caller per-minute request cap.
type limiter struct {
	mu    sync.Mutex
	limit int
	// Recent request timestamps per caller within the current rate window.
	asked map[string][]time.Time
}

// allow reports whether who is within the rate limit and records the request.
func (l *limiter) allow(who string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	for other, at := range l.asked {
		if other != who && (len(at) == 0 || now.Sub(at[len(at)-1]) > rateWindow) {
			delete(l.asked, other)
		}
	}
	recent := slices.DeleteFunc(l.asked[who], func(at time.Time) bool { return now.Sub(at) > rateWindow })
	if len(recent) >= l.limit {
		l.asked[who] = recent
		return false
	}
	l.asked[who] = append(recent, now)
	return true
}

// task holds the state and push configuration for a single A2A task.
type task struct {
	ID, Context, Peer string
	State, Reply      string
	Created           time.Time
	Ended             time.Time
	// Push callback URL and its config ID.
	Push, PushID string
}

func (t task) view(artifacts bool) object {
	at := t.Created
	if !t.Ended.IsZero() {
		at = t.Ended
	}
	return shown(t.ID, t.Context, t.State, t.Reply, at, artifacts)
}

func (t task) pushView() object {
	return object{"configId": t.PushID, "taskId": t.ID, "createdAt": stamp(t.Created), "pushNotificationConfig": object{"url": t.Push}}
}

// tasks stores active and recent completed A2A tasks, evicting old completed entries past endedTasks.
type tasks struct {
	mu       sync.Mutex
	order    []string
	held     map[string]*task
	watching map[string][]chan struct{}
	// Signals the orphan monitor when a new task is created.
	made chan struct{}
}

func newTasks() *tasks {
	return &tasks{held: map[string]*task{}, watching: map[string][]chan struct{}{}, made: make(chan struct{}, 1)}
}

func (s *tasks) create(id, context, peer string) task {
	s.mu.Lock()
	defer s.mu.Unlock()
	made := &task{ID: id, Context: context, Peer: peer, State: submitted, Created: time.Now()}
	s.held[id] = made
	s.order = append(s.order, id)
	select {
	case s.made <- struct{}{}:
	default:
	}
	return *made
}

func (s *tasks) get(id string) (task, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if found := s.held[id]; found != nil {
		return *found, true
	}
	return task{}, false
}

// set updates a non-terminal task's state.
func (s *tasks) set(id, state string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if found := s.held[id]; found != nil && !ended(found.State) {
		found.State = state
	}
}

// complete transitions a task to a terminal state and notifies all watchers.
func (s *tasks) complete(id, state, reply string) (task, bool) {
	s.mu.Lock()
	found := s.held[id]
	if found == nil || ended(found.State) {
		s.mu.Unlock()
		return task{}, false
	}
	found.State, found.Reply, found.Ended = state, reply, time.Now()
	waiting := s.watching[id]
	delete(s.watching, id)
	over := -endedTasks
	for _, other := range s.order {
		if ended(s.held[other].State) {
			over++
		}
	}
	for at := 0; over > 0 && at < len(s.order); {
		if other := s.order[at]; ended(s.held[other].State) && other != id {
			delete(s.held, other)
			s.order = slices.Delete(s.order, at, at+1)
			over--
			continue
		}
		at++
	}
	out := *found
	s.mu.Unlock()
	for _, told := range waiting {
		close(told)
	}
	return out, true
}

// watch returns a channel that closes when task id finishes, or nil if unknown.
func (s *tasks) watch(id string) <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	found := s.held[id]
	if found == nil {
		return nil
	}
	told := make(chan struct{})
	if ended(found.State) {
		close(told)
		return told
	}
	s.watching[id] = append(s.watching[id], told)
	return told
}

// list returns a paginated slice of tasks matching optional context and state filters, newest first.
func (s *tasks) list(context, state string, size, offset int) ([]task, int, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var all []task
	for at := len(s.order) - 1; at >= 0; at-- {
		one := s.held[s.order[at]]
		if (context == "" || one.Context == context) && (state == "" || one.State == state) {
			all = append(all, *one)
		}
	}
	size = max(1, min(size, 100))
	offset = min(max(offset, 0), len(all))
	page := all[offset:min(offset+size, len(all))]
	next := 0
	if offset+size < len(all) {
		next = offset + size
	}
	return page, next, len(all)
}

// peerOf returns the peer from the most recent task in context.
func (s *tasks) peerOf(context string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	for at := len(s.order) - 1; at >= 0; at-- {
		if one := s.held[s.order[at]]; one.Context == context {
			return one.Peer
		}
	}
	return ""
}

// push stores a push notification callback URL for task id.
func (s *tasks) push(id, address string) (task, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	found := s.held[id]
	if found == nil {
		return task{}, false
	}
	found.Push, found.PushID = address, fresh("cfg")
	return *found, true
}

// pushed returns the push config for task id if it matches config.
func (s *tasks) pushed(id, config string) (task, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	found := s.held[id]
	if found == nil || found.Push == "" || config != "" && found.PushID != config {
		return task{}, false
	}
	return *found, true
}

func (s *tasks) unpush(id, config string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	found := s.held[id]
	if found == nil || found.Push == "" || config != "" && found.PushID != config {
		return false
	}
	found.Push, found.PushID = "", ""
	return true
}

// takePush consumes and returns the push URL for task id.
func (s *tasks) takePush(id string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	found := s.held[id]
	if found == nil {
		return ""
	}
	address := found.Push
	found.Push = ""
	return address
}

// orphans fails unwaited tasks past the limit, and returns when the next one is due.
func (s *tasks) orphans(limit time.Duration, active func(id string) bool) ([]string, time.Time) {
	s.mu.Lock()
	var stale []string
	var next time.Time
	soon := func(at time.Time) {
		if next.IsZero() || at.Before(next) {
			next = at
		}
	}
	now := time.Now()
	for _, id := range s.order {
		one := s.held[id]
		if ended(one.State) {
			continue
		}
		switch due := one.Created.Add(limit); {
		case due.After(now):
			soon(due)
		case active(id):
			// Defer failing tasks that still have an active waiter.
			soon(now.Add(orphanEvery))
		default:
			stale = append(stale, id)
		}
	}
	s.mu.Unlock()
	var out []string
	for _, id := range stale {
		if _, ok := s.complete(id, failed, "[task orphaned, no reply produced]"); ok {
			out = append(out, id)
		}
	}
	return out, next
}
