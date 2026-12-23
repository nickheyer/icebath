package apps

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"strconv"
	"time"

	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

// Liveness states that keep a server from being offered, besides the availability states.
const (
	// NotRunning: the application is installed but not running.
	NotRunning = "app_not_running"
	// NoSession: the application needs an interactive desktop session, which this process cannot reach.
	NoSession = "no_interactive_session"
	// EndpointUnavailable: the application runs but names no usable local address.
	EndpointUnavailable = "endpoint_unavailable"
)

// Presence states of a catalog entry's application before it is installed.
const (
	PresencePresent    = "present"
	PresenceMissing    = "missing_app"
	PresenceNotRunning = "app_not_running"
	PresenceUnknown    = "unknown"
)

// runtimeMost bounds the runtime file a running application writes.
const runtimeMost = 1 << 20

// Endpoint is the loopback MCP address a running application names in its runtime file, and the bearer token it names with it.
type Endpoint struct {
	URL, Token string
}

// Status is whether the server can be offered now: State is "" when it can, else an availability or liveness state. Endpoint is set
// for a server_json application that runs with a usable address.
type Status struct {
	State        string
	Availability Availability
	Endpoint     Endpoint
}

// Liveness returns the effective liveness policy on this operating system, merging any per-OS app liveness overrides over the
// server's top-level liveness declaration.
func (d Declaration) Liveness() Live {
	out := d.Live
	if def, ok := d.Apps[runtime.GOOS]; ok {
		if def.Live.Kind != "" {
			out.Kind = def.Live.Kind
		}
		if def.Live.Path != "" {
			out.Path = def.Live.Path
		}
		if def.Live.EndpointPath != "" {
			out.EndpointPath = def.Live.EndpointPath
		}
		if def.Live.PIDKey != "" {
			out.PIDKey = def.Live.PIDKey
		}
		if def.Live.URLKey != "" {
			out.URLKey = def.Live.URLKey
		}
		if def.Live.TokenKey != "" {
			out.TokenKey = def.Live.TokenKey
		}
	}
	if out.Kind == ServerJSON {
		out.EndpointPath = cmp.Or(out.EndpointPath, "/mcp")
		out.PIDKey = cmp.Or(out.PIDKey, "pid")
		out.URLKey = cmp.Or(out.URLKey, "http")
		out.TokenKey = cmp.Or(out.TokenKey, "token")
	}
	return out
}

// Status judges the declaration now: its availability, then its liveness, reading the runtime file of a server_json application fresh
// on every call. It starts nothing and opens no connection.
func (d Declaration) Status() Status {
	st := Status{Availability: d.Availability()}
	switch st.Availability.State {
	case Missing, UnsupportedOS:
		st.State = Missing
		return st
	case UnsupportedGPU, TooOld:
		st.State = st.Availability.State
		return st
	}
	switch live := d.Liveness(); live.Kind {
	case Interactive:
		if !proc.Interactive() {
			st.State = NoSession
		}
	case ServerJSON:
		if len(d.Apps) > 0 {
			if _, ok := d.Apps[runtime.GOOS]; !ok {
				st.State = Missing
				return st
			}
		}
		pid, address, token, ok := readRuntime(expand(live.Path), live)
		if !ok || pid == 0 || !proc.Running(pid) {
			st.State = NotRunning
			return st
		}
		endpoint, ok := loopbackEndpoint(address, live.EndpointPath)
		if !ok {
			st.State = EndpointUnavailable
			return st
		}
		st.Endpoint = Endpoint{URL: endpoint, Token: token}
	}
	return st
}

// readRuntime reads a runtime file: the process ID (0 when it names no valid one), the address and the token at live's keys. ok is false
// when the file cannot be read or is not a JSON object.
func readRuntime(path string, live Live) (pid int, address, token string, ok bool) {
	file, err := os.Open(path)
	if err != nil {
		return 0, "", "", false
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, runtimeMost+1))
	if err != nil || len(data) > runtimeMost {
		return 0, "", "", false
	}
	var fields map[string]any
	if json.Unmarshal(data, &fields) != nil || fields == nil {
		return 0, "", "", false
	}
	// A JSON number is the only process ID taken: a whole number from 1 to the largest 32-bit ID.
	if n, isNumber := fields[live.PIDKey].(float64); isNumber && n == math.Trunc(n) && n > 0 && n <= 0x7FFFFFFF {
		pid = int(n)
	}
	address, _ = fields[live.URLKey].(string)
	token, _ = fields[live.TokenKey].(string)
	return pid, address, token, true
}

// loopbackHosts are the hosts a runtime file's address may name.
var loopbackHosts = []string{"127.0.0.1", "localhost", "::1"}

// plainLoopback reports whether u is plain http to a loopback host with no user information.
func plainLoopback(u *url.URL) bool {
	if u.Scheme != "http" || u.User != nil {
		return false
	}
	host := u.Hostname()
	for _, loopback := range loopbackHosts {
		if host == loopback {
			return true
		}
	}
	return false
}

// loopbackEndpoint returns the MCP address of a runtime file's address and the declared path, or false unless the address is plain http
// to a loopback host with a numeric port. The path comes from a manifest, so the joined address is parsed and checked again: a crafted
// path never moves the bearer token to another host.
func loopbackEndpoint(address, path string) (string, bool) {
	u, err := url.Parse(address)
	if address == "" || err != nil || !plainLoopback(u) {
		return "", false
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil || port < 1 || port > 65535 {
		return "", false
	}
	joined := "http://" + net.JoinHostPort(u.Hostname(), u.Port()) + path
	again, err := url.Parse(joined)
	if err != nil || !plainLoopback(again) || again.Port() != u.Port() || again.Hostname() != u.Hostname() {
		return "", false
	}
	return joined, true
}

// Describe returns the sentence that says why the server cannot be offered and what to do, naming the application title, or "" when
// st holds no problem.
func (d Declaration) Describe(title string, st Status) string {
	a := st.Availability
	switch st.State {
	case "":
		return ""
	case Missing:
		if a.State == UnsupportedOS {
			return title + " is not supported on this operating system. Use it on an operating system it supports."
		}
		if a.MinVersion != "" {
			return title + " is not installed. Install " + title + " " + a.MinVersion + " or newer, then try again."
		}
		return title + " is not installed. Install " + title + ", then try again."
	case UnsupportedGPU:
		gpu := GPULabel(d.Requires.GPU)
		return title + " needs " + gpu + ", and none was found on this computer. Use " + title + " on a computer with " + gpu + "."
	case TooOld:
		said := title
		if a.Version != "" {
			said += " version " + a.Version
		}
		said += " is too old"
		if a.MinVersion != "" {
			said += ", since version " + a.MinVersion + " or newer is required"
		}
		return said + ". Update " + title + ", then try again."
	case NoSession:
		return title + " needs an interactive desktop session. Open an interactive desktop session and start " + title + ", then try again."
	case EndpointUnavailable:
		return "The local connection of " + title + " is unavailable. Open " + title + " and turn on its local connection, then try again."
	}
	return title + " is not running. Start " + title + ", then try again."
}

// Presence judges, before the server's package is installed, whether its application is here: present, missing (not installed, too old,
// on an unsupported system or GPU), not running, or unknown for a declaration that requires nothing. The sentence says what is missing.
func (d Declaration) Presence(title string) (string, string) {
	a := d.Availability()
	live := d.Liveness()
	switch a.State {
	case NoRequirements:
		if live.Kind == "" || live.Kind == Static {
			return PresenceUnknown, ""
		}
	case Missing, UnsupportedOS:
		return PresenceMissing, "needs " + title
	case UnsupportedGPU:
		return PresenceMissing, "needs " + GPULabel(d.Requires.GPU)
	case TooOld:
		said := "needs " + title + " " + a.MinVersion + " or newer"
		if a.Version != "" {
			said += " (found " + a.Version + ")"
		}
		return PresenceMissing, said
	}
	switch live.Kind {
	case Interactive:
		if !proc.Interactive() {
			return PresenceNotRunning, title + " needs an interactive desktop session"
		}
	case ServerJSON:
		if len(d.Apps) > 0 {
			if _, ok := d.Apps[runtime.GOOS]; !ok {
				return PresenceMissing, "needs " + title
			}
		}
		if pid, _, _, ok := readRuntime(expand(live.Path), live); !ok || pid == 0 || !proc.Running(pid) {
			return PresenceNotRunning, title + " is not running"
		}
	}
	return PresencePresent, ""
}

// Answering reports whether the MCP server at a running application's endpoint answers an initialize request within wait. Only a plain
// loopback http address is asked, through a client that bypasses proxies and follows no redirect, since the bearer token rides on the
// request. A 200, 401 or 403 answer counts: the server is there either way.
func Answering(ctx context.Context, env httpx.Env, endpoint Endpoint, wait time.Duration) bool {
	u, err := url.Parse(endpoint.URL)
	if err != nil || !plainLoopback(u) || u.Port() == "" {
		return false
	}
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{
		"protocolVersion": "2025-06-18", "capabilities": map[string]any{}, "clientInfo": map[string]any{"name": "icebath",
			"version": "probe"}}})
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(body))
	if err != nil {
		return false
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json, text/event-stream")
	if endpoint.Token != "" {
		request.Header.Set("Authorization", "Bearer "+endpoint.Token)
	}
	client := httpx.Client(httpx.Unproxied(env), wait)
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	response, err := client.Do(request)
	if err != nil {
		return false
	}
	defer response.Body.Close()
	io.Copy(io.Discard, io.LimitReader(response.Body, 64<<10))
	switch response.StatusCode {
	case http.StatusOK, http.StatusUnauthorized, http.StatusForbidden:
		return true
	}
	return false
}
