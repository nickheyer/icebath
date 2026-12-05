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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	shellconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/shellhooks/config"
	"github.com/nickheyer/icebath/v2/internal/web"
	"github.com/nickheyer/icebath/v2/pkg/hooksig"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const (
	// Times a post is tried, and the wait before the next try, longer each time
	attempts = 2
	backoff  = time.Second
	// Posts that may wait to be delivered, the next dropped once they all wait
	queueSize = 256
	// Longest icebath waits for the posts still waiting as it exits
	flushWait = 5 * time.Second
)

// One target of the outbound setting: where events are posted, which events, and how
type Target struct {
	// Its key among the targets of the setting
	Key string
	// Address the posts go to, as it is read for use, each ${NAME} in it the variable it names
	URL string
	// Address as the settings write it, every ${NAME} in its place: what a user is shown
	Address string
	Events  []string
	// Name it was given, as the settings write it
	Name string
	// Key the posts are signed with, empty for unsigned posts
	Secret string
	// Variable named to hold the secret, as it is read for use and as the settings write it, and whether that variable is not set, which
	// stops the posts
	SecretEnv, Variable string
	Missing             bool
	Matcher             Matcher
	Timeout             int
}

// Name of the target, its address as the settings write it when it has none
func (t *Target) Label() string {
	if t.Name != "" {
		return t.Name
	}
	return t.Address
}

// Targets of the profile's outbound setting, read again only when the setting as written or what it reads as changed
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

// Target of the key, nil when the setting holds none that can be used
func (r *Registrant) Target(cfg *config.Config, key string) *Target {
	for _, target := range r.Targets(cfg) {
		if target.Key == key {
			return target
		}
	}
	return nil
}

// Targets of the outbound setting as the settings write it by key, each read as raw, the same value read for use, reads it, each malformed
// one warned about and left out
func (r *Registrant) parseTargets(cfg *config.Config, written, raw any) []*Target {
	if raw == nil {
		return nil
	}
	table, ok := raw.(map[string]any)
	if !ok {
		r.warn(cfg.Profile(), fmt.Sprintf("%s must be a mapping of webhook targets by name; got %s", shellconfig.Outbound, kindOf(raw)))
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

// One target of the table as it is read for use, with the entry as the settings write it, which every value a warning or a user is shown
// comes from. nil with a warning when it is malformed
func (r *Registrant) target(cfg *config.Config, key string, raw, written any) *Target {
	warn := func(format string, args ...any) {
		r.warn(cfg.Profile(), shellconfig.Outbound+"."+key+fmt.Sprintf(format, args...))
	}
	entry, ok := raw.(map[string]any)
	if !ok {
		warn(" must be a mapping with 'url' and 'events' keys; got %s", kindOf(raw))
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
		warn(".url must be http or https, not %s, so it is skipped", show(address))
		return nil
	}
	if strings.HasPrefix(lower, "http://") {
		warn(".url uses plain http://, so posts, tool inputs among them, travel unencrypted. Prefer https.")
	}
	valid := strings.Join(hooks.Points(), ", ")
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
			warn(".matcher must be a regex in text, so it is ignored")
		}
	}
	if matcher != "" && !toolScoped(events) {
		warn(".matcher=%s is ignored, as only pre_tool_call and post_tool_call take a matcher.", show(shown(shellconfig.Matcher)))
		matcher = ""
	}
	timeout := shellconfig.PostTimeout
	if value, given := entry[shellconfig.Timeout]; given {
		if n, whole := config.Whole(value); whole {
			timeout = n
		} else {
			warn(".timeout must be a whole number (got %s), so the default of %ds is used", show(shown(shellconfig.Timeout)),
				shellconfig.PostTimeout)
		}
	}
	pattern := ""
	if matcher != "" {
		pattern = text(shellconfig.Matcher)
	}
	t := &Target{Key: key, URL: href, Address: address, Events: events, Name: text(shellconfig.Name),
		Matcher: r.matcher(cfg.Profile(), "outbound webhook", matcher, pattern), Timeout: max(1, min(timeout, shellconfig.MaxPostTimeout))}
	if variable, _ := entry[shellconfig.SecretEnv].(string); strings.TrimSpace(variable) != "" {
		t.SecretEnv, t.Variable = strings.TrimSpace(variable), text(shellconfig.SecretEnv)
		if t.Secret = cfg.Getenv(t.SecretEnv); t.Secret == "" {
			t.Missing = true
			warn(".secret_env=%s is not set in the environment, so the webhook posts nothing until it is", show(t.Variable))
		}
	} else if secret, ok := entry[shellconfig.Secret].(string); ok {
		t.Secret = secret
	}
	return t
}

// Whether one of the events is fired for each tool call, so a matcher of tools applies
func toolScoped(events []string) bool {
	for _, event := range events {
		if point, _ := hooks.PointOf(event); point.Tool {
			return true
		}
	}
	return false
}

// Callbacks of the profile's outbound webhooks, one for each event of each address, which queue a post and answer nothing
func (r *Registrant) posts(cfg *config.Config) []hooks.Hook {
	var out []hooks.Hook
	seen := map[[2]string]bool{}
	for _, target := range r.Targets(cfg) {
		// An unset secret variable stops the webhook's posts, because the settings ask for signed posts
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

// Callback that queues a post of the event to the target, for the tools its matcher names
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

// Body of a post of the event: its name, the profile, the fields of the event, then the id and the time of the delivery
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

// One post waiting to be delivered
type sending struct {
	// Settings of the profile whose webhook posts, whose rules of which addresses may be reached the post follows
	cfg *config.Config
	// Address the post goes to, as it is read for use, and as the settings write it, which is what a user is shown
	url, address string
	label, event string
	body         []byte
	headers      map[string]string
	timeout      int
	// Key each try is signed with as it goes, with the time it goes at, empty for unsigned posts
	secret string
}

// delivery prepares the body's post to the profile's target. When the target has a secret, the post includes icebath's body signature,
// and each try adds the generic signature over the try's time and the body, which receivers check to refuse replayed events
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

// Posts waiting and the one worker that delivers them in order
type queue struct {
	posts   chan *sending
	mu      sync.Mutex
	started bool
	pending int
	idle    *sync.Cond
	// Client of each profile, by name, that reaches only the addresses the profile's rules let it and never follows a redirect, so a
	// redirected post never turns into a get without its body
	clients map[string]profileClient
}

// Client of a profile's posts and the network its environment set when it was made
type profileClient struct {
	// Transport httpx shares among environments of the same proxy and authorities, which stands for those settings
	network *http.Transport
	client  *http.Client
}

func newQueue() *queue {
	q := &queue{posts: make(chan *sending, queueSize), clients: map[string]profileClient{}}
	q.idle = sync.NewCond(&q.mu)
	return q
}

// Client the posts of the profile go through, made the first time it posts and again once its environment names another proxy or other
// authorities
func (q *queue) client(cfg *config.Config) *http.Client {
	network := httpx.Transport(cfg.Getenv)
	q.mu.Lock()
	defer q.mu.Unlock()
	kept, ok := q.clients[cfg.Profile()]
	if !ok || kept.network != network {
		kept = profileClient{network: network, client: web.Client(cfg, 0, false)}
		q.clients[cfg.Profile()] = kept
	}
	return kept.client
}

// Queues the post, starting the worker the first time. A post the full queue has no room for is dropped with a warning
func (q *queue) put(s *sending) {
	q.mu.Lock()
	if !q.started {
		q.started = true
		go q.work()
	}
	q.pending++
	q.mu.Unlock()
	select {
	case q.posts <- s:
	default:
		q.done()
		log.Warn().Msgf("the outbound webhook queue is full (%d waiting), so the %s event for %s is dropped", queueSize, s.event, s.label)
	}
}

func (q *queue) done() {
	q.mu.Lock()
	q.pending--
	q.mu.Unlock()
	q.idle.Broadcast()
}

func (q *queue) work() {
	for s := range q.posts {
		func() {
			defer q.done()
			defer func() {
				if p := recover(); p != nil {
					log.Warn().Str("error", fmt.Sprint(p)).Msgf("outbound webhook delivery crashed (target=%s)", s.label)
				}
			}()
			q.deliver(s)
		}()
	}
}

// Waits until every queued post was delivered or the time passed. Whether they all were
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

// Posts with a retry: a failed connection and a server error tried once more, a refusal and a redirect final
func (q *queue) deliver(s *sending) {
	last := ""
	for attempt := 1; attempt <= attempts; attempt++ {
		status, location, err := q.send(s)
		_, blocked := errors.AsType[*web.BlockedError](err)
		switch {
		case blocked:
			log.Warn().Msgf("outbound webhook not posted, as the profile's web settings keep icebath from its address (event=%s "+
				"target=%s): %s, so it is not tried again", s.event, s.label, err)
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
			log.Warn().Msgf("outbound webhook target redirected (event=%s target=%s): %s -> %s. Redirects are not followed, so update "+
				"the url in its settings", s.event, s.label, last, cmp.Or(location, "?"))
			return
		case status >= 400 && status < 500:
			last = fmt.Sprintf("HTTP %d", status)
			log.Warn().Msgf("outbound webhook rejected (event=%s target=%s): %s, so it is not tried again", s.event, s.label, last)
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

// One post: the status and redirect of the answer, or why it failed, a *web.BlockedError for an address the profile's rules keep it from
func (q *queue) send(s *sending) (int, string, error) {
	if web.Blocked(s.cfg, s.url) != nil {
		return 0, "", &web.BlockedError{Message: "The profile's web blocklist blocks " + s.address}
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
		// Signed at the time of this try, so a try after a wait is still within the window a receiver takes
		hooksig.Sign(hooksig.Generic, request.Header, s.body, s.secret, time.Now())
	}
	response, err := q.client(s.cfg).Do(request)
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

// Failure of the post without the address it names, which is the address as it is read for use and may hold what a variable holds, and
// with what else it says of that address put as the settings write it
func (s *sending) failed(err error) error {
	if failure, ok := errors.AsType[*url.Error](err); ok {
		err = failure.Err
	}
	if text := s.unread(err.Error()); text != err.Error() {
		return errors.New(text)
	}
	return err
}

// Text of a failure of the post with the address as it is read for use put as the settings write it, where it names a variable: the
// address whole, then its host where the host is what a variable holds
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

// Host and port of an address as it is written: the text between its scheme and its path
func authority(address string) string {
	_, rest, _ := strings.Cut(address, "://")
	if end := strings.IndexAny(rest, "/?#"); end >= 0 {
		rest = rest[:end]
	}
	return rest
}
