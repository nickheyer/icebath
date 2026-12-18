package tools

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/browser"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/generation"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const cdpDocs = "https://chromedevtools.github.io/devtools-protocol/"

// browser_cdp tool description fragments assembled based on available sibling tools.
const (
	cdpLead = "Send a raw Chrome DevTools Protocol (CDP) command. Escape hatch for browser operations the other browser tools don't cover.\n\n" +
		"**Requires a reachable CDP endpoint.** Available when the user has connected a running Chrome, Brave, Chromium or Edge browser in " +
		"/browser, and reaches only that browser."
	cdpStarted = " Browsers launched by icebath, either locally or on a cloud service (Browserbase, Browser Use, Firecrawl), accept the " +
		"same commands through browser_exec's cdp('Domain.method', **params) helper."
	cdpAbout = " If the tool is in your toolset at all, a CDP endpoint is already reachable.\n\n" +
		"**CDP method reference:** " + cdpDocs + ". Use an available documentation lookup or extraction tool on a method's URL (e.g. " +
		"'/tot/Page/#method-handleJavaScriptDialog') to look up parameters and return shape.\n\n" +
		"**Common patterns:**\n" +
		"- List tabs: method='Target.getTargets', params={}\n" +
		"- Handle a native JS dialog: method='Page.handleJavaScriptDialog', params={'accept': true, 'promptText': ''}, target_id=<tabId>\n" +
		"- Get all cookies: method='Network.getAllCookies', params={}\n" +
		"- Eval in a specific tab: method='Runtime.evaluate', params={'expression': '...', 'returnByValue': true}, target_id=<tabId>\n" +
		"- Set viewport for a tab: method='Emulation.setDeviceMetricsOverride', params={'width': 1280, 'height': 720, 'deviceScaleFactor': 1, " +
		"'mobile': false}, target_id=<tabId>\n\n" +
		"**Usage rules:**\n" +
		"- Browser-level methods (Target.*, Browser.*, Storage.*): omit target_id and frame_id.\n" +
		"- Page-level methods (Page.*, Runtime.*, DOM.*, Emulation.*, Network.* scoped to a tab): pass target_id from Target.getTargets.\n" +
		"- **Cross-origin iframe scope** (Runtime.evaluate inside an OOPIF, Page.* targeting a frame target, etc.): pass a frame_id from " +
		"Page.getFrameTree. This routes through the CDP supervisor's live connection, which is required on Browserbase where stateless CDP " +
		"calls hit signed-URL expiry.\n" +
		"- Each stateless call (without frame_id) is independent: sessions and event subscriptions do not persist between calls. For stateful " +
		"workflows, use frame_id routing"
	cdpStateful  = ", or browser_exec, which keeps its tab and connection across calls"
	cdpReference = " The web_extract tool is available for fetching CDP documentation URLs."
)

// cdpDescription assembles the browser_cdp description, naming browser_exec and web_extract only when carries reports them offered.
func cdpDescription(carries func(name string) bool) string {
	exec := carries(Exec)
	description := cdpLead
	if exec {
		description += cdpStarted
	}
	description += cdpAbout
	if exec {
		description += cdpStateful
	}
	description += "."
	if carries(extractTool) {
		description += cdpReference
	}
	return description
}

// fitCDP rebuilds the browser_cdp description against the tools the session is offered. The served schema is shared, so a fitted one is
// a copy.
func fitCDP(schema map[string]any, carries func(name string) bool) map[string]any {
	description := cdpDescription(carries)
	if served, _ := schema["description"].(string); served == description {
		return schema
	}
	out := maps.Clone(schema)
	out["description"] = description
	return out
}

// cdpSchema returns the browser_cdp tool schema with the description that names every sibling tool; fitCDP trims it per session.
func cdpSchema() map[string]any {
	description := cdpDescription(func(string) bool { return true })
	return map[string]any{"description": description, "parameters": map[string]any{"type": "object", "required": []string{"method"},
		"properties": map[string]any{
			"method": tools.Property("string", "CDP method name, e.g. 'Target.getTargets', 'Runtime.evaluate', 'Page.handleJavaScriptDialog'."),
			"params": map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": true,
				"description": "Method-specific parameters as a JSON object. Omit or pass {} for methods that take no parameters."},
			"target_id": tools.Property("string", "Optional. Target/tab ID from Target.getTargets result (each entry's 'targetId'). Use for "+
				"page-level methods at the top-level tab scope. Mutually exclusive with frame_id."),
			"frame_id": tools.Property("string", "Optional. Out-of-process iframe (OOPIF) frame id from Page.getFrameTree. When set, routes the "+
				"call through the CDP supervisor's live session for that iframe. Essential for Runtime.evaluate inside cross-origin iframes, "+
				"especially on Browserbase where fresh per-call CDP connections can't keep up with signed URL rotation. For same-origin iframes, "+
				"use parent contentWindow/contentDocument from Runtime.evaluate at the top-level page instead."),
			"timeout": map[string]any{"type": "number", "default": 30, "description": "Timeout in seconds (default 30, max 300)."},
		}}}
}

// Methods that inspect or manage tabs without reading page bodies, cookies, DOM, or storage.
var pageSafe = []string{"Browser.getVersion", "Target.getTargets", "Target.attachToTarget", "Target.detachFromTarget", "Target.createTarget",
	"Target.activateTarget", "Target.closeTarget", "Page.navigate", "Page.reload", "Page.stopLoading"}

// Result paths that always contain opaque base64, and paths that do when paired with base64Encoded, by method, built on first use.
var (
	alwaysBinary = sync.OnceValue(func() map[string][][]string {
		return map[string][][]string{"Page.captureScreenshot": {{"data"}}, "Page.printToPDF": {{"data"}},
			"Network.streamResourceContent": {{"bufferedData"}}, "HeadlessExperimental.beginFrame": {{"screenshotData"}},
			"CacheStorage.requestCachedResponse": {{"response", "body"}}}
	})
	flaggedBinary = sync.OnceValue(func() map[string][][]string {
		return map[string][][]string{"Network.getResponseBody": {{"body"}}, "Fetch.getResponseBody": {{"body"}}, "IO.read": {{"data"}},
			"Network.getRequestPostData": {{"postData"}}}
	})
)

func leaf(paths [][]string, key string) bool {
	return slices.ContainsFunc(paths, func(p []string) bool { return len(p) == 1 && p[0] == key })
}

func descend(paths [][]string, key string) [][]string {
	var out [][]string
	for _, p := range paths {
		if len(p) > 1 && p[0] == key {
			out = append(out, p[1:])
		}
	}
	return out
}

// redactResult masks profile secrets in browser results while leaving declared binary paths untouched.
func redactResult(profile string, value any, always, flagged [][]string, depth int) any {
	if depth >= redact.WalkDepth {
		return redact.WalkMarker
	}
	switch v := value.(type) {
	case string:
		return pageText(profile, v)
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = redactResult(profile, item, nil, nil, depth+1)
		}
		return out
	case map[string]any:
		encoded := v["base64Encoded"] == true
		out := make(map[string]any, len(v))
		for key, item := range v {
			opaque := leaf(always, key) || leaf(flagged, key) && encoded
			if s, ok := item.(string); ok && opaque {
				out[pageText(profile, key)] = s
				continue
			}
			out[pageText(profile, key)] = redactResult(profile, item, descend(always, key), descend(flagged, key), depth+1)
		}
		return out
	}
	return value
}

// Opaque replaces base64 payloads at declared result paths using the keep callback.
func Opaque(method string, result any, keep func(data string) any) any {
	return opaque(result, alwaysBinary()[method], flaggedBinary()[method], keep, 0)
}

func opaque(value any, always, flagged [][]string, keep func(string) any, depth int) any {
	object, ok := value.(map[string]any)
	if !ok || depth >= redact.WalkDepth || len(always) == 0 && len(flagged) == 0 {
		return value
	}
	encoded := object["base64Encoded"] == true
	out := make(map[string]any, len(object))
	for key, item := range object {
		if s, ok := item.(string); ok && (leaf(always, key) || leaf(flagged, key) && encoded) {
			out[key] = keep(s)
			continue
		}
		out[key] = opaque(item, descend(always, key), descend(flagged, key), keep, depth+1)
	}
	return out
}

// thumbnail returns a data URL thumbnail for the first image in a method result's declared binary paths, or "".
func thumbnail(method string, result any) string {
	for _, declared := range []struct {
		paths   [][]string
		flagged bool
	}{{alwaysBinary()[method], false}, {flaggedBinary()[method], true}} {
		for _, path := range declared.paths {
			parent, _ := result.(map[string]any)
			for _, key := range path[:len(path)-1] {
				parent, _ = parent[key].(map[string]any)
			}
			data, _ := parent[path[len(path)-1]].(string)
			if data == "" || declared.flagged && parent["base64Encoded"] != true {
				continue
			}
			raw, err := base64.StdEncoding.DecodeString(data)
			if err != nil {
				continue
			}
			if small, mime := tools.Thumbnail(raw); small != nil {
				return generation.DataURL(mime, small)
			}
		}
	}
	return ""
}

// toolErr formats a JSON error response with message first followed by ordered extra key-value pairs.
func toolErr(message string, extra ...any) string {
	result := map[string]any{"error": message}
	order := []string{"error"}
	for i := 0; i+1 < len(extra); i += 2 {
		result[extra[i].(string)] = extra[i+1]
		order = append(order, extra[i].(string))
	}
	return orderedJSON(result, order...)
}

func cdpBlocked(message, method string) string {
	return toolErr(message, "method", method, "cdp_docs", cdpDocs)
}

func paramStr(params map[string]any, key string) string {
	v := params[key]
	if !config.Truthy(v) {
		return ""
	}
	return fmt.Sprint(v)
}

type paramGuard struct {
	probe    func(params map[string]any, blocked func(string) bool) string
	template string
}

// navigateTarget returns the target URL if Page.navigate is blocked, or "" if allowed.
func navigateTarget(params map[string]any, blocked func(string) bool) string {
	if target := strings.TrimSpace(paramStr(params, "url")); target != "" && blocked(target) {
		return target
	}
	return ""
}

// paramGuards maps each CDP method with an address in its parameters to the probe that finds it and the refusal to give, built on
// first use.
var paramGuards = sync.OnceValue(func() map[string]paramGuard {
	return map[string]paramGuard{
		"Page.navigate": {navigateTarget, "Blocked: CDP Page.navigate target is a private or internal address (%s)."},
		"Target.createTarget": {func(params map[string]any, blocked func(string) bool) string {
			if strings.ToLower(strings.TrimSpace(paramStr(params, "url"))) == "about:blank" {
				return ""
			}
			return navigateTarget(params, blocked)
		}, "Blocked: CDP Target.createTarget url is a private or internal address (%s)."},
		"Runtime.evaluate": {func(params map[string]any, blocked func(string) bool) string {
			return scriptTargets(paramStr(params, "expression"), blocked)
		}, "Blocked: CDP Runtime.evaluate expression targets a private or internal address (%s)."},
	}
})

const unverified = "<unverified>"

var originless = []string{"about:", "chrome:", "chrome-untrusted:", "chrome-search:", "devtools:", "edge:", "brave:"}

// privatePage returns any private page URL reachable by a non-safe method, or unverified if targets cannot be read.
func (r *registrant) privatePage(ctx context.Context, cfg *config.Config, endpoint, target string) string {
	if endpoint == "" {
		return unverified
	}
	raw, err := freshCall(ctx, cfg.Getenv, endpoint, "Target.getTargets", map[string]any{}, "", 5*time.Second)
	if err != nil {
		log.Debug().Msgf("browser_cdp: page-URL probe failed: %s", r.echo(cfg, err.Error()))
		return unverified
	}
	var listed struct {
		TargetInfos []targetInfo `json:"targetInfos"`
	}
	json.Unmarshal(raw, &listed)
	var acted *targetInfo
	if target != "" {
		for i := range listed.TargetInfos {
			if listed.TargetInfos[i].TargetID == target {
				acted = &listed.TargetInfos[i]
				break
			}
		}
	}
	if acted != nil && acted.URL != "" {
		if blocked(cfg, acted.URL) {
			return acted.URL
		}
		if acted.Type == "page" {
			return ""
		}
	}
	for _, t := range listed.TargetInfos {
		if t.Type != "page" || t.URL == "" || slices.ContainsFunc(originless, func(p string) bool { return strings.HasPrefix(t.URL, p) }) {
			continue
		}
		if blocked(cfg, t.URL) {
			return t.URL
		}
	}
	return ""
}

// nonFetching lists methods with URL parameters that specify hosts without fetching them.
var nonFetching = []string{"Network.setBlockedURLs", "Network.setRequestInterception", "Fetch.enable", "Page.handleJavaScriptDialog",
	"Network.setCookie", "Network.setCookies", "Network.deleteCookies", "Storage.setCookies"}

// paramLiterals extracts all URLs from parameters, including full "url" values and http or scheme-relative literals.
func paramLiterals(value any, key string) []string {
	switch v := value.(type) {
	case string:
		var out []string
		if key == "url" && strings.TrimSpace(v) != "" {
			out = append(out, strings.TrimSpace(v))
		}
		return append(out, urlLiterals(v, true)...)
	case []any:
		var out []string
		for _, item := range v {
			out = append(out, paramLiterals(item, key)...)
		}
		return out
	case map[string]any:
		var out []string
		for _, k := range slices.Sorted(func(yield func(string) bool) {
			for k := range v {
				if !yield(k) {
					return
				}
			}
		}) {
			out = append(out, paramLiterals(v[k], k)...)
		}
		return out
	}
	return nil
}

// fetched returns distinct URLs that a CDP call could cause the browser to fetch.
func fetched(method string, params map[string]any) []string {
	if strings.HasPrefix(method, "Input.") || slices.Contains(nonFetching, method) {
		return nil
	}
	return strs.Unique(paramLiterals(params, ""))
}

// cdpGuard returns a blocked error JSON if a raw call targets cloud metadata, a private address, or a private page.
func (r *registrant) cdpGuard(ctx context.Context, cfg *config.Config, method string, params map[string]any, endpoint, target string) string {
	if msg := r.cdpGuardReason(ctx, cfg, method, params, endpoint, target, false); msg != "" {
		return cdpBlocked(msg, method)
	}
	return ""
}

// cdpGuardReason returns the refusal message if a raw CDP call targets cloud metadata, a private address, or a private page, or "".
func (r *registrant) cdpGuardReason(ctx context.Context, cfg *config.Config, method string, params map[string]any, endpoint, target string, local bool) string {
	active := !local && r.guardActive(cfg)
	guard, guarded := paramGuards()[method]
	refused := func(u string) bool { return blocked(cfg, u) }
	if active && guarded {
		if literal := guard.probe(params, refused); literal != "" {
			return fmt.Sprintf(guard.template, literal)
		}
	}
	literals := fetched(method, params)
	for _, u := range literals {
		if metadataLiteral(u) {
			return fmt.Sprintf("Blocked: CDP %s targets a cloud metadata endpoint (%s).", method, u)
		}
	}
	if !active {
		return ""
	}
	if !guarded {
		for _, u := range literals {
			low := strings.ToLower(u)
			if (strings.HasPrefix(low, "http://") || strings.HasPrefix(low, "https://")) && blocked(cfg, u) {
				return fmt.Sprintf("Blocked: CDP %s params target a private or internal address (%s).", method, u)
			}
		}
	}
	if !slices.Contains(pageSafe, method) {
		switch page := r.privatePage(ctx, cfg, endpoint, target); page {
		case "":
		case unverified:
			return fmt.Sprintf("Blocked: could not read browser targets to verify that raw CDP method %s cannot reach a private "+
				"or internal page.", strconv.Quote(method))
		default:
			return fmt.Sprintf("Blocked: page URL targets a private or internal address (%s). Raw CDP method %s could expose private "+
				"page content or state.", page, strconv.Quote(method))
		}
	}
	return ""
}

// freshCall executes a CDP command on a new connection, attaching to target with flatten=true when specified.
func freshCall(ctx context.Context, env httpx.Env, endpoint, method string, params map[string]any, target string, timeout time.Duration) (json.RawMessage,
	error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	conn, err := browser.Dial(ctx, env, endpoint, 0)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	session := ""
	if target != "" {
		raw, err := conn.Call(ctx, "Target.attachToTarget", map[string]any{"targetId": target, "flatten": true}, "")
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				return nil, fmt.Errorf("Timed out attaching to target %s: %w", target, err)
			}
			return nil, fmt.Errorf("Target.attachToTarget failed: %w", err)
		}
		var attached struct {
			SessionID string `json:"sessionId"`
		}
		if json.Unmarshal(raw, &attached) != nil || attached.SessionID == "" {
			return nil, errors.New("Target.attachToTarget did not return a sessionId")
		}
		session = attached.SessionID
	}
	raw, err := conn.Call(ctx, method, params, session)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, fmt.Errorf("Timed out waiting for response to %s: %w", method, err)
		}
		return nil, err
	}
	return raw, nil
}

// echo formats an endpoint or error string for tool results and logs by redacting secrets and restoring configured variable syntax.
func (r *registrant) echo(cfg *config.Config, text string) string {
	return r.said(cfg, redactEndpoint(cfg, text))
}

// cdpFailed formats a browser_cdp error result for a failed fresh-connection call with endpoint details redacted.
func (r *registrant) cdpFailed(cfg *config.Config, endpoint, method string, limit float64, err error) string {
	said := r.echo(cfg, err.Error())
	var protocol *browser.ProtocolError
	var socket *browser.SocketError
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return toolErr(fmt.Sprintf("CDP call timed out after %ss: %s", strconv.FormatFloat(limit, 'f', -1, 64), said), "method", method)
	case errors.As(err, &protocol):
		return toolErr(said, "method", method)
	case errors.As(err, &socket), errors.Is(err, browser.ErrClosed):
		return toolErr(fmt.Sprintf("WebSocket error talking to CDP at %s: %s. The browser may have disconnected, so try '/browser connect' again.",
			r.echo(cfg, endpoint), said), "method", method)
	case strings.HasPrefix(err.Error(), "Target.attachToTarget"):
		return toolErr(said, "method", method)
	default:
		log.Error().Str("error", said).Msg("browser_cdp unexpected error")
		return toolErr("Unexpected error: "+said, "method", method)
	}
}

// viaSupervisor routes a CDP command through the supervisor's live session for an out-of-process iframe.
func (r *registrant) viaSupervisor(call *tools.Call, task, frame, method string, params map[string]any, timeout time.Duration) string {
	s := r.supervisors.get(task)
	if s == nil {
		return toolErr(fmt.Sprintf("No CDP supervisor is attached for task=%s. Call browser_exec first, or ask the user to type /browser connect, "+
			"so the supervisor can attach. Page.getFrameTree then lists the frame ids you can pass here.", strconv.Quote(task)))
	}
	tree := s.snapshot().Tree
	var info map[string]any
	candidates := []any{tree["top"]}
	if children, ok := tree["children"].([]any); ok {
		candidates = append(candidates, children...)
	}
	for _, f := range candidates {
		if o, ok := f.(map[string]any); ok && o["frame_id"] == frame {
			info = o
			break
		}
	}
	if info == nil {
		s.mu.Lock()
		f, ok := s.frames.get(frame)
		s.mu.Unlock()
		if ok {
			info = f.view()
		}
	}
	if info == nil {
		return toolErr(fmt.Sprintf("frame_id %s not found in supervisor state. Call Page.getFrameTree to see the current frames.", strconv.Quote(frame)))
	}
	session, _ := info["session_id"].(string)
	if session == "" {
		return toolErr(fmt.Sprintf("frame_id %s is not an out-of-process iframe (no dedicated CDP session). For same-origin iframes, use "+
			"`browser_cdp(method='Runtime.evaluate', params={'expression': \"document.querySelector('iframe').contentDocument.title\"})` at the "+
			"top-level page instead.", strconv.Quote(frame)))
	}
	conn := s.connection()
	if conn == nil || !s.healthy() {
		return toolErr("CDP supervisor loop is not running. Try reconnecting with /browser connect.")
	}
	raw, err := s.call(conn, method, params, session, timeout)
	if err != nil {
		return toolErr("CDP call via supervisor failed: "+r.echo(call.Env.Config, err.Error()), "cdp_docs", cdpDocs)
	}
	var result any = map[string]any{}
	if len(raw) > 0 {
		json.Unmarshal(raw, &result)
	}
	call.Display = thumbnail(method, result)
	return orderedJSON(map[string]any{"success": true, "method": method, "frame_id": frame, "session_id": session,
		"result": redactResult(call.Env.Config.Profile(), result, alwaysBinary()[method], flaggedBinary()[method], 0)}, "success", "method", "frame_id",
		"session_id", "result")
}

// secondsArg parses a numeric timeout argument, returning false if unset or invalid.
func secondsArg(v any) (float64, bool) {
	switch t := v.(type) {
	case nil:
		return 0, false
	case bool:
		if t {
			return 1, true
		}
		return 0, true
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(strings.ReplaceAll(t, "_", "")), 64)
		return f, err == nil
	}
	f, err := cast.ToFloat64E(v)
	return f, err == nil
}

// cdp executes a raw CDP command on a fresh connection or through a frame's supervisor session under the private-page guard.
func (r *registrant) cdp(ctx context.Context, call *tools.Call) string {
	cfg := call.Env.Config
	task := cmp.Or(call.SessionID, "default")
	method, _ := call.Args["method"].(string)
	target, _ := call.Args["target_id"].(string)
	frame, _ := call.Args["frame_id"].(string)
	timeoutArg, given := call.Args["timeout"]
	if !given {
		timeoutArg = 30.0
	}
	rawParams := call.Args["params"]
	params, isObject := rawParams.(map[string]any)
	if rawParams == nil || !config.Truthy(rawParams) {
		params, isObject = map[string]any{}, true
	}
	endpoint := strings.TrimSpace(r.override(ctx, cfg))
	if frame != "" {
		if !isObject {
			params = map[string]any{}
		}
		if refused := r.cdpGuard(ctx, cfg, method, params, endpoint, frame); refused != "" {
			return refused
		}
		wait, ok := secondsArg(timeoutArg)
		if !ok {
			return toolErr(fmt.Sprintf("CDP call via supervisor failed: timeout must be a number, got %T", timeoutArg), "cdp_docs", cdpDocs)
		}
		return r.viaSupervisor(call, task, frame, method, params, time.Duration(wait*float64(time.Second)))
	}
	if method == "" {
		return toolErr("'method' is required (e.g. 'Target.getTargets')", "cdp_docs", cdpDocs)
	}
	if endpoint == "" {
		return toolErr("No CDP endpoint is available. Ask the user to run /browser connect to attach a running Chrome, Brave, Chromium, "+
			"or Edge browser.", "cdp_docs", cdpDocs)
	}
	if !strings.HasPrefix(endpoint, "ws://") && !strings.HasPrefix(endpoint, "wss://") {
		return toolErr(fmt.Sprintf("CDP endpoint is not a WebSocket URL: %s. Expected ws://... or wss://... from /browser connect "+
			"resolution. Check that a Chromium-family browser is listening on the debug port.", strconv.Quote(r.echo(cfg, endpoint))))
	}
	if !isObject {
		return toolErr(fmt.Sprintf("'params' must be an object/dict, got %T", rawParams))
	}
	if refused := r.cdpGuard(ctx, cfg, method, params, endpoint, target); refused != "" {
		return refused
	}
	limit := 30.0
	if config.Truthy(timeoutArg) {
		if f, ok := secondsArg(timeoutArg); ok {
			limit = f
		}
	}
	limit = max(min(limit, 300), 1)
	raw, err := freshCall(ctx, cfg.Getenv, endpoint, method, params, target, time.Duration(limit*float64(time.Second)))
	if err != nil {
		return r.cdpFailed(cfg, endpoint, method, limit, err)
	}
	var result any = map[string]any{}
	if len(raw) > 0 {
		if json.Unmarshal(raw, &result) != nil {
			result = map[string]any{}
		}
	}
	if _, ok := result.(map[string]any); !ok {
		return toolErr(fmt.Sprintf("Unexpected error: browser response for %s is not a JSON object", method), "method", method)
	}
	call.Display = thumbnail(method, result)
	payload := map[string]any{"success": true, "method": method, "result": redactResult(cfg.Profile(), result, alwaysBinary()[method],
		flaggedBinary()[method], 0)}
	if target != "" {
		payload["target_id"] = target
	}
	return orderedJSON(payload, "success", "method", "result", "target_id")
}
