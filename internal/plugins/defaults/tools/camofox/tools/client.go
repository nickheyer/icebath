package tools

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog/log"
	"github.com/spf13/cast"

	browserconfig "github.com/nickheyer/icebath/v2/internal/browser/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	camofoxconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/camofox/config"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const (
	noSession  = "No browser session. Call browser_navigate first."
	dockerHint = "docker run -p 9377:9377 -e CAMOFOX_PORT=9377 jo-inc/camofox-browser"
	// commandTimeout uses the browser Startup command timeout setting.
	commandTimeout = 0
	// Maximum Camofox HTTP response body size.
	maxCamofoxBody = 64 << 20
)

// scope bundles the context, profile config, and tool environment for a Camofox call.
type scope struct {
	r   *registrant
	ctx context.Context
	cfg *config.Config
	env *tools.Env
	// Active tool call used to attach screenshot thumbnails, or nil outside a tool call.
	call *tools.Call
}

// setting returns the trimmed string value for a profile setting key.
func (s *scope) setting(key string) string { return strings.TrimSpace(s.cfg.GetString(key)) }

// url returns the Camofox server URL without trailing slashes, or "" if unset.
func (s *scope) url() string { return strings.TrimRight(s.setting(camofoxconfig.URL), "/") }

// authHeaders returns an Authorization Bearer header when an API key is configured.
func (s *scope) authHeaders() http.Header {
	h := http.Header{}
	if key := s.setting(camofoxconfig.APIKey); key != "" {
		h.Set("Authorization", "Bearer "+key)
	}
	return h
}

// commandTimeout returns the configured command timeout in seconds, clamped to at least 5.
func (s *scope) commandTimeout() int64 {
	return max(int64(s.cfg.GetDuration(browserconfig.CommandTimeout)/time.Second), 5)
}

// flag reports whether a boolean toggle is enabled, preferring a valid env var over the stored setting.
func (s *scope) flag(variable, key string) bool {
	raw := strings.ToLower(strings.TrimSpace(s.cfg.Getenv(variable)))
	switch raw {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	}
	if raw != "" {
		log.Debug().Msgf("Ignoring invalid boolean env %s=%s", variable, strconv.Quote(raw))
	}
	return cast.ToBool(s.cfg.Stored(key))
}

// stateDir returns the profile's Camofox state directory, used to derive a stable user identity.
func (s *scope) stateDir() string {
	return filepath.Join(s.cfg.ProfileDir(s.cfg.Profile()), "browser_auth", "camofox")
}

// identity pairs a Camofox user ID with a task session key.
type identity struct{ userID, sessionKey string }

// uuid5Hex returns a dashless hex SHA-1 UUIDv5 for name in the URL namespace.
func uuid5Hex(name string) string {
	return strings.ReplaceAll(uuid.NewSHA1(uuid.NameSpaceURL, []byte(name)).String(), "-", "")
}

// managedIdentity derives a deterministic user ID for the profile and session key for the task.
func (s *scope) managedIdentity(task string) identity {
	root := s.stateDir()
	return identity{userID: "icebath_" + uuid5Hex("camofox-user:" + root)[:10], sessionKey: "task_" + uuid5Hex("camofox-session:" + root + ":" + cmp.Or(task, "default"))[:16]}
}

// identityOverride returns configured user and session overrides, or nil when no user ID is set.
func (s *scope) identityOverride(task string) *identity {
	userID := s.setting(camofoxconfig.UserID)
	if userID == "" {
		return nil
	}
	key := s.setting(camofoxconfig.SessionKey)
	if key == "" {
		key = "task_" + strs.Head(cmp.Or(task, "default"), 16)
	}
	return &identity{userID: userID, sessionKey: key}
}

// managed reports whether the profile reuses a single Camofox user across sessions.
func (s *scope) managed() bool { return s.cfg.GetBool(camofoxconfig.ManagedPersistence) }

// loopbackHost reports whether hostname resolves to a local loopback address.
func loopbackHost(hostname string) bool {
	host := strings.ToLower(strings.TrimSpace(hostname))
	return host != "" && (host == "localhost.localdomain" || httpx.Loopback(host))
}

// rewriteLoopback rewrites loopback URLs to the configured Docker host alias when enabled,
// returning rewrite metadata if changed.
func (s *scope) rewriteLoopback(raw string) (string, map[string]any, error) {
	if !s.flag(camofoxconfig.RewriteLoopbackEnv, camofoxconfig.RewriteLoopback) {
		return raw, nil, nil
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return raw, nil, nil
	}
	alias := s.setting(camofoxconfig.LoopbackHostAlias)
	hostname := strings.ToLower(parsed.Hostname())
	if parsed.Scheme != "http" && parsed.Scheme != "https" || !loopbackHost(hostname) {
		return raw, nil, nil
	}
	host := alias
	if strings.Contains(alias, ":") && !strings.HasPrefix(alias, "[") {
		host = "[" + alias + "]"
	}
	if port := parsed.Port(); port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n < 0 || n > 65535 {
			return "", nil, fmt.Errorf("Port could not be cast to integer value as %s", strconv.Quote(port))
		}
		if n != 0 {
			host += ":" + strconv.Itoa(n)
		}
	}
	next := *parsed
	next.Host = host
	if next.User.Username() == "" {
		next.User = nil
	}
	rewritten := next.String()
	return rewritten, map[string]any{"from": hostname, "to": alias, "original_url": raw, "rewritten_url": rewritten}, nil
}

// reply represents an HTTP response from the Camofox server.
type reply struct {
	status int
	body   []byte
	url    string
	// Sanitized 3xx Location target without userinfo, query, or fragment.
	moved string
}

// httpError represents a 3xx, 4xx, or 5xx HTTP response from Camofox.
type httpError struct {
	status int
	text   string
	body   []byte
}

func (e *httpError) Error() string { return e.text }

// statusIn reports whether err is an httpError matching any of the given status codes.
func statusIn(err error, statuses ...int) bool {
	var he *httpError
	if !errors.As(err, &he) {
		return false
	}
	for _, st := range statuses {
		if he.status == st {
			return true
		}
	}
	return false
}

// connectionError wraps transport failures where no response was received from the server.
type connectionError struct{ err error }

func (e *connectionError) Error() string { return e.err.Error() }
func (e *connectionError) Unwrap() error { return e.err }

// Request lifecycle stages used to distinguish connection failures from server errors.
const (
	connecting int32 = iota
	waiting
	answered
)

// unanswered wraps err as a connectionError unless the call was canceled, received response bytes,
// or timed out after sending the request.
func unanswered(err error, stage int32) error {
	timeout := false
	if failed, ok := errors.AsType[net.Error](err); ok {
		timeout = failed.Timeout()
	}
	if errors.Is(err, context.Canceled) || stage == answered || stage == waiting && timeout {
		return err
	}
	return &connectionError{err}
}

// prepare validates and parses a Camofox HTTP or HTTPS server URL.
func prepare(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("Invalid Camofox URL %q. Provide an address such as http://localhost:9377.", raw)
	}
	if u.Scheme == "" {
		return nil, fmt.Errorf("Camofox URL %q is missing a scheme; use http:// or https:// (for example, https://%s).", raw, raw)
	}
	if scheme := strings.ToLower(u.Scheme); scheme != "http" && scheme != "https" {
		return nil, fmt.Errorf("Camofox URL %q uses unsupported scheme %s://; use http:// or https://.", raw, u.Scheme)
	}
	if u.Host == "" {
		return nil, fmt.Errorf("Camofox URL %q is missing a host; provide an address such as http://localhost:9377.", raw)
	}
	return u, nil
}

// readIdle reads the response body up to maxCamofoxBody and aborts if no data arrives within limit.
func readIdle(body io.ReadCloser, limit time.Duration) ([]byte, error) {
	timer := time.AfterFunc(limit, func() { body.Close() })
	defer timer.Stop()
	var out bytes.Buffer
	buf := make([]byte, 32<<10)
	limited := io.LimitReader(body, maxCamofoxBody+1)
	for {
		n, err := limited.Read(buf)
		if n > 0 {
			if out.Len()+n > maxCamofoxBody {
				return nil, fmt.Errorf("Camofox response exceeded %d-byte limit.", maxCamofoxBody)
			}
			out.Write(buf[:n])
			timer.Reset(limit)
		}
		if errors.Is(err, io.EOF) {
			return out.Bytes(), nil
		}
		if err != nil {
			if !timer.Stop() {
				return nil, fmt.Errorf("Camofox response stalled for %d seconds; aborted read.", int(limit.Seconds()))
			}
			return nil, err
		}
	}
}

// shownURL returns the unexpanded Camofox URL from config so error messages preserve ${VAR} placeholders.
func (s *scope) shownURL() string {
	if s.url() == "" {
		return ""
	}
	return strings.TrimRight(strings.TrimSpace(cast.ToString(s.cfg.Written(camofoxconfig.URL))), "/")
}

// said replaces the expanded Camofox base URL prefix with the unexpanded config value.
func (s *scope) said(address string) string {
	if used, shown := s.url(), s.shownURL(); used != "" && shown != "" {
		if rest, ok := strings.CutPrefix(address, used); ok {
			return shown + rest
		}
	}
	return address
}

// shownTarget strips userinfo, query parameters, and fragments from u before displaying it in errors.
func shownTarget(u *url.URL) string {
	shown := *u
	shown.User, shown.RawQuery, shown.ForceQuery, shown.Fragment, shown.RawFragment = nil, "", false, "", ""
	return shown.String()
}

// send executes an HTTP request against Camofox with per-stage timeouts.
// Direct requests bypass proxies and refuse redirects; other requests follow same-origin redirects via httpx.Redirect.
func (s *scope) send(method, raw string, headers http.Header, params url.Values, body any, timeout int64, direct bool) (answer *reply,
	err error) {
	defer func() { err = httpx.Said(err, s.url(), s.shownURL()) }()
	u, err := prepare(raw)
	if err != nil {
		return nil, err
	}
	if len(params) > 0 {
		if u.RawQuery != "" {
			u.RawQuery += "&" + params.Encode()
		} else {
			u.RawQuery = params.Encode()
		}
	}
	var reader io.Reader
	if body != nil {
		payload, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		reader = bytes.NewReader(payload)
	}
	// Track request progress to distinguish unanswered connection errors from server responses.
	var stage atomic.Int32
	ctx := httptrace.WithClientTrace(s.ctx, &httptrace.ClientTrace{
		GetConn: func(string) { stage.Store(connecting) },
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			if info.Err == nil {
				stage.Store(waiting)
			}
		},
		GotFirstResponseByte: func() { stage.Store(answered) },
	})
	req, err := http.NewRequestWithContext(ctx, method, u.String(), reader)
	if err != nil {
		return nil, err
	}
	for k, vs := range headers {
		req.Header[k] = vs
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	limit := time.Duration(timeout) * time.Second
	// Clone the profile transport (preserving proxy and CA settings) and apply per-request timeouts.
	transport := httpx.Transport(s.cfg.Getenv).Clone()
	defer transport.CloseIdleConnections()
	transport.DialContext = httpx.Dialing(&net.Dialer{Timeout: limit, KeepAlive: 30 * time.Second})
	transport.TLSHandshakeTimeout, transport.ResponseHeaderTimeout = limit, limit
	client := &http.Client{Transport: transport, CheckRedirect: httpx.Redirect}
	if direct {
		transport.Proxy = nil
		client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, unanswered(err, stage.Load())
	}
	defer resp.Body.Close()
	data, err := readIdle(resp.Body, limit)
	if err != nil {
		return nil, err
	}
	answer = &reply{status: resp.StatusCode, body: data, url: resp.Request.URL.String()}
	if location, failed := resp.Location(); failed == nil && resp.StatusCode >= 300 && resp.StatusCode < 400 {
		answer.moved = shownTarget(location)
	}
	return answer, nil
}

// decode unmarshals JSON from body after replacing invalid UTF-8 sequences.
func decode(body []byte) (any, error) {
	var v any
	err := json.Unmarshal([]byte(strings.ToValidUTF8(string(body), "�")), &v)
	return v, err
}

// errorDetail extracts error, code, and recovery fields from a JSON error response.
func errorDetail(body []byte) string {
	v, err := decode(body)
	obj, ok := v.(map[string]any)
	if err != nil || !ok {
		return ""
	}
	var parts []string
	for _, k := range []string{"error", "code", "recovery"} {
		if x := obj[k]; config.Truthy(x) {
			parts = append(parts, k+": "+text(x))
		}
	}
	return strings.Join(parts, ", ")
}

// statusText formats an HTTP error status line using the unexpanded Camofox URL.
func (s *scope) statusText(r *reply) string {
	kind := "Client"
	if r.status >= 500 {
		kind = "Server"
	}
	return fmt.Sprintf("%d %s Error: %s for url: %s", r.status, kind, http.StatusText(r.status), s.said(r.url))
}

// unfollowed formats an error message for an unfollowed 3xx redirect response.
func (s *scope) unfollowed(r *reply) string {
	if r.moved == "" {
		return fmt.Sprintf("Camofox at %s returned %d %s without a redirect address. Check the address on the Camofox page in /browser.",
			s.said(r.url), r.status, http.StatusText(r.status))
	}
	return fmt.Sprintf("Camofox at %s returned %d %s redirecting to %s, which icebath did not follow. If the server moved, update "+
		"the address on the Camofox page in /browser.", s.said(r.url), r.status, http.StatusText(r.status), r.moved)
}

// request sends an authenticated HTTP request and returns *httpError on 3xx, 4xx, or 5xx responses.
func (s *scope) request(method, path string, timeout int64, params url.Values, body any, direct bool) (*reply, error) {
	if timeout == commandTimeout {
		timeout = s.commandTimeout()
	}
	r, err := s.send(method, s.url()+path, s.authHeaders(), params, body, timeout, direct)
	if err != nil {
		return nil, err
	}
	switch {
	case r.status >= 400:
		msg := s.statusText(r)
		if detail := errorDetail(r.body); detail != "" {
			msg += " (" + detail + ")"
		}
		return nil, &httpError{status: r.status, text: msg, body: r.body}
	case r.status >= 300:
		return nil, &httpError{status: r.status, text: s.unfollowed(r), body: r.body}
	}
	return r, nil
}

func (s *scope) post(path string, body any, timeout int64) (any, error) {
	r, err := s.request("POST", path, timeout, nil, body, false)
	if err != nil {
		return nil, err
	}
	return decode(r.body)
}

func (s *scope) get(path string, params url.Values, timeout int64) (any, error) {
	r, err := s.request("GET", path, timeout, params, nil, false)
	if err != nil {
		return nil, err
	}
	return decode(r.body)
}

func (s *scope) delete(path string, timeout int64) (any, error) {
	r, err := s.request("DELETE", path, timeout, nil, nil, false)
	if err != nil {
		return nil, err
	}
	return decode(r.body)
}

// connectionMessage formats a connection error message with startup instructions.
func (s *scope) connectionMessage() string {
	return fmt.Sprintf("Cannot connect to Camofox at %s. Is the server running? Start with: npm start (in camofox-browser dir) or: %s", s.shownURL(), dockerHint)
}

// field looks up key in a JSON object map, returning def if absent or an error if v is not an object.
func field(v any, key string, def any) (any, error) {
	if o, ok := v.(map[string]any); ok {
		if val, has := o[key]; has {
			return val, nil
		}
		return def, nil
	}
	return nil, errors.New("Camofox returned JSON that is not an object.")
}

// vncFromHealth extracts a VNC viewer URL from a /health response body, or returns nil if unavailable.
func vncFromHealth(server string, body []byte) *string {
	v, err := decode(body)
	if err != nil {
		return nil
	}
	port, err := field(v, "vncPort", nil)
	if err != nil {
		return nil
	}
	n, err := cast.ToInt64E(port)
	if err != nil || n < 1 || n > 65535 {
		return nil
	}
	parsed, err := url.Parse(server)
	if err != nil {
		return nil
	}
	host := strings.ToLower(parsed.Hostname())
	switch {
	case host == "":
		host = "localhost"
	case strings.Contains(host, ":"):
		host = "[" + host + "]"
	}
	out := "http://" + host + ":" + strconv.FormatInt(n, 10)
	return &out
}

// available probes /health and caches the VNC URL from the first HTTP 200 response per server.
func (s *scope) available() bool {
	server := s.url()
	if server == "" {
		return false
	}
	r, err := s.send("GET", server+"/health", http.Header{}, nil, nil, 5, false)
	if err != nil {
		return false
	}
	if r.status == 200 {
		s.r.vncMu.Lock()
		if _, known := s.r.vnc[server]; !known {
			s.r.vnc[server] = vncFromHealth(server, r.body)
		}
		s.r.vncMu.Unlock()
	}
	return r.status == 200
}

// vncURL returns the cached VNC viewer URL for the configured server, probing /health if needed.
func (s *scope) vncURL() string {
	server := s.url()
	s.r.vncMu.Lock()
	_, known := s.r.vnc[server]
	s.r.vncMu.Unlock()
	if !known {
		s.available()
	}
	s.r.vncMu.Lock()
	defer s.r.vncMu.Unlock()
	if v := s.r.vnc[server]; v != nil {
		return *v
	}
	return ""
}

// session tracks Camofox user/session identifiers and the active tab ID for a task.
type session struct {
	userID, sessionKey string
	adopt              bool
	mu                 sync.Mutex
	tabID              any
}

func (ss *session) tab() any {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	return ss.tabID
}

func (ss *session) setTab(v any) {
	ss.mu.Lock()
	ss.tabID = v
	ss.mu.Unlock()
}

func (ss *session) hasTab() bool { return config.Truthy(ss.tab()) }

// slot identifies a session by profile and task
type slot struct{ profile, task string }

func (s *scope) slot(task string) slot { return slot{s.cfg.Profile(), cmp.Or(task, "default")} }

// tabPath builds the API path for a tab action.
func tabPath(ss *session, suffix string) string { return "/tabs/" + text(ss.tab()) + "/" + suffix }

// userParams returns query parameters containing the session's user ID.
func userParams(ss *session) url.Values { return url.Values{"userId": {ss.userID}} }

// listTabs fetches open tabs for the session's user.
func (s *scope) listTabs(ss *session, timeout int64) ([]any, error) {
	data, err := s.get("/tabs", userParams(ss), timeout)
	if err != nil {
		return nil, err
	}
	tabs, err := field(data, "tabs", []any{})
	if err != nil {
		return nil, err
	}
	list, _ := tabs.([]any)
	return list, nil
}

// adopt attaches an existing open tab matching ss.sessionKey when tab adoption is enabled.
func (s *scope) adopt(ss *session) *session {
	if ss.hasTab() || !ss.adopt || s.url() == "" {
		return ss
	}
	tabs, err := s.listTabs(ss, 5)
	if err != nil {
		log.Debug().Msgf("Camofox tab adoption failed for %s: %v", ss.userID, err)
		return ss
	}
	var mine []map[string]any
	for _, tab := range tabs {
		if o, ok := tab.(map[string]any); ok && o["listItemId"] == ss.sessionKey {
			mine = append(mine, o)
		}
	}
	if len(mine) == 0 {
		return ss
	}
	if id, ok := mine[len(mine)-1]["tabId"].(string); ok && id != "" {
		ss.setTab(id)
		log.Debug().Msgf("Adopted existing Camofox tab %s for %s", id, ss.userID)
	}
	return ss
}

// session returns or initializes the Camofox session for task.
func (s *scope) session(task string) *session {
	key := s.slot(task)
	s.r.mu.Lock()
	existing := s.r.sessions[key]
	s.r.mu.Unlock()
	if existing != nil {
		return s.adopt(existing)
	}
	s.r.mu.Lock()
	if found := s.r.sessions[key]; found != nil {
		s.r.mu.Unlock()
		return found
	}
	id := s.identityOverride(key.task)
	if id == nil && s.managed() {
		managed := s.managedIdentity(key.task)
		id = &managed
	}
	ss := &session{}
	if id == nil {
		ss.userID = "icebath_" + strs.Random(5)
		ss.sessionKey = "task_" + strs.Head(key.task, 16)
	} else {
		ss.userID, ss.sessionKey = id.userID, id.sessionKey
		ss.adopt = s.flag(camofoxconfig.AdoptExistingTabEnv, camofoxconfig.AdoptExistingTab)
	}
	s.r.sessions[key] = ss
	s.r.mu.Unlock()
	return s.adopt(ss)
}

// resync re-verifies or re-attaches a live tab after a 404/410 response.
func (s *scope) resync(ss *session) bool {
	tabs, err := s.listTabs(ss, 5)
	if err != nil {
		log.Debug().Msgf("Camofox tab resync failed for %s: %v", ss.userID, err)
		return false
	}
	var live []map[string]any
	for _, tab := range tabs {
		if o, ok := tab.(map[string]any); ok && config.Truthy(o["tabId"]) {
			live = append(live, o)
		}
	}
	tracked := ss.tab()
	for _, tab := range live {
		if tab["tabId"] == tracked {
			return true
		}
	}
	var mine []map[string]any
	for _, tab := range live {
		if tab["listItemId"] == ss.sessionKey {
			mine = append(mine, tab)
		}
	}
	if len(mine) == 0 {
		ss.setTab(nil)
		return false
	}
	ss.setTab(mine[len(mine)-1]["tabId"])
	return true
}

// ensureTab returns the task session, opening a new tab at the given URL if needed.
// ensureTab creates a tab for task if none is open and returns the session and creation payload.
func (s *scope) ensureTab(task, at string) (*session, any, error) {
	ss := s.session(task)
	var data any
	if !ss.hasTab() {
		var err error
		data, err = s.post("/tabs", map[string]any{"userId": ss.userID, "listItemId": ss.sessionKey, "url": at}, commandTimeout)
		if err != nil {
			return nil, nil, err
		}
		id, err := field(data, "tabId", nil)
		if err != nil {
			return nil, nil, err
		}
		ss.setTab(id)
	}
	return ss, data, nil
}

// drop removes and returns the cached session for task.
func (s *scope) drop(task string) *session {
	key := s.slot(task)
	s.r.mu.Lock()
	defer s.r.mu.Unlock()
	ss := s.r.sessions[key]
	delete(s.r.sessions, key)
	return ss
}

// tracked returns the cached session for task without creating one.
func (s *scope) tracked(task string) *session {
	s.r.mu.Lock()
	defer s.r.mu.Unlock()
	return s.r.sessions[s.slot(task)]
}

// softCleanup drops local session tracking while preserving server state for persistent users.
func (s *scope) softCleanup(task string) bool {
	if s.managed() || s.identityOverride(task) != nil {
		s.drop(task)
		log.Debug().Msgf("Camofox soft cleanup for task %s (managed persistence)", task)
		return true
	}
	return false
}

// closeSession removes the local session and deletes it on the server, returning any error text.
func (s *scope) closeSession(task string) string {
	ss := s.drop(task)
	if ss == nil {
		return ""
	}
	if _, err := s.delete("/sessions/"+ss.userID, commandTimeout); err != nil {
		return err.Error()
	}
	return ""
}

// cleanupTask cleans up the task session, deleting ephemeral server sessions.
func (s *scope) cleanupTask(task string) {
	if s.softCleanup(task) {
		return
	}
	if warning := s.closeSession(task); warning != "" {
		log.Debug().Msgf("Camofox close for task %s: %s", task, warning)
	}
}

// identityMode describes how sessions in this profile select their Camofox user ID.
func (s *scope) identityMode() string {
	switch {
	case s.identityOverride("") != nil:
		return "Configured user from /browser (Camofox) or CAMOFOX_USER_ID"
	case s.managed():
		return "Shared user across sessions in this profile (persistent sign-ins)"
	}
	return "Ephemeral user per session"
}

// text converts a JSON value to string, returning "" for nil.
func text(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	}
	return cast.ToString(v)
}
