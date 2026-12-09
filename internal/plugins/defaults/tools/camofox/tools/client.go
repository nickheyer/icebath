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
	// commandTimeout is the timeout value that makes a call wait as long as the browser Startup settings allow a command
	commandTimeout = 0
)

// scope has everything that one call needs to reach the Camofox server for a profile
type scope struct {
	r   *registrant
	ctx context.Context
	cfg *config.Config
	env *tools.Env
	// The running tool call, which shows the user a screenshot thumbnail. It is nil outside a tool call
	call *tools.Call
}

// setting returns the profile setting under the key without the spaces around it
func (s *scope) setting(key string) string { return strings.TrimSpace(s.cfg.GetString(key)) }

// url returns the Camofox server address without trailing slashes, or an empty string when the setting is empty
func (s *scope) url() string { return strings.TrimRight(s.setting(camofoxconfig.URL), "/") }

// authHeaders returns the Authorization header with the API key as a bearer token, or an empty header when the API key is empty
func (s *scope) authHeaders() http.Header {
	h := http.Header{}
	if key := s.setting(camofoxconfig.APIKey); key != "" {
		h.Set("Authorization", "Bearer "+key)
	}
	return h
}

// commandTimeout returns the seconds that the browser Startup settings allow a command, and at least five
func (s *scope) commandTimeout() int64 {
	return max(int64(s.cfg.GetDuration(browserconfig.CommandTimeout)/time.Second), 5)
}

// flag reports whether a toggle is on. The variable wins over the setting when its value spells a boolean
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

// stateDir returns the folder for the profile's Camofox state. Its path sets the stable identity for the profile
func (s *scope) stateDir() string {
	return filepath.Join(s.cfg.ProfileDir(s.cfg.Profile()), "browser_auth", "camofox")
}

// identity is a Camofox user and the session key for a task
type identity struct{ userID, sessionKey string }

// uuid5Hex returns the name-based SHA-1 UUID for the name in the URL namespace, in hex without dashes
func uuid5Hex(name string) string {
	return strings.ReplaceAll(uuid.NewSHA1(uuid.NameSpaceURL, []byte(name)).String(), "-", "")
}

// managedIdentity returns the stable user for the profile and the session key for the task
func (s *scope) managedIdentity(task string) identity {
	root := s.stateDir()
	return identity{userID: "icebath_" + uuid5Hex("camofox-user:" + root)[:10], sessionKey: "task_" + uuid5Hex("camofox-session:" + root + ":" + cmp.Or(task, "default"))[:16]}
}

// identityOverride returns the user and the session key that the settings or their variables give, or nil when the User setting is
// empty. Without a Tab group setting, the session key comes from the task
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

// managed reports whether the profile shares one Camofox user across its sessions
func (s *scope) managed() bool { return s.cfg.GetBool(camofoxconfig.ManagedPersistence) }

// loopbackHost reports whether the host is a loopback host on this machine, such as localhost, 127.0.0.1 or localhost.localdomain
func loopbackHost(hostname string) bool {
	host := strings.ToLower(strings.TrimSpace(hostname))
	return host != "" && (host == "localhost.localdomain" || httpx.Loopback(host))
}

// rewriteLoopback returns the page address with a loopback host replaced by the Docker host alias when the loopback rewrite is on, and a
// description of the rewrite. It returns the address unchanged and a nil description when the rewrite is off or the host is not a
// loopback host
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

// reply is an answer from the Camofox server
type reply struct {
	status int
	body   []byte
	url    string
	// The redirect address in a 3xx answer, without user info, query and fragment. It is empty when the answer is not a 3xx or has no
	// usable Location
	moved string
}

// httpError is the error for an answer that a call cannot use: a 4xx or 5xx status with the explanation from the server in its text, or a
// redirect that the call did not follow
type httpError struct {
	status int
	text   string
	body   []byte
}

func (e *httpError) Error() string { return e.text }

// statusIn reports whether err is an httpError with one of the statuses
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

// connectionError is the error for a request without an answer from the server: no connection, a refused or timed out connection, a
// proxy or TLS failure, or a connection that closed before the answer
type connectionError struct{ err error }

func (e *connectionError) Error() string { return e.err.Error() }
func (e *connectionError) Unwrap() error { return e.err }

// connecting, waiting and answered are the stages that the latest request in a call reaches: looking for a connection, waiting for the
// answer after the request went out, and reading the answer
const (
	connecting int32 = iota
	waiting
	answered
)

// unanswered returns the error for a call without a reply, from the stage that its latest request reached. The error stays unchanged
// when the context canceled the call, when the server answered, such as a redirect chain past the limit or a redirect address that cannot
// be parsed, and when the request timed out after it went out. Any other failure means that the server never answered, and the error
// becomes a connectionError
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

// prepare returns the request address for an http or https address with a host. Any other address returns an error that tells the user
// how to fix it
func prepare(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("The Camofox address “%s” cannot be read. Give one such as http://localhost:9377.", raw)
	}
	if u.Scheme == "" {
		return nil, fmt.Errorf("The Camofox address “%s” does not start with http:// or https://. Perhaps you meant https://%s.", raw, raw)
	}
	if scheme := strings.ToLower(u.Scheme); scheme != "http" && scheme != "https" {
		return nil, fmt.Errorf("The Camofox address “%s” starts with %s://, but it must start with http:// or https://.", raw, u.Scheme)
	}
	if u.Host == "" {
		return nil, fmt.Errorf("The Camofox address “%s” has no host. Give an address such as http://localhost:9377.", raw)
	}
	return u, nil
}

// readIdle reads the body and fails when a pause between two reads lasts longer than the limit
func readIdle(body io.ReadCloser, limit time.Duration) ([]byte, error) {
	timer := time.AfterFunc(limit, func() { body.Close() })
	defer timer.Stop()
	var out bytes.Buffer
	buf := make([]byte, 32<<10)
	for {
		n, err := body.Read(buf)
		out.Write(buf[:n])
		if n > 0 {
			timer.Reset(limit)
		}
		if errors.Is(err, io.EOF) {
			return out.Bytes(), nil
		}
		if err != nil {
			if !timer.Stop() {
				return nil, fmt.Errorf("The Camofox answer stopped arriving for %d seconds, so icebath stopped reading it.", int(limit.Seconds()))
			}
			return nil, err
		}
	}
}

// shownURL returns the Camofox address the way the settings write it, with every ${NAME} kept, so an error shows it in place of the
// expanded address. It returns an empty string when the setting is empty
func (s *scope) shownURL() string {
	if s.url() == "" {
		return ""
	}
	return strings.TrimRight(strings.TrimSpace(cast.ToString(s.cfg.Written(camofoxconfig.URL))), "/")
}

// said returns the address with the written Camofox address from shownURL in place of the expanded Camofox address at its start
func (s *scope) said(address string) string {
	if used, shown := s.url(), s.shownURL(); used != "" && shown != "" {
		if rest, ok := strings.CutPrefix(address, used); ok {
			return shown + rest
		}
	}
	return address
}

// shownTarget returns the address without its user info, query and fragment, so an error never shows a credential from the address
func shownTarget(u *url.URL) string {
	shown := *u
	shown.User, shown.RawQuery, shown.ForceQuery, shown.Fragment, shown.RawFragment = nil, "", false, "", ""
	return shown.String()
}

// send makes one HTTP call to the Camofox server and holds the connection and each read to the timeout. A direct call skips the proxy and
// refuses every redirect. Any other call follows redirects under httpx.Redirect, so the API key, the request body and the credentials in
// the address stay on the Camofox origin. A 3xx answer that the call did not follow comes back with its redirect address in moved. An
// error shows the Camofox address the way the settings write it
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
	// The latest request's stage decides whether a failure counts as a connection failure, which needs a request without an answer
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
	// The transport has the profile's proxy and authorities, and the request's own limit bounds the dial and the wait for an answer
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

// decode reads the body as JSON after it replaces invalid UTF-8
func decode(body []byte) (any, error) {
	var v any
	err := json.Unmarshal([]byte(strings.ToValidUTF8(string(body), "�")), &v)
	return v, err
}

// errorDetail returns the error, code and recovery fields from an error reply, or an empty string when the reply has no such field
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

// statusText returns the text for a failed status in the form that the requests library gives, such as 404 Client Error: Not Found for
// url: http://localhost:9377/tabs, with the Camofox address the way the settings write it
func (s *scope) statusText(r *reply) string {
	kind := "Client"
	if r.status >= 500 {
		kind = "Server"
	}
	return fmt.Sprintf("%d %s Error: %s for url: %s", r.status, kind, http.StatusText(r.status), s.said(r.url))
}

// unfollowed returns the text for a 3xx answer that the call did not follow. A direct call never follows a redirect, and any other call
// stops before it sends the request body to another origin
func (s *scope) unfollowed(r *reply) string {
	if r.moved == "" {
		return fmt.Sprintf("Camofox at %s answered %d %s with no redirect address. Check the address on the Camofox page in /browser.",
			s.said(r.url), r.status, http.StatusText(r.status))
	}
	return fmt.Sprintf("Camofox at %s answered %d %s and pointed to %s, which icebath did not follow. If the server moved there, set "+
		"that address on the Camofox page in /browser.", s.said(r.url), r.status, http.StatusText(r.status), r.moved)
}

// request sends a request with the API key to the server. An answer with a 3xx, 4xx or 5xx status returns an *httpError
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

// connectionMessage returns the tool error for a Camofox server that does not answer, with the address the way the settings write it
func (s *scope) connectionMessage() string {
	return fmt.Sprintf("Cannot connect to Camofox at %s. Is the server running? Start with: npm start (in camofox-browser dir) or: %s", s.shownURL(), dockerHint)
}

// field returns the value under the key in a decoded object, or def when the object has no such key. It returns an error when the value
// is not an object
func field(v any, key string, def any) (any, error) {
	if o, ok := v.(map[string]any); ok {
		if val, has := o[key]; has {
			return val, nil
		}
		return def, nil
	}
	return nil, errors.New("The Camofox server answered with JSON that is not an object.")
}

// vncFromHealth returns the VNC viewer address on the server host that a health reply gives, or nil when the reply has no usable VNC port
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

// available reports whether the server answers 200 to /health, and keeps the VNC address from the first such answer for each server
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

// vncURL returns the VNC viewer address that the server gives, or an empty string when the server has no VNC viewer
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

// session is the Camofox session for one task. A mutex guards its tab, because tools can run at the same time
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

// tabPath returns the server path for an action on the session's tab
func tabPath(ss *session, suffix string) string { return "/tabs/" + text(ss.tab()) + "/" + suffix }

// userParams returns the query with the session's user ID
func userParams(ss *session) url.Values { return url.Values{"userId": {ss.userID}} }

// listTabs returns the tabs that the server lists for the session's user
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

// adopt takes over the open tab with the session key when the session may adopt a tab and has no tab yet. It never takes a tab from
// another session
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

// session returns the session for the task. A new session takes the user from the settings, then the stable user for the profile, then
// a fresh user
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

// resync reports whether the session tracks a live tab again after a 404 or 410 for its tab. It keeps the tracked tab when the server
// still lists it, and otherwise takes the newest tab with the session key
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

// ensureTab returns the session for the task with a tab, and opens a tab at the address when the session has no tab
func (s *scope) ensureTab(task, at string) (*session, error) {
	ss := s.session(task)
	if !ss.hasTab() {
		data, err := s.post("/tabs", map[string]any{"userId": ss.userID, "listItemId": ss.sessionKey, "url": at}, commandTimeout)
		if err != nil {
			return nil, err
		}
		id, err := field(data, "tabId", nil)
		if err != nil {
			return nil, err
		}
		ss.setTab(id)
	}
	return ss, nil
}

// drop forgets the task's session and returns it
func (s *scope) drop(task string) *session {
	key := s.slot(task)
	s.r.mu.Lock()
	defer s.r.mu.Unlock()
	ss := s.r.sessions[key]
	delete(s.r.sessions, key)
	return ss
}

// tracked returns the task's session without making a new session
func (s *scope) tracked(task string) *session {
	s.r.mu.Lock()
	defer s.r.mu.Unlock()
	return s.r.sessions[s.slot(task)]
}

// softCleanup reports whether the task's session has a stable user. When it does, softCleanup forgets the session here and the server
// keeps that user's profile. A fresh user stays, and the caller deletes that user on the server
func (s *scope) softCleanup(task string) bool {
	if s.managed() || s.identityOverride(task) != nil {
		s.drop(task)
		log.Debug().Msgf("Camofox soft cleanup for task %s (managed persistence)", task)
		return true
	}
	return false
}

// closeSession forgets the task's session and deletes it on the server. It returns the failure text, or an empty string when the delete
// worked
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

// cleanupTask ends the task's session. A stable user keeps its profile on the server, and the server deletes a fresh user
func (s *scope) cleanupTask(task string) {
	if s.softCleanup(task) {
		return
	}
	if warning := s.closeSession(task); warning != "" {
		log.Debug().Msgf("Camofox close for task %s: %s", task, warning)
	}
}

// identityMode returns the text that describes how the sessions in the profile pick their Camofox user
func (s *scope) identityMode() string {
	switch {
	case s.identityOverride("") != nil:
		return "The user from User on the Camofox page in /browser, or from CAMOFOX_USER_ID"
	case s.managed():
		return "One user for every session in this profile, so sign-ins last"
	}
	return "A new user for each session"
}

// text returns the JSON value in text form. A nil value gives an empty string
func text(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	}
	return cast.ToString(v)
}
