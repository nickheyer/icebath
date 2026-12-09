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
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/browser"
	"github.com/nickheyer/icebath/v2/internal/config"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// liveOverrides keeps the endpoint that /browser connect published for each profile, and a count of the publishes for each profile
type liveOverrides struct {
	mu          sync.Mutex
	urls        map[string]liveEndpoint
	generations map[string]int
}

// liveEndpoint is the endpoint that a profile's browser tools drive in used, and the address a user sees in shown: the settings text with
// its ${NAME} references when the endpoint came from the settings
type liveEndpoint struct {
	used, shown string
}

func (l *liveOverrides) get(profile string) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.urls[profile].used
}

// shown returns the endpoint address that a user sees for the profile, and an empty string when the profile has no live endpoint
func (l *liveOverrides) shown(profile string) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.urls[profile].shown
}

// set publishes the live endpoint for the profile and the address a user sees for it, clears the live endpoint when endpoint is empty, and
// counts one more publish for the profile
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

var hostPortOnly = regexp.MustCompile(`^wss?://[^/]+:\d+/?$`)

// The blanks of the three address patterns are Python's, which end an address: an address written after a no-break space or a vertical
// tab is an address of its own, never part of the query, fragment, user info or path segment before it
var (
	// queried matches an address with a query: the scheme, the host, the path, the query and the fragment
	queried = regexp.MustCompile(`(https?|wss?|ftp)://([^` + strs.SpaceClass + `/?#]+)([^` + strs.SpaceClass + `?#]*)\?([^` +
		strs.SpaceClass + `#]+)(#[^` + strs.SpaceClass + `]*)?`)
	// passworded matches the scheme, the user name and the password in an address with user info
	passworded = regexp.MustCompile(`(https?|wss?|ftp)://([^/` + strs.SpaceClass + `:@]+):([^/` + strs.SpaceClass + `@]+)@`)
	// longSegment matches a path segment with 32 characters or more, together with the slash before it
	longSegment = regexp.MustCompile(`/[^/` + strs.SpaceClass + `?#'"<>]{32,}`)
	// targetID matches a DevTools target id: a UUID or 32 hex digits
	targetID = regexp.MustCompile(`^(?:[0-9A-Fa-f]{8}(?:-[0-9A-Fa-f]{4}){3}-[0-9A-Fa-f]{12}|[0-9A-Fa-f]{32})$`)
	// targetKind matches the /devtools/<kind> path that comes before a DevTools target id
	targetKind = regexp.MustCompile(`/devtools/[a-z_]+$`)
)

// redactEndpoint returns an endpoint text that is safe to show or log, such as a signed address for a cloud session or a failure that
// repeats one. The text first loses every value held for the profile, those the vault filled and those its secret sources applied, and
// then every credential shape the redaction knows, assignments included, unless the profile turned its redaction off. Whatever the
// profile says, every address in the text then loses the value of each credential query parameter, each path segment with 32 characters
// or more other than a DevTools target id or a host, and the password in its user info, because a cloud browser takes its key in any of
// them
func redactEndpoint(cfg *config.Config, text string) string {
	text = redact.Text(cfg.Profile(), text, redact.Mode{Off: !cfg.GetBool(toolsconfig.RedactSecrets)})
	if text == "" {
		return text
	}
	text = queried.ReplaceAllStringFunc(text, func(address string) string {
		parts := queried.FindStringSubmatch(address)
		return parts[1] + "://" + parts[2] + parts[3] + "?" + redact.Query(parts[4]) + parts[5]
	})
	return passworded.ReplaceAllString(pathTokens(text), "${1}://${2}:***@")
}

// pathTokens returns the text with each path segment of 32 characters or more replaced by ***, the slash before it kept, as a CDP gateway
// may carry its key in the path. A run right after the :// of an address is its host and stays, and so does a DevTools target id, a UUID
// or 32 hex digits after /devtools/<kind>/ that runs up to the next delimiter
func pathTokens(text string) string {
	var out strings.Builder
	last := 0
	for _, at := range longSegment.FindAllStringIndex(text, -1) {
		host := strings.HasSuffix(text[:at[0]+1], "://")
		target := targetID.MatchString(text[at[0]+1:at[1]]) && targetKind.MatchString(text[:at[0]])
		if host || target {
			continue
		}
		out.WriteString(text[last:at[0]] + "/***")
		last = at[1]
	}
	if last == 0 {
		return text
	}
	out.WriteString(text[last:])
	return out.String()
}

// said returns the text with the user's own browser address in the form that the settings write. When browser.cdp_url refers to a
// variable, each place in the text with the address that the reference gives, or with its host and port, gets the written form instead,
// so no log line or message shows the variable value. Every other address stays unchanged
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

// sayer returns echo as a function for the profile settings, for code that only takes a function: the endpoint discovery, the supervisor
// and the browser_exec connection mask each endpoint text they log or answer with through it
func (r *registrant) sayer(cfg *config.Config) func(string) string {
	return func(text string) string { return r.echo(cfg, text) }
}

// hostOf returns the host and port in an address: the text after its scheme up to its path, without the user info before the host. The
// text starts at the beginning when the address has no scheme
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

// resolveCDP returns the endpoint as a concrete websocket address. For a debugging port or a bare host and port, it asks /json/version in
// the environment, which is usually the profile environment, so the profile proxy reaches the endpoint unless it is on this machine.
// said masks an endpoint text for the log and gives the user's own browser address in the form the settings write it (the registrant's
// sayer)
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
		if !hostPortOnly.MatchString(raw) {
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

// versioned returns the /json/version address for a discovery root. A root with a path that ends in /json/version stays unchanged, and
// any other root gets /json/version at the end of its path, before its query and fragment, because a cloud browser may take its key in
// the query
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

// webSocketURL returns webSocketDebuggerUrl from the /json/version answer, asked in the environment. The address may carry a cloud
// browser key in its user info, path or query, so the client follows redirects with httpx.Redirect, which keeps the key, the Referer and
// every credential header on the first origin, and a failure gives only the scheme, host and port for the address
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

// keyless returns the scheme, host and port in an address, without the user info, path, query and fragment, where a cloud browser may
// carry its key. It returns "the browser address" for an address that does not parse
func keyless(address string) string {
	parsed, err := url.Parse(address)
	if err != nil || parsed.Host == "" {
		return "the browser address"
	}
	return parsed.Scheme + "://" + parsed.Host
}

// unkeyed returns the failure with the address in its *url.Error cut to the scheme, host and port (keyless), because Go writes the
// full address into that error
func unkeyed(err error) error {
	if failed, ok := errors.AsType[*url.Error](err); ok {
		failed.URL = keyless(failed.URL)
	}
	return err
}

// tcpOpen reports whether a TCP connection to the host and port opens in time
func tcpOpen(host string, port int, timeout time.Duration) bool {
	conn, err := httpx.Dialing(&net.Dialer{Timeout: timeout})(context.Background(), "tcp", net.JoinHostPort(strings.Trim(host, "[]"), strconv.Itoa(port)))
	if err != nil {
		return false
	}
	conn.Close()
	return true
}

// debugReady reports whether the address on this machine exposes a DevTools endpoint that answers, asked without a proxy. An address on
// another machine never counts. The probe never follows a redirect: a DevTools endpoint never redirects, and the transport has no
// proxy, so a redirect off this machine would skip the profile proxy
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

// discoverLocal returns the first loopback address on the port that speaks CDP, and tries IPv4 first because a squatter on one loopback
// can push Chrome onto the other. It returns an empty string when neither loopback speaks CDP
func discoverLocal(ctx context.Context, port int, timeout time.Duration) string {
	for _, host := range []string{"127.0.0.1", "[::1]"} {
		u := fmt.Sprintf("http://%s:%d", host, port)
		if debugReady(ctx, u, timeout) {
			return u
		}
	}
	return ""
}

// portInUse reports whether either loopback accepts TCP on the port
func portInUse(port int, timeout time.Duration) bool {
	return tcpOpen("127.0.0.1", port, timeout) || tcpOpen("::1", port, timeout)
}
