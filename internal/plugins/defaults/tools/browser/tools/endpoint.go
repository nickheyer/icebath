package tools

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/browser"
	"github.com/lotekrelay/icebath/v2/internal/config"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// liveOverrides stores the endpoint published by /browser connect per profile along with a publication counter.
type liveOverrides struct {
	mu          sync.Mutex
	urls        map[string]liveEndpoint
	generations map[string]int
}

// liveEndpoint stores the effective CDP URL in used and the display form in shown (preserving ${NAME} references from settings).
type liveEndpoint struct {
	used, shown string
}

func (l *liveOverrides) get(profile string) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.urls[profile].used
}

// shown returns the display endpoint address for profile, or "" if none is set.
func (l *liveOverrides) shown(profile string) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.urls[profile].shown
}

// set records or clears the live endpoint and display address for profile and increments its generation counter.
func (l *liveOverrides) set(profile, endpoint, shown string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.urls == nil {
		l.urls, l.generations = map[string]liveEndpoint{}, map[string]int{}
	}
	if endpoint != "" {
		l.urls[profile] = liveEndpoint{used: endpoint, shown: cmp.Or(shown, endpoint)}
	} else {
		delete(l.urls, profile)
	}
	l.generations[profile]++
}

func (l *liveOverrides) generation(profile string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.generations[profile]
}

// hostPortOnly matches a WebSocket address that names only a host and port.
var hostPortOnly = lazyRegexp(`^wss?://[^/]+:\d+/?$`)

// The character classes below mirror Python whitespace rules so spaces like NBSP or vertical tab delimit URLs.
var (
	// queried matches URLs with a query string and optional fragment.
	queried = lazyRegexp(`(https?|wss?|ftp)://([^` + strs.SpaceClass + `/?#]+)([^` + strs.SpaceClass + `?#]*)\?([^` +
		strs.SpaceClass + `#]+)(#[^` + strs.SpaceClass + `]*)?`)
	// passworded matches URL userinfo containing a username and password.
	passworded = lazyRegexp(`(https?|wss?|ftp)://([^/` + strs.SpaceClass + `:@]+):([^/` + strs.SpaceClass + `@]+)@`)
	// longSegment matches a path segment of 32 or more characters with its leading slash.
	longSegment = lazyRegexp(`/[^/` + strs.SpaceClass + `?#'"<>]{32,}`)
	// targetID matches a DevTools target ID (UUID or 32 hex characters).
	targetID = lazyRegexp(`^(?:[0-9A-Fa-f]{8}(?:-[0-9A-Fa-f]{4}){3}-[0-9A-Fa-f]{12}|[0-9A-Fa-f]{32})$`)
	// targetKind matches the /devtools/<kind> prefix preceding a DevTools target ID.
	targetKind = lazyRegexp(`/devtools/[a-z_]+$`)
)

// redactEndpoint strips stored secrets, credential patterns, query token values, long path segments (excluding target IDs and hosts), and
// userinfo passwords from text.
func redactEndpoint(cfg *config.Config, text string) string {
	text = redact.Text(cfg.Profile(), text, redact.Mode{Off: !cfg.GetBool(toolsconfig.RedactSecrets)})
	if text == "" {
		return text
	}
	query := queried()
	text = query.ReplaceAllStringFunc(text, func(address string) string {
		parts := query.FindStringSubmatch(address)
		return parts[1] + "://" + parts[2] + parts[3] + "?" + redact.Query(parts[4]) + parts[5]
	})
	return passworded().ReplaceAllString(pathTokens(text), "${1}://${2}:***@")
}

// pathTokens replaces path segments of 32+ characters with ***, preserving hosts and DevTools target IDs.
func pathTokens(text string) string {
	var out strings.Builder
	last := 0
	id, kind := targetID(), targetKind()
	for _, at := range longSegment().FindAllStringIndex(text, -1) {
		host := strings.HasSuffix(text[:at[0]+1], "://")
		target := id.MatchString(text[at[0]+1:at[1]]) && kind.MatchString(text[:at[0]])
		if host || target {
			continue
		}
		out.WriteString(text[last:at[0]])
		out.WriteString("/***")
		last = at[1]
	}
	if last == 0 {
		return text
	}
	out.WriteString(text[last:])
	return out.String()
}

// said replaces expanded browser.cdp_url addresses and hosts in text with their configured ${NAME} display form.
func (r *registrant) said(cfg *config.Config, text string) string {
	raw, shown := r.overrideRaw(cfg), r.shownRaw(cfg)
	if raw == "" || shown == "" || shown == raw {
		return text
	}
	text = strings.ReplaceAll(text, raw, shown)
	if host := hostOf(raw); host != "" {
		text = strings.ReplaceAll(text, host, hostOf(shown))
	}
	return text
}

// sayer returns a redaction helper bound to cfg for discovery, the supervisor, and browser_exec.
func (r *registrant) sayer(cfg *config.Config) func(string) string {
	return func(text string) string { return r.echo(cfg, text) }
}

// hostOf returns the host and port portion of an address, excluding scheme, userinfo, and path.
func hostOf(address string) string {
	_, rest, found := strings.Cut(address, "://")
	if !found {
		rest = address
	}
	host, _, _ := strings.Cut(rest, "/")
	if _, after, credentials := strings.Cut(host, "@"); credentials {
		host = after
	}
	return host
}

// resolveCDP resolves a debugging port or host:port endpoint to a concrete WebSocket URL via /json/version.
func resolveCDP(ctx context.Context, env httpx.Env, endpoint string, said func(string) string) string {
	raw := strings.TrimSpace(endpoint)
	if raw == "" {
		return ""
	}
	lowered := strings.ToLower(raw)
	if strings.Contains(lowered, "/devtools/browser/") {
		return raw
	}
	found := raw
	if strings.HasPrefix(lowered, "ws://") || strings.HasPrefix(lowered, "wss://") {
		if !hostPortOnly().MatchString(raw) {
			return raw
		}
		scheme := "http://"
		if strings.HasPrefix(lowered, "wss://") {
			scheme = "https://"
		}
		_, rest, _ := strings.Cut(raw, "://")
		found = scheme + rest
	}
	version := versioned(found)
	ws, err := webSocketURL(ctx, env, version)
	if err != nil {
		log.Warn().Str("endpoint", said(raw)).Str("via", said(version)).Str("error", said(err.Error())).
			Msg("browser: CDP discovery failed, using raw endpoint")
		return raw
	}
	if ws == "" {
		log.Warn().Str("via", said(version)).Msg("browser: CDP discovery did not return a webSocketDebuggerUrl, using raw endpoint")
		return raw
	}
	log.Info().Str("endpoint", said(raw)).Str("resolved", said(ws)).Msg("browser: CDP endpoint resolved")
	return ws
}

// versioned appends /json/version to root's path before any query or fragment.
func versioned(root string) string {
	path, rest := root, ""
	if i := strings.IndexAny(root, "?#"); i >= 0 {
		path, rest = root[:i], root[i:]
	}
	if !strings.HasSuffix(strings.ToLower(path), "/json/version") {
		path = strings.TrimRight(path, "/") + "/json/version"
	}
	return path + rest
}

// webSocketURL fetches webSocketDebuggerUrl from /json/version while keeping credentials on the initial origin.
func webSocketURL(ctx context.Context, env httpx.Env, version string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, version, nil)
	if err != nil {
		return "", unkeyed(err)
	}
	client := &http.Client{Timeout: 10 * time.Second, Transport: browser.DevToolsTransport(env), CheckRedirect: httpx.Redirect}
	resp, err := client.Do(req)
	if err != nil {
		return "", unkeyed(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("HTTP %d from %s", resp.StatusCode, keyless(resp.Request.URL.String()))
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", unkeyed(err)
	}
	var payload struct {
		WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return "", err
	}
	return strings.TrimSpace(payload.WebSocketDebuggerURL), nil
}

// keyless strips userinfo, path, query, and fragment from address, returning "the browser address" if invalid.
func keyless(address string) string {
	parsed, err := url.Parse(address)
	if err != nil || parsed.Host == "" {
		return "the browser address"
	}
	return parsed.Scheme + "://" + parsed.Host
}

// unkeyed redacts the URL stored inside a *url.Error down to scheme, host, and port.
func unkeyed(err error) error {
	if failed, ok := errors.AsType[*url.Error](err); ok {
		failed.URL = keyless(failed.URL)
	}
	return err
}

// tcpOpen reports whether a TCP connection to host:port succeeds within timeout.
func tcpOpen(host string, port int, timeout time.Duration) bool {
	conn, err := httpx.Dialing(&net.Dialer{Timeout: timeout})(context.Background(), "tcp", net.JoinHostPort(strings.Trim(host, "[]"), strconv.Itoa(port)))
	if err != nil {
		return false
	}
	conn.Close()
	return true
}

// debugReady reports whether a local loopback DevTools endpoint responds without following redirects.
func debugReady(ctx context.Context, raw string, timeout time.Duration) bool {
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || !httpx.Loopback(u.Hostname()) {
		return false
	}
	scheme := strings.ToLower(u.Scheme)
	port := 80
	if scheme == "https" || scheme == "wss" {
		port = 443
	}
	if p := u.Port(); p != "" {
		if port, err = strconv.Atoi(p); err != nil {
			return false
		}
	}
	if (scheme == "ws" || scheme == "wss") && strings.HasPrefix(u.Path, "/devtools/browser/") {
		return tcpOpen(u.Hostname(), port, timeout)
	}
	httpScheme := map[string]string{"ws": "http", "wss": "https", "http": "http", "https": "https"}[scheme]
	if httpScheme == "" {
		return false
	}
	root := httpScheme + "://" + u.Host
	client := &http.Client{Timeout: timeout, Transport: browser.LocalDevTools,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	for _, probe := range []string{root + "/json/version", root + "/json"} {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, probe, nil)
		if err != nil {
			continue
		}
		resp, err := client.Do(req)
		if err != nil {
			continue
		}
		resp.Body.Close()
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return true
		}
	}
	return false
}

// discoverLocal returns the first loopback address on port responding to CDP, trying IPv4 before IPv6.
func discoverLocal(ctx context.Context, port int, timeout time.Duration) string {
	for _, host := range []string{"127.0.0.1", "[::1]"} {
		u := fmt.Sprintf("http://%s:%d", host, port)
		if debugReady(ctx, u, timeout) {
			return u
		}
	}
	return ""
}

// portInUse reports whether either IPv4 or IPv6 loopback accepts TCP connections on port.
func portInUse(port int, timeout time.Duration) bool {
	return tcpOpen("127.0.0.1", port, timeout) || tcpOpen("::1", port, timeout)
}
