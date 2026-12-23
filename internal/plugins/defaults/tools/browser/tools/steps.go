package tools

import (
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"

	"github.com/HugoSmits86/nativewebp"
	"github.com/rs/zerolog/log"
	"golang.org/x/image/bmp"
	"golang.org/x/image/draw"
	"golang.org/x/image/tiff"

	"github.com/lotekrelay/icebath/v2/internal/browser"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/images"
	"github.com/lotekrelay/icebath/v2/internal/web"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/lines"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

var (
	// Timeout bounds for PNG and JPEG screenshot captures.
	pngDeadline  = 10 * time.Second
	jpegDeadline = 60 * time.Second
	// Default per-call timeout for browser helper IPC requests.
	helperDeadline = 5 * time.Second
)

const (
	execMaxMessage = 256 << 20
	execPoll       = 300 * time.Millisecond
	tabGlyph       = "\U0001F9CA"
	setupTimeout   = 120 * time.Second
	eventBuffer    = 500
	markerTimeout  = 2 * time.Second
	noDeadline     = time.Duration(1 << 62)
)

// internalPrefixes lists internal browser URL schemes.
var internalPrefixes = []string{"chrome://", "chrome-untrusted://", "devtools://", "chrome-extension://", "about:"}

func internalURL(u string) bool {
	return slices.ContainsFunc(internalPrefixes, func(p string) bool { return strings.HasPrefix(u, p) })
}

// startupPage reports whether a tab is a launcher placeholder page.
func startupPage(title, u string) bool {
	return strings.HasPrefix(title, "Starting agent ") && (u == "" || u == "about:blank" || strings.HasPrefix(u, "about:blank#"))
}

// execSession stores the persistent DevTools connection, attached tab, and buffered events for browser_exec.
type execSession struct {
	mu        sync.Mutex
	conn      *browser.DevTools
	endpoint  string
	target    string
	session   string
	pinned    bool
	selectAll int
	off       func()
	eventMu   sync.Mutex
	dialog    map[string]any
	events    []browser.Event
	// Cached browser.tab_marker setting for the active profile.
	marker bool
	// Navigation URL policy checker and latest Fetch refusal for browser_exec tabs.
	navCheck   func(string) map[string]any
	navRefusal string
}

// execSessions tracks browser_exec sessions by profile and session name.
type execSessions struct {
	mu      sync.Mutex
	byKey   map[string]*execSession
	profile map[string]string
}

func newExecSessions() execSessions {
	return execSessions{byKey: map[string]*execSession{}, profile: map[string]string{}}
}

func (e *execSessions) of(key, profile string) *execSession {
	e.mu.Lock()
	defer e.mu.Unlock()
	s, ok := e.byKey[key]
	if !ok {
		s = &execSession{}
		e.byKey[key] = s
		e.profile[key] = profile
	}
	return s
}

// close disconnects all sessions, or only those belonging to profile if non-empty.
func (e *execSessions) close(profile string) {
	e.mu.Lock()
	var closing []*execSession
	for key, s := range e.byKey {
		if profile == "" || e.profile[key] == profile {
			closing = append(closing, s)
			delete(e.byKey, key)
			delete(e.profile, key)
		}
	}
	e.mu.Unlock()
	for _, s := range closing {
		s.mu.Lock()
		s.disconnect()
		s.mu.Unlock()
	}
}

func (s *execSession) disconnect() {
	if s.off != nil {
		s.off()
	}
	if s.conn != nil {
		s.conn.Close()
	}
	s.eventMu.Lock()
	s.conn, s.off, s.target, s.session, s.pinned, s.selectAll = nil, nil, "", "", false, 0
	s.eventMu.Unlock()
}

// onEvent buffers CDP events, tracks JS dialogs, and reapplies the tab marker on page load.
func (s *execSession) onEvent(ev browser.Event) {
	s.eventMu.Lock()
	defer s.eventMu.Unlock()
	if len(s.events) >= eventBuffer {
		s.events = s.events[1:]
	}
	s.events = append(s.events, ev)
	switch ev.Method {
	case "Page.javascriptDialogOpening":
		var dialog map[string]any
		if json.Unmarshal(ev.Params, &dialog) == nil {
			s.dialog = dialog
		}
	case "Page.javascriptDialogClosed":
		s.dialog = nil
	case "Page.loadEventFired", "Page.domContentEventFired":
		if conn, session := s.conn, s.session; conn != nil && session != "" && s.marker {
			go conn.Within("Runtime.evaluate", map[string]any{"expression": markTab}, session, markerTimeout)
		}
	case "Fetch.requestPaused":
		if conn, check := s.conn, s.navCheck; conn != nil {
			go s.handleFetchPaused(conn, check, ev.Params, ev.SessionID)
		}
	}
}

// handleFetchPaused judges paused document requests (including redirects) off the CDP read loop.
func (s *execSession) handleFetchPaused(conn *browser.DevTools, check func(string) map[string]any, params json.RawMessage, session string) {
	var p map[string]any
	if len(params) == 0 || json.Unmarshal(params, &p) != nil {
		return
	}
	reqID := str(p, "requestId")
	if reqID == "" {
		return
	}
	raw := str(obj(p, "request"), "url")
	if !strings.Contains(raw, bridgeHost) && check != nil && raw != "" {
		if refused := check(raw); refused != nil {
			msg, _ := refused["error"].(string)
			s.eventMu.Lock()
			s.navRefusal = cmp.Or(msg, "Blocked: unsafe URL")
			s.eventMu.Unlock()
			conn.Within("Fetch.failRequest", map[string]any{"requestId": reqID, "errorReason": "BlockedByClient"}, session, 3*time.Second)
			return
		}
	}
	conn.Within("Fetch.continueRequest", map[string]any{"requestId": reqID}, session, 3*time.Second)
}

// connect dials endpoint unless already connected, redacting endpoint details in any error via mask.
func (s *execSession) connect(ctx context.Context, env httpx.Env, endpoint string, mask func(string) string) error {
	if s.conn != nil && s.conn.Alive() && s.endpoint == endpoint {
		return nil
	}
	s.disconnect()
	conn, err := browser.Dial(ctx, env, endpoint, execMaxMessage)
	if err != nil {
		// Mask the error text too because the WebSocket library echoes malformed URLs verbatim.
		return fmt.Errorf("the browser at %s could not be reached: %s", mask(endpoint), mask(err.Error()))
	}
	s.conn, s.endpoint = conn, endpoint
	s.eventMu.Lock()
	s.events, s.dialog = nil, nil
	s.eventMu.Unlock()
	s.off = conn.On(s.onEvent)
	return nil
}

var (
	markTab   = "if(!document.title.startsWith('" + tabGlyph + "'))document.title='" + tabGlyph + " '+document.title"
	unmarkTab = "if(document.title.startsWith('" + tabGlyph + " '))document.title=document.title.slice(3)"
)

// helperRun handles browser helper IPC calls for a single browser_exec invocation.
type helperRun struct {
	ctx       context.Context
	reg       *registrant
	cfg       *config.Config
	local     bool
	s         *execSession
	sup       *supervisor
	workspace string
	shotDir   string
	activate  bool
	ownTab    bool
}

func (r *helperRun) checkURL(target string, allowBlank bool) error {
	trimmed := strings.TrimSpace(target)
	if allowBlank && (trimmed == "" || trimmed == "about:blank" || strings.HasPrefix(trimmed, "about:blank#")) {
		return nil
	}
	if refused := r.reg.urlSafety(r.cfg, target, r.local); refused != nil {
		msg, _ := refused["error"].(string)
		return errors.New(cmp.Or(msg, "Blocked: unsafe URL"))
	}
	return nil
}

func (r *helperRun) clearRefusal() {
	if r.s != nil {
		r.s.eventMu.Lock()
		r.s.navRefusal = ""
		r.s.eventMu.Unlock()
	}
	if r.sup != nil {
		r.sup.clearRefusals()
	}
}

func (r *helperRun) takeRefusal() string {
	if r.s != nil {
		r.s.eventMu.Lock()
		msg := r.s.navRefusal
		r.s.navRefusal = ""
		r.s.eventMu.Unlock()
		if msg != "" {
			if r.sup != nil {
				r.sup.clearRefusals()
			}
			return msg
		}
	}
	if r.sup != nil {
		return r.sup.takeRefusal()
	}
	return ""
}

func (r *helperRun) enableNavGuard() {
	if err := r.call("Fetch.enable", map[string]any{"patterns": []any{navFetchPattern()}, "handleAuthRequests": false}, nil); err != nil {
		log.Debug().Msgf("browser_exec: Fetch.enable failed on %s: %s", r.s.target, err)
	}
}

// helperTimeout represents an IPC CDP call timeout mapped to Python TimeoutError.
type helperTimeout string

func (e helperTimeout) Error() string { return string(e) }

func secondsG(d time.Duration) string { return strconv.FormatFloat(d.Seconds(), 'g', 6, 64) }

func (r *helperRun) send(session, method string, params any, timeout time.Duration) (json.RawMessage, error) {
	ctx, cancel := context.WithTimeout(r.ctx, timeout)
	defer cancel()
	raw, err := r.s.conn.Call(ctx, method, params, session)
	if err != nil && errors.Is(err, context.DeadlineExceeded) && r.ctx.Err() == nil {
		return nil, helperTimeout(fmt.Sprintf("%s timed out after %ss waiting for the browser", method, secondsG(timeout)))
	}
	return raw, err
}

// call sends a CDP command on the attached tab (or browser-level for Target.* methods) and decodes the result into out.
func (r *helperRun) call(method string, params any, out any) error {
	session := r.s.session
	if strings.HasPrefix(method, "Target.") {
		session = ""
	}
	raw, err := r.send(session, method, params, helperDeadline)
	if err != nil || out == nil || len(raw) == 0 {
		return err
	}
	return json.Unmarshal(raw, out)
}

func (r *helperRun) sleep(d time.Duration) error {
	select {
	case <-r.ctx.Done():
		return r.ctx.Err()
	case <-time.After(d):
		return nil
	}
}

// listTabs returns open page targets, excluding startup placeholders and optionally internal browser pages.
func (r *helperRun) listTabs(includeChrome bool) ([]map[string]any, error) {
	var out struct {
		TargetInfos []targetInfo `json:"targetInfos"`
	}
	if err := r.call("Target.getTargets", nil, &out); err != nil {
		return nil, err
	}
	tabs := []map[string]any{}
	for _, t := range out.TargetInfos {
		if t.Type != "page" || startupPage(t.Title, t.URL) || !includeChrome && internalURL(t.URL) {
			continue
		}
		tabs = append(tabs, map[string]any{"targetId": t.TargetID, "target_id": t.TargetID, "title": t.Title, "url": t.URL})
	}
	return tabs, nil
}

// currentTab returns metadata for the currently attached tab.
func (r *helperRun) currentTab() (map[string]any, error) {
	if r.s.target == "" {
		return nil, errors.New("not_attached")
	}
	var out struct {
		TargetInfo targetInfo `json:"targetInfo"`
	}
	if err := r.call("Target.getTargetInfo", map[string]any{"targetId": r.s.target}, &out); err != nil {
		return nil, errors.New("cdp_disconnected")
	}
	t := out.TargetInfo
	return map[string]any{"targetId": t.TargetID, "target_id": t.TargetID, "url": t.URL, "title": t.Title}, nil
}

// switchTab attaches to target, transfers the tab marker, and returns its CDP session ID.
func (r *helperRun) switchTab(target string, activate bool) (string, error) {
	if r.s.marker && r.s.session != "" {
		r.call("Runtime.evaluate", map[string]any{"expression": unmarkTab}, nil)
	}
	if activate {
		if err := r.call("Target.activateTarget", map[string]any{"targetId": target}, nil); err != nil {
			return "", err
		}
	}
	var out struct {
		SessionID *string `json:"sessionId"`
	}
	if err := r.call("Target.attachToTarget", map[string]any{"targetId": target, "flatten": true}, &out); err != nil {
		return "", err
	}
	if out.SessionID == nil {
		return "", errors.New("Target.attachToTarget did not return a sessionId")
	}
	r.s.eventMu.Lock()
	r.s.target, r.s.session, r.s.dialog = target, *out.SessionID, nil
	r.s.eventMu.Unlock()
	for _, domain := range []string{"Page.enable", "Network.enable"} {
		if err := r.call(domain, nil, nil); err != nil {
			log.Debug().Msgf("browser_exec: %s failed on %s: %s", domain, target, err)
		}
	}
	r.enableNavGuard()
	if r.s.marker {
		r.call("Runtime.evaluate", map[string]any{"expression": markTab}, nil)
	}
	return r.s.session, nil
}

// ensureTab keeps the session attached to an active tab, opening a dedicated tab for private/named sessions.
func (r *helperRun) ensureTab() error {
	tabs, err := r.listTabs(true)
	if err != nil {
		return err
	}
	if r.s.session != "" && slices.ContainsFunc(tabs, func(t map[string]any) bool { return t["targetId"] == r.s.target }) {
		r.enableNavGuard()
		return nil
	}
	if r.ownTab && !r.s.pinned {
		r.s.pinned = true
		return r.openTab(false)
	}
	for _, t := range tabs {
		if !internalURL(t["url"].(string)) {
			_, err := r.switchTab(t["targetId"].(string), false)
			return err
		}
	}
	if len(tabs) > 0 {
		_, err := r.switchTab(tabs[0]["targetId"].(string), false)
		return err
	}
	return r.openTab(true)
}

func (r *helperRun) openTab(background bool) error {
	params := map[string]any{"url": "about:blank"}
	if background {
		params["background"] = true
	}
	var out struct {
		TargetID string `json:"targetId"`
	}
	if err := r.call("Target.createTarget", params, &out); err != nil {
		return err
	}
	_, err := r.switchTab(out.TargetID, false)
	return err
}

// unserializable represents a JS value that cannot be represented in JSON (NaN, Infinity, -0, BigInt).
type unserializable string

// snippet truncates expr to a single 160-character line for error messages.
func snippet(expr string) string {
	return strs.Fit(strings.ReplaceAll(strings.TrimSpace(expr), "\n", `\n`), 160, "...")
}

// evaluate runs Runtime.evaluate on session and formats JS exceptions with line, column, and snippet.
func (r *helperRun) evaluate(session, expr string, await bool) (any, error) {
	raw, err := r.send(session, "Runtime.evaluate", map[string]any{"expression": expr, "returnByValue": true, "awaitPromise": await}, helperDeadline)
	var timeout helperTimeout
	if errors.As(err, &timeout) {
		return nil, fmt.Errorf("Runtime.evaluate timed out for expression: %s", snippet(expr))
	}
	if err != nil {
		return nil, err
	}
	var resp struct {
		Result  map[string]json.RawMessage `json:"result"`
		Details map[string]any             `json:"exceptionDetails"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, err
	}
	var subtype string
	json.Unmarshal(resp.Result["subtype"], &subtype)
	if len(resp.Details) > 0 || subtype == "error" {
		where := ""
		if line, col := resp.Details["lineNumber"], resp.Details["columnNumber"]; line != nil && col != nil {
			where = fmt.Sprintf(" at line %v, column %v", line, col)
		}
		return nil, fmt.Errorf("JavaScript evaluation failed%s: %s. Expression: %s", where, exceptionText(resp.Result, resp.Details), snippet(expr))
	}
	if value, ok := resp.Result["value"]; ok {
		return value, nil
	}
	if value, ok := resp.Result["unserializableValue"]; ok {
		var text string
		json.Unmarshal(value, &text)
		return unserializable(text), nil
	}
	return nil, nil
}

// exceptionText extracts a human-readable message from Runtime.evaluate exception details.
func exceptionText(result map[string]json.RawMessage, details map[string]any) string {
	var description any
	if raw, ok := result["description"]; ok {
		json.Unmarshal(raw, &description)
	}
	if config.Truthy(description) {
		return fmt.Sprint(description)
	}
	if exc, ok := details["exception"].(map[string]any); ok {
		var d any
		if v, ok := exc["description"]; ok && v != nil {
			d = v
		} else if v, ok := exc["value"]; ok {
			d = fmt.Sprint(v)
		} else if v, ok := exc["className"]; ok && v != nil {
			d = v
		}
		if config.Truthy(d) {
			return fmt.Sprint(d)
		}
	}
	if text := details["text"]; config.Truthy(text) {
		return fmt.Sprint(text)
	}
	return "JavaScript evaluation failed"
}

// js evaluates expr in the page while awaiting promises, wrapping top-level return statements in a function if needed.
func (r *helperRun) js(session, expr string) (any, error) {
	value, err := r.evaluate(session, expr, true)
	if err != nil && strings.Contains(err.Error(), "Illegal return statement") {
		return r.evaluate(session, "(function(){"+expr+"})()", true)
	}
	return value, err
}

// jsTruthy evaluates truthiness of a raw JSON CDP result.
func jsTruthy(value any) bool {
	raw, ok := value.(json.RawMessage)
	if !ok {
		return config.Truthy(value)
	}
	var decoded any
	if json.Unmarshal(raw, &decoded) != nil {
		return false
	}
	return config.Truthy(decoded)
}

func quoteJS(s string) string {
	data, _ := json.Marshal(s)
	return string(data)
}

// poll evaluates expr repeatedly until pass returns true or timeout elapses.
func (r *helperRun) poll(expr string, timeout float64, pass func(any) bool) (bool, error) {
	deadline := time.Now().Add(time.Duration(timeout * float64(time.Second)))
	for time.Now().Before(deadline) {
		value, err := r.js(r.s.session, expr)
		if err != nil {
			return false, err
		}
		if pass(value) {
			return true, nil
		}
		if err := r.sleep(execPoll); err != nil {
			return false, err
		}
	}
	return false, nil
}

func (r *helperRun) waitForElement(selector string, timeout float64, visible bool) (bool, error) {
	check := "!!document.querySelector(" + quoteJS(selector) + ")"
	if visible {
		check = "(()=>{const e=document.querySelector(" + quoteJS(selector) + ");if(!e)return false;" +
			"if(typeof e.checkVisibility==='function')return e.checkVisibility({checkOpacity:true,checkVisibilityCSS:true});" +
			"const s=getComputedStyle(e);return s.display!=='none'&&s.visibility!=='hidden'&&s.opacity!=='0'})()"
	}
	return r.poll(check, timeout, jsTruthy)
}

// specialKey holds the virtual key code, physical code and text a special key sends.
type specialKey struct {
	vk   int
	code string
	text string
}

// namedKeys maps special key names to virtual key codes, physical codes, and text, built on first use.
var namedKeys = sync.OnceValue(func() map[string]specialKey {
	return map[string]specialKey{
		"Enter": {13, "Enter", "\r"}, "Tab": {9, "Tab", "\t"}, "Backspace": {8, "Backspace", ""}, "Escape": {27, "Escape", ""},
		"Delete": {46, "Delete", ""}, " ": {32, "Space", " "}, "ArrowLeft": {37, "ArrowLeft", ""}, "ArrowUp": {38, "ArrowUp", ""},
		"ArrowRight": {39, "ArrowRight", ""}, "ArrowDown": {40, "ArrowDown", ""}, "Home": {36, "Home", ""}, "End": {35, "End", ""},
		"PageUp": {33, "PageUp", ""}, "PageDown": {34, "PageDown", ""},
	}
})

// domKeyCodes maps special key names to DOM KeyboardEvent keyCode values, built on first use.
var domKeyCodes = sync.OnceValue(func() map[string]int {
	return map[string]int{"Enter": 13, "Tab": 9, "Escape": 27, "Backspace": 8, " ": 32, "ArrowLeft": 37, "ArrowUp": 38, "ArrowRight": 39,
		"ArrowDown": 40}
})

// punctuationKey holds the physical code and virtual key code a punctuation key sends.
type punctuationKey struct {
	code string
	vk   int
}

// punctuationKeys maps unshifted US keyboard punctuation runes to physical codes and virtual key codes, built on first use.
var punctuationKeys = sync.OnceValue(func() map[rune]punctuationKey {
	return map[rune]punctuationKey{
		'`': {"Backquote", 192}, '-': {"Minus", 189}, '=': {"Equal", 187}, '[': {"BracketLeft", 219}, ']': {"BracketRight", 221},
		'\\': {"Backslash", 220}, ';': {"Semicolon", 186}, '\'': {"Quote", 222}, ',': {"Comma", 188}, '.': {"Period", 190}, '/': {"Slash", 191},
	}
})

// shiftedChars maps shifted US keyboard symbols to their unshifted base characters, built on first use.
var shiftedChars = sync.OnceValue(func() map[rune]rune {
	return map[rune]rune{
		'~': '`', '!': '1', '@': '2', '#': '3', '$': '4', '%': '5', '^': '6', '&': '7', '*': '8', '(': '9', ')': '0', '_': '-', '+': '=',
		'{': '[', '}': ']', '|': '\\', ':': ';', '"': '\'', '<': ',', '>': '.', '?': '/',
	}
})

// printableKey returns the physical code, virtual key code, and shift state for a printable US keyboard character.
func printableKey(char rune) (string, int, bool, bool) {
	unshifted, shifted := char, false
	if base, ok := shiftedChars()[char]; ok {
		unshifted, shifted = base, true
	}
	shifted = shifted || unicode.IsUpper(char)
	switch lower := unicode.ToLower(unshifted); {
	case unshifted < 128 && lower >= 'a' && lower <= 'z':
		upper := unicode.ToUpper(unshifted)
		return "Key" + string(upper), int(upper), shifted, true
	case unshifted >= '0' && unshifted <= '9':
		return "Digit" + string(unshifted), int(unshifted), shifted, true
	}
	if key, ok := punctuationKeys()[unshifted]; ok {
		return key.code, key.vk, shifted, true
	}
	return "", 0, false, false
}

// pressKey dispatches keyDown, char (if printable), and keyUp CDP key events.
func (r *helperRun) pressKey(key string, modifiers int) error {
	vk, code, text := 0, key, ""
	runes := []rune(key)
	if named, ok := namedKeys()[key]; ok {
		vk, code, text = named.vk, named.code, named.text
	} else if len(runes) == 1 {
		text, code = key, ""
		if c, v, shift, ok := printableKey(runes[0]); ok {
			code, vk = c, v
			if shift && modifiers&7 == 0 {
				modifiers |= 8
			}
		}
	}
	base := func(kind string) map[string]any {
		return map[string]any{"type": kind, "key": key, "code": code, "modifiers": modifiers, "windowsVirtualKeyCode": vk, "nativeVirtualKeyCode": vk}
	}
	printable := len(runes) == 1 && text != "" && modifiers&7 == 0
	down := base("keyDown")
	if !printable && text != "" {
		down["text"] = text
	}
	if err := r.call("Input.dispatchKeyEvent", down, nil); err != nil {
		return err
	}
	if printable {
		char := base("char")
		char["text"] = text
		if err := r.call("Input.dispatchKeyEvent", char, nil); err != nil {
			return err
		}
	}
	return r.call("Input.dispatchKeyEvent", base("keyUp"), nil)
}

// fillInput focuses an input, optionally clears it, types text key-by-key, and dispatches input/change events.
func (r *helperRun) fillInput(selector, text string, clear bool, timeout float64) error {
	notFound := fmt.Errorf("fill_input: element not found: %s", pyQuote(selector))
	if timeout > 0 {
		found, err := r.waitForElement(selector, timeout, false)
		if err != nil {
			return err
		}
		if !found {
			return notFound
		}
	}
	focused, err := r.js(r.s.session, "(()=>{const e=document.querySelector("+quoteJS(selector)+");if(!e)return false;e.focus();return true;})()")
	if err != nil {
		return err
	}
	if !jsTruthy(focused) {
		return notFound
	}
	if clear {
		if r.s.selectAll == 0 {
			var version struct {
				UserAgent string `json:"userAgent"`
			}
			if err := r.call("Browser.getVersion", nil, &version); err != nil {
				return err
			}
			r.s.selectAll = 2
			if strings.Contains(version.UserAgent, "Mac OS X") || strings.Contains(version.UserAgent, "Macintosh") {
				r.s.selectAll = 4
			}
		}
		selectAll := map[string]any{"type": "rawKeyDown", "key": "a", "code": "KeyA", "modifiers": r.s.selectAll, "windowsVirtualKeyCode": 65,
			"nativeVirtualKeyCode": 65, "commands": []string{"SelectAll"}}
		if err := r.call("Input.dispatchKeyEvent", selectAll, nil); err != nil {
			return err
		}
		delete(selectAll, "commands")
		selectAll["type"] = "keyUp"
		if err := r.call("Input.dispatchKeyEvent", selectAll, nil); err != nil {
			return err
		}
		if err := r.pressKey("Backspace", 0); err != nil {
			return err
		}
	}
	for _, ch := range text {
		if err := r.pressKey(string(ch), 0); err != nil {
			return err
		}
	}
	_, err = r.js(r.s.session, "(()=>{const e=document.querySelector("+quoteJS(selector)+");if(!e)return;"+
		"e.dispatchEvent(new Event('input',{bubbles:true}));e.dispatchEvent(new Event('change',{bubbles:true}));})();")
	return err
}

// pyQuote formats s as a Python-style quoted string literal.
func pyQuote(s string) string {
	if strings.Contains(s, "'") && !strings.Contains(s, `"`) {
		return `"` + strings.ReplaceAll(s, `\`, `\\`) + `"`
	}
	return "'" + strings.ReplaceAll(strings.ReplaceAll(s, `\`, `\\`), "'", `\'`) + "'"
}

// drainEvents returns and clears all buffered CDP events.
func (r *helperRun) drainEvents() []browser.Event {
	r.s.eventMu.Lock()
	defer r.s.eventMu.Unlock()
	out := r.s.events
	r.s.events = nil
	return out
}

// waitNetworkIdle waits until no tab network requests are inflight and network activity is idle for idleMS.
func (r *helperRun) waitNetworkIdle(timeout, idleMS float64) (bool, error) {
	deadline := time.Now().Add(time.Duration(timeout * float64(time.Second)))
	last := time.Now()
	inflight := map[string]bool{}
	active := r.s.session
	for time.Now().Before(deadline) {
		for _, ev := range r.drainEvents() {
			if ev.SessionID != active {
				continue
			}
			var p struct {
				RequestID string `json:"requestId"`
			}
			json.Unmarshal(ev.Params, &p)
			switch {
			case ev.Method == "Network.requestWillBeSent":
				inflight[p.RequestID] = true
				last = time.Now()
			case ev.Method == "Network.loadingFinished" || ev.Method == "Network.loadingFailed":
				delete(inflight, p.RequestID)
				last = time.Now()
			case strings.HasPrefix(ev.Method, "Network."):
				last = time.Now()
			}
		}
		if len(inflight) == 0 && float64(time.Since(last).Milliseconds()) >= idleMS {
			return true, nil
		}
		if err := r.sleep(100 * time.Millisecond); err != nil {
			return false, err
		}
	}
	return false, nil
}

// gotoURL navigates the active tab and optionally returns matching domain-skills files from the workspace.
func (r *helperRun) gotoURL(target string, domainSkills bool) (any, error) {
	if err := r.checkURL(target, true); err != nil {
		return nil, err
	}
	r.clearRefusal()
	var out map[string]any
	err := r.call("Page.navigate", map[string]any{"url": target}, &out)
	if refused := r.takeRefusal(); refused != "" {
		return nil, errors.New(refused)
	}
	if err != nil {
		return nil, err
	}
	if out == nil {
		out = map[string]any{}
	}
	if !domainSkills || r.workspace == "" {
		return out, nil
	}
	host := ""
	if u, err := url.Parse(target); err == nil {
		host = strings.ToLower(u.Hostname())
	}
	host, _, _ = strings.Cut(strings.TrimPrefix(host, "www."), ".")
	dir := filepath.Join(r.workspace, "domain-skills", host)
	if !fsx.IsDir(dir) {
		return out, nil
	}
	names := []string{}
	filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err == nil && path != dir && strings.HasSuffix(d.Name(), ".md") {
			names = append(names, d.Name())
		}
		return nil
	})
	sort.Strings(names)
	out["domain_skills"] = names
	return out, nil
}

// newTab opens or reuses a blank tab, navigates to target, and activates it when r.activate is true.
func (r *helperRun) newTab(target string) (any, error) {
	if err := r.checkURL(target, true); err != nil {
		return nil, err
	}
	id, err := r.openOrReuse(target)
	if err != nil {
		return nil, err
	}
	if id != "" && r.activate {
		if err := r.call("Target.activateTarget", map[string]any{"targetId": id}, nil); err != nil {
			log.Warn().Msgf("new_tab: Target.activateTarget failed, tab left in background: %s", err)
		}
	}
	return id, nil
}

func (r *helperRun) openOrReuse(target string) (string, error) {
	if target != "about:blank" {
		if cur, err := r.currentTab(); err == nil {
			u := cur["url"].(string)
			if u == "" || u == "about:blank" || u == "data:text/html," || strings.HasPrefix(u, "about:blank#") || strings.HasPrefix(u, "chrome://newtab") ||
				strings.HasPrefix(u, "chrome://new-tab-page") || strings.HasPrefix(u, "edge://newtab") || strings.HasPrefix(u, "about:newtab") {
				_, err := r.gotoURL(target, false)
				if err == nil {
					return cur["targetId"].(string), nil
				}
				if strings.HasPrefix(err.Error(), "Blocked") {
					return "", err
				}
			}
		}
	}
	var out struct {
		TargetID string `json:"targetId"`
	}
	if err := r.call("Target.createTarget", map[string]any{"url": "about:blank", "background": true}, &out); err != nil {
		return "", err
	}
	if _, err := r.switchTab(out.TargetID, false); err != nil {
		return "", err
	}
	if target != "about:blank" {
		if _, err := r.gotoURL(target, false); err != nil {
			return "", err
		}
	}
	return out.TargetID, nil
}

// ensureRealTab switches to a non-internal tab if the current tab is internal or missing.
func (r *helperRun) ensureRealTab() (any, error) {
	tabs, err := r.listTabs(false)
	if err != nil || len(tabs) == 0 {
		return nil, err
	}
	if cur, err := r.currentTab(); err == nil && cur["url"] != "" && !internalURL(cur["url"].(string)) {
		return cur, nil
	}
	if _, err := r.switchTab(tabs[0]["targetId"].(string), false); err != nil {
		return nil, err
	}
	return tabs[0], nil
}

// jsIn evaluates expr in the active tab or a temporarily attached iframe target.
func (r *helperRun) jsIn(expr, target string) (any, error) {
	if target == "" {
		return r.js(r.s.session, expr)
	}
	var out struct {
		SessionID *string `json:"sessionId"`
	}
	if err := r.call("Target.attachToTarget", map[string]any{"targetId": target, "flatten": true}, &out); err != nil {
		return nil, err
	}
	if out.SessionID == nil {
		return nil, errors.New("Target.attachToTarget did not return a sessionId")
	}
	value, err := r.js(*out.SessionID, expr)
	derr := r.call("Target.detachFromTarget", map[string]any{"sessionId": *out.SessionID}, nil)
	if err != nil {
		return nil, err
	}
	if derr != nil {
		msg := strings.ToLower(derr.Error())
		if !strings.Contains(msg, "no session with given id") && !strings.Contains(msg, "session with given id not found") {
			return nil, derr
		}
	}
	return value, nil
}

// frontIfHidden activates the current tab if its visibilityState is hidden.
func (r *helperRun) frontIfHidden() {
	var state struct {
		Result struct {
			Value any `json:"value"`
		} `json:"result"`
	}
	if err := r.call("Runtime.evaluate", map[string]any{"expression": "document.visibilityState", "returnByValue": true}, &state); err != nil ||
		state.Result.Value != "hidden" {
		return
	}
	if cur, err := r.currentTab(); err == nil {
		r.call("Target.activateTarget", map[string]any{"targetId": cur["targetId"]}, nil)
	}
}

// captureScreenshot captures a PNG screenshot (falling back to JPEG on timeout) and optionally scales it to maxDim.
func (r *helperRun) captureScreenshot(path string, full json.RawMessage, maxDim float64) (string, error) {
	if path == "" {
		if err := os.MkdirAll(r.shotDir, 0o700); err != nil {
			return "", err
		}
		path = filepath.Join(r.shotDir, "shot.png")
	} else {
		if !filepath.IsAbs(path) && r.workspace != "" {
			path = filepath.Join(r.workspace, path)
		}
		abs, err := filepath.Abs(path)
		if err != nil {
			return "", err
		}
		path = abs
		if r.reg != nil && r.reg.registry != nil && r.cfg != nil {
			if reason := r.reg.registry.Unprompted(r.cfg, path); reason != "" {
				return "", errors.New(reason)
			}
			if real := fsx.Resolved(path); real != "" && real != path {
				if reason := r.reg.registry.Unprompted(r.cfg, real); reason != "" {
					return "", errors.New(reason)
				}
			}
		}
	}
	if r.activate {
		r.frontIfHidden()
	}
	shot := func(params map[string]any, deadline time.Duration) (string, error) {
		raw, err := r.send(r.s.session, "Page.captureScreenshot", params, deadline)
		if err != nil {
			return "", err
		}
		var out map[string]json.RawMessage
		if err := json.Unmarshal(raw, &out); err != nil {
			return "", err
		}
		data, ok := out["data"]
		if !ok {
			return "", errors.New("'data'")
		}
		var text string
		return text, json.Unmarshal(data, &text)
	}
	var timeout helperTimeout
	format := "png"
	data, err := shot(map[string]any{"format": "png", "captureBeyondViewport": full}, pngDeadline)
	if errors.As(err, &timeout) {
		format = "jpeg"
		data, err = shot(map[string]any{"format": "jpeg", "quality": 90, "captureBeyondViewport": full}, jpegDeadline)
		if errors.As(err, &timeout) {
			err = fmt.Errorf("Page.captureScreenshot timed out (png after %ss, jpeg after %ss)", secondsG(pngDeadline), secondsG(jpegDeadline))
		}
	}
	if err != nil {
		return "", err
	}
	raw, err := base64.StdEncoding.DecodeString(data)
	if err != nil {
		return "", err
	}
	if err := writeShot(raw, path, format); err != nil {
		return "", err
	}
	if maxDim != 0 {
		if err := shrinkFile(path, int(math.Floor(maxDim))); err != nil {
			return "", err
		}
	}
	return path, nil
}

// writeShot writes screenshot bytes to path, converting JPEG captures to PNG when the path ends in .png. Captures are read through the
// guarded images reader, which contains a panicking decoder and refuses images past images.MaxPixels.
func writeShot(data []byte, path, format string) error {
	if format == "jpeg" && strings.HasSuffix(strings.ToLower(path), ".png") {
		img, err := images.Decode(data, "image/jpeg")
		if err != nil {
			return err
		}
		var buf bytes.Buffer
		if err := png.Encode(&buf, img); err != nil {
			return err
		}
		data = buf.Bytes()
	}
	return fsx.Write(path, data, 0o644)
}

// shrinkFile resizes an image file so its longest side fits within side while preserving format, reading it through the guarded
// images reader.
func shrinkFile(path string, side int) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	img, err := images.Decode(data, "")
	if err != nil {
		return err
	}
	size := img.Bounds().Size()
	if max(size.X, size.Y) <= side || side <= 0 {
		return nil
	}
	alpha := false
	switch img.(type) {
	case *image.NRGBA, *image.NRGBA64, *image.RGBA, *image.RGBA64:
		alpha = !opaqueImage(img)
	}
	w, h := side, max(1, int(math.Round(float64(size.Y)*float64(side)/float64(size.X))))
	if size.Y > size.X {
		w, h = max(1, int(math.Round(float64(size.X)*float64(side)/float64(size.Y)))), side
	}
	thumb := image.NewNRGBA(image.Rect(0, 0, w, h))
	draw.CatmullRom.Scale(thumb, thumb.Bounds(), img, img.Bounds(), draw.Src, nil)
	var buf bytes.Buffer
	ext := strings.ToLower(filepath.Ext(path))
	switch ext {
	case ".png", ".apng":
		err = png.Encode(&buf, thumb)
	case ".jpg", ".jpeg", ".jpe", ".jfif":
		if alpha {
			return errors.New("cannot write mode RGBA as JPEG")
		}
		err = jpeg.Encode(&buf, thumb, &jpeg.Options{Quality: 75})
	case ".gif":
		err = gif.Encode(&buf, thumb, nil)
	case ".bmp", ".dib":
		err = bmp.Encode(&buf, thumb)
	case ".tif", ".tiff":
		err = tiff.Encode(&buf, thumb, nil)
	case ".webp":
		err = nativewebp.Encode(&buf, thumb, nil)
	default:
		return fmt.Errorf("unknown file extension: %s", ext)
	}
	if err != nil {
		return err
	}
	return fsx.Write(path, buf.Bytes(), 0o644)
}

func opaqueImage(img image.Image) bool {
	if o, ok := img.(interface{ Opaque() bool }); ok {
		return o.Opaque()
	}
	return false
}

// helperArgs stores JSON-encoded arguments passed from Python helper calls.
type helperArgs map[string]json.RawMessage

func (a helperArgs) str(key string) string {
	var v string
	json.Unmarshal(a[key], &v)
	return v
}

func (a helperArgs) num(key string) float64 {
	var v float64
	json.Unmarshal(a[key], &v)
	return v
}

func (a helperArgs) truthy(key string) bool {
	var v any
	if json.Unmarshal(a[key], &v) != nil {
		return false
	}
	return config.Truthy(v)
}

// raw returns the raw JSON argument or "null" if omitted.
func (a helperArgs) raw(key string) json.RawMessage {
	if v, ok := a[key]; ok {
		return v
	}
	return json.RawMessage("null")
}

// target extracts a target ID string from a string or tab object argument.
func (a helperArgs) target(key string) string {
	var v any
	json.Unmarshal(a[key], &v)
	switch t := v.(type) {
	case string:
		return t
	case map[string]any:
		for _, k := range []string{"targetId", "target_id"} {
			if id, ok := t[k].(string); ok && id != "" {
				return id
			}
		}
	}
	return ""
}

// helper dispatches a single Python helper call and returns its result.
func (r *helperRun) helper(name string, a helperArgs) (any, error) {
	switch name {
	case "cdp":
		session := r.s.session
		var explicit string
		if json.Unmarshal(a["session_id"], &explicit) == nil && explicit != "" {
			session = explicit
		}
		method := a.str("method")
		if strings.HasPrefix(method, "Target.") {
			session = ""
		}
		timeout := time.Duration(a.num("response_timeout") * float64(time.Second))
		if string(a.raw("response_timeout")) == "null" {
			timeout = noDeadline
		}
		params := a.raw("params")
		if string(params) == "null" {
			params = json.RawMessage("{}")
		}
		var decoded map[string]any
		if json.Unmarshal(params, &decoded) == nil {
			if method == "Page.navigate" || method == "Target.createTarget" {
				if target, ok := decoded["url"].(string); ok {
					if err := r.checkURL(target, true); err != nil {
						return nil, err
					}
				}
			}
			if refused := r.reg.cdpGuardReason(r.ctx, r.cfg, method, decoded, r.s.endpoint, r.s.target, r.local); refused != "" {
				return nil, errors.New(refused)
			}
		}
		navMethod := method == "Page.navigate" || method == "Page.reload" || method == "Page.navigateToHistoryEntry" || method == "Target.createTarget"
		if navMethod {
			r.clearRefusal()
		}
		raw, err := r.send(session, method, params, timeout)
		if navMethod || bytes.Contains(raw, []byte("ERR_BLOCKED_BY_CLIENT")) {
			if refused := r.takeRefusal(); refused != "" {
				return nil, errors.New(refused)
			}
		}
		if err != nil {
			return nil, err
		}
		if len(raw) == 0 {
			return map[string]any{}, nil
		}
		return raw, nil
	case "drain_events":
		events := []map[string]any{}
		for _, ev := range r.drainEvents() {
			params := ev.Params
			if len(params) == 0 {
				params = json.RawMessage("{}")
			}
			var session any
			if ev.SessionID != "" {
				session = ev.SessionID
			}
			events = append(events, map[string]any{"method": ev.Method, "params": params, "session_id": session})
		}
		return events, nil
	case "goto_url":
		return r.gotoURL(a.str("url"), a.truthy("domain_skills"))
	case "page_info":
		r.s.eventMu.Lock()
		dialog := r.s.dialog
		r.s.eventMu.Unlock()
		if dialog != nil {
			return map[string]any{"dialog": dialog}, nil
		}
		value, err := r.evaluate(r.s.session, "JSON.stringify({url:location.href,title:document.title,w:innerWidth,h:innerHeight,"+
			"sx:scrollX,sy:scrollY,pw:document.documentElement.scrollWidth,ph:document.documentElement.scrollHeight})", false)
		if err != nil {
			return nil, err
		}
		var text string
		if raw, ok := value.(json.RawMessage); !ok || json.Unmarshal(raw, &text) != nil || !json.Valid([]byte(text)) {
			return nil, errors.New("page_info: the page did not describe itself as JSON")
		}
		return json.RawMessage(text), nil
	case "click_at_xy":
		for _, kind := range []string{"mousePressed", "mouseReleased"} {
			if err := r.call("Input.dispatchMouseEvent", map[string]any{"type": kind, "x": a.raw("x"), "y": a.raw("y"), "button": a.raw("button"),
				"clickCount": a.raw("clicks")}, nil); err != nil {
				return nil, err
			}
		}
		return nil, nil
	case "type_text":
		return nil, r.call("Input.insertText", map[string]any{"text": a.raw("text")}, nil)
	case "fill_input":
		return nil, r.fillInput(a.str("selector"), a.str("text"), a.truthy("clear_first"), a.num("timeout"))
	case "press_key":
		return nil, r.pressKey(a.str("key"), int(a.num("modifiers")))
	case "scroll":
		return nil, r.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseWheel", "x": a.raw("x"), "y": a.raw("y"), "deltaX": a.raw("dx"),
			"deltaY": a.raw("dy")}, nil)
	case "capture_screenshot":
		return r.captureScreenshot(a.str("path"), a.raw("full"), a.num("max_dim"))
	case "list_tabs":
		return r.listTabs(a.truthy("include_chrome"))
	case "current_tab":
		return r.currentTab()
	case "activate_tab":
		target := a.target("target")
		return target, r.call("Target.activateTarget", map[string]any{"targetId": target}, nil)
	case "switch_tab":
		return r.switchTab(a.target("target"), a.truthy("activate"))
	case "new_tab":
		return r.newTab(a.str("url"))
	case "close_tab":
		target := a.target("target")
		if target == "" {
			cur, err := r.currentTab()
			if err != nil {
				return nil, err
			}
			target = cur["targetId"].(string)
		}
		return nil, r.call("Target.closeTarget", map[string]any{"targetId": target}, nil)
	case "ensure_real_tab":
		return r.ensureRealTab()
	case "iframe_target":
		var out struct {
			TargetInfos []targetInfo `json:"targetInfos"`
		}
		if err := r.call("Target.getTargets", nil, &out); err != nil {
			return nil, err
		}
		for _, t := range out.TargetInfos {
			if t.Type == "iframe" && strings.Contains(t.URL, a.str("url_substr")) {
				return t.TargetID, nil
			}
		}
		return nil, nil
	case "wait_for_load":
		return r.poll("document.readyState", a.num("timeout"), func(v any) bool {
			raw, ok := v.(json.RawMessage)
			return ok && string(raw) == `"complete"`
		})
	case "wait_for_element":
		return r.waitForElement(a.str("selector"), a.num("timeout"), a.truthy("visible"))
	case "wait_for_network_idle":
		return r.waitNetworkIdle(a.num("timeout"), a.num("idle_ms"))
	case "js":
		return r.jsIn(a.str("expression"), a.target("target_id"))
	case "dispatch_key":
		key := a.str("key")
		code, ok := domKeyCodes()[key]
		if runes := []rune(key); !ok && len(runes) == 1 {
			code = int(runes[0])
		}
		_, err := r.js(r.s.session, fmt.Sprintf("(()=>{const e=document.querySelector(%s);if(e){e.focus();e.dispatchEvent(new KeyboardEvent(%s,"+
			"{key:%s,code:%s,keyCode:%d,which:%d,bubbles:true}));}})()", quoteJS(a.str("selector")), quoteJS(a.str("event")), quoteJS(key), quoteJS(key),
			code, code))
		return nil, err
	case "upload_file":
		if r.reg != nil && !r.local && !r.reg.localBackend(r.cfg) {
			return nil, errors.New("upload_file is only available with a local browser")
		}
		rawFiles := a.raw("path")
		var list []string
		var single string
		if json.Unmarshal(rawFiles, &single) == nil {
			list = []string{single}
		} else if err := json.Unmarshal(rawFiles, &list); err != nil || len(list) == 0 {
			return nil, errors.New("upload_file requires a file path or non-empty list of file paths")
		}
		validated := make([]string, len(list))
		for i, item := range list {
			item = strings.TrimSpace(item)
			if item == "" {
				return nil, errors.New("upload_file received an empty file path")
			}
			candidate := item
			if !filepath.IsAbs(candidate) && r.workspace != "" {
				candidate = filepath.Join(r.workspace, candidate)
			}
			abs, err := filepath.Abs(candidate)
			if err != nil {
				return nil, err
			}
			real := fsx.Resolved(abs)
			if real == "" {
				real = abs
			}
			st, err := os.Stat(real)
			if err != nil {
				return nil, err
			}
			if !st.Mode().IsRegular() {
				return nil, fmt.Errorf("upload_file requires a regular file: %s", item)
			}
			if r.reg != nil && r.reg.registry != nil && r.cfg != nil {
				if reason := r.reg.registry.Unreadable(r.cfg, abs); reason != "" {
					return nil, errors.New(reason)
				}
				if real != abs {
					if reason := r.reg.registry.Unreadable(r.cfg, real); reason != "" {
						return nil, errors.New(reason)
					}
				}
			}
			validated[i] = real
		}
		var doc struct {
			Root struct {
				NodeID int `json:"nodeId"`
			} `json:"root"`
		}
		if err := r.call("DOM.getDocument", map[string]any{"depth": -1}, &doc); err != nil {
			return nil, err
		}
		var node struct {
			NodeID int `json:"nodeId"`
		}
		if err := r.call("DOM.querySelector", map[string]any{"nodeId": doc.Root.NodeID, "selector": a.raw("selector")}, &node); err != nil {
			return nil, err
		}
		if node.NodeID == 0 {
			return nil, fmt.Errorf("no element for %s", a.str("selector"))
		}
		return nil, r.call("DOM.setFileInputFiles", map[string]any{"files": validated, "nodeId": node.NodeID}, nil)
	case "http_get":
		return r.httpGet(a.str("url"), a.raw("headers"), a.num("timeout"))
	}
	return nil, fmt.Errorf("%s is not a browser helper", pyQuote(name))
}

func (r *helperRun) httpGet(target string, rawHeaders json.RawMessage, timeoutSec float64) (string, error) {
	if err := r.checkURL(target, false); err != nil {
		return "", err
	}
	if timeoutSec <= 0 {
		timeoutSec = 20.0
	}
	timeout := time.Duration(min(max(timeoutSec, 1.0), 300.0) * float64(time.Second))
	var extra map[string]string
	var hdrs map[string]any
	if len(rawHeaders) > 0 && string(rawHeaders) != "null" && json.Unmarshal(rawHeaders, &hdrs) == nil && len(hdrs) > 0 {
		extra = make(map[string]string, len(hdrs))
		for k, v := range hdrs {
			extra[k] = fmt.Sprint(v)
		}
	}
	if !r.local && r.reg.browserUseByKey(r.cfg) {
		if p, ok := r.reg.browser.Provider("browser-use"); ok && p.Fetch != nil {
			return p.Fetch(r.ctx, r.cfg, target, extra, timeout)
		}
	}
	private := r.local || r.reg.localBackend(r.cfg) || privateURLs(r.cfg)
	client := web.Guarded(r.cfg, timeout, true, web.Policy{Private: private})
	prev := client.CheckRedirect
	client.CheckRedirect = func(next *http.Request, via []*http.Request) error {
		if prev != nil {
			if err := prev(next, via); err != nil {
				return err
			}
		}
		return r.checkURL(next.URL.String(), false)
	}
	req, err := http.NewRequestWithContext(r.ctx, http.MethodGet, target, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0")
	req.Header.Set("Accept-Encoding", "gzip")
	for k, v := range extra {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if err := r.checkURL(resp.Request.URL.String(), false); err != nil {
		return "", err
	}
	if resp.StatusCode >= 400 {
		return "", fmt.Errorf("HTTP Error %d: %s", resp.StatusCode, resp.Status)
	}
	const maxHTTPGetBody = 64 << 20
	var reader io.Reader = resp.Body
	if strings.EqualFold(strings.TrimSpace(resp.Header.Get("Content-Encoding")), "gzip") {
		gz, err := gzip.NewReader(resp.Body)
		if err != nil {
			return "", err
		}
		defer gz.Close()
		reader = gz
	}
	data, err := io.ReadAll(io.LimitReader(reader, maxHTTPGetBody+1))
	if err != nil {
		return "", err
	}
	if len(data) > maxHTTPGetBody {
		return "", fmt.Errorf("http_get response exceeded %d-byte limit", maxHTTPGetBody)
	}
	return strings.ToValidUTF8(string(web.Decoded(resp.Header.Get("Content-Type"), data)), "\uFFFD"), nil
}

// servedHelpers lists all browser helper names exposed to Python.
var servedHelpers = []string{"cdp", "drain_events", "goto_url", "page_info", "click_at_xy", "type_text", "fill_input", "press_key", "scroll",
	"capture_screenshot", "list_tabs", "current_tab", "activate_tab", "switch_tab", "new_tab", "close_tab", "ensure_real_tab", "iframe_target",
	"wait_for_load", "wait_for_element", "wait_for_network_idle", "js", "dispatch_key", "upload_file", "http_get"}

// answer executes a JSON-RPC helper request and returns the serialized JSON reply.
func (r *helperRun) answer(line []byte) []byte {
	var req struct {
		Helper string     `json:"helper"`
		Args   helperArgs `json:"args"`
	}
	var value any
	err := json.Unmarshal(line, &req)
	if err == nil {
		if !slices.Contains(servedHelpers, req.Helper) {
			err = fmt.Errorf("%s is not a browser helper", pyQuote(req.Helper))
		} else {
			value, err = r.helper(req.Helper, req.Args)
		}
	}
	var reply map[string]any
	switch {
	case err != nil:
		reply = errorReply(err)
	default:
		if text, ok := value.(unserializable); ok {
			reply = map[string]any{"unserializable": string(text)}
		} else {
			reply = map[string]any{"result": value}
		}
	}
	data, merr := json.Marshal(reply)
	if merr != nil {
		data, _ = json.Marshal(map[string]any{"error": merr.Error(), "type": "RuntimeError"})
	}
	return data
}

// errorReply maps a Go error to a Python exception payload, including OSError errno details.
func errorReply(err error) map[string]any {
	var timeout helperTimeout
	if errors.As(err, &timeout) {
		return map[string]any{"error": err.Error(), "type": "TimeoutError"}
	}
	var pathErr *os.PathError
	var errno syscall.Errno
	if errors.As(err, &pathErr) && errors.As(pathErr.Err, &errno) {
		args := []any{int(errno), errno.Error(), pathErr.Path}
		if runtime.GOOS == "windows" {
			args = []any{0, strings.TrimRight(errno.Error(), " .\r\n"), pathErr.Path, int(errno)}
		}
		return map[string]any{"error": err.Error(), "type": "OSError", "oserror": args}
	}
	return map[string]any{"error": err.Error(), "type": "RuntimeError"}
}

// serve reads newline-delimited helper requests from requests and writes replies until EOF or write failure.
func (r *helperRun) serve(requests io.Reader, replies io.Writer) {
	var failed error
	split := lines.New(func(line string) {
		if failed == nil {
			_, failed = replies.Write(append(r.answer([]byte(line)), '\n'))
		}
	})
	buf := make([]byte, 64<<10)
	for failed == nil {
		n, err := requests.Read(buf)
		split.Write(buf[:n])
		if err != nil {
			return
		}
	}
}
