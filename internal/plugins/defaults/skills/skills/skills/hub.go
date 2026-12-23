// Package skills implements the skills hub: registry discovery, security scanning, and lockfile-tracked installation, updates, and removal.
package skills

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/logs"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	terminalconfig "github.com/lotekrelay/icebath/v2/internal/terminal/config"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	"github.com/lotekrelay/icebath/v2/internal/web"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

type Hub struct {
	registry *skills.Registry
	// Provides child environments for skill commands and detects remote terminal backends.
	terminal *terminal.Registry

	mu sync.Mutex
	// Staged installs awaiting user confirmation, keyed by ID.
	staged map[string]*staged
	// Cached scan verdicts keyed by content, source, and scan parameters.
	verdicts map[string]skills.Verdict
	// Cached content digests for trusted project skill directories.
	digests map[string]keptDigest
	// Embedded skills index decoded on first use.
	shipped *index
	loading sync.Mutex

	listing sync.Mutex
	// Cached search and browse results plus in-flight fetch trackers.
	lists     map[string]*gathered
	gathering map[string]*gathering
	// Most recently decoded profile skills index with its file version.
	cachedIndex *keptIndex
}

// Register creates a Hub, registers it as the skills host guard and local command runner, and returns it.
func Register(registry *skills.Registry, backends *terminal.Registry) *Hub {
	h := &Hub{registry: registry, terminal: backends, staged: map[string]*staged{}, verdicts: map[string]skills.Verdict{}}
	registry.Register(h)
	return h
}

// Ships reports that the hub returns no sources of any kind, since hub skills are installed into the profile skills folder.
func (h *Hub) Ships(skills.Kind) bool {
	return false
}

func (h *Hub) Sources(*config.Config) []skills.Source {
	return nil
}

// Environment returns the child process environment for a skill command on this host, or an empty map if the terminal host is unavailable.
func (h *Hub) Environment(cfg *config.Config, session string) map[string]string {
	host := h.terminal.Host()
	switch {
	case host == nil:
		return map[string]string{}
	case session != "":
		return host.SessionEnv(cfg, session)
	}
	return host.ChildEnv(cfg, nil)
}

// Which resolves name on PATH within variables, returning empty if not found.
func (h *Hub) Which(name string, variables map[string]string) string {
	path, _ := terminal.PathKey(variables)
	return packages.Which(name, variables[path])
}

// Remote returns the configured remote terminal backend name, or empty if commands run locally.
func (h *Hub) Remote(cfg *config.Config) string {
	name := strings.ToLower(strings.TrimSpace(cfg.GetString(terminalconfig.Backend)))
	for _, backend := range h.terminal.Of(cfg) {
		if backend.Name == name && backend.Remote {
			return backend.Name
		}
	}
	return ""
}

// Withheld returns the names in names that skill commands on this host never receive because the profile consumes them as icebath-managed
// credentials.
func (h *Hub) Withheld(cfg *config.Config, names []string) []string {
	host := h.terminal.Host()
	if host == nil || len(names) == 0 {
		return nil
	}
	return host.Consumed(cfg, names)
}

// Tone says what a hub output line is. The values match the numbers of the skills proto Tone.
type Tone int

const (
	// A plain line with no particular role.
	Plain Tone = iota
	// A detail of the step before it, such as a path or a source.
	Detail
	// A step that succeeded.
	Good
	// A problem that did not stop the operation.
	Warn
	// A failure.
	Bad
	// Heading of a group of lines that follow.
	Heading
	// An outcome worth noticing among the details, such as a job that was suggested.
	Note
)

// Line represents a single status line emitted during a hub operation.
type Line struct {
	Text string
	Tone Tone
}

// Say receives status lines from a hub operation.
type Say func(Line)

// run holds per-operation state for HTTP requests, GitHub access, and output.
type run struct {
	reach
	hub   *Hub
	scope *skills.Scope
	cfg   *config.Config
	say   Say
	gh    *github
}

func (h *Hub) run(scope *skills.Scope, say Say) *run {
	if say == nil {
		say = func(Line) {}
	}
	r := &run{hub: h, scope: scope, cfg: scope.Config, say: say}
	r.reach = reach{follow: web.Client(scope.Config, 0, true), direct: web.Client(scope.Config, 0, false), cfg: scope.Config,
		cache: r.cacheDir()}
	r.gh = newGitHub(&r.reach, &auth{cfg: r.cfg, client: r.direct, env: r.environ, refused: map[string]bool{},
		refusedMethod: map[string]bool{}})
	return r
}

// reach handles HTTP fetches, URL safety checks, and response caching.
type reach struct {
	// HTTP clients enforcing URL checks; follow follows redirects.
	follow, direct *http.Client
	// Profile config enforcing allow/block rules; nil outside a profile.
	cfg *config.Config
	// Index cache directory, or empty to disable caching.
	cache string
}

// environ returns the profile's sanitized child environment for tools like gh or skillevaluator.
func (r *run) environ() map[string]string {
	return r.hub.Environment(r.cfg, "")
}

// line emits a formatted status line with the given tone.
func (r *run) line(tone Tone, format string, args ...any) {
	if len(args) > 0 {
		format = fmt.Sprintf(format, args...)
	}
	r.say(Line{Text: format, Tone: tone})
}

// fail emits an error status line.
func (r *run) fail(format string, args ...any) {
	r.line(Bad, format, args...)
}

// Paths to hub state inside the profile skills directory.
func (r *run) dir() string        { return filepath.Join(r.scope.Dir(), ".hub") }
func (r *run) quarantine() string { return filepath.Join(r.dir(), "quarantine") }
func (r *run) auditPath() string  { return filepath.Join(r.dir(), "audit.log") }
func (r *run) tapsPath() string   { return filepath.Join(r.dir(), "taps.json") }
func (r *run) cacheDir() string   { return filepath.Join(r.dir(), "index-cache") }
func (r *run) scanCache() string  { return filepath.Join(r.dir(), "scan-cache") }

// ensure creates hub state directories and default lock/taps files if missing.
func (r *run) ensure() error {
	for _, dir := range []string{r.dir(), r.quarantine(), r.cacheDir()} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	for path, empty := range map[string]string{
		filepath.Join(r.dir(), "lock.json"): "{\"version\": 1, \"installed\": {}}\n",
		r.tapsPath():                        "{\"taps\": []}\n",
	} {
		if fsx.Exists(path) {
			continue
		}
		if err := fsx.Write(path, []byte(empty), 0o644); err != nil {
			return err
		}
	}
	return nil
}

// audit appends a redacted entry to the hub audit log.
func (r *run) audit(action, name, source, trust, verdict, extra string) {
	line := strings.Join([]string{time.Now().UTC().Format("2006-01-02T15:04:05Z"), action, name, source + ":" + trust, verdict}, " ")
	if extra != "" {
		line += " " + extra
	}
	file := logs.File(r.cfg, r.auditPath())
	defer file.Close()
	if _, err := file.Write([]byte(redact.Logged(line) + "\n")); err != nil {
		log.Debug().Err(err).Msg("Failed to write skills hub audit log")
	}
}

// maxBody caps HTTP response bodies read by the hub.
const maxBody = 128 << 20

// defaultTimeout is the default HTTP request timeout.
const defaultTimeout = 20 * time.Second

// request configures a hub HTTP GET request.
type request struct {
	query  url.Values
	header map[string]string
	// Timeout duration; defaults to defaultTimeout when zero.
	timeout time.Duration
	follow  bool
	// Response byte limit; defaults to maxBody when zero.
	limit int64
}

type response struct {
	status int
	header http.Header
	body   []byte
	// True if response exceeded the byte limit and was truncated.
	over bool
}

// ok reports whether the response succeeded with 200 OK and was not truncated.
func (r *response) ok() bool { return r != nil && r.status == http.StatusOK && !r.over }

// get executes a GET request. Every hop, the first included, is checked against URL safety and website policy, credential headers
// never follow a redirect to another origin, and query parameters apply to the first hop only. With follow set, up to maxRedirects
// redirects are followed; otherwise a redirect response is returned as is. A refused hop fails with *blockedError, which callers
// must not retry, and a host that does not resolve fails with *unresolvedError, which is transient.
func (r *reach) get(ctx context.Context, raw string, q request) (*response, error) {
	if q.timeout == 0 {
		q.timeout = defaultTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, q.timeout)
	defer cancel()
	current, query := raw, q.query
	for range maxRedirects + 1 {
		if err := r.check(ctx, current); err != nil {
			return nil, err
		}
		resp, err := r.once(ctx, current, query, hopHeaders(q.header, raw, current), q.limit)
		if err != nil {
			return nil, err
		}
		location := resp.header.Get("Location")
		if !q.follow || !redirects()[resp.status] || location == "" {
			return resp, nil
		}
		base, err := url.Parse(current)
		if err != nil {
			return nil, &blockedError{url: current, why: "it is not a valid address"}
		}
		next, err := base.Parse(location)
		if err != nil {
			return nil, &blockedError{url: current, why: "it redirects to a malformed address"}
		}
		current, query = next.String(), nil
	}
	log.Warn().Msg("Skills Hub fetch exceeded redirect limit for " + raw)
	return nil, fmt.Errorf("more than %d redirects from %s", maxRedirects, raw)
}

// once performs a single GET of raw without following redirects and reads the body up to limit (maxBody when zero).
func (r *reach) once(ctx context.Context, raw string, query url.Values, header map[string]string, limit int64) (*response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
	if err != nil {
		return nil, &blockedError{url: raw, why: "it is not a valid address"}
	}
	if len(query) > 0 {
		values := req.URL.Query()
		for name, list := range query {
			values[name] = list
		}
		req.URL.RawQuery = values.Encode()
	}
	req.Header.Set("User-Agent", provider.UserAgent("icebath"))
	for name, value := range header {
		req.Header.Set(name, value)
	}
	resp, err := r.direct.Do(req)
	if err != nil {
		if _, refused := errors.AsType[*web.BlockedError](err); refused {
			if unresolvable(ctx, raw) {
				return nil, &unresolvedError{url: raw}
			}
			return nil, &blockedError{url: raw, why: err.Error()}
		}
		return nil, err
	}
	defer resp.Body.Close()
	if limit == 0 {
		limit = maxBody
	}
	if resp.ContentLength > limit {
		return &response{status: resp.StatusCode, header: resp.Header, over: true}, nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > limit {
		return &response{status: resp.StatusCode, header: resp.Header, body: body[:limit], over: true}, nil
	}
	return &response{status: resp.StatusCode, header: resp.Header, body: body}, nil
}

// blockedError reports a hop refused by URL safety or website policy.
type blockedError struct {
	url, why string
}

func (e *blockedError) Error() string {
	return "Skills Hub refused " + e.url + " because " + e.why + "."
}

// unresolvedError reports a host that did not resolve, a transient failure unlike a policy refusal.
type unresolvedError struct {
	url string
}

func (e *unresolvedError) Error() string { return "DNS resolution failed for " + e.url + "." }

// policyRefusal reports whether err is a policy refusal that retrying cannot change.
func policyRefusal(err error) bool {
	_, blocked := errors.AsType[*blockedError](err)
	return blocked
}

// credentialHeaders lists request headers that stay on the origin of the first hop.
var credentialHeaders = []string{"authorization", "proxy-authorization", "cookie"}

// hopHeaders returns header for a hop to hop, dropping credential headers when hop's origin (scheme, host, port) differs from
// origin's, so a token never rides a redirect to another host.
func hopHeaders(header map[string]string, origin, hop string) map[string]string {
	if len(header) == 0 || sameOrigin(origin, hop) {
		return header
	}
	out := make(map[string]string, len(header))
	for name, value := range header {
		if !slices.Contains(credentialHeaders, strings.ToLower(name)) {
			out[name] = value
		}
	}
	return out
}

// sameOrigin reports whether a and b share scheme, host, and port, filling in the scheme's default port.
func sameOrigin(a, b string) bool {
	ua, errA := url.Parse(a)
	ub, errB := url.Parse(b)
	if errA != nil || errB != nil {
		return false
	}
	port := func(u *url.URL) string {
		if p := u.Port(); p != "" {
			return p
		}
		switch strings.ToLower(u.Scheme) {
		case "http":
			return "80"
		case "https":
			return "443"
		}
		return ""
	}
	return strings.EqualFold(ua.Scheme, ub.Scheme) && strings.EqualFold(ua.Hostname(), ub.Hostname()) && port(ua) == port(ub)
}

// unresolvable reports whether raw names a host that does not resolve, so its refusal is a transient DNS failure. A host refused by
// name (a cloud metadata host or an ambiguous authority) stays a refusal even when it does not resolve.
func unresolvable(ctx context.Context, raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || web.AlwaysBlocked(raw) {
		return false
	}
	host := strings.TrimSuffix(u.Hostname(), ".")
	if host == "" {
		return false
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return false
	}
	_, err = net.DefaultResolver.LookupHost(ctx, host)
	_, dns := errors.AsType[*net.DNSError](err)
	return dns
}

// getJSON fetches raw and unmarshals a 200 OK JSON response into v.
func (r *reach) getJSON(ctx context.Context, raw string, q request, v any) bool {
	resp, err := r.get(ctx, raw, q)
	if err != nil {
		log.Debug().Str("url", raw).Err(err).Msg("Skills hub request failed")
		return false
	}
	return resp.ok() && json.Unmarshal(resp.body, v) == nil
}

// getText fetches raw and returns the body if the response is 200 OK.
func (r *reach) getText(ctx context.Context, raw string, q request) (string, bool) {
	resp, err := r.get(ctx, raw, q)
	if err != nil {
		log.Debug().Str("url", raw).Err(err).Msg("Skills hub request failed")
		return "", false
	}
	return string(resp.body), resp.ok()
}

// redirects lists HTTP status codes treated as redirects.
var redirects = sync.OnceValue(func() map[int]bool { return map[int]bool{301: true, 302: true, 303: true, 307: true, 308: true} })

// maxRedirects caps the redirect hops a hub fetch follows.
const maxRedirects = 5

// check refuses raw when it fails URL safety or website policy, reporting a host that does not resolve as transient instead.
func (r *reach) check(ctx context.Context, raw string) error {
	if r.cfg == nil {
		return nil
	}
	if !web.SafeURL(r.cfg, raw) {
		if unresolvable(ctx, raw) {
			return &unresolvedError{url: raw}
		}
		log.Warn().Msg("Blocked unsafe Skills Hub URL: " + raw)
		return &blockedError{url: raw, why: "it is not a safe public address"}
	}
	if block := web.Blocked(r.cfg, raw); block != nil {
		log.Info().Msgf("Blocked Skills Hub fetch for %s by rule %s", block.Host, block.Rule)
		return &blockedError{url: raw, why: "website policy blocks " + block.Host}
	}
	return nil
}

// guarded fetches raw, following checked redirects, and returns nil on any refusal or transport failure.
func (r *reach) guarded(ctx context.Context, raw string, q request) *response {
	q.follow = true
	resp, err := r.get(ctx, raw, q)
	if err != nil {
		log.Debug().Str("url", raw).Err(err).Msg("Skills Hub fetch failed")
		return nil
	}
	return resp
}

// fetch performs a guarded GET and returns the body on 200 OK.
func (r *reach) fetch(ctx context.Context, raw string) ([]byte, bool) {
	resp := r.guarded(ctx, raw, request{})
	if !resp.ok() {
		return nil, false
	}
	return resp.body, true
}

// cacheTTL is how long cached index entries remain fresh.
const cacheTTL = time.Hour

// cached reads a fresh cache entry into v, returning false on miss, expiration, or disabled cache.
func (r *reach) cached(key string, ttl time.Duration, v any) bool {
	if r.cache == "" {
		return false
	}
	path := filepath.Join(r.cache, key+".json")
	info, err := os.Stat(path)
	if err != nil || time.Since(info.ModTime()) > ttl {
		return false
	}
	data, err := os.ReadFile(path)
	return err == nil && json.Unmarshal(data, v) == nil
}

// keep writes a value to the index cache and creates a .ignore marker to exclude hub internals from search tools.
func (r *reach) keep(key string, v any) {
	if r.cache == "" {
		return
	}
	data, err := json.Marshal(v)
	if err == nil {
		err = os.MkdirAll(r.cache, 0o755)
	}
	if err == nil {
		if ignore := filepath.Join(filepath.Dir(r.cache), ".ignore"); !fsx.Exists(ignore) {
			err = fsx.Write(ignore, []byte("# Exclude hub internals from search tools\n*\n"), 0o644)
		}
		err = errors.Join(err, fsx.Replace(filepath.Join(r.cache, key+".json"), data, 0o644))
	}
	if err != nil {
		log.Debug().Str("key", key).Err(err).Msg("Failed to write skills hub cache")
	}
}
