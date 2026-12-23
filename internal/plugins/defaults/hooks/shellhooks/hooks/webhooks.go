package hooks

import (
	"bytes"
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	shellconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/shellhooks/config"
	"github.com/lotekrelay/icebath/v2/internal/web"
	"github.com/lotekrelay/icebath/v2/pkg/hooksig"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const (
	// Maximum delivery attempts and initial retry backoff.
	attempts = 2
	backoff  = time.Second
	// Maximum queued outbound deliveries before new events are dropped.
	queueSize = 256
	// Maximum wait time when flushing queued deliveries on shutdown.
	flushWait = 5 * time.Second
)

// Target defines a configured outbound webhook destination.
type Target struct {
	// Config key under hooks.shell.outbound.
	Key string
	// Expanded target URL used for HTTP delivery.
	URL string
	// Unexpanded URL string from config for display and error messages.
	Address string
	Events  []string
	// Configured display name, or empty if unset.
	Name string
	// Signing secret used for HMAC headers, or empty for unsigned requests.
	Secret string
	// Expanded and raw environment variable name holding the signing secret, plus whether it is unset.
	SecretEnv, Variable string
	Missing             bool
	Matcher             Matcher
	Timeout             int
}

// Label returns the target display name, falling back to its configured URL string.
func (t *Target) Label() string {
	if t.Name != "" {
		return t.Name
	}
	return t.Address
}

// Targets returns configured outbound webhooks for the profile, reparsing only when config changes.
func (r *Registrant) Targets(cfg *config.Config) []*Target {
	written := cfg.Written(shellconfig.Outbound)
	raw := cfg.Expanded(written)
	posted, _ := encode([]any{written, raw}, false)
	r.mu.Lock()
	p := r.state(cfg.Profile())
	if p.listed && p.posted == posted {
		targets := p.targets
		r.mu.Unlock()
		return targets
	}
	r.mu.Unlock()
	targets := r.parseTargets(cfg, written, raw)
	r.mu.Lock()
	defer r.mu.Unlock()
	p.posted, p.targets, p.listed = posted, targets, true
	return targets
}

// Target returns the configured webhook matching key, or nil if absent or invalid.
func (r *Registrant) Target(cfg *config.Config, key string) *Target {
	for _, target := range r.Targets(cfg) {
		if target.Key == key {
			return target
		}
	}
	return nil
}

// parseTargets decodes configured outbound webhook entries, using written for unexpanded display values in warnings.
func (r *Registrant) parseTargets(cfg *config.Config, written, raw any) []*Target {
	if raw == nil {
		return nil
	}
	table, ok := raw.(map[string]any)
	if !ok {
		r.warn(cfg.Profile(), fmt.Sprintf("%s must be a mapping of webhook targets by name, not %s", shellconfig.Outbound, kindOf(raw)))
		return nil
	}
	shown, _ := written.(map[string]any)
	var out []*Target
	for _, key := range slices.Sorted(maps.Keys(table)) {
		if t := r.target(cfg, key, table[key], shown[key]); t != nil {
			out = append(out, t)
		}
	}
	return out
}

// target parses a single webhook configuration entry, returning nil and warning if invalid.
func (r *Registrant) target(cfg *config.Config, key string, raw, written any) *Target {
	warn := func(format string, args ...any) {
		r.warn(cfg.Profile(), shellconfig.Outbound+"."+key+fmt.Sprintf(format, args...))
	}
	entry, ok := raw.(map[string]any)
	if !ok {
		warn(" must be a mapping with 'url' and 'events' keys, not %s", kindOf(raw))
		return nil
	}
	shown := func(field string) any { return writtenField(written, field) }
	text := func(field string) string {
		value, _ := shown(field).(string)
		return strings.TrimSpace(value)
	}
	href, _ := entry[shellconfig.URL].(string)
	if href = strings.TrimSpace(href); href == "" {
		warn(" is missing a non-empty 'url'")
		return nil
	}
	address := text(shellconfig.URL)
	lower := strings.ToLower(href)
	if !strings.HasPrefix(lower, "http://") && !strings.HasPrefix(lower, "https://") {
		warn(".url must use http:// or https://, not %s, so the webhook is skipped", show(address))
		return nil
	}
	if strings.HasPrefix(lower, "http://") {
		warn(".url uses unencrypted http://, so webhook payloads including tool inputs are sent in cleartext. Prefer https://")
	}
	valid := strings.Join(Points(), ", ")
	listed, _ := entry[shellconfig.Posted].([]any)
	if len(listed) == 0 {
		warn(" needs a non-empty 'events' list (valid: %s)", valid)
		return nil
	}
	writ, _ := shown(shellconfig.Posted).([]any)
	var events []string
	for i, item := range listed {
		if name, ok := item.(string); ok {
			if _, known := hooks.PointOf(name); known {
				events = append(events, name)
				continue
			}
		}
		if i < len(writ) {
			item = writ[i]
		}
		warn(": unknown event %s ignored (valid: %s)", show(item), valid)
	}
	if len(events) == 0 {
		warn(" has no valid events, so it is skipped")
		return nil
	}
	matcher := ""
	if value, given := entry[shellconfig.Matcher]; given && value != nil {
		if held, ok := value.(string); ok {
			matcher = held
		} else {
			warn(".matcher must be a regex string, so it is ignored")
		}
	}
	every := matcher != "" && shellconfig.Every(matcher)
	if every {
		matcher = ""
	}
	if matcher != "" && !toolScoped(events) {
		warn(".matcher=%s is ignored because only pre_tool_call and post_tool_call support matchers", show(shown(shellconfig.Matcher)))
		matcher = ""
	}
	timeout := shellconfig.PostTimeout
	if value, given := entry[shellconfig.Timeout]; given {
		if n, whole := config.Whole(value); whole {
			timeout = n
		} else {
			warn(".timeout must be an integer, not %s, so the default of %ds applies", show(shown(shellconfig.Timeout)),
				shellconfig.PostTimeout)
		}
	}
	pattern := ""
	if matcher != "" || every {
		pattern = text(shellconfig.Matcher)
	}
	t := &Target{Key: key, URL: href, Address: address, Events: events, Name: text(shellconfig.Name),
		Matcher: r.matcher(cfg.Profile(), "outbound webhook", matcher, pattern), Timeout: max(1, min(timeout, shellconfig.MaxPostTimeout))}
	if variable, _ := entry[shellconfig.SecretEnv].(string); strings.TrimSpace(variable) != "" {
		t.SecretEnv, t.Variable = strings.TrimSpace(variable), text(shellconfig.SecretEnv)
		if t.Secret = cfg.Getenv(t.SecretEnv); t.Secret == "" {
			t.Missing = true
			warn(".secret_env=%s is not set, so webhook deliveries are paused until it is", show(t.Variable))
		}
	} else if secret, ok := entry[shellconfig.Secret].(string); ok {
		t.Secret = secret
	}
	return t
}

// toolScoped reports whether any event in events is a tool-call hook point.
func toolScoped(events []string) bool {
	for _, event := range events {
		if point, _ := hooks.PointOf(event); point.Tool {
			return true
		}
	}
	return false
}

// posts builds asynchronous hook callbacks for configured outbound webhooks, deduplicated per event and URL.
func (r *Registrant) posts(cfg *config.Config) []hooks.Hook {
	var out []hooks.Hook
	seen := map[[2]string]bool{}
	for _, target := range r.Targets(cfg) {
		// Skip delivery while the configured signing secret environment variable is unset.
		if target.Missing {
			continue
		}
		for _, event := range target.Events {
			if seen[[2]string{event, target.URL}] {
				continue
			}
			seen[[2]string{event, target.URL}] = true
			out = append(out, hooks.Hook{Point: event, Name: fmt.Sprintf("outbound_webhook[%s:%s]", event, target.Label()), Owner: "shellhooks",
				Run: r.post(cfg, event, target)})
		}
	}
	return out
}

// post returns a hook callback that enqueues an event delivery to target if its tool matcher matches.
func (r *Registrant) post(cfg *config.Config, event string, target *Target) func(context.Context, hooks.Event) (*hooks.Result, error) {
	point, _ := hooks.PointOf(event)
	return func(ctx context.Context, fired hooks.Event) (*hooks.Result, error) {
		fields := hooks.Payload(fired)
		if point.Tool {
			tool, _ := fields["tool_name"].(string)
			if ok, err := target.Matcher.Matches(tool); err != nil || !ok {
				return nil, err
			}
		}
		id := strs.Random(16)
		text, err := postBody(ctx, cfg, event, fields, id)
		if err != nil {
			log.Warn().Err(err).Msgf("outbound webhook payload serialization failed (event=%s target=%s)", event, target.Label())
			return nil, nil
		}
		r.outbound.put(delivery(cfg, event, target, []byte(text), id))
		return nil, nil
	}
}

// postBody serializes an outbound webhook JSON payload with event metadata and timestamp.
func postBody(ctx context.Context, cfg *config.Config, event string, fields map[string]any, id string) (string, error) {
	body := ordered{{"hook_event_name", event}, {"profile", cfg.Profile()}}
	for _, f := range common(ctx, cfg, fields) {
		if f.key != "profile" {
			body = append(body, f)
		}
	}
	body = append(body, field{"delivery_id", id}, field{"timestamp", stamp(time.Now())})
	return encode(body, false)
}

// sending represents a prepared outbound webhook HTTP request awaiting delivery.
type sending struct {
	// Profile config governing outbound network and blocklist policy.
	cfg *config.Config
	// Expanded URL for delivery and unexpanded URL string for diagnostics.
	url, address string
	label, event string
	body         []byte
	headers      map[string]string
	timeout      int
	// Signing secret used per delivery attempt, or empty if unsigned.
	secret string
}

// delivery constructs an outbound webhook delivery payload and adds the static body signature when configured.
func delivery(cfg *config.Config, event string, target *Target, body []byte, id string) *sending {
	headers := map[string]string{"Content-Type": "application/json", "User-Agent": "Icebath-Agent-Outbound-Webhook", "X-Icebath-Event": event,
		"X-Icebath-Delivery": id}
	if target.Secret != "" {
		mac := hmac.New(sha256.New, []byte(target.Secret))
		mac.Write(body)
		headers[hooksig.IcebathHeader] = "sha256=" + hex.EncodeToString(mac.Sum(nil))
	}
	return &sending{cfg: cfg, url: target.URL, address: target.Address, label: target.Label(), event: event, body: body, headers: headers,
		timeout: target.Timeout, secret: target.Secret}
}

// queue manages bounded asynchronous delivery of outbound webhook payloads using a single worker goroutine.
type queue struct {
	posts   chan *sending
	done    chan struct{}
	mu      sync.Mutex
	started bool
	closed  bool
	pending int
	idle    *sync.Cond
	// Per-profile HTTP clients that enforce profile blocklists and disable redirects.
	clients map[string]profileClient
}

// profileClient pairs a cached HTTP client with its underlying proxy/TLS transport.
type profileClient struct {
	network *http.Transport
	client  *http.Client
}

func newQueue() *queue {
	q := &queue{posts: make(chan *sending, queueSize), done: make(chan struct{}), clients: map[string]profileClient{}}
	q.idle = sync.NewCond(&q.mu)
	return q
}

// client returns a cached HTTP client for the profile, recreating it if proxy or certificate env settings changed.
// When the profile no longer exists on disk or the queue is closed, it returns an uncached one-off client.
func (q *queue) client(cfg *config.Config) (*http.Client, bool) {
	if !cfg.Exists(cfg.Profile()) {
		return web.Client(cfg, 0, false), false
	}
	network := httpx.Transport(cfg.Getenv)
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return web.Client(cfg, 0, false), false
	}
	kept, ok := q.clients[cfg.Profile()]
	if !ok || kept.network != network {
		if ok {
			kept.client.CloseIdleConnections()
		}
		kept = profileClient{network: network, client: web.Client(cfg, 0, false)}
		q.clients[cfg.Profile()] = kept
	}
	return kept.client, true
}

// evict removes and closes idle connections on the cached HTTP client for profile.
func (q *queue) evict(profile string) {
	q.mu.Lock()
	kept, ok := q.clients[profile]
	delete(q.clients, profile)
	q.mu.Unlock()
	if ok {
		kept.client.CloseIdleConnections()
	}
}

// close flushes pending deliveries up to wait, stops accepting new events, closes the worker channel, and closes cached clients.
func (q *queue) close(wait time.Duration) {
	q.flush(wait)
	q.mu.Lock()
	if !q.closed {
		q.closed = true
		close(q.posts)
	}
	clients := make([]*http.Client, 0, len(q.clients))
	for _, kept := range q.clients {
		clients = append(clients, kept.client)
	}
	clear(q.clients)
	q.mu.Unlock()
	for _, client := range clients {
		client.CloseIdleConnections()
	}
}

// put enqueues s for background delivery, starting the worker on first use and dropping events if closed or full.
func (q *queue) put(s *sending) {
	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return
	}
	if !q.started {
		q.started = true
		go q.work()
	}
	select {
	case q.posts <- s:
		q.pending++
		q.mu.Unlock()
	default:
		q.mu.Unlock()
		log.Warn().Msgf("outbound webhook queue is full with %d pending, so the %s event for %s is dropped", queueSize, s.event, s.label)
	}
}

func (q *queue) finish() {
	q.mu.Lock()
	q.pending--
	q.mu.Unlock()
	q.idle.Broadcast()
}

func (q *queue) work() {
	defer close(q.done)
	for s := range q.posts {
		func() {
			defer q.finish()
			defer func() {
				if p := recover(); p != nil {
					log.Warn().Str("error", fmt.Sprint(p)).Msgf("outbound webhook delivery crashed (target=%s)", s.label)
				}
			}()
			q.deliver(s)
		}()
	}
}

// flush waits up to wait for all queued deliveries to finish and reports whether the queue drained.
func (q *queue) flush(wait time.Duration) bool {
	timer := time.AfterFunc(wait, q.idle.Broadcast)
	defer timer.Stop()
	deadline := time.Now().Add(wait)
	q.mu.Lock()
	defer q.mu.Unlock()
	for q.pending > 0 && time.Now().Before(deadline) {
		q.idle.Wait()
	}
	return q.pending == 0
}

// deliver sends s with retries on transient connection or 5xx errors. Blocklist, 3xx, and 4xx failures are terminal.
func (q *queue) deliver(s *sending) {
	last := ""
	for attempt := 1; attempt <= attempts; attempt++ {
		status, location, err := q.send(s)
		_, blocked := errors.AsType[*web.BlockedError](err)
		switch {
		case blocked:
			log.Warn().Msgf("outbound webhook blocked by profile web policy (event=%s target=%s): %s. It is not retried", s.event, s.label, err)
			return
		case err != nil:
			last = err.Error()
			if last == "" {
				last = fmt.Sprintf("%T", err)
			}
		case status >= 200 && status < 300:
			log.Debug().Msgf("outbound webhook delivered: %s -> %s (HTTP %d)", s.event, s.label, status)
			return
		case status >= 300 && status < 400:
			last = fmt.Sprintf("HTTP %d", status)
			log.Warn().Msgf("outbound webhook target redirected (event=%s target=%s): %s -> %s. Redirects are not followed, so update the "+
				"configured URL", s.event, s.label, last, cmp.Or(location, "?"))
			return
		case status >= 400 && status < 500:
			last = fmt.Sprintf("HTTP %d", status)
			log.Warn().Msgf("outbound webhook rejected (event=%s target=%s): %s. It is not retried", s.event, s.label, last)
			return
		default:
			last = fmt.Sprintf("HTTP %d", status)
		}
		if attempt < attempts {
			time.Sleep(backoff * time.Duration(attempt))
		}
	}
	log.Warn().
		Msgf("outbound webhook delivery failed after %s (event=%s target=%s): %s", strs.Count(attempts, "attempt"), s.event, s.label, last)
}

// send performs a single HTTP POST for s, returning status code, Location header, or a redacted error.
func (q *queue) send(s *sending) (int, string, error) {
	if web.Blocked(s.cfg, s.url) != nil {
		return 0, "", &web.BlockedError{Message: "Blocked by profile web blocklist: " + s.address}
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(s.timeout)*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, s.url, bytes.NewReader(s.body))
	if err != nil {
		return 0, "", s.failed(err)
	}
	for name, value := range s.headers {
		request.Header.Set(name, value)
	}
	if s.secret != "" {
		// Sign with the attempt timestamp so retries remain within receiver replay windows.
		hooksig.Sign(hooksig.Generic, request.Header, s.body, s.secret, time.Now())
	}
	client, cached := q.client(s.cfg)
	if !cached {
		defer client.CloseIdleConnections()
	}
	response, err := client.Do(request)
	if err != nil {
		if blocked, ok := errors.AsType[*web.BlockedError](err); ok {
			return 0, "", &web.BlockedError{Message: s.unread(blocked.Message)}
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return 0, "", errors.New("timed out")
		}
		return 0, "", s.failed(err)
	}
	defer response.Body.Close()
	io.Copy(io.Discard, response.Body)
	return response.StatusCode, response.Header.Get("Location"), nil
}

// failed unwraps url.Error and replaces expanded URL/host substrings with the unexpanded configured address.
func (s *sending) failed(err error) error {
	if failure, ok := errors.AsType[*url.Error](err); ok {
		err = failure.Err
	}
	if text := s.unread(err.Error()); text != err.Error() {
		return errors.New(text)
	}
	return err
}

// unread replaces expanded URL and host values in text with their unexpanded placeholders from s.address.
func (s *sending) unread(text string) string {
	if s.url == s.address {
		return text
	}
	text = strings.ReplaceAll(text, s.url, s.address)
	read, err := url.Parse(s.url)
	host := authority(s.address)
	if err != nil || read.Hostname() == "" || strings.Contains(host, read.Hostname()) {
		return text
	}
	return strings.ReplaceAll(strings.ReplaceAll(text, read.Host, host), read.Hostname(), host)
}

// authority extracts the host[:port] section between scheme and path from address.
func authority(address string) string {
	_, rest, _ := strings.Cut(address, "://")
	if end := strings.IndexAny(rest, "/?#"); end >= 0 {
		rest = rest[:end]
	}
	return rest
}
