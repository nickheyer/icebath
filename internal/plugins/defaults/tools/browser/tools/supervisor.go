package tools

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/browser"
	browserconfig "github.com/lotekrelay/icebath/v2/internal/browser/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	"github.com/lotekrelay/icebath/v2/internal/vault"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const (
	// Maximum consecutive reconnect failures after initial attach before stopping.
	reconnectBudget = 5
	recentDialogs   = 20
	frameEntries    = 30
	oopifDepth      = 2
	bridgeHost      = "icebath-dialog-bridge.invalid"
	bridgePattern   = "http://" + bridgeHost + "/*"
	supervisorStart = 15 * time.Second
	supervisorMax   = 50 << 20
)

// bridgeScript routes alert, confirm, and prompt through synchronous XHR requests intercepted by the supervisor.
const bridgeScript = `
(() => {
  if (window.__icebathDialogBridgeInstalled) return;
  window.__icebathDialogBridgeInstalled = true;
  const ENDPOINT = "http://icebath-dialog-bridge.invalid/";
  function ask(kind, message, defaultPrompt) {
    try {
      const xhr = new XMLHttpRequest();
      const params = new URLSearchParams({
        kind: String(kind || ""),
        message: String(message == null ? "" : message),
        default_prompt: String(defaultPrompt == null ? "" : defaultPrompt),
      });
      xhr.open("GET", ENDPOINT + "?" + params.toString(), false);  // sync
      xhr.send(null);
      if (xhr.status !== 200) return null;
      let parsed;
      try { parsed = JSON.parse(xhr.responseText || ""); } catch (e) { return null; }
      if (kind === "alert") return undefined;
      if (kind === "confirm") return Boolean(parsed && parsed.accept);
      if (kind === "prompt") {
        if (!parsed || !parsed.accept) return null;
        return parsed.prompt_text == null ? "" : String(parsed.prompt_text);
      }
      return null;
    } catch (e) {
      return null;
    }
  }
  window.alert   = function(message) { ask("alert",   message, ""); };
  window.confirm = function(message) {
    const r = ask("confirm", message, "");
    return r === null ? false : Boolean(r);
  };
  window.prompt  = function(message, def) {
    const r = ask("prompt", message, def == null ? "" : def);
    return r === null ? null : String(r);
  };
})();
`

// autoAttach returns the Target.setAutoAttach parameters that attach nested targets flattened onto the same connection.
func autoAttach() map[string]any {
	return map[string]any{"autoAttach": true, "waitForDebuggerOnStart": false, "flatten": true}
}

// navFetchPattern returns the Fetch pattern that intercepts top-level and iframe document requests (including every redirect hop) before
// they load.
func navFetchPattern() map[string]any {
	return map[string]any{"urlPattern": "*", "resourceType": "Document", "requestStage": "Request"}
}

// pageText redacts stored secrets and credential patterns from page or browser text regardless of the redaction toggle.
func pageText(profile, text string) string {
	return redact.Text(profile, text, redact.Mode{Force: true})
}

// pendingDialog represents an open dialog on a frame's CDP session.
type pendingDialog struct {
	ID, Type, Message, DefaultPrompt string
	OpenedAt                         float64
	Session                          string
	FrameID                          any
	// Intercepted Fetch request ID for bridged dialogs, or "" for native dialogs.
	Bridge string
}

// view returns the dialog formatted for tool output with page text redacted.
func (d pendingDialog) view(profile string) map[string]any {
	return map[string]any{"id": d.ID, "type": d.Type, "message": pageText(profile, d.Message), "default_prompt": pageText(profile, d.DefaultPrompt),
		"opened_at": d.OpenedAt, "frame_id": d.FrameID}
}

// dialogRecord records a handled dialog.
type dialogRecord struct {
	ID, Type, Message  string
	OpenedAt, ClosedAt float64
	ClosedBy           string
	FrameID            any
}

// view returns the closed dialog formatted for tool output with page text redacted.
func (r dialogRecord) view(profile string) map[string]any {
	return map[string]any{"id": r.ID, "type": r.Type, "message": pageText(profile, r.Message), "opened_at": r.OpenedAt, "closed_at": r.ClosedAt,
		"closed_by": r.ClosedBy, "frame_id": r.FrameID}
}

// frameInfo describes a page frame, including dedicated session IDs for OOPIFs.
type frameInfo struct {
	FrameID, URL, Origin, Parent string
	OOPIF                        bool
	Session, Name                string
}

func (f frameInfo) view() map[string]any {
	d := map[string]any{"frame_id": f.FrameID, "url": f.URL, "origin": f.Origin, "is_oopif": f.OOPIF}
	for k, v := range map[string]string{"session_id": f.Session, "parent_frame_id": f.Parent, "name": f.Name} {
		if v != "" {
			d[k] = v
		}
	}
	return d
}

// frames maintains an insertion-ordered map of frames by ID.
type frames struct {
	keys []string
	m    map[string]frameInfo
}

func (t *frames) get(id string) (frameInfo, bool) {
	f, ok := t.m[id]
	return f, ok
}

func (t *frames) set(f frameInfo) {
	if t.m == nil {
		t.m = map[string]frameInfo{}
	}
	if _, ok := t.m[f.FrameID]; !ok {
		t.keys = append(t.keys, f.FrameID)
	}
	t.m[f.FrameID] = f
}

func (t *frames) pop(id string) {
	if _, ok := t.m[id]; ok {
		delete(t.m, id)
		t.keys = slices.DeleteFunc(t.keys, func(k string) bool { return k == id })
	}
}

func (t *frames) values() []frameInfo {
	out := make([]frameInfo, 0, len(t.keys))
	for _, k := range t.keys {
		out = append(out, t.m[k])
	}
	return out
}

// watched stores a snapshot of supervisor dialog and frame state.
type watched struct {
	Pending []pendingDialog
	Recent  []dialogRecord
	Tree    map[string]any
	Active  bool
}

// view returns watched formatted for tool output with dialog messages redacted.
func (w watched) view(profile string) map[string]any {
	pending := make([]any, 0, len(w.Pending))
	for _, d := range w.Pending {
		pending = append(pending, d.view(profile))
	}
	out := map[string]any{"pending_dialogs": pending, "frame_tree": w.Tree}
	if len(w.Recent) > 0 {
		recent := make([]any, 0, len(w.Recent))
		for _, r := range w.Recent {
			recent = append(recent, r.view(profile))
		}
		out["recent_dialogs"] = recent
	}
	return out
}

func failed(msg string) map[string]any { return map[string]any{"ok": false, "error": msg} }

func now() float64 { return float64(time.Now().UnixNano()) / 1e9 }

// supervisor maintains a per-task DevTools connection watching page dialogs and frame trees, reconnecting on drop.
type supervisor struct {
	task, cdp, policy string
	timeout           time.Duration
	// Profile environment used for proxy and TLS configuration.
	env httpx.Env
	// Owning profile used for secret redaction in dialogs.
	profile string
	// Endpoint redaction helper for logs and errors.
	said func(string) string

	mu sync.Mutex
	// Navigation URL policy checker for Fetch.requestPaused document interception.
	check func(raw string) map[string]any
	local bool
	// Recorded navigation refusals keyed by CDP session ID, plus the most recent refusal.
	refusals    map[string]string
	lastRefusal string
	keys        []string
	pending     map[string]pendingDialog
	recent      []dialogRecord
	frames      frames
	active      bool
	page        string
	// Number of top-level documents committed per page session to invalidate stale checks.
	documents map[string]int
	conn      *browser.DevTools
	seq       int
	dogs      map[string]*time.Timer
	// Target of the tab the task's browser_exec helper last drove, or empty when unknown; focus prefers it.
	driven  string
	stopped bool
	stop    chan struct{}
	done    chan struct{}
	// Signals completion or failure of the initial attach.
	ready chan error
}

// newSupervisor constructs a supervisor for task on cdp using policy, dialog timeout, and navigation checker.
func newSupervisor(env httpx.Env, profile, task, cdp, policy string, timeout time.Duration, said func(string) string,
	check func(string) map[string]any, local bool) (*supervisor, error) {
	if !slices.Contains([]string{browserconfig.AutoAccept, browserconfig.AutoDismiss, browserconfig.MustRespond}, policy) {
		return nil, fmt.Errorf("Invalid dialog_policy %q, which must be one of ['auto_accept', 'auto_dismiss', 'must_respond']", policy)
	}
	return &supervisor{task: task, cdp: cdp, policy: policy, timeout: timeout, env: env, profile: profile, said: said, check: check, local: local,
		refusals: map[string]string{}, pending: map[string]pendingDialog{}, documents: map[string]int{}, dogs: map[string]*time.Timer{},
		stop: make(chan struct{}), done: make(chan struct{}), ready: make(chan error, 1)}, nil
}

func (s *supervisor) setCheck(check func(string) map[string]any, local bool) {
	s.mu.Lock()
	s.check, s.local = check, local
	s.mu.Unlock()
}

func (s *supervisor) recordRefusal(session, msg string) {
	s.mu.Lock()
	if s.refusals == nil {
		s.refusals = map[string]string{}
	}
	if session != "" {
		s.refusals[session] = msg
	}
	s.lastRefusal = msg
	s.mu.Unlock()
}

func (s *supervisor) clearRefusals() {
	s.mu.Lock()
	clear(s.refusals)
	s.lastRefusal = ""
	s.mu.Unlock()
}

func (s *supervisor) takeRefusal() string {
	s.mu.Lock()
	msg := s.lastRefusal
	s.lastRefusal = ""
	clear(s.refusals)
	s.mu.Unlock()
	return msg
}

func (s *supervisor) healthy() bool {
	select {
	case <-s.done:
		return false
	default:
		return true
	}
}

func (s *supervisor) connection() *browser.DevTools {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.conn
}

// start launches the supervisor loop and waits for the initial attach.
func (s *supervisor) start(timeout time.Duration, gone func(*supervisor)) error {
	go s.run(gone)
	select {
	case err := <-s.ready:
		if err != nil {
			s.end(5 * time.Second)
			return errors.New("CDP supervisor failed to start: " + s.said(err.Error()))
		}
		return nil
	case <-time.After(timeout):
		s.end(5 * time.Second)
		return fmt.Errorf("CDP supervisor did not attach within %gs (cdp_url=%s...)", timeout.Seconds(), strs.Head(s.said(s.cdp), 80))
	}
}

// end stops the supervisor loop and waits up to timeout for shutdown.
func (s *supervisor) end(timeout time.Duration) {
	s.mu.Lock()
	if !s.stopped {
		s.stopped = true
		close(s.stop)
	}
	conn := s.conn
	s.mu.Unlock()
	if conn != nil {
		conn.Close()
	}
	select {
	case <-s.done:
	case <-time.After(timeout):
	}
	s.mu.Lock()
	s.active = false
	s.mu.Unlock()
}

func (s *supervisor) halted() bool {
	select {
	case <-s.stop:
		return true
	default:
		return false
	}
}

func (s *supervisor) sleep(d time.Duration) {
	select {
	case <-time.After(d):
	case <-s.stop:
	}
}

// failStart delivers err to the initial attach waiter if still pending.
func (s *supervisor) failStart(err error) bool {
	select {
	case s.ready <- err:
		return true
	default:
		return false
	}
}

// run connects, attaches, and monitors CDP events until stopped or reconnectBudget is exhausted.
func (s *supervisor) run(gone func(*supervisor)) {
	defer close(s.done)
	attached := false
	failures, backoff := 0, 500*time.Millisecond
	var since time.Time
	spent := func(err error) bool {
		if failures < reconnectBudget {
			return false
		}
		log.Warn().Msgf("CDP supervisor %s: stopped after %d failed reconnect attempts: %s", s.task, failures, s.said(err.Error()))
		gone(s)
		return true
	}
	for !s.halted() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		conn, err := browser.Dial(ctx, s.env, s.cdp, supervisorMax)
		cancel()
		if err != nil {
			if !attached && s.failStart(err) {
				return
			}
			failures++
			if spent(err) {
				return
			}
			log.Warn().Msgf("CDP supervisor %s: connect failed (attempt %d/%d): %s", s.task, failures, reconnectBudget, s.said(err.Error()))
			s.sleep(min(backoff, 10*time.Second))
			backoff = min(backoff*2, 10*time.Second)
			continue
		}
		s.mu.Lock()
		s.conn, s.page, s.documents = conn, "", map[string]int{}
		s.mu.Unlock()
		off := conn.On(s.dispatch)
		err = s.attachInitial(conn)
		if err == nil {
			s.mu.Lock()
			s.active = true
			s.mu.Unlock()
			attached, since = true, time.Now()
			failures, backoff = 0, 500*time.Millisecond
			s.failStart(nil)
			select {
			case <-conn.Done():
			case <-s.stop:
			}
		}
		off()
		s.mu.Lock()
		s.active = false
		for id, t := range s.dogs {
			t.Stop()
			delete(s.dogs, id)
		}
		s.conn = nil
		s.mu.Unlock()
		conn.Close()
		if err != nil {
			if !attached && s.failStart(err) {
				return
			}
			failures++
			if spent(err) {
				return
			}
			log.Warn().Msgf("CDP supervisor %s: session dropped after %.1fs (attempt %d/%d): %s", s.task, time.Since(since).Seconds(),
				failures, reconnectBudget, s.said(err.Error()))
		}
		if s.halted() {
			return
		}
		log.Debug().Msgf("CDP supervisor %s: reconnecting in %.1fs...", s.task, backoff.Seconds())
		s.sleep(backoff)
		backoff = min(backoff*2, 10*time.Second)
	}
}

func (s *supervisor) call(conn *browser.DevTools, method string, params any, session string, timeout time.Duration) (json.RawMessage, error) {
	if conn == nil {
		return nil, errors.New("supervisor WebSocket is not connected")
	}
	return conn.Within(method, params, session, timeout)
}

// quiet sends a CDP command and logs any error at debug level.
func (s *supervisor) quiet(conn *browser.DevTools, method string, params any, session string, timeout time.Duration, what string) {
	if _, err := s.call(conn, method, params, session, timeout); err != nil {
		log.Debug().Msgf("%s failed (%s): %s", method, what, err)
	}
}

// attachInitial attaches to the first page target (creating about:blank if needed) and enables domains and the dialog bridge.
func (s *supervisor) attachInitial(conn *browser.DevTools) error {
	raw, err := s.call(conn, "Target.getTargets", nil, "", 10*time.Second)
	if err != nil {
		return err
	}
	var listed struct {
		TargetInfos []targetInfo `json:"targetInfos"`
	}
	json.Unmarshal(raw, &listed)
	target := ""
	for _, t := range listed.TargetInfos {
		if t.Type == "page" {
			target = t.TargetID
			break
		}
	}
	if target == "" {
		raw, err := s.call(conn, "Target.createTarget", map[string]any{"url": "about:blank"}, "", 10*time.Second)
		if err != nil {
			return err
		}
		var created struct {
			TargetID string `json:"targetId"`
		}
		if json.Unmarshal(raw, &created) != nil || created.TargetID == "" {
			return errors.New("KeyError: 'targetId'")
		}
		target = created.TargetID
	}
	session, err := s.attach(conn, target, 10*time.Second)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.page = session
	s.mu.Unlock()
	return nil
}

// attach attaches to target with flatten=true, enables domains, and installs the dialog bridge.
func (s *supervisor) attach(conn *browser.DevTools, target string, timeout time.Duration) (string, error) {
	raw, err := s.call(conn, "Target.attachToTarget", map[string]any{"targetId": target, "flatten": true}, "", timeout)
	if err != nil {
		return "", err
	}
	var attached struct {
		SessionID string `json:"sessionId"`
	}
	if json.Unmarshal(raw, &attached) != nil || attached.SessionID == "" {
		return "", errors.New("KeyError: 'sessionId'")
	}
	if err := s.enable(conn, attached.SessionID, timeout); err != nil {
		return "", err
	}
	s.bridge(conn, attached.SessionID)
	return attached.SessionID, nil
}

// enable turns on Page, Runtime, and auto-attach for nested targets on session.
func (s *supervisor) enable(conn *browser.DevTools, session string, timeout time.Duration) error {
	for _, method := range []string{"Page.enable", "Runtime.enable"} {
		if _, err := s.call(conn, method, nil, session, timeout); err != nil {
			return err
		}
	}
	_, err := s.call(conn, "Target.setAutoAttach", autoAttach(), session, timeout)
	return err
}

// bridge installs the dialog bridge script and Fetch interception for dialogs and document navigations on session.
func (s *supervisor) bridge(conn *browser.DevTools, session string) {
	what := "dialog bridge sid=" + strs.Head(session, 16)
	s.quiet(conn, "Page.addScriptToEvaluateOnNewDocument", map[string]any{"source": bridgeScript, "runImmediately": true}, session, 5*time.Second, what)
	s.quiet(conn, "Fetch.enable", map[string]any{"patterns": []any{
		map[string]any{"urlPattern": bridgePattern, "requestStage": "Request"},
		navFetchPattern(),
	}, "handleAuthRequests": false}, session, 5*time.Second, what)
	s.quiet(conn, "Runtime.evaluate", map[string]any{"expression": bridgeScript, "returnByValue": true}, session, 3*time.Second,
		"dialog bridge inject sid="+strs.Head(session, 16))
}

// dispatch handles incoming CDP events, spawning goroutines for follow-up commands so the reader never deadlocks.
func (s *supervisor) dispatch(e browser.Event) {
	if s.halted() {
		return
	}
	var p map[string]any
	if len(e.Params) > 0 && json.Unmarshal(e.Params, &p) != nil {
		return
	}
	if p == nil {
		p = map[string]any{}
	}
	switch e.Method {
	case "Page.javascriptDialogOpening":
		s.admit(str(p, "type"), str(p, "message"), str(p, "defaultPrompt"), e.SessionID, p["frameId"], "")
	case "Page.javascriptDialogClosed":
		s.closed(e.SessionID)
	case "Fetch.requestPaused":
		s.paused(p, e.SessionID)
	case "Page.frameAttached":
		if id := str(p, "frameId"); id != "" {
			s.mu.Lock()
			s.frames.set(frameInfo{FrameID: id, Parent: str(p, "parentFrameId"), Session: e.SessionID})
			s.mu.Unlock()
		}
	case "Page.frameNavigated":
		s.navigated(obj(p, "frame"), e.SessionID)
	case "Page.frameDetached":
		id, reason := str(p, "frameId"), cmp.Or(str(p, "reason"), "remove")
		if id == "" || strings.ToLower(reason) == "swap" {
			return
		}
		s.mu.Lock()
		if old, ok := s.frames.get(id); !(ok && old.OOPIF && old.Session != "") {
			s.frames.pop(id)
		}
		s.mu.Unlock()
	case "Target.attachedToTarget":
		s.targetAttached(p)
	case "Target.detachedFromTarget":
		session := str(p, "sessionId")
		if session == "" {
			return
		}
		s.mu.Lock()
		for _, f := range s.frames.values() {
			if f.Session == session {
				f.Session = ""
				s.frames.set(f)
			}
		}
		s.mu.Unlock()
	}
}

// str returns the string representation of v[key], or "" if missing.
func str(v map[string]any, key string) string {
	switch x := v[key].(type) {
	case string:
		return x
	case nil, bool:
		if x == true {
			return "True"
		}
		return ""
	case float64:
		if x == 0 {
			return ""
		}
		return strconv.FormatFloat(x, 'f', -1, 64)
	}
	return fmt.Sprint(v[key])
}

func obj(v map[string]any, key string) map[string]any {
	if o, ok := v[key].(map[string]any); ok {
		return o
	}
	return map[string]any{}
}

func (s *supervisor) navigated(frame map[string]any, session string) {
	id := str(frame, "id")
	if id == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	old, ok := s.frames.get(id)
	if !ok {
		old = frameInfo{FrameID: id, Session: session}
	}
	s.frames.set(frameInfo{FrameID: id, URL: str(frame, "url"), Origin: cmp.Or(str(frame, "securityOrigin"), str(frame, "origin")),
		Parent: cmp.Or(str(frame, "parentId"), old.Parent), OOPIF: old.OOPIF, Session: old.Session, Name: cmp.Or(str(frame, "name"), old.Name)})
	if session != "" && str(frame, "parentId") == "" {
		if s.documents == nil {
			s.documents = map[string]int{}
		}
		s.documents[session]++
	}
}

func (s *supervisor) targetAttached(p map[string]any) {
	info := obj(p, "targetInfo")
	session := str(p, "sessionId")
	kind := info["type"]
	if session == "" || kind != "iframe" && kind != "worker" {
		return
	}
	if kind == "iframe" {
		id := str(info, "targetId")
		s.mu.Lock()
		old, ok := s.frames.get(id)
		name, parent := str(info, "title"), ""
		if ok {
			parent = old.Parent
			name = cmp.Or(name, old.Name)
		}
		s.frames.set(frameInfo{FrameID: id, URL: str(info, "url"), OOPIF: true, Session: session, Parent: parent, Name: name})
		s.mu.Unlock()
	}
	conn := s.connection()
	go func() {
		if err := s.enable(conn, session, 3*time.Second); err != nil {
			log.Debug().Msgf("child session %s setup failed: %s", strs.Head(session, 16), err)
		}
		s.bridge(conn, session)
	}()
}

// paused intercepts dialog bridge requests as pending dialogs and judges document navigation requests against URL policy.
func (s *supervisor) paused(p map[string]any, session string) {
	request := str(p, "requestId")
	if request == "" {
		return
	}
	raw := str(obj(p, "request"), "url")
	conn := s.connection()
	if !strings.Contains(raw, bridgeHost) {
		go s.handleNavPaused(conn, request, raw, session)
		return
	}
	query := map[string]string{}
	if u, err := url.Parse(raw); err == nil {
		for _, part := range strings.FieldsFunc(u.RawQuery, func(r rune) bool { return r == '&' }) {
			k, v, _ := strings.Cut(part, "=")
			key, err1 := url.QueryUnescape(k)
			val, err2 := url.QueryUnescape(v)
			if err1 != nil || err2 != nil || val == "" {
				continue
			}
			if _, seen := query[key]; !seen {
				query[key] = val
			}
		}
	}
	s.admit(cmp.Or(query["kind"], "alert"), query["message"], query["default_prompt"], session, p["frameId"], request)
}

// handleNavPaused judges a paused document navigation (including redirect hops) off the CDP read loop.
func (s *supervisor) handleNavPaused(conn *browser.DevTools, request, raw, session string) {
	s.mu.Lock()
	check := s.check
	s.mu.Unlock()
	if check != nil && raw != "" {
		if refused := check(raw); refused != nil {
			msg, _ := refused["error"].(string)
			s.recordRefusal(session, cmp.Or(msg, "Blocked: unsafe URL"))
			s.quiet(conn, "Fetch.failRequest", map[string]any{"requestId": request, "errorReason": "BlockedByClient"}, session, 3*time.Second, "nav block")
			return
		}
	}
	s.quiet(conn, "Fetch.continueRequest", map[string]any{"requestId": request}, session, 3*time.Second, "passthrough")
}

// admit applies the configured dialog policy or queues the dialog with a watchdog timer.
func (s *supervisor) admit(kind, message, prompt, session string, frame any, bridge string) {
	s.mu.Lock()
	s.seq++
	d := pendingDialog{ID: fmt.Sprintf("d-%d", s.seq), Type: kind, Message: message, DefaultPrompt: prompt, OpenedAt: now(),
		Session: cmp.Or(session, s.page), FrameID: frame, Bridge: bridge}
	if s.policy == browserconfig.AutoDismiss || s.policy == browserconfig.AutoAccept {
		s.archive(d, "auto_policy")
		s.mu.Unlock()
		accept := s.policy == browserconfig.AutoAccept
		text := ""
		if accept {
			text = prompt
		}
		go s.respondQuiet(d, accept, &text)
		return
	}
	if _, ok := s.pending[d.ID]; !ok {
		s.keys = append(s.keys, d.ID)
	}
	s.pending[d.ID] = d
	id := d.ID
	s.dogs[id] = time.AfterFunc(s.timeout, func() { s.expired(id) })
	s.mu.Unlock()
}

// respond fulfills a bridged dialog request or handles a native dialog via CDP.
func (s *supervisor) respond(d pendingDialog, accept bool, prompt *string) error {
	conn := s.connection()
	if d.Bridge != "" {
		text := ""
		if d.Type == "prompt" && prompt != nil {
			text = *prompt
		}
		body, err := json.Marshal(map[string]any{"accept": accept, "dialog_id": d.ID, "prompt_text": text})
		if err != nil {
			return err
		}
		s.quiet(conn, "Fetch.fulfillRequest", map[string]any{"requestId": d.Bridge, "responseCode": 200, "responseHeaders": []any{
			map[string]any{"name": "Content-Type", "value": "application/json"}, map[string]any{"name": "Access-Control-Allow-Origin", "value": "*"}},
			"body": base64.StdEncoding.EncodeToString(body)}, d.Session, 5*time.Second, "bridge fulfill "+d.ID)
		return nil
	}
	params := map[string]any{"accept": accept}
	if prompt != nil && d.Type == "prompt" {
		params["promptText"] = *prompt
	}
	_, err := s.call(conn, "Page.handleJavaScriptDialog", params, d.Session, 5*time.Second)
	return err
}

func (s *supervisor) respondQuiet(d pendingDialog, accept bool, prompt *string) {
	if err := s.respond(d, accept, prompt); err != nil {
		log.Debug().Msgf("auto response failed for %s: %s", d.ID, err)
	}
}

func (s *supervisor) expired(id string) {
	s.mu.Lock()
	d, ok := s.pending[id]
	s.mu.Unlock()
	if !ok {
		return
	}
	log.Warn().Msgf("CDP supervisor %s: dialog %s (%s) auto-dismissed after %gs timeout", s.task, id, d.Type, s.timeout.Seconds())
	s.retire(id, "watchdog")
	s.respondQuiet(d, false, nil)
}

// retire moves a pending dialog to the recent ring buffer and cancels its watchdog.
func (s *supervisor) retire(id, by string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if d, ok := s.pending[id]; ok {
		delete(s.pending, id)
		s.keys = slices.DeleteFunc(s.keys, func(k string) bool { return k == id })
		s.archive(d, by)
	}
	if t := s.dogs[id]; t != nil {
		t.Stop()
	}
	delete(s.dogs, id)
}

func (s *supervisor) archive(d pendingDialog, by string) {
	s.recent = append(s.recent, dialogRecord{ID: d.ID, Type: d.Type, Message: d.Message, OpenedAt: d.OpenedAt, ClosedAt: now(), ClosedBy: by,
		FrameID: d.FrameID})
	if len(s.recent) > recentDialogs*2 {
		s.recent = slices.Clone(s.recent[len(s.recent)-recentDialogs:])
	}
}

// closed retires the oldest pending native dialog on session when closed externally.
func (s *supervisor) closed(session string) {
	s.mu.Lock()
	candidate := ""
	for _, k := range s.keys {
		if d := s.pending[k]; d.Session == session && d.Bridge == "" {
			candidate = d.ID
			break
		}
	}
	s.mu.Unlock()
	if candidate != "" {
		s.retire(candidate, "remote")
	}
}

// snapshot returns a copy of current dialog and frame state.
func (s *supervisor) snapshot() watched {
	s.mu.Lock()
	defer s.mu.Unlock()
	pending := make([]pendingDialog, 0, len(s.keys))
	for _, k := range s.keys {
		pending = append(pending, s.pending[k])
	}
	recent := s.recent
	if len(recent) > recentDialogs {
		recent = recent[len(recent)-recentDialogs:]
	}
	return watched{Pending: pending, Recent: slices.Clone(recent), Tree: s.tree(), Active: s.active}
}

// tree builds a breadth-first capped frame tree from the top frame (caller holds s.mu).
func (s *supervisor) tree() map[string]any {
	all := s.frames.values()
	var tops []frameInfo
	for _, f := range all {
		if f.Parent == "" {
			tops = append(tops, f)
		}
	}
	if len(tops) == 0 {
		return map[string]any{"top": nil, "children": []any{}, "truncated": false}
	}
	top := tops[0]
	for _, f := range tops {
		if !f.OOPIF {
			top = f
			break
		}
	}
	type queued struct {
		frame frameInfo
		depth int
	}
	var queue []queued
	for _, f := range all {
		if f.Parent == top.FrameID {
			queue = append(queue, queued{f, 1})
		}
	}
	children := []any{}
	truncated := false
	visited := map[string]bool{top.FrameID: true}
	for len(queue) > 0 && len(children) < frameEntries {
		q := queue[0]
		queue = queue[1:]
		if visited[q.frame.FrameID] {
			continue
		}
		visited[q.frame.FrameID] = true
		if q.frame.OOPIF && q.depth > oopifDepth {
			truncated = true
			continue
		}
		children = append(children, q.frame.view())
		for _, f := range all {
			if f.Parent == q.frame.FrameID && !visited[f.FrameID] {
				queue = append(queue, queued{f, q.depth + 1})
			}
		}
	}
	return map[string]any{"top": top.view(), "children": children, "truncated": truncated || len(queue) > 0}
}

// answer accepts or dismisses a pending dialog.
func (s *supervisor) answer(action string, prompt *string, id string) map[string]any {
	if action != "accept" && action != "dismiss" {
		return failed("action must be 'accept' or 'dismiss', got " + strconv.Quote(action))
	}
	s.mu.Lock()
	if !s.active {
		s.mu.Unlock()
		return failed("supervisor is not active")
	}
	if len(s.keys) == 0 {
		s.mu.Unlock()
		return failed("no dialog is currently open")
	}
	var d pendingDialog
	switch {
	case id != "":
		found, ok := s.pending[id]
		if !ok {
			known := slices.Sorted(slices.Values(s.keys))
			s.mu.Unlock()
			return failed(fmt.Sprintf("dialog_id %q not found (known: %s)", id, pyList(known)))
		}
		d = found
	case len(s.keys) > 1:
		ids := slices.Clone(s.keys)
		s.mu.Unlock()
		return failed(fmt.Sprintf("%d pending dialogs. Specify dialog_id. Candidates: %s", len(ids), pyList(ids)))
	default:
		d = s.pending[s.keys[0]]
	}
	s.mu.Unlock()
	text := ""
	if prompt != nil {
		text = *prompt
	}
	err := s.respond(d, action == "accept", &text)
	s.retire(d.ID, "agent")
	if err != nil {
		return failed(err.Error())
	}
	return map[string]any{"ok": true, "dialog": d.view(s.profile)}
}

// pyList formats items as a Python-style quoted list.
func pyList(items []string) string {
	quoted := make([]string, len(items))
	for i, item := range items {
		quoted[i] = "'" + strings.ReplaceAll(strings.ReplaceAll(item, `\`, `\\`), "'", `\'`) + "'"
	}
	return "[" + strings.Join(quoted, ", ") + "]"
}

// sessionChanged is returned when the supervisor moved to a different page session after validation.
const sessionChanged = "the page session changed since it was validated"

// moved builds a failure map indicating why the target page changed.
func moved(msg, code string) map[string]any {
	return map[string]any{"ok": false, "error": msg, "code": code}
}

// current returns the active page session ID, or "" if inactive.
func (s *supervisor) current() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.active {
		return ""
	}
	return s.page
}

// evaluate runs Runtime.evaluate on the attached page, falling back to by-reference on deep objects and verifying session stability.
func (s *supervisor) evaluate(expression string, byValue, await bool, timeout time.Duration, session string) map[string]any {
	s.mu.Lock()
	active, current, conn := s.active, s.page, s.conn
	s.mu.Unlock()
	if !active {
		return failed("supervisor is not active")
	}
	if current == "" {
		return failed("supervisor has no attached page session")
	}
	if session != "" && session != current {
		return moved(sessionChanged, "session_changed")
	}
	document := 0
	run := func(value bool) (json.RawMessage, error) {
		s.mu.Lock()
		document = s.documents[current]
		s.mu.Unlock()
		return s.call(conn, "Runtime.evaluate", map[string]any{"expression": expression, "returnByValue": value, "awaitPromise": await,
			"userGesture": true}, current, timeout)
	}
	raw, err := run(byValue)
	if err != nil {
		if !byValue || !strings.Contains(strings.ToLower(err.Error()), "reference chain is too long") {
			return failed(err.Error())
		}
		if raw, err = run(false); err != nil {
			return failed(err.Error())
		}
	}
	var payload map[string]any
	json.Unmarshal(raw, &payload)
	if details, ok := payload["exceptionDetails"].(map[string]any); ok && len(details) > 0 {
		text := cmp.Or(str(details, "text"), "JavaScript exception")
		if description := str(obj(details, "exception"), "description"); description != "" {
			return failed(text + ": " + description)
		}
		return failed(text)
	}
	result := obj(payload, "result")
	kind, ok := result["type"]
	if !ok {
		kind = "undefined"
	}
	var value any
	if v, has := result["value"]; has {
		value = v
	} else if kind != "undefined" {
		value = cmp.Or(str(result, "description"), str(result, "unserializableValue"))
		if value == "" {
			value = nil
		}
	}
	return map[string]any{"ok": true, "result": value, "result_type": kind, "session": current, "document": document}
}

// insertText dispatches trusted Input.insertText to the focused element after verifying session and document count.
func (s *supervisor) insertText(text, session string, document int, timeout time.Duration) map[string]any {
	s.mu.Lock()
	active, current, conn, committed := s.active, s.page, s.conn, s.documents[session]
	s.mu.Unlock()
	if !active {
		return failed("supervisor is not active")
	}
	if session == "" || session != current {
		return moved(sessionChanged, "session_changed")
	}
	if committed != document {
		return moved("the page navigated or moved since it was checked", "document_changed")
	}
	if _, err := s.call(conn, "Input.insertText", map[string]any{"text": text}, session, timeout); err != nil {
		return failed("Input.insertText failed: " + err.Error())
	}
	return map[string]any{"ok": true}
}

// setDriven records the target the task's browser_exec helper drives, or empty when it is unknown.
func (s *supervisor) setDriven(target string) {
	s.mu.Lock()
	s.driven = target
	s.mu.Unlock()
}

// focus re-attaches the page session to an open http(s) tab on one of origins (an empty origin matches any site). The first page target
// the initial attach picked is often not where a login form is, because browser_exec opens its own tabs. With accept, the first matching
// tab where the expression is truthy wins, so a login and a checkout tab on one site resolve to the right one. When the tab browser_exec
// drives is on one of the origins it is the only candidate, probe or not: on a shared browser another matching tab can be another
// session's or a stale one, and that holds across all origins at once. On failure the previous session stays.
func (s *supervisor) focus(origins []string, accept string, timeout time.Duration) map[string]any {
	conn := s.connection()
	if conn == nil {
		return failed("supervisor loop is not running")
	}
	raw, err := s.call(conn, "Target.getTargets", nil, "", timeout)
	if err != nil {
		return failed(err.Error())
	}
	var listed struct {
		TargetInfos []targetInfo `json:"targetInfos"`
	}
	json.Unmarshal(raw, &listed)
	anySite := slices.Contains(origins, "")
	type candidate struct{ target, url string }
	var candidates []candidate
	for _, t := range listed.TargetInfos {
		if t.Type != "page" || !strings.HasPrefix(t.URL, "http://") && !strings.HasPrefix(t.URL, "https://") || t.TargetID == "" {
			continue
		}
		if !anySite {
			if norm, err := vault.NormalizeOrigin(t.URL); err != nil || !slices.Contains(origins, norm) {
				continue
			}
		}
		candidates = append(candidates, candidate{t.TargetID, t.URL})
	}
	s.mu.Lock()
	driven := s.driven
	s.mu.Unlock()
	probe := accept
	if i := slices.IndexFunc(candidates, func(c candidate) bool { return driven != "" && c.target == driven }); i >= 0 {
		// Focus our own tab even before its form renders rather than let the probe fall through to another session's tab.
		candidates, probe = candidates[i:i+1], ""
	}
	for _, c := range candidates {
		session, err := s.attach(conn, c.target, timeout)
		if err != nil {
			return failed(err.Error())
		}
		if probe != "" {
			result, err := s.call(conn, "Runtime.evaluate", map[string]any{"expression": probe, "returnByValue": true}, session, timeout)
			if err != nil {
				return failed(err.Error())
			}
			var got struct {
				Result struct {
					Value any `json:"value"`
				} `json:"result"`
			}
			json.Unmarshal(result, &got)
			if !config.Truthy(got.Result.Value) {
				if _, err := s.call(conn, "Target.detachFromTarget", map[string]any{"sessionId": session}, "", timeout); err != nil {
					return failed(err.Error())
				}
				continue
			}
		}
		s.mu.Lock()
		s.page = session
		s.mu.Unlock()
		return map[string]any{"ok": true, "url": c.url, "session": session}
	}
	named := slices.DeleteFunc(slices.Clone(origins), func(o string) bool { return o == "" })
	where := cmp.Or(strings.Join(named, ", "), "any site")
	suffix := ""
	if accept != "" && len(candidates) > 0 {
		suffix = " with the expected form"
	}
	return failed("no open page on " + where + suffix)
}

// live reports whether conn is still the supervisor's attached connection.
func (s *supervisor) live(conn *browser.DevTools) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.active && !s.stopped && s.conn == conn
}

// pinned reports whether a captured connection is still the live one of a supervisor that is still registered for its task.
type pinned struct {
	r *supervisors
	s *supervisor
}

func (p pinned) Pins(conn *browser.DevTools) bool { return p.r.get(p.s.task) == p.s && p.s.live(conn) }

// capture pins task's running supervisor and its current page session; it never starts, reconnects or refocuses one.
func (r *supervisors) capture(task string) (*browser.Captured, error) {
	s := r.get(task)
	if s == nil || !s.healthy() {
		return nil, fmt.Errorf("No browser supervisor is running for task %q. %w", task, browser.ErrCaptureGone)
	}
	s.mu.Lock()
	conn, page, attached := s.conn, s.page, s.active && !s.stopped
	s.mu.Unlock()
	if !attached || conn == nil || page == "" {
		return nil, fmt.Errorf("The browser supervisor for task %q has no attached page. %w", task, browser.ErrCaptureGone)
	}
	return browser.NewCaptured(pinned{r, s}, conn, task, s.cdp, page), nil
}

// supervisors tracks active supervisors keyed by task.
type supervisors struct {
	mu      sync.Mutex
	byTask  map[string]*supervisor
	profile map[string]string
}

func newSupervisors() supervisors {
	return supervisors{byTask: map[string]*supervisor{}, profile: map[string]string{}}
}

func (r *supervisors) get(task string) *supervisor {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.byTask[task]
}

func (r *supervisors) pop(task string) *supervisor {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.byTask[task]
	delete(r.byTask, task)
	delete(r.profile, task)
	return s
}

// ensure returns a healthy supervisor for task on cdp, replacing any stale or retargeted instance.
func (r *supervisors) ensure(cfg *config.Config, task, cdp string, said func(string) string,
	check func(string) map[string]any, local bool) (*supervisor, error) {
	r.mu.Lock()
	existing := r.byTask[task]
	if existing != nil {
		if existing.cdp == cdp && existing.healthy() {
			r.mu.Unlock()
			existing.setCheck(check, local)
			return existing, nil
		}
		delete(r.byTask, task)
		delete(r.profile, task)
	}
	r.mu.Unlock()
	if existing != nil {
		existing.end(5 * time.Second)
	}
	policy, timeout := dialogPolicy(cfg)
	s, err := newSupervisor(cfg.Getenv, cfg.Profile(), task, cdp, policy, timeout, said, check, local)
	if err != nil {
		return nil, err
	}
	gone := func(s *supervisor) {
		r.mu.Lock()
		if r.byTask[task] == s {
			delete(r.byTask, task)
			delete(r.profile, task)
		}
		r.mu.Unlock()
	}
	if err := s.start(supervisorStart, gone); err != nil {
		return nil, err
	}
	r.mu.Lock()
	if already := r.byTask[task]; already != nil && already.cdp == cdp {
		r.mu.Unlock()
		already.setCheck(check, local)
		s.end(5 * time.Second)
		return already, nil
	}
	r.byTask[task] = s
	r.profile[task] = cfg.Profile()
	r.mu.Unlock()
	return s, nil
}

func (r *supervisors) stop(task string) {
	if s := r.pop(task); s != nil {
		s.end(5 * time.Second)
	}
}

// stopProfile stops all supervisors started by profile.
func (r *supervisors) stopProfile(profile string) {
	r.mu.Lock()
	var tasks []string
	for task, p := range r.profile {
		if p == profile {
			tasks = append(tasks, task)
		}
	}
	r.mu.Unlock()
	for _, task := range tasks {
		r.stop(task)
	}
}

func (r *supervisors) stopAll() {
	r.mu.Lock()
	all := make([]*supervisor, 0, len(r.byTask))
	for _, s := range r.byTask {
		all = append(all, s)
	}
	r.byTask, r.profile = map[string]*supervisor{}, map[string]string{}
	r.mu.Unlock()
	for _, s := range all {
		s.end(5 * time.Second)
	}
}

// ensureSupervisor starts a supervisor for key's session on the attached or session endpoint, logging failures.
func (r *registrant) ensureSupervisor(ctx context.Context, cfg *config.Config, key string) {
	local := false
	endpoint := r.override(ctx, cfg)
	if endpoint == "" {
		r.sessions.mu.Lock()
		s := r.sessions.get(key)
		r.sessions.mu.Unlock()
		if s != nil && s.cdp != "" {
			local = s.features["local"]
			endpoint = resolveCDP(ctx, cfg.Getenv, s.cdp, r.sayer(cfg))
		}
	}
	if endpoint == "" {
		return
	}
	if _, err := r.supervisors.ensure(cfg, key, endpoint, r.sayer(cfg), r.navChecker(cfg, local), local); err != nil {
		log.Debug().Msgf("CDP supervisor attach for task=%s failed (non-fatal): %s", key, r.echo(cfg, err.Error()))
	}
}
