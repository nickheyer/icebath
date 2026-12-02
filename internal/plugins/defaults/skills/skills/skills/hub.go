// Package skills is the skills hub: the registries skills are found in, the guard that scans a skill before it is installed or loaded,
// and the installs, updates and removals recorded in the lock of a profile's skills folder
package skills

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/logs"
	"github.com/nickheyer/icebath/v2/internal/packages"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/skills"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	terminalconfig "github.com/nickheyer/icebath/v2/internal/terminal/config"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/internal/web"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

type Hub struct {
	registry *skills.Registry
	// Where the commands of skills and the programs the hub runs get their environment, and whether a profile's commands run off this
	// machine
	terminal *terminal.Registry

	mu sync.Mutex
	// Installs fetched and scanned that wait for the user's yes, by id
	staged map[string]*staged
	// Verdicts of the guard by the content and source they were given for, so an unchanged skill is not scanned again
	verdicts map[string]skills.Verdict
	// Digests of the trusted projects' skill folders the guard was given, by folder
	digests map[string]keptDigest
	// The index icebath ships, decoded on first use
	shipped *index
	loading sync.Mutex

	listing sync.Mutex
	// Lists the registries answered for the search page, and searches of them going on, by profile, sources, filter and words
	lists     map[string]*gathered
	gathering map[string]*gathering
	// The last index read from a profile's cache, decoded, with the size and time of its file
	cachedIndex *keptIndex
}

// The hub, registered as the guard of the skills host and as what runs the commands of skills on this machine: it brings no skills of its
// own
func Register(registry *skills.Registry, backends *terminal.Registry) *Hub {
	h := &Hub{registry: registry, terminal: backends, staged: map[string]*staged{}, verdicts: map[string]skills.Verdict{}}
	registry.Register(h)
	return h
}

func (h *Hub) Sources(*config.Config) []skills.Source {
	return nil
}

// Variables of a command run for a skill on this machine: the child environment of the profile's commands, from the toolchain of the client
// of the session named when one is; none before the terminal host is up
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

// Program the name resolves to on the search path of the variables, empty when it is on none
func (h *Hub) Which(name string, variables map[string]string) string {
	path, _ := terminal.PathKey(variables)
	return packages.Which(name, variables[path])
}

// Backend the commands of the profile of the settings run on when it is off this machine, by name; none for this machine
func (h *Hub) Remote(cfg *config.Config) string {
	name := strings.ToLower(strings.TrimSpace(cfg.GetString(terminalconfig.Backend)))
	for _, backend := range h.terminal.Of(cfg) {
		if backend.Name == name && backend.Remote {
			return backend.Name
		}
	}
	return ""
}

// How a line the hub says reads. Whoever shows the line marks one that went well, warns or went wrong by its tone, so its text carries no
// mark of its own
type Tone int

const (
	Plain Tone = iota
	Dim
	Good
	Warn
	Bad
	Heading
	Accent
)

// One line the hub says as it works
type Line struct {
	Text string
	Tone Tone
}

// Where the lines of an operation go
type Say func(Line)

// One operation of the hub over a scope: how it reaches the registries, its GitHub session and where its lines go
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

// How one operation reaches the registries over HTTP, which a profile's hub and the build of the site's index share: the clients, the
// settings that guard the addresses fetched, and the index cache answers are kept in a while
type reach struct {
	// Clients that check every address they connect to, one following redirects
	follow, direct *http.Client
	// Settings whose address rules and website blocklist an address must pass, nil for a listing outside any profile
	cfg *config.Config
	// Folder of the index cache, empty to keep nothing
	cache string
}

// Environment of a program the hub runs for the profile, such as gh or a scanner: the profile's own as its commands get it, without the
// credentials commands may not see; none before the terminal host is up
func (r *run) environ() map[string]string {
	return r.hub.Environment(r.cfg, "")
}

// Says a line, the format filled when there are arguments
func (r *run) line(tone Tone, format string, args ...any) {
	if len(args) > 0 {
		format = fmt.Sprintf(format, args...)
	}
	r.say(Line{Text: format, Tone: tone})
}

// Says an error line, which its tone marks as one
func (r *run) fail(format string, args ...any) {
	r.line(Bad, format, args...)
}

// Folder of the hub's own state in the profile's skills folder
func (r *run) dir() string        { return filepath.Join(r.scope.Dir(), ".hub") }
func (r *run) quarantine() string { return filepath.Join(r.dir(), "quarantine") }
func (r *run) auditPath() string  { return filepath.Join(r.dir(), "audit.log") }
func (r *run) tapsPath() string   { return filepath.Join(r.dir(), "taps.json") }
func (r *run) cacheDir() string   { return filepath.Join(r.dir(), "index-cache") }
func (r *run) scanCache() string  { return filepath.Join(r.dir(), "scan-cache") }

// Makes the hub's folders and its empty state files where they are missing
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

// Adds a line to the hub's audit log, masked and written as every log of icebath is; a failed write is only logged
func (r *run) audit(action, name, source, trust, verdict, extra string) {
	line := strings.Join([]string{time.Now().UTC().Format("2006-01-02T15:04:05Z"), action, name, source + ":" + trust, verdict}, " ")
	if extra != "" {
		line += " " + extra
	}
	file := logs.File(r.cfg, r.auditPath())
	defer file.Close()
	if _, err := file.Write([]byte(redact.Logged(line) + "\n")); err != nil {
		log.Debug().Err(err).Msg("Could not write the skills hub audit log")
	}
}

// Most bytes of an answer read
const maxBody = 128 << 20

// Seconds a registry gets to answer when its caller names none
const defaultTimeout = 20 * time.Second

// One GET of the hub
type request struct {
	query  url.Values
	header map[string]string
	// Longest it may take, defaultTimeout when zero
	timeout time.Duration
	follow  bool
	// Most bytes of the answer read, maxBody when zero
	limit int64
}

type response struct {
	status int
	header http.Header
	body   []byte
	// Whether the answer was longer than the request's limit, its body cut there
	over bool
}

// Whether the answer is a whole 200
func (r *response) ok() bool { return r != nil && r.status == http.StatusOK && !r.over }

// GET through a client that checks every address it connects to
func (r *reach) get(ctx context.Context, raw string, q request) (*response, error) {
	if q.timeout == 0 {
		q.timeout = defaultTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, q.timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
	if err != nil {
		return nil, err
	}
	if len(q.query) > 0 {
		values := req.URL.Query()
		for name, list := range q.query {
			values[name] = list
		}
		req.URL.RawQuery = values.Encode()
	}
	req.Header.Set("User-Agent", provider.UserAgent("icebath"))
	for name, value := range q.header {
		req.Header.Set(name, value)
	}
	client := r.direct
	if q.follow {
		client = r.follow
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	limit := q.limit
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

// Answer of a GET read as JSON into v, false on any other status, a failure or an answer that is not that JSON
func (r *reach) getJSON(ctx context.Context, raw string, q request, v any) bool {
	resp, err := r.get(ctx, raw, q)
	if err != nil {
		log.Debug().Str("url", raw).Err(err).Msg("Skills hub request failed")
		return false
	}
	return resp.ok() && json.Unmarshal(resp.body, v) == nil
}

// Body of a GET answered with 200
func (r *reach) getText(ctx context.Context, raw string, q request) (string, bool) {
	resp, err := r.get(ctx, raw, q)
	if err != nil {
		log.Debug().Str("url", raw).Err(err).Msg("Skills hub request failed")
		return "", false
	}
	return string(resp.body), resp.ok()
}

// Statuses that redirect
var redirects = map[int]bool{301: true, 302: true, 303: true, 307: true, 308: true}

// Redirects a guarded GET follows
const maxRedirects = 5

// Whether a URL may be fetched: a public address and no rule of the website blocklist; every one outside a profile, whose fixed
// registries are all a listing asks
func (r *reach) allowed(raw string) bool {
	if r.cfg == nil {
		return true
	}
	if !web.SafeURL(r.cfg, raw) {
		log.Warn().Msg("Blocked unsafe Skills Hub URL: " + raw)
		return false
	}
	if block := web.Blocked(r.cfg, raw); block != nil {
		log.Info().Msgf("Blocked Skills Hub fetch for %s by rule %s", block.Host, block.Rule)
		return false
	}
	return true
}

// GET of a URL anyone may have written, every redirect checked against the address rules and the website blocklist before it is followed;
// nil when blocked or failed
func (r *reach) guarded(ctx context.Context, raw string, q request) *response {
	current := raw
	for range maxRedirects + 1 {
		if !r.allowed(current) {
			return nil
		}
		q.follow = false
		resp, err := r.get(ctx, current, q)
		if err != nil {
			log.Debug().Str("url", current).Err(err).Msg("Skills Hub fetch failed")
			return nil
		}
		if !redirects[resp.status] {
			return resp
		}
		location := resp.header.Get("Location")
		base, err := url.Parse(current)
		if location == "" || err != nil {
			return nil
		}
		next, err := base.Parse(location)
		if err != nil {
			return nil
		}
		current, q.query = next.String(), nil
	}
	log.Warn().Msg("Skills Hub fetch exceeded redirect limit for " + raw)
	return nil
}

// Body of a guarded GET answered with 200
func (r *reach) fetch(ctx context.Context, raw string) ([]byte, bool) {
	resp := r.guarded(ctx, raw, request{})
	if !resp.ok() {
		return nil, false
	}
	return resp.body, true
}

// Seconds an entry of the index cache stays fresh
const cacheTTL = time.Hour

// Value the index cache holds under the key, read into v when written within the time given; false on a miss, always without a cache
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

// Keeps a value in the index cache, with the file beside it that keeps search tools out of the hub's folder; nothing without a cache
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
		log.Debug().Str("key", key).Err(err).Msg("Could not write the skills hub cache")
	}
}
