package gateway

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// mostBody caps JSON-RPC request sizes; keepAlive is the SSE heartbeat interval.
const (
	mostBody  = 1 << 20
	keepAlive = 5 * time.Second
)

// methods pairs each internal handler name with its A2A v1.0 method name, followed by its legacy method names.
var methods = []struct {
	request string
	names   []string
}{
	{"send", []string{"SendMessage", "message/send"}},
	{"stream", []string{"SendStreamingMessage", "message/stream"}},
	{"get", []string{"GetTask", "tasks/get"}},
	{"list", []string{"ListTasks", "tasks/list"}},
	{"cancel", []string{"CancelTask", "tasks/cancel"}},
	{"subscribe", []string{"SubscribeToTask", "tasks/subscribe"}},
	{"pushSet", []string{"CreateTaskPushNotificationConfig", "tasks/pushNotificationConfig/create", "tasks/pushNotificationConfig/set",
		"tasks/pushNotification/set"}},
	{"pushGet", []string{"GetTaskPushNotificationConfig", "tasks/pushNotificationConfig/get"}},
	{"pushList", []string{"ListTaskPushNotificationConfigs", "tasks/pushNotificationConfig/list"}},
	{"pushDelete", []string{"DeleteTaskPushNotificationConfig", "tasks/pushNotificationConfig/delete"}},
	{"card", []string{"GetExtendedAgentCard", "agent/getAuthenticatedExtendedCard"}},
}

// method returns the internal handler key and whether name is the A2A v1.0 method name.
func method(name string) (string, bool) {
	for _, each := range methods {
		for i, known := range each.names {
			if known == name {
				return each.request, i == 0
			}
		}
	}
	return "", false
}

// reply writes a JSON HTTP response.
func reply(w http.ResponseWriter, status int, payload any) {
	body, _ := json.Marshal(payload)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(status)
	w.Write(body)
}

// caller extracts the normalized client IP address from r.RemoteAddr.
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

// ServeHTTP routes incoming HTTP requests to local agents, forwarded peer inboxes, or tenant-dispatched root handlers.
func (e *exchange) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a, path := e.routed(r.URL.Path)
	head, _, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	if slug := slugOf(head); (a == nil || a.slug == "") && slug != "" && !slices.Contains(reserved, slug) && e.handOn(w, r, nil, slug, "") {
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

// named dispatches root POST requests by JSON params.tenant when no root agent is registered.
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

// allows rejects non-loopback or unexpected Host requests when no token is configured.
func (a *agent) allows(w http.ResponseWriter, r *http.Request) bool {
	if a.security.local() && (!loopback(caller(r)) || !namesHere(r.Host, a.public)) {
		reply(w, http.StatusForbidden, failure(nil, errUnauthorized, "Host must be a loopback name or the A2A_PUBLIC_URL host (no A2A token configured)"))
		return false
	}
	return true
}

// sender authenticates the request and rejects browser requests when no token is configured.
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

// get serves agent cards, metrics, and health status endpoints.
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

// post validates, authenticates, rate-limits, and dispatches JSON-RPC A2A requests.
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
	// Dispatch root requests specifying params.tenant to the matching local or forwarded agent.
	if tenant := slugOf(text(params["tenant"])); tenant != "" && tenant != a.slug {
		named := a.exchange.tenant(tenant)
		if named == nil && a.slug == "" && a.exchange.handOn(w, r, raw, tenant, "/"+tenant+r.URL.Path) {
			return
		}
		if named == nil || a.slug != "" {
			reply(w, http.StatusBadRequest, failure(id, errParams, fmt.Sprintf("tenant %q does not match routed agent %s", tenant, strs.Filled(a.slug, "default"))))
			return
		}
		// Enforce the target tenant's own security rules.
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
	case (which == "send" || which == "stream") && !served.callable(pushOf(params)):
		reply(w, http.StatusOK, failure(id, errParams, refusedPush))
	case which == "send":
		reply(w, http.StatusOK, served.send(r.Context(), id, params, who, current))
	case which == "stream":
		served.stream(w, r, id, params, who)
	case which == "subscribe":
		served.subscribe(w, r, id, params)
	case which == "card":
		reply(w, http.StatusOK, result(id, served.extended(r)))
	default:
		reply(w, http.StatusOK, served.manage(which, id, params))
	}
}

// admission derives the ID that recognizes a resend of message in talk.
func admission(talk, message string) string {
	sum := sha256.Sum256([]byte(talk + "\x00" + message))
	return "a2a-msg:" + hex.EncodeToString(sum[:])
}

// refusedPush is the error for a push notification URL that safeCallback refuses.
const refusedPush = "push notification URL refused: it must be an http or https URL without credentials whose host is not private, " +
	"or a loopback host when no A2A token is configured"

// callable reports whether address is empty or a push callback this agent may notify.
func (a *agent) callable(address string) bool {
	return address == "" || safeCallback(a.link.Config, address, a.security.local())
}

// pushOf returns the callback URL an inbound message's configuration registers inline, across A2A versions.
func pushOf(params object) string {
	config, _ := params["configuration"].(object)
	push, _ := config["taskPushNotificationConfig"].(object)
	if address := text(push["url"]); address != "" {
		return address
	}
	nested, _ := push["pushNotificationConfig"].(object)
	return text(nested["url"])
}

// begin validates and dispatches an inbound A2A task to the profile's agent. It returns a finished task when the request ends at once,
// a waiter for a dispatched task, or the ID of the task that already accepted the same message when this request is a resend of it,
// so a retry after a timeout finds the accepted work instead of starting another turn.
func (a *agent) begin(params object, peer string) (object, *waiting, string) {
	said := said(params)
	talk, message := contextOf(params), messageID(params)
	if talk == "" {
		talk = fresh("ctx")
		if message != "" {
			talk = conversation(a.slug+"\x00"+peer, message)
		}
	}
	id := fresh("task")
	asked, _ := params["message"].(object)
	input, again := "", false
	if message == "" {
		a.tasks.create(id, talk, peer, asked)
	} else {
		// The task is created as it is recorded for the message, before any disk read, so a concurrent resend attaches to it.
		input = admission(talk, message)
		prior, seen := a.tasks.admit(input, id, talk, peer, asked)
		if prior != "" {
			if address := pushOf(params); address != "" {
				a.tasks.push(prior, address)
			}
			return nil, nil, prior
		}
		// The memory of accepted requests misses a resend after a restart or an eviction, and the transcript still knows it. A turn that
		// settled there settles this task the same way, and one cut off before it settled runs again.
		accepted, state, answer := a.records.admitted(talk, input)
		if accepted && settled(state) {
			a.tasks.complete(id, state, answer)
			return nil, nil, id
		}
		again = seen || accepted
	}
	created, _ := a.tasks.get(id)
	end := func(state, why string) (object, *waiting, string) {
		if !again {
			a.tasks.unadmit(input)
		}
		a.tasks.complete(id, state, "")
		if state == failed {
			a.metrics.failed.Add(1)
		}
		return shown(id, talk, state, why, created.Created, true), nil, ""
	}
	if !again {
		if taken := a.turns.track(talk); taken > a.maxTurns {
			a.metrics.loops.Add(1)
			a.link.Log().Warn().Str("talk", talk).Int("requests", taken).
				Msg("A2A exchange exceeded turn limit")
			return end(rejected, fmt.Sprintf("Anti-loop protection: context %s exceeded %d turns. Start a new context or increase "+
				"A2A_MAX_PINGPONG_TURNS.", talk, a.maxTurns))
		}
	}
	if said == "" {
		return end(rejected, "Empty task, nothing to do.")
	}
	a.records.audit("inbound", peer, id, said)
	if !again {
		a.records.keep(talk, "user", said, id, input, "")
		a.metrics.inbound.Add(1)
	}
	if address := pushOf(params); address != "" {
		a.tasks.push(id, address)
	}
	w := a.await(id, talk, peer)
	a.tasks.set(id, working)
	a.link.Receive(gateway.Message{ID: id, Chat: gateway.Chat{ID: talk, Kind: gateway.Direct, Title: "a2a:" + peer},
		From: gateway.Person{ID: peer, Name: peer}, Text: framed(peer, said), Files: a.attachments(params), Mentioned: true})
	return nil, w, ""
}

// follow waits until task id ends, the reply timeout passes, or ctx ends, sending keepalives through alive, and returns the task as it
// then stands. It reports false when the task is unknown or the caller went away.
func (a *agent) follow(ctx context.Context, id string, alive func() error) (task, bool) {
	ended := a.tasks.watch(id)
	if ended == nil {
		return task{}, false
	}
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
		case <-ctx.Done():
			return task{}, false
		case <-beat.C:
			if alive != nil && alive() != nil {
				return task{}, false
			}
		}
	}
	return a.tasks.get(id)
}

// attachments turns the file parts of an inbound message into gateway files across A2A versions. URL parts are downloaded by the
// gateway through its private-address guard, and inline base64 parts are staged under the platform folder, which the gateway moves
// into the media cache.
func (a *agent) attachments(params object) []gateway.File {
	message, ok := params["message"].(object)
	if !ok {
		message = params
	}
	parts, _ := message["parts"].([]any)
	var out []gateway.File
	for _, one := range parts {
		part, ok := one.(object)
		if !ok {
			continue
		}
		name, kind := text(first(part["filename"], part["name"])), text(first(part["mediaType"], part["mimeType"]))
		address, raw := text(part["url"]), text(part["raw"])
		if file, ok := part["file"].(object); ok {
			name, kind = strs.Filled(name, text(file["name"])), strs.Filled(kind, text(file["mimeType"]))
			address = strs.Filled(address, text(first(file["fileWithUri"], file["uri"])))
			raw = strs.Filled(raw, text(first(file["fileWithBytes"], file["bytes"])))
		}
		switch {
		case address != "":
			parsed, err := url.Parse(address)
			if err != nil || parsed.Scheme != "http" && parsed.Scheme != "https" || parsed.Host == "" {
				continue
			}
			name = strs.Filled(name, path.Base(parsed.Path))
			if name == "/" || name == "." {
				name = ""
			}
			out = append(out, gateway.File{Kind: kindOf(name, kind), Name: name, MIME: kind, URL: address})
		case raw != "":
			staged, err := a.stage(name, kind, raw)
			if err != nil {
				a.link.Log().Warn().Err(err).Str("file", name).Msg("Failed to save a file sent by an A2A peer")
				continue
			}
			out = append(out, staged)
		}
	}
	return out
}

// kindOf classifies an attachment by its media type, falling back to its file extension.
func kindOf(name, media string) string {
	switch major, _, _ := strings.Cut(strings.ToLower(media), "/"); major {
	case "image":
		return gateway.Image
	case "audio":
		return gateway.Audio
	case "video":
		return gateway.Video
	}
	return gateway.KindOf(name)
}

// stage decodes a base64 file part into a fresh folder under the platform folder.
func (a *agent) stage(name, media, raw string) (gateway.File, error) {
	raw = strings.TrimSpace(raw)
	var data []byte
	var err error
	for _, encoding := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		if data, err = encoding.DecodeString(raw); err == nil {
			break
		}
	}
	if err != nil {
		return gateway.File{}, fmt.Errorf("the file is not valid base64: %w", err)
	}
	name = path.Base(strings.ReplaceAll(strings.TrimSpace(name), "\\", "/"))
	if name == "" || name == "." || name == ".." || name == "/" || strings.ContainsAny(name, "\x00:") {
		name = "attachment"
		if extensions, _ := mime.ExtensionsByType(media); len(extensions) > 0 {
			name += extensions[0]
		}
	}
	folder := filepath.Join(a.link.Folder(), "incoming", strs.Random(12))
	if err := os.MkdirAll(folder, 0o700); err != nil {
		return gateway.File{}, err
	}
	target := filepath.Join(folder, name)
	if err := os.WriteFile(target, data, 0o600); err != nil {
		os.RemoveAll(folder)
		return gateway.File{}, err
	}
	return gateway.File{Kind: kindOf(name, media), Name: name, MIME: media, Size: int64(len(data)), Path: target}, nil
}

// finish finalizes a task, redacts and persists the reply, updates metrics, and sends any push notification.
func (a *agent) finish(w *waiting, state, said string) (string, string) {
	a.forget(w)
	said = a.records.redacted(said)
	if trimmed := strings.TrimLeftFunc(said, unicode.IsSpace); state == completed && len(trimmed) >= len(inputMarker) &&
		strings.EqualFold(trimmed[:len(inputMarker)], inputMarker) {
		state, said = inputRequired, strings.TrimSpace(trimmed[len(inputMarker):])
	}
	a.records.keep(w.talk, "agent", said, w.task, "", state)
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

// notify delivers a signed push notification when a task reaches a terminal state.
func (a *agent) notify(task, talk, state, said string) {
	address := a.tasks.takePush(task)
	if address == "" {
		return
	}
	if !safeCallback(a.link.Config, address, a.security.local()) {
		a.metrics.pushFailed.Add(1)
		a.link.Log().Warn().Str("address", address).
			Msg("Skipped A2A push notification because the callback address is not allowed")
		return
	}
	signature, body := a.security.sign(statusUpdate(task, talk, state, said))
	sending, cancel := context.WithTimeout(a.link.Context(), 10*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(sending, http.MethodPost, address, bytes.NewReader(body))
	if err == nil {
		request.Header.Set("Content-Type", "application/json")
		if signature != "" {
			request.Header.Set("X-A2A-Signature", signature)
		}
		// A loopback callback passed the check only in local mode, and every other one goes through the private-address guard.
		client := a.pushes
		if loopback(request.URL.Hostname()) {
			client = a.nearby
		}
		// Only the status matters: the callback's body is never read, so a hostile receiver cannot stream data back at the agent.
		var response *http.Response
		if response, err = client.Do(request); err == nil {
			response.Body.Close()
			if response.StatusCode/100 != 2 {
				err = fmt.Errorf("the callback answered HTTP %d", response.StatusCode)
			}
		}
	}
	if err != nil {
		a.metrics.pushFailed.Add(1)
		a.link.Log().Warn().Str("address", address).Err(err).Msg("Failed to deliver A2A push notification")
		return
	}
	a.metrics.pushed.Add(1)
}

// answered blocks until w completes or the reply timeout passes, streaming interim chunks through each and keepalives through alive.
// It reports false when ctx ends or the caller stops reading first, which leaves the turn running for settle to finish.
func (a *agent) answered(ctx context.Context, w *waiting, each func(interim string) error, alive func() error) (string, string, bool) {
	limit := time.NewTimer(time.Until(w.began.Add(a.replyWait)))
	defer limit.Stop()
	beat := time.NewTicker(keepAlive)
	defer beat.Stop()
	for {
		select {
		case <-w.done:
			// Flush any remaining interim updates into the history and the stream before returning the final result.
			for drained := false; !drained; {
				select {
				case said := <-w.interim:
					a.tasks.note(w.task, a.records.redacted(said))
					if each != nil {
						each(said)
					}
				default:
					drained = true
				}
			}
			return w.state, w.reply, true
		case <-limit.C:
			return failed, "[agent did not reply in time]", true
		case <-ctx.Done():
			return "", "", false
		case said := <-w.interim:
			a.tasks.note(w.task, a.records.redacted(said))
			if each != nil && each(said) != nil {
				return "", "", false
			}
		case <-beat.C:
			if alive != nil && alive() != nil {
				return "", "", false
			}
		}
	}
}

// settle waits for a turn whose caller went away and finishes its task, so the turn keeps running and a resend attaches to it. The
// reply timeout still applies, and the turn fails when the agent closes first.
func (a *agent) settle(w *waiting) {
	state, said, ok := a.answered(a.running, w, nil, nil)
	if !ok {
		state, said = failed, "[agent shutting down]"
	}
	a.finish(w, state, said)
}

// send handles synchronous SendMessage requests.
func (a *agent) send(ctx context.Context, id any, params object, peer string, current bool) object {
	configured, _ := params["configuration"].(object)
	history := historyLength(configured["historyLength"])
	task, w, prior := a.begin(params, peer)
	switch {
	case prior != "":
		found, ok := a.follow(ctx, prior, nil)
		if !ok {
			return failure(id, errNoTask, "task not found: "+prior)
		}
		task = found.view(true, history)
	case task == nil:
		state, said, ok := a.answered(ctx, w, nil, nil)
		if ok {
			state, said = a.finish(w, state, said)
		} else {
			// The caller went away: the turn keeps running, and this answer only reaches a closed connection.
			go a.settle(w)
			state = working
		}
		task = shown(w.task, w.talk, state, said, time.Now(), true)
		if kept, ok := a.tasks.get(w.task); ok {
			task = kept.view(true, history)
		}
	}
	if current {
		return result(id, object{"task": task})
	}
	return result(id, task)
}

// events writes Server-Sent Events for streaming A2A tasks.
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

// end emits the final artifact (if completed), status update, and done marker.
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

// stream handles SendStreamingMessage requests over SSE.
func (a *agent) stream(w http.ResponseWriter, r *http.Request, id any, params object, peer string) {
	a.metrics.streams.Add(1)
	out := events{w: w, id: id}
	out.open()
	task, waiter, prior := a.begin(params, peer)
	switch {
	case prior != "":
		// A resend streams the accepted task to its end instead of starting another one.
		if found, ok := a.tasks.get(prior); ok && out.event(object{"task": found.view(false, 0)}) == nil {
			if found, ok = a.follow(r.Context(), prior, out.alive); ok {
				out.end(found.ID, found.Context, found.State, found.Reply)
			}
		}
		return
	case task != nil:
		status, _ := task["status"].(object)
		message, _ := status["message"].(object)
		out.end(text(task["id"]), text(task["contextId"]), text(status["state"]), said(object{"message": message}))
		return
	}
	state, reply, ok := "", "", false
	if out.event(object{"task": shown(waiter.task, waiter.talk, submitted, "", time.Now(), false)}) == nil &&
		out.event(statusUpdate(waiter.task, waiter.talk, working, "")) == nil {
		state, reply, ok = a.answered(r.Context(), waiter, func(interim string) error {
			return out.event(statusUpdate(waiter.task, waiter.talk, working, a.records.redacted(interim)))
		}, out.alive)
	}
	if !ok {
		// The caller stopped reading: the turn keeps running so a resend attaches to it.
		go a.settle(waiter)
		return
	}
	state, reply = a.finish(waiter, state, reply)
	out.end(waiter.task, waiter.talk, state, reply)
}

// subscribe streams updates for an existing task until it reaches a terminal state.
func (a *agent) subscribe(w http.ResponseWriter, r *http.Request, id any, params object) {
	name := text(first(params["taskId"], params["id"]))
	if _, ok := a.tasks.get(name); !ok {
		reply(w, http.StatusOK, failure(id, errNoTask, "task not found: "+name))
		return
	}
	out := events{w: w, id: id}
	out.open()
	if found, ok := a.follow(r.Context(), name, out.alive); ok {
		out.end(found.ID, found.Context, found.State, found.Reply)
	}
}

// manage handles GetTask, ListTasks, CancelTask, and push notification configuration methods.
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
			listed[i] = one.view(artifacts, historyLength(params["historyLength"]))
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
			if !a.callable(address) {
				return failure(id, errParams, refusedPush)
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
		// Resolve pending waiters and signal the agent to stop processing.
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
	return result(id, found.view(true, historyLength(params["historyLength"])))
}
