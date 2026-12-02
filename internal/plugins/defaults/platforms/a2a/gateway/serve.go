package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/gateway/wire"
	"github.com/nickheyer/icebath/v2/internal/web"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Largest request taken, and how often a caller that follows a task is sent a line so its connection stays open
const (
	mostBody  = 1 << 20
	keepAlive = 5 * time.Second
)

// What each request is called, under the names the protocol had over its versions; the first of each is the one of version 1.0
var methods = map[string][]string{
	"send":       {"SendMessage", "message/send"},
	"stream":     {"SendStreamingMessage", "message/stream"},
	"get":        {"GetTask", "tasks/get"},
	"list":       {"ListTasks", "tasks/list"},
	"cancel":     {"CancelTask", "tasks/cancel"},
	"subscribe":  {"SubscribeToTask", "tasks/subscribe"},
	"pushSet":    {"CreateTaskPushNotificationConfig", "tasks/pushNotificationConfig/create", "tasks/pushNotificationConfig/set", "tasks/pushNotification/set"},
	"pushGet":    {"GetTaskPushNotificationConfig", "tasks/pushNotificationConfig/get"},
	"pushList":   {"ListTaskPushNotificationConfigs", "tasks/pushNotificationConfig/list"},
	"pushDelete": {"DeleteTaskPushNotificationConfig", "tasks/pushNotificationConfig/delete"},
}

// The request a name stands for, and whether the name is the one of version 1.0
func method(name string) (string, bool) {
	for request, names := range methods {
		for i, known := range names {
			if known == name {
				return request, i == 0
			}
		}
	}
	return "", false
}

// Answers with the payload as JSON
func reply(w http.ResponseWriter, status int, payload any) {
	body, _ := json.Marshal(payload)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(status)
	w.Write(body)
}

// The address a request came from, as the caller is known by it
func caller(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if rest, mapped := strings.CutPrefix(host, "::ffff:"); mapped && strings.Contains(rest, ".") {
		return rest
	}
	return strs.Filled(host, "unknown")
}

// Answers a request at the address: by the agent of this icebath whose path it starts with, by an agent another icebath of this computer
// serves under that path, else by the agent at the top, which a request may name another agent to by its tenant
func (e *exchange) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a, path := e.routed(r.URL.Path)
	head, _, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	if slug := slugOf(head); (a == nil || a.slug == "") && slug != "" && !reserved[slug] && e.handOn(w, r, nil, slug, "") {
		return
	}
	if a == nil && e.handOn(w, r, nil, "", "") {
		return
	}
	if a == nil {
		if r.Method == http.MethodPost {
			e.named(w, r)
			return
		}
		reply(w, http.StatusNotFound, object{"error": "not found"})
		return
	}
	if !a.allows(w, r) {
		return
	}
	switch r.Method {
	case http.MethodGet:
		a.get(w, r, strs.Filled(strings.TrimRight(path, "/"), "/"))
	case http.MethodPost:
		a.post(w, r, nil)
	default:
		w.Header().Set("Allow", "GET, POST")
		reply(w, http.StatusMethodNotAllowed, object{"error": "method not allowed"})
	}
}

// Answers a request at a path no agent of this icebath sits under, by the agent the request names by its tenant: one of this icebath, or
// one another icebath of this computer serves here
func (e *exchange) named(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, mostBody+1))
	var asked struct {
		Params struct {
			Tenant string `json:"tenant"`
		} `json:"params"`
	}
	if err == nil && len(raw) <= mostBody && json.Unmarshal(raw, &asked) == nil {
		if tenant := slugOf(asked.Params.Tenant); tenant != "" {
			if a := e.tenant(tenant); a != nil {
				if a.allows(w, r) {
					a.post(w, r, raw)
				}
				return
			}
			if e.handOn(w, r, raw, tenant, "/"+tenant+r.URL.Path) {
				return
			}
		}
	}
	reply(w, http.StatusNotFound, object{"error": "not found"})
}

// Whether the request may reach the agent, a request refused answered: an agent no token guards answers this computer alone, so the
// request has to come from it and has to name it, which a page that was pointed at this computer under another name does not
func (a *agent) allows(w http.ResponseWriter, r *http.Request) bool {
	if a.security.local() && (!loopback(caller(r)) || !namesHere(r.Host, a.public)) {
		reply(w, http.StatusForbidden, failure(nil, errUnauthorized, "Host must be a loopback name or the A2A_PUBLIC_URL host (no A2A token configured)"))
		return false
	}
	return true
}

// Who sent a request the agent takes, false for one it refused, which is answered: whoever sent it has to prove who they are, and while
// no token guards the agent, a request a browser made is refused, as a page a person has open must not ask the agent on their behalf
func (a *agent) sender(w http.ResponseWriter, r *http.Request) (string, bool) {
	who, ok := a.security.authenticate(r.Header.Get("Authorization"), caller(r))
	if !ok {
		reply(w, http.StatusUnauthorized, failure(nil, errUnauthorized, "unauthorized"))
		return "", false
	}
	if a.security.local() {
		if why := browserRefusal(r.Header); why != "" {
			reply(w, http.StatusForbidden, failure(nil, errUnauthorized, why))
			return "", false
		}
	}
	return who, true
}

// Answers what is asked of the agent without a task: its card, how it is doing with the agents served beside it for whoever may ask it,
// and what it counted
func (a *agent) get(w http.ResponseWriter, r *http.Request, path string) {
	switch path {
	case "/.well-known/agent.json", "/.well-known/agent-card.json":
		reply(w, http.StatusOK, a.card(r))
	case "/metrics":
		reply(w, http.StatusOK, a.metrics.snapshot())
	case "/", "/health":
		health := object{"status": "ok", "agent": a.name}
		if _, known := a.security.authenticate(r.Header.Get("Authorization"), caller(r)); known {
			health["served_agents"] = a.exchange.summary(r)
		}
		reply(w, http.StatusOK, health)
	default:
		reply(w, http.StatusNotFound, object{"error": "not found"})
	}
}

// Takes one request, its body given when it was read already: whoever sent it has to prove who they are, stay within their share of
// requests and be an agent the profile takes requests of
func (a *agent) post(w http.ResponseWriter, r *http.Request, raw []byte) {
	who, ok := a.sender(w, r)
	if !ok {
		return
	}
	if raw == nil {
		var err error
		if raw, err = io.ReadAll(io.LimitReader(r.Body, mostBody+1)); err != nil {
			reply(w, http.StatusBadRequest, failure(nil, errParse, "parse error"))
			return
		}
	}
	if len(raw) > mostBody {
		reply(w, http.StatusRequestEntityTooLarge, failure(nil, errParse, "payload too large"))
		return
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		raw = []byte("{}")
	}
	var request any
	if !utf8.Valid(raw) || json.Unmarshal(raw, &request) != nil {
		reply(w, http.StatusBadRequest, failure(nil, errParse, "parse error"))
		return
	}
	asked, isObject := request.(object)
	if !isObject {
		reply(w, http.StatusBadRequest, failure(nil, errParams, "JSON-RPC request must be an object"))
		return
	}
	id := asked["id"]
	params, isObject := asked["params"].(object)
	if asked["params"] == nil {
		params, isObject = object{}, true
	}
	name := text(asked["method"])
	which, current := method(name)
	version := strings.TrimSpace(r.Header.Get("A2A-Version"))
	served := a
	switch {
	case !isObject:
		reply(w, http.StatusOK, failure(id, errParams, "params must be an object"))
		return
	case version != "" && version != "1.0" && version != "1.0.0":
		reply(w, http.StatusOK, failure(id, errParams, "unsupported A2A-Version: "+version))
		return
	}
	// A request at the top may name the agent it is for by its path among those served at the address, here or by another icebath
	if tenant := slugOf(text(params["tenant"])); tenant != "" && tenant != a.slug {
		named := a.exchange.tenant(tenant)
		if named == nil && a.slug == "" && a.exchange.handOn(w, r, raw, tenant, "/"+tenant+r.URL.Path) {
			return
		}
		if named == nil || a.slug != "" {
			reply(w, http.StatusBadRequest, failure(id, errParams, fmt.Sprintf("tenant %q does not match routed agent %s", tenant, strs.Filled(a.slug, "default"))))
			return
		}
		// The agent named answers by its own rules
		if !named.allows(w, r) {
			return
		}
		if who, ok = named.sender(w, r); !ok {
			return
		}
		served = named
	}
	switch {
	case !served.limiter.allow(who):
		served.metrics.limited.Add(1)
		reply(w, http.StatusTooManyRequests, failure(id, errRateLimited, "rate limit exceeded"))
	case !served.security.trusts(who):
		reply(w, http.StatusForbidden, failure(id, errUntrusted, fmt.Sprintf("peer %q not trusted", who)))
	case which == "":
		reply(w, http.StatusOK, failure(id, errMethod, "method not found: "+name))
	case which == "send":
		reply(w, http.StatusOK, served.send(r.Context(), id, params, who, current))
	case which == "stream":
		served.stream(w, r, id, params, who)
	case which == "subscribe":
		served.subscribe(w, r, id, params)
	default:
		reply(w, http.StatusOK, served.manage(which, id, params))
	}
}

// Starts a task for what another agent asked: the message goes to the profile's agent as one written in the chat of the talk, and the
// request waits for the answer. A task that can't start comes back ended, with why
func (a *agent) begin(params object, peer string) (object, *waiting) {
	said := said(params)
	talk, message := contextOf(params), messageID(params)
	if talk == "" {
		talk = fresh("ctx")
		if message != "" {
			talk = conversation(a.slug+"\x00"+peer, message)
		}
	}
	// A message an agent sends again, having heard no answer, is no further request of the talk
	again := message != "" && a.again(talk+"\x00"+message)
	id := fresh("task")
	created := a.tasks.create(id, talk, peer)
	end := func(state, why string) (object, *waiting) {
		a.tasks.complete(id, state, "")
		if state == failed {
			a.metrics.failed.Add(1)
		}
		return shown(id, talk, state, why, created.Created, true), nil
	}
	if !again {
		if taken := a.turns.track(talk); taken > a.maxTurns {
			a.metrics.loops.Add(1)
			a.link.Log().Warn().Str("talk", talk).Int("requests", taken).
				Msg("Two agents went on answering each other, so their talk was cut off")
			return end(rejected, fmt.Sprintf("Anti-loop protection: context %s exceeded %d turns. Start a new context or increase "+
				"A2A_MAX_PINGPONG_TURNS.", talk, a.maxTurns))
		}
	}
	if said == "" {
		return end(rejected, "Empty task — nothing to do.")
	}
	a.records.audit("inbound", peer, id, said)
	if !again {
		a.records.keep(talk, "user", said, id)
		a.metrics.inbound.Add(1)
	}
	if config, ok := params["configuration"].(object); ok {
		if push, ok := config["taskPushNotificationConfig"].(object); ok {
			address := text(push["url"])
			if nested, ok := push["pushNotificationConfig"].(object); ok && address == "" {
				address = text(nested["url"])
			}
			if address != "" {
				a.tasks.push(id, address)
			}
		}
	}
	w := a.await(id, talk, peer)
	a.tasks.set(id, working)
	a.link.Receive(gateway.Message{ID: id, Chat: gateway.Chat{ID: talk, Kind: gateway.Direct, Title: "a2a:" + peer},
		From: gateway.Person{ID: peer, Name: peer}, Text: framed(peer, said), Mentioned: true})
	return nil, w
}

// Ends the wait of a request: the task takes the standing the answer gives it, the answer is kept, and whoever asked to be told of the
// end at an address of theirs is told. An answer that starts by saying it needs more leaves the task waiting on whoever asked
func (a *agent) finish(w *waiting, state, said string) (string, string) {
	a.forget(w)
	said = a.records.redacted(said)
	if trimmed := strings.TrimLeftFunc(said, unicode.IsSpace); state == completed && len(trimmed) >= len(inputMarker) &&
		strings.EqualFold(trimmed[:len(inputMarker)], inputMarker) {
		state, said = inputRequired, strings.TrimSpace(trimmed[len(inputMarker):])
	}
	a.records.keep(w.talk, "agent", said, w.task)
	a.records.audit("outbound", w.peer, w.task, said)
	if state == completed || state == inputRequired {
		a.metrics.outbound.Add(1)
		a.metrics.done.Add(1)
		a.metrics.answered(time.Since(w.began))
	} else {
		a.metrics.failed.Add(1)
	}
	a.tasks.complete(w.task, state, said)
	go a.notify(w.task, w.talk, state, said)
	return state, said
}

// Tells the address a caller named how the task ended, signed so the caller knows who says so
func (a *agent) notify(task, talk, state, said string) {
	address := a.tasks.takePush(task)
	if address == "" {
		return
	}
	if !safeCallback(address, a.security.local()) {
		a.metrics.pushFailed.Add(1)
		a.link.Log().Warn().Str("address", address).
			Msg("A notice of a task was not sent, as the address it was asked to go to is inside this network")
		return
	}
	signature, body := a.security.sign(statusUpdate(task, talk, state, strs.Clip(said, 2000)))
	sending, cancel := context.WithTimeout(a.link.Context(), 10*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(sending, http.MethodPost, address, bytes.NewReader(body))
	if err == nil {
		request.Header.Set("Content-Type", "application/json")
		if signature != "" {
			request.Header.Set("X-A2A-Signature", signature)
		}
		err = wire.Do(a.notices(request.URL.Hostname()), request, nil)
	}
	if err != nil {
		a.metrics.pushFailed.Add(1)
		a.link.Log().Warn().Str("address", address).Err(err).Msg("A notice of a task could not be sent")
		return
	}
	a.metrics.pushed.Add(1)
}

// Client a notice is sent with: one that checks that no address it reaches, redirects included, is inside this computer's network, or for
// a notice to this computer itself, which only an agent no token guards sends, one that follows no redirect
func (a *agent) notices(host string) *http.Client {
	if !loopback(host) {
		return web.Client(a.link.Config, 0, true)
	}
	client := a.link.Client(0)
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return client
}

// Waits for the answer of a request: until it comes, the caller goes away, or the agent took longer than the profile lets a request wait
func (a *agent) answered(ctx context.Context, w *waiting, each func(interim string) error, alive func() error) (string, string) {
	limit := time.NewTimer(time.Until(w.began.Add(a.replyWait)))
	defer limit.Stop()
	beat := time.NewTicker(keepAlive)
	defer beat.Stop()
	for {
		select {
		case <-w.done:
			// What the agent wrote on the way to its answer is told before the answer
			for each != nil {
				select {
				case said := <-w.interim:
					each(said)
					continue
				default:
				}
				break
			}
			return w.state, w.reply
		case <-limit.C:
			return failed, "[agent did not reply in time]"
		case <-ctx.Done():
			return failed, "[client disconnected]"
		case said := <-w.interim:
			if each != nil && each(said) != nil {
				return failed, "[client disconnected]"
			}
		case <-beat.C:
			if alive != nil && alive() != nil {
				return failed, "[client disconnected]"
			}
		}
	}
}

// Answers a request that waits for the whole answer
func (a *agent) send(ctx context.Context, id any, params object, peer string, current bool) object {
	task, w := a.begin(params, peer)
	if task == nil {
		state, said := a.answered(ctx, w, nil, nil)
		state, said = a.finish(w, state, said)
		task = shown(w.task, w.talk, state, said, time.Now(), true)
	}
	if current {
		return result(id, object{"task": task})
	}
	return result(id, task)
}

// What a caller that follows a task is sent, one event to a line
type events struct {
	w  http.ResponseWriter
	id any
}

func (e events) open() {
	e.w.Header().Set("Content-Type", "text/event-stream")
	e.w.Header().Set("Cache-Control", "no-cache")
	e.w.Header().Set("Connection", "close")
	e.w.WriteHeader(http.StatusOK)
	http.NewResponseController(e.w).Flush()
}

func (e events) write(line string) error {
	if _, err := io.WriteString(e.w, line); err != nil {
		return err
	}
	return http.NewResponseController(e.w).Flush()
}

func (e events) event(payload object) error {
	body, _ := json.Marshal(result(e.id, payload))
	return e.write("data: " + string(body) + "\n\n")
}

func (e events) alive() error {
	return e.write(": keepalive\n\n")
}

// Says how a task ended: what the agent made, when it made anything, and then the standing the task took
func (e events) end(task, talk, state, said string) error {
	if said != "" && state == completed {
		if err := e.event(artifactUpdate(task, talk, said)); err != nil {
			return err
		}
		said = ""
	}
	if err := e.event(statusUpdate(task, talk, state, said)); err != nil {
		return err
	}
	return e.write(": done\n\n")
}

// Answers a request that follows its task as it goes: the task as it starts, what the agent writes on the way, and how it ends
func (a *agent) stream(w http.ResponseWriter, r *http.Request, id any, params object, peer string) {
	a.metrics.streams.Add(1)
	out := events{w: w, id: id}
	out.open()
	task, waiter := a.begin(params, peer)
	if task != nil {
		status, _ := task["status"].(object)
		message, _ := status["message"].(object)
		out.end(text(task["id"]), text(task["contextId"]), text(status["state"]), said(object{"message": message}))
		return
	}
	state, reply := failed, "[client disconnected]"
	if out.event(object{"task": shown(waiter.task, waiter.talk, submitted, "", time.Now(), false)}) == nil &&
		out.event(statusUpdate(waiter.task, waiter.talk, working, "")) == nil {
		state, reply = a.answered(r.Context(), waiter, func(interim string) error {
			return out.event(statusUpdate(waiter.task, waiter.talk, working, a.records.redacted(interim)))
		}, out.alive)
	}
	state, reply = a.finish(waiter, state, reply)
	out.end(waiter.task, waiter.talk, state, reply)
}

// Answers a request that follows a task started before, until the task ends
func (a *agent) subscribe(w http.ResponseWriter, r *http.Request, id any, params object) {
	name := text(first(params["taskId"], params["id"]))
	found, ok := a.tasks.get(name)
	if !ok {
		reply(w, http.StatusOK, failure(id, errNoTask, "task not found: "+name))
		return
	}
	out := events{w: w, id: id}
	out.open()
	ended := a.tasks.watch(name)
	limit := time.NewTimer(a.replyWait)
	defer limit.Stop()
	beat := time.NewTicker(keepAlive)
	defer beat.Stop()
	for ended != nil {
		select {
		case <-ended:
			ended = nil
		case <-limit.C:
			ended = nil
		case <-r.Context().Done():
			return
		case <-beat.C:
			if out.alive() != nil {
				return
			}
		}
	}
	if now, ok := a.tasks.get(name); ok {
		found = now
	}
	out.end(found.ID, found.Context, found.State, found.Reply)
}

// Answers the requests about tasks that are there: one task, a list of them, one called off, and where notices of one go
func (a *agent) manage(which string, id any, params object) object {
	name := text(first(params["taskId"], params["id"]))
	if which == "list" {
		size, offset := 50, 0
		if asked, err := strconv.Atoi(fmt.Sprint(first(params["pageSize"], 50))); err == nil {
			size = asked
		}
		if asked, err := strconv.Atoi(fmt.Sprint(first(params["pageToken"], 0))); err == nil {
			offset = asked
		}
		page, next, total := a.tasks.list(text(params["contextId"]), text(first(params["status"], params["state"])), size, offset)
		artifacts, _ := params["includeArtifacts"].(bool)
		listed := make([]any, len(page))
		for i, one := range page {
			listed[i] = one.view(artifacts)
		}
		token := ""
		if next != 0 {
			token = strconv.Itoa(next)
		}
		return result(id, object{"tasks": listed, "nextPageToken": token, "pageSize": max(1, min(size, 100)), "totalSize": total})
	}
	if strings.HasPrefix(which, "push") {
		name = text(params["taskId"])
		config := text(first(params["id"], params["configId"]))
		if name == "" {
			return failure(id, errParams, "taskId required")
		}
		switch which {
		case "pushSet":
			held, _ := first(params["pushNotificationConfig"], params["config"]).(object)
			address := text(held["url"])
			if address == "" {
				return failure(id, errParams, "taskId and pushNotificationConfig.url required")
			}
			if kept, ok := a.tasks.push(name, address); ok {
				return result(id, kept.pushView())
			}
			return failure(id, errNoTask, "task not found: "+name)
		case "pushGet":
			if kept, ok := a.tasks.pushed(name, config); ok {
				return result(id, kept.pushView())
			}
		case "pushList":
			configs := []any{}
			if kept, ok := a.tasks.pushed(name, ""); ok {
				configs = append(configs, kept.pushView())
			}
			return result(id, object{"configs": configs, "nextPageToken": ""})
		case "pushDelete":
			if a.tasks.unpush(name, config) {
				return result(id, object{"deleted": true})
			}
		}
		return failure(id, errNoTask, "push config not found for task: "+name)
	}
	found, ok := a.tasks.get(name)
	if !ok {
		return failure(id, errNoTask, "task not found: "+name)
	}
	if which == "cancel" {
		if ended(found.State) {
			return failure(id, errNotCancelable, fmt.Sprintf("task %s already %s", name, found.State))
		}
		a.tasks.complete(name, canceled, "")
		a.turns.reset(found.Context)
		// Whoever waits on the task hears it was called off, and the agent stops writing the answer nobody waits for
		a.mu.Lock()
		for _, w := range a.pending[found.Context] {
			if w.task == name {
				w.resolve(canceled, "")
			}
		}
		a.mu.Unlock()
		a.link.Receive(gateway.Message{Chat: gateway.Chat{ID: found.Context, Kind: gateway.Direct}, From: gateway.Person{ID: found.Peer, Name: found.Peer},
			Stop: true})
		if now, ok := a.tasks.get(name); ok {
			found = now
		}
	}
	return result(id, found.view(true))
}
