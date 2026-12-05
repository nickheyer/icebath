package tools

import (
	"cmp"
	"context"
	"encoding/json"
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
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// Endpoint the /browser connect of each profile published, and how many times one was
type liveOverrides struct {
	mu          sync.Mutex
	urls        map[string]liveEndpoint
	generations map[string]int
}

// Endpoint a profile's browser tools are attached to: the one they drive, and the one a user is shown, which is the address as the
// settings write it, ${NAME} and all, when it came from them
type liveEndpoint struct {
	used, shown string
}

func (l *liveOverrides) get(profile string) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.urls[profile].used
}

// Endpoint the profile is attached to as a user is shown it, empty when it is attached to none
func (l *liveOverrides) shown(profile string) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.urls[profile].shown
}

// Publishes the profile's live endpoint and the endpoint as it is shown, empty clearing it, and moves its generation on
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

// Endpoint safe to log, the credentials of its query and userinfo masked, such as a cloud session's signed address
func redactEndpoint(text string) string {
	return redact.Text(text, false, redact.Ends)
}

// Text with the address of your own browser said as the settings write it: where the address the profile attaches to is browser.cdp_url
// written with a reference to a variable, every place the text holds the address it comes to, or the host and port of it, holds the address
// as written instead, so no log or message shows the variable's value. Text of any other address is left as it is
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

// What says the address of your own browser as the settings write it in a text, as said does, for code that holds no settings
func (r *registrant) sayer(cfg *config.Config) func(string) string {
	return func(text string) string { return r.said(cfg, text) }
}

// Host and port of an address: what follows its scheme up to its path, without the credentials before them. The address itself when it
// has no scheme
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

// Endpoint as a concrete websocket address, found over /json/version for a debugging port or a bare host and port, asked in the
// environment, such as the profile's, whose proxy reaches it unless it is on this machine. Said says an address as the log tells it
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
	version := found
	if !strings.HasSuffix(strings.ToLower(found), "/json/version") {
		version = strings.TrimRight(found, "/") + "/json/version"
	}
	ws, err := webSocketURL(ctx, env, version)
	if err != nil {
		log.Warn().Str("endpoint", said(redactEndpoint(raw))).Str("error", said(redactEndpoint(err.Error()))).
			Msg("browser: CDP discovery failed, using raw endpoint")
		return raw
	}
	if ws == "" {
		log.Warn().Str("endpoint", said(redactEndpoint(version))).Msg("browser: CDP discovery did not return a webSocketDebuggerUrl")
		return raw
	}
	return ws
}

// webSocketDebuggerUrl of a /json/version answer asked in the environment
func webSocketURL(ctx context.Context, env httpx.Env, version string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, version, nil)
	if err != nil {
		return "", err
	}
	resp, err := (&http.Client{Timeout: 10 * time.Second, Transport: browser.DevToolsTransport(env)}).Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("HTTP %d from %s", resp.StatusCode, version)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", err
	}
	var payload struct {
		WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return "", err
	}
	return strings.TrimSpace(payload.WebSocketDebuggerURL), nil
}

// Whether a TCP connection to the host and port opens in time
func tcpOpen(host string, port int, timeout time.Duration) bool {
	conn, err := httpx.Dialing(&net.Dialer{Timeout: timeout})(context.Background(), "tcp", net.JoinHostPort(strings.Trim(host, "[]"), strconv.Itoa(port)))
	if err != nil {
		return false
	}
	conn.Close()
	return true
}

// Whether the address of this machine exposes a DevTools endpoint that answers, asked never through a proxy. false for an address of
// another machine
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
	client := &http.Client{Timeout: timeout, Transport: browser.LocalDevTools}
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

// First loopback address on the port that speaks CDP, IPv4 first since a squatter on one can push Chrome onto the other. Empty for none
func discoverLocal(ctx context.Context, port int, timeout time.Duration) string {
	for _, host := range []string{"127.0.0.1", "[::1]"} {
		u := fmt.Sprintf("http://%s:%d", host, port)
		if debugReady(ctx, u, timeout) {
			return u
		}
	}
	return ""
}

// Whether either loopback takes TCP on the port
func portInUse(port int, timeout time.Duration) bool {
	return tcpOpen("127.0.0.1", port, timeout) || tcpOpen("::1", port, timeout)
}
