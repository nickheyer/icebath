package transport

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/rs/zerolog/log"
	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/models"
	codexconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/codexresponses/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/internal/transport"
	transportconfig "github.com/nickheyer/icebath/v2/internal/transport/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const carrier = string(provider.ModeCodexResponses)

type registrant struct {
	// Registry the wire registers into, which says how long a request's prompt is cached and which routes key their cache to a slot
	registry  *transport.Registry
	config    *config.Config
	providers *provider.Registry
	models    *models.Models
	pool      transport.Pool
	// Sessions that stopped replaying encrypted reasoning after it was refused, models warned of as taking no reasoning off
	replayOff, warned sync.Map
	// Blobs of encrypted reasoning a session's endpoint and model refused, by replayKey and digest, which its requests replay no more; and
	// the sessions whose endpoint and model refused even their own blobs once, whom the next refusal stops replaying
	refused, rejected sync.Map
	// The warning about reasoning sealed to another endpoint or model was logged, which it is once
	crossWarned atomic.Bool
	rasters     rasters
}

func Register(registry *transport.Registry, cfg *config.Config, providers *provider.Registry, m *models.Models) {
	registry.Register(&registrant{registry: registry, config: cfg, providers: providers, models: m})
}

func (r *registrant) Factories() map[provider.APIMode]provider.Factory {
	return map[provider.APIMode]provider.Factory{
		provider.ModeCodexResponses: func(route provider.Route) (provider.Client, error) {
			if strings.TrimSpace(route.BaseURL) == "" {
				return nil, fmt.Errorf("%s has no address for %s. Set its Base URL in /providers.", route.Provider, route.Model)
			}
			return &client{r: r, route: route}, nil
		},
	}
}

// Closes the idle connections the wire pools after a transient transport failure of a route of the wire, so its next request dials anew
func (r *registrant) Rebuild(route provider.Route) bool {
	return route.Mode == provider.ModeCodexResponses && r.pool.Reset()
}

// Key of a session's verdicts on replayed encrypted reasoning, which hold for the endpoint and model that made them
func replayKey(session, issuer, model string) string {
	return session + "\x00" + issuer + "\x00" + model
}

// off reports whether the session no longer replays encrypted reasoning to the endpoint and model.
func (r *registrant) off(key string) bool {
	_, ok := r.replayOff.Load(key)
	return ok
}

// Whether the session's endpoint and model refused the blob of the digest
func (r *registrant) refusedBlob(key, digest string) bool {
	_, ok := r.refused.Load(key + "\x00" + digest)
	return ok
}

// SVG pictures turned into PNG by the digest of the SVG, the newest few kept, so a picture the history holds is converted once and goes
// out as the same bytes on every request
type rasters struct {
	mu    sync.Mutex
	kept  map[string][]byte
	order []string
}

// Most SVG pictures whose PNG is kept
const rastersKept = 32

func (r *registrant) raster(ctx context.Context, svg []byte) ([]byte, error) {
	key := digest(string(svg))
	r.rasters.mu.Lock()
	png, ok := r.rasters.kept[key]
	r.rasters.mu.Unlock()
	if ok {
		return png, nil
	}
	png, err := transport.Rasterize(ctx, svg)
	if err != nil {
		return nil, err
	}
	r.rasters.mu.Lock()
	defer r.rasters.mu.Unlock()
	if r.rasters.kept == nil {
		r.rasters.kept = map[string][]byte{}
	}
	if _, ok := r.rasters.kept[key]; !ok {
		r.rasters.kept[key] = png
		r.rasters.order = append(r.rasters.order, key)
		if len(r.rasters.order) > rastersKept {
			delete(r.rasters.kept, r.rasters.order[0])
			r.rasters.order = r.rasters.order[1:]
		}
	}
	return png, nil
}

type client struct {
	r     *registrant
	route provider.Route
}

func (c *client) Route() provider.Route {
	return c.route
}

// Physical retries of one call whose stream broke on its way
const physicalRetries = 1

func (c *client) Stream(ctx context.Context, request *provider.Request, fn provider.StreamFunc) (*provider.Response, error) {
	clocks := &clocks{call: time.Now()}
	recovered := map[string]bool{}
	asked := request
	known := transport.Know(ctx, c.r.models, cmp.Or(request.Config, c.r.config), c.route, cmp.Or(request.Model, c.route.Model))
	delivered := false
	watched := func(event provider.StreamEvent) error {
		delivered = delivered || event.Delivers()
		if fn == nil {
			return nil
		}
		return fn(event)
	}
	// Digests of the replayed blobs the ladder cut from this call's requests after the provider refused them
	cut := map[string]bool{}
	for {
		p, err := c.prepare(ctx, asked, known)
		if err != nil {
			return nil, err
		}
		w := c.watchdogs(ctx, p)
		response, err := c.attempts(ctx, p, w, clocks, watched)
		if err == nil || ctx.Err() != nil {
			if response != nil && recovered["flex"] {
				response.Refused = "flex"
			}
			if err == nil && response != nil {
				known.Answered(response.Usage)
				response.Dropped = dropped(cut, p.withheld)
			}
			return response, err
		}
		failure, ok := errors.AsType[*provider.APIError](err)
		// The flex tier with no room for the request now: what the refusal asks waited out once, within a minute, then the request goes at
		// the usual tier, its answer saying so in Refused, so the caller stops asking for flex a while
		if ok && p.flex && noRoom(failure) {
			if wait := failure.RetryAfter; !recovered["flex_wait"] && wait > 0 && wait <= flexWait {
				recovered["flex_wait"] = true
				transport.Say(fn, provider.EventWait, fmt.Sprintf("The flex tier has no room for %s now, so the request waits %s for it.",
					p.model, span(wait)))
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-time.After(wait):
				}
				transport.Say(fn, provider.EventWait, "")
				continue
			}
			recovered["flex"] = true
			asked = usual(request, known.Facts)
			transport.Say(fn, provider.EventStatus, fmt.Sprintf("The flex tier has no room for %s now, so this request goes at the usual "+
				"tier and costs what it does.", p.model))
			log.Warn().Str("model", p.model).Msg("The flex tier had no room; the request goes at the usual tier")
			continue
		}
		// A platform that does not serve the model at the flex tier refuses it and never falls back by itself, as Microsoft Foundry answers
		// "HTTP 400 invalid_request_error" for a model not on its flex list: the request goes at the usual tier
		if ok && p.flex && !recovered["flex"] && failure.StatusCode == http.StatusBadRequest && flexRefused(failure) {
			recovered["flex"] = true
			asked = usual(request, known.Facts)
			known.Refuse(provider.TierRefusal("flex"), provider.RemedyDrop)
			transport.Say(fn, provider.EventStatus, fmt.Sprintf("The provider does not serve %s at the flex tier, so this request goes at the "+
				"usual tier and costs what it does.", p.model))
			log.Warn().Str("model", p.model).Msg("The flex tier was refused for the model; the request goes at the usual tier")
			continue
		}
		if !ok {
			return nil, err
		}
		shaped := failure.StatusCode == 0 || failure.StatusCode == http.StatusBadRequest
		switch {
		case shaped && failure.Reason == provider.ReasonEncrypted && c.recoverReplay(fn, asked, p, recovered, cut):
		// The Codex backend answers a replayed blob it can no longer read as an expired sign-in: the blobs go before any credential is renewed
		case expiredReplay(failure) && len(p.replayed) > 0 && c.recoverReplay(fn, asked, p, recovered, cut):
		case shaped && !delivered && known.Taught(err, p.body, allTurns):
			transport.Say(fn, provider.EventStatus, "The provider turned down part of the request, so it is sent again with that part changed.")
		default:
			return nil, err
		}
	}
}

// Digests of the replayed blobs the session's stored messages drop after this call: those the ladder cut and those its requests left out
// because the endpoint and model refused them before, sorted. nil when there are none
func dropped(cut, withheld map[string]bool) []string {
	all := maps.Clone(cut)
	maps.Copy(all, withheld)
	if len(all) == 0 {
		return nil
	}
	return slices.Sorted(maps.Keys(all))
}

// Whether a refusal is a 401 whose error names token_expired, as the Codex backend answers a replayed encrypted reasoning item it can no
// longer read: the code of the body's error object, otherwise its type, otherwise its error, the first that is given
func expiredReplay(failure *provider.APIError) bool {
	if failure.StatusCode != http.StatusUnauthorized {
		return false
	}
	payload := failure.Body
	if inner, ok := payload["error"].(map[string]any); ok {
		payload = inner
	}
	for _, field := range []string{"code", "type", "error"} {
		if value := payload[field]; truthy(value) {
			text, ok := value.(string)
			return ok && strings.EqualFold(strings.TrimSpace(text), "token_expired")
		}
	}
	return false
}

// The ladder a refusal of replayed encrypted reasoning climbs, one rung for each refusal, the request then sent again: first the blobs it
// replayed with no exact stamp of this endpoint and model are dropped; when there were none, every blob it replayed is, replay kept on for
// the blobs made from then on; a refusal after that stops replay for the session's endpoint and model and drops the blobs it replayed. Each
// blob dropped goes into cut, so the stored messages lose it too. False when no rung applies
func (c *client) recoverReplay(fn provider.StreamFunc, request *provider.Request, p *prepared, recovered, cut map[string]bool) bool {
	key := replayKey(request.SessionID, p.issuer, p.model)
	if c.r.off(key) {
		return false
	}
	refuse := func(sum string) {
		c.r.refused.Store(key+"\x00"+sum, true)
		cut[sum] = true
	}
	dropped := 0
	for sum := range stripUnverified(request.Messages, p.issuer, p.model) {
		if p.replayed[sum] {
			refuse(sum)
			dropped++
		}
	}
	_, rejected := c.r.rejected.Load(key)
	status := ""
	switch {
	case dropped > 0:
		log.Warn().Str("model", p.model).Int("items", dropped).Msg("The provider refused replayed encrypted reasoning, so the items not " +
			"stamped by this endpoint and model are dropped and the request is sent again")
		status = fmt.Sprintf("The provider refused saved reasoning that another provider or model made, so the request is sent again "+
			"without %s of it.", strs.Count(dropped, "item"))
	case len(p.replayed) > 0 && !rejected:
		for sum := range p.replayed {
			refuse(sum)
		}
		c.r.rejected.Store(key, true)
		recovered["replay_strip"] = true
		log.Warn().Str("model", p.model).Int("items", len(p.replayed)).Msg("The provider refused the session's own encrypted reasoning, so " +
			"every item replayed is dropped and the request is sent again with replay kept on")
		status = fmt.Sprintf("The provider refused the saved reasoning, so the request is sent again without %s of it.",
			strs.Count(len(p.replayed), "item"))
	case len(p.replayed) > 0 || recovered["replay_strip"]:
		for sum := range p.replayed {
			refuse(sum)
		}
		c.r.replayOff.Store(key, true)
		log.Warn().Str("model", p.model).Int("items", len(p.replayed)).Msg("The provider refused encrypted reasoning again after the " +
			"session's items were dropped, so the session no longer replays it")
		status = fmt.Sprintf("The provider refused saved reasoning again, so %s no longer gets it back in this session and the request is "+
			"sent again without it.", p.model)
	default:
		return false
	}
	transport.Say(fn, provider.EventStatus, status)
	return true
}

// allTurns reads a refusal of every turn's reasoning, which the request then goes without.
func allTurns(failure *provider.APIError, sent map[string]any, _ provider.Facts) []transport.Lesson {
	reasoning, _ := sent[provider.FieldReasoning].(map[string]any)
	text := strings.ToLower(failure.Message + " " + fmt.Sprint(failure.Err))
	if reasoning["context"] == nil || !strings.Contains(text, "reasoning.context") && !strings.Contains(text, "all_turns") {
		return nil
	}
	return []transport.Lesson{{Field: fieldTurns, Remedy: provider.RemedyDrop}}
}

// Longest a request of the flex tier is waited on, as OpenAI's flex guide sets its client's timeout, and the longest wait a refusal of it
// for want of room is followed for before the request goes at the usual tier
const (
	flexBound = 15 * time.Minute
	flexWait  = time.Minute
)

// Whether a refusal says the flex tier has no room for the request now: OpenAI's "429 Resource Unavailable", which is not charged
func noRoom(failure *provider.APIError) bool {
	text := strings.ToLower(failure.Code + " " + failure.Type + " " + failure.Message)
	return failure.StatusCode == http.StatusTooManyRequests &&
		(strings.Contains(text, "resource unavailable") || strings.Contains(text, "resource_unavailable"))
}

// Whether a 400 refuses the flex tier itself rather than something else of the request: its words name the service tier or flex
func flexRefused(failure *provider.APIError) bool {
	text := strings.ToLower(failure.Code + " " + failure.Type + " " + failure.Message + " " + fmt.Sprint(failure.Err))
	return strings.Contains(text, "service_tier") || strings.Contains(text, "flex")
}

// The request as it goes again at the usual tier, once the flex tier had no room for it or was refused for the model
func usual(request *provider.Request, facts provider.Facts) *provider.Request {
	copied := *request
	copied.Extra = facts.WithoutTier(request.Extra)
	return &copied
}

// Physical attempts of one call: a stream that broke on its way before any event asked once more, its oversized tool outputs saved to
// files first
func (c *client) attempts(ctx context.Context, p *prepared, w watchdogs, clocks *clocks, fn provider.StreamFunc) (*provider.Response, error) {
	for attempt := 0; ; attempt++ {
		response, events, err := c.once(ctx, p, w, attempt, clocks, fn)
		if err == nil {
			return response, nil
		}
		if ctx.Err() != nil {
			return nil, interrupted(ctx, clocks, err)
		}
		if attempt >= physicalRetries || !broken(err) {
			return nil, c.classify(ctx, p, err)
		}
		log.Debug().Msgf("Codex Responses stream transport failed (attempt %d/%d); retrying. model=%s error=%v", attempt+1,
			physicalRetries+1, p.model, err)
		if events == 0 {
			spill(p, attempt+1)
		}
	}
}

// Error of a call the caller cancelled: a wait on its first event long enough to count toward the session's stalls, otherwise the attempt's
// own. A cancel once the reply began stays neutral
func interrupted(ctx context.Context, clocks *clocks, err error) error {
	waited := time.Since(clocks.call)
	if !clocks.event.IsZero() || waited < transport.InterruptedStall {
		return err
	}
	log.Warn().Msgf("Interrupted provider wait counted as stale after %.0fs with no output.", waited.Seconds())
	return &transport.WaitedError{Waited: waited, Err: ctx.Err()}
}

// Attempt the watch over the call cut short, which no physical retry asks again: the retry loops of the caller reconnect
type killed struct{ err error }

func (e *killed) Error() string { return e.err.Error() }

func (e *killed) Unwrap() error { return e.err }

// Whether an attempt broke on its way rather than on the provider's answer, the watch over it or the consumer of its events
func broken(err error) bool {
	if _, ok := errors.AsType[*killed](err); ok {
		return false
	}
	if _, ok := errors.AsType[*stopped](err); ok {
		return false
	}
	if _, ok := errors.AsType[*provider.APIError](err); ok {
		return false
	}
	if _, ok := errors.AsType[*eventError](err); ok {
		return false
	}
	if _, ok := errors.AsType[*transport.StreamError](err); ok {
		return false
	}
	_, network := errors.AsType[net.Error](err)
	_, timed := errors.AsType[*transport.TimeoutError](err)
	return network || timed || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE)
}

// Error of a failed attempt as its caller reads it
func (c *client) classify(ctx context.Context, p *prepared, err error) error {
	if _, ok := errors.AsType[*provider.APIError](err); ok {
		return err
	}
	if stop, ok := errors.AsType[*stopped](err); ok {
		return stop.err
	}
	if cut, ok := errors.AsType[*killed](err); ok {
		return p.refused.Transport(ctx, cut.err)
	}
	if event, ok := errors.AsType[*eventError](err); ok {
		failure := p.refused.Stream(&transport.StreamError{Body: event.body(), Text: event.message})
		if failure.Message == "" {
			failure.Message = event.message
		}
		return failure
	}
	if stream, ok := errors.AsType[*transport.StreamError](err); ok {
		return p.refused.Stream(stream)
	}
	return p.refused.Transport(ctx, transport.Timed(err, transport.PhaseConnect))
}

// Saves the oversized tool outputs of the request's input to files, for a stream that broke before any event when its input is past the
// budget of one turn
func spill(p *prepared, attempt int) {
	items, _ := p.body["input"].([]any)
	raw, _ := json.Marshal(items)
	budget := tools.BudgetFor(p.cfg, 0)
	if len(raw) <= budget.Turn {
		return
	}
	env := &tools.Env{Config: p.cfg}
	spilled := 0
	out := make([]any, len(items))
	for i, item := range items {
		out[i] = item
		entry, ok := item.(map[string]any)
		output, isText := entry["output"].(string)
		if !ok || entry["type"] != "function_call_output" || !isText {
			continue
		}
		id, _ := entry["call_id"].(string)
		if replaced := tools.Spill(env, output, "codex_zero_event_retry", strs.Filled(id, "call"), budget.Result, budget.Preview); replaced != output {
			copied := map[string]any{}
			for k, v := range entry {
				copied[k] = v
			}
			copied["output"] = replaced
			out[i] = copied
			spilled++
		}
	}
	if spilled == 0 {
		log.Warn().Msgf("Codex zero-event retry (attempt %d/%d): no prunable tool output; resending payload unchanged "+
			"(serialized_input_bytes=%d, model=%s)", attempt, physicalRetries+1, len(raw), p.model)
		return
	}
	after, _ := json.Marshal(out)
	log.Warn().Msgf("Codex zero-event retry (attempt %d/%d): spilled %s before reconnect, serialized_input_bytes=%d -> %d (model=%s)",
		attempt, physicalRetries+1, strs.Count(spilled, "oversized tool output"), len(raw), len(after), p.model)
	p.body["input"] = out
}

// Clocks of one call across its physical attempts
type clocks struct {
	call, attempt, event, progress, retry time.Time
}

// Thresholds of the watch over one call: its whole call silence limit, the first event, the first progress and the silence between events
type watchdogs struct {
	stale time.Duration
	// Setting that gave the stale limit, with where it is, empty for the request kind's own under Connections
	setting             string
	firstEvent          time.Duration
	firstEventOn        bool
	idle                time.Duration
	idleOn              bool
	afterProgress       bool
	progress            time.Duration
	tokens              int
	local, codexWatched bool
}

// First progress grace of a large request to the Codex backend
const firstProgress = 300 * time.Second

// Least silence limit of a request to the Codex backend by the size of its context
func codexFloor(tokens int) time.Duration {
	switch {
	case tokens > 100_000:
		return 1200 * time.Second
	case tokens > 50_000:
		return 900 * time.Second
	case tokens > 10_000:
		return 600 * time.Second
	}
	return 0
}

// Whether a setting was given in the file or the environment rather than left at its default
func set(cfg *config.Config, key string) bool {
	_, setting, ok := cfg.Setting(key)
	if !ok {
		return false
	}
	source, _ := cfg.Source(setting)
	return source != config.FromDefault
}

func (c *client) watchdogs(ctx context.Context, p *prepared) watchdogs {
	cfg := p.cfg
	effort := p.call.Ask.Requested()
	w := watchdogs{tokens: p.tokens, local: c.route.Local || models.Local(c.route.BaseURL), codexWatched: p.codex}
	quiet := p.limits.Quiet(ctx, effort, p.hops)
	w.stale, w.setting = quiet.Stale, quiet.Setting
	effortFloor := transport.EffortFloor(effort)
	floor := time.Duration(0)
	if !w.local {
		floor = codexFloor(p.tokens)
		if floor > 0 && w.stale < floor {
			w.stale = floor
		}
		if hard := cfg.GetDuration(codexconfig.HardTimeout); hard > 0 && w.stale > hard {
			w.stale, w.setting = hard, "Idle timeout cap in /settings under Connections › OpenAI responses API"
		}
	}
	idle := 12 * time.Second
	switch {
	case p.tokens > 100_000:
		idle = 180 * time.Second
	case p.tokens > 50_000:
		idle = 120 * time.Second
	case p.tokens > 10_000:
		idle = 60 * time.Second
	}
	idle = max(idle, effortFloor)
	explicit := set(cfg, codexconfig.FirstEventTimeout)
	w.firstEvent = cfg.GetDuration(codexconfig.FirstEventTimeout)
	w.firstEventOn = w.firstEvent > 0
	switch {
	case !w.firstEventOn:
	case !w.local:
		above := cast.ToFloat64(cfg.Get(codexconfig.FirstEventLargeAbove))
		if !cfg.GetBool(codexconfig.FirstEventStrict) && above > 0 && float64(p.tokens) >= above && w.firstEvent < idle {
			log.Info().Msgf("Scaling codex-responses no-event TTFB watchdog from %.0fs to %.0fs for large request (context=~%s tokens >= "+
				"%.0f). Set %s to keep the smaller cutoff.", w.firstEvent.Seconds(), idle.Seconds(), strs.Thousands(p.tokens), above,
				codexconfig.FirstEventStrict)
			w.firstEvent = idle
		}
		if limit := cfg.GetDuration(codexconfig.FirstEventMax); limit > 0 && w.firstEvent > limit {
			log.Info().Msgf("Capping codex-responses no-event TTFB timeout from %.0fs to %.0fs (context=~%s tokens) per %s.",
				w.firstEvent.Seconds(), limit.Seconds(), strs.Thousands(p.tokens), codexconfig.FirstEventMax)
			w.firstEvent = limit
		}
	case !explicit:
		if ceiling := cfg.GetDuration(transportconfig.LocalStaleTimeout); ceiling > w.firstEvent {
			log.Info().Msgf("Local provider detected (%s) — no-event TTFB watchdog raised from %.0fs to %.0fs (%s); set %s for an "+
				"explicit cutoff.", c.route.BaseURL, w.firstEvent.Seconds(), ceiling.Seconds(), transportconfig.LocalStaleTimeout,
				codexconfig.FirstEventTimeout)
			w.firstEvent = ceiling
		}
	}
	observed := p.knowledge.Floor()
	if w.firstEventOn && !explicit {
		w.firstEvent = max(w.firstEvent, effortFloor, observed.FirstEvent)
	}
	// The flex tier answers later than the usual one, and OpenAI's flex guide gives its client a timeout of 15 minutes: a request of it is
	// waited on that long, unless the user's own settings bound it closer
	if p.flex && !w.local {
		if hard := cfg.GetDuration(codexconfig.HardTimeout); w.stale > 0 && (hard <= 0 || hard >= flexBound) {
			w.stale = max(w.stale, flexBound)
		}
		if w.firstEventOn && !explicit {
			w.firstEvent = max(w.firstEvent, flexBound)
		}
	}
	// An empty Silence limit picks the limit from the request, and a 0 sets no limit
	idleSet := cfg.Present(codexconfig.EventTimeout)
	w.idle = max(idle, observed.Silence)
	if idleSet {
		w.idle = cfg.GetDuration(codexconfig.EventTimeout)
	}
	w.idleOn = w.idle > 0
	if p.codex && floor > 0 && !idleSet {
		w.afterProgress, w.progress = true, firstProgress
	}
	return w
}

// Error the consumer of the stream's events returned, which ends the stream as it is
type stopped struct{ err error }

func (e *stopped) Error() string { return e.err.Error() }

func (e *stopped) Unwrap() error { return e.err }

func emit(fn provider.StreamFunc, kind provider.EventKind, text string) error {
	if fn == nil {
		return nil
	}
	if err := fn(provider.StreamEvent{Kind: kind, Text: text}); err != nil {
		return &stopped{err}
	}
	return nil
}

// Tells the consumer that an answer of the provider arrived, with its headers, before its status is judged
func opens(fn provider.StreamFunc, header http.Header) error {
	if fn == nil {
		return nil
	}
	if err := fn(provider.StreamEvent{Kind: provider.EventOpened, Header: header}); err != nil {
		return &stopped{err}
	}
	return nil
}

// Request of one attempt, signed when the route signs, with the body as it goes on the wire and as plain JSON. The wire body is compressed
// for the official Codex backend, unless plain asks for the JSON as it is
func (c *client) request(ctx context.Context, p *prepared, plain bool) (*http.Request, []byte, []byte, error) {
	streamed := maps.Clone(p.body)
	streamed["stream"] = true
	payload, err := json.Marshal(streamed)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("The request to the provider could not be built: %w", err)
	}
	body := payload
	header := p.header.Clone()
	if !plain && p.compress && header.Get("Content-Encoding") == "" {
		if encoder, err := zstd.NewWriter(nil); err == nil {
			body = encoder.EncodeAll(payload, make([]byte, 0, len(payload)))
			encoder.Close()
			header.Set("Content-Encoding", "zstd")
		}
	}
	call, err := http.NewRequestWithContext(ctx, http.MethodPost, p.url, bytes.NewReader(body))
	if err != nil {
		return nil, nil, nil, err
	}
	call.Header = header
	if c.route.Sign != nil {
		if err := c.route.Sign(call, body); err != nil {
			return nil, nil, nil, fmt.Errorf("The request to %s could not be signed: %w", c.route.Provider, err)
		}
	}
	return call, body, payload, nil
}

// Whether an answer's body is exactly {"detail": "Bad Request"}, which the Codex backend gives a compressed body it could not read
func bareBadRequest(data []byte) bool {
	var answer map[string]any
	if json.Unmarshal(data, &answer) != nil || len(answer) != 1 {
		return false
	}
	detail, ok := answer["detail"].(string)
	return ok && detail == "Bad Request"
}

// Sends an attempt's request, as the wire body. A compressed body the Codex backend answers with a bare 400 goes once more as plain JSON,
// the headers of that first answer handed back for the opened event they make
func (c *client) send(ctx context.Context, p *prepared, via *http.Client, call *http.Request, wire, plain []byte) (*http.Response,
	http.Header, error) {
	response, err := transport.Send(via, transport.Pin(call, p.call, p.spec, p.hosted), wire, true)
	if err != nil || response.StatusCode != http.StatusBadRequest || bytes.Equal(wire, plain) {
		return response, nil, err
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, transport.ErrorBodyLimit))
	response.Body.Close()
	if err != nil {
		return nil, response.Header, err
	}
	if !bareBadRequest(data) {
		return transport.Replaced(response, data), nil, nil
	}
	log.Warn().Int("bytes", len(plain)).Msg("Codex answered a compressed request body with a bare 400, so it is sent once more as plain JSON")
	again, resent, _, err := c.request(ctx, p, true)
	if err != nil {
		return nil, response.Header, err
	}
	answer, err := transport.Send(via, transport.Pin(again, p.call, p.spec, p.hosted), resent, true)
	return answer, response.Header, err
}

type frame struct {
	frame *transport.Frame
	err   error
}

// One physical attempt under the watch: the reply, the events it parsed, and the error that ended it
func (c *client) once(ctx context.Context, p *prepared, w watchdogs, attempt int, clocks *clocks, fn provider.StreamFunc) (*provider.Response, int,
	error) {
	timeouts := p.limits.Stream(ctx)
	attemptCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	if timeouts.Configured {
		var stop context.CancelFunc
		attemptCtx, stop = context.WithTimeout(attemptCtx, timeouts.Request)
		defer stop()
	}
	start := time.Now()
	if attempt == 0 || w.afterProgress {
		clocks.attempt, clocks.event, clocks.progress = start, time.Time{}, time.Time{}
	}
	if attempt > 0 && w.afterProgress {
		clocks.retry = start
		log.Info().Msgf("Codex physical stream retry at %.3f (attempt=%d/%d, model=%s)", float64(start.UnixNano())/1e9, attempt+1,
			physicalRetries+1, p.model)
	}
	call, wire, plain, err := c.request(attemptCtx, p, false)
	if err != nil {
		return nil, 0, err
	}
	// Only the send holds the plain JSON, so a long stream keeps no second copy of the body once the answer arrived
	size := len(plain)
	_ = emit(fn, provider.EventActivity, "waiting for the provider to answer")
	type opened struct {
		response *http.Response
		// Headers of an answer the request was sent again after, which an opened event tells first
		first http.Header
		err   error
	}
	result := make(chan opened, 1)
	go func() {
		response, first, err := c.send(attemptCtx, p, c.r.pool.Client(p.settings, timeouts.Connect, false), call, wire, plain)
		result <- opened{response, first, err}
	}()
	// An answer that arrives after the attempt ended has its body closed once it does
	taken := false
	defer func() {
		if !taken {
			go func() {
				if o := <-result; o.response != nil {
					o.response.Body.Close()
				}
			}()
		}
	}()
	frames := make(chan frame, 32)
	var response *http.Response
	// When the first event came and the longest silence between two events, which a reply that ends well tells the model's pace with
	var firstAt time.Time
	var gap time.Duration
	paced := func() {
		if !firstAt.IsZero() {
			p.knowledge.Observe(firstAt.Sub(start), gap)
		}
	}
	kill := func(status string, cut error) error {
		_ = emit(fn, provider.EventStatus, status)
		cancel()
		return &killed{&transport.TimeoutError{Phase: transport.PhaseRead, Err: cut}}
	}
	a := newAssembler(p.model)
	a.text = func(text string) error { return emit(fn, provider.EventTextDelta, text) }
	a.reasoning = func(text string) error { return emit(fn, provider.EventReasoningDelta, text) }
	a.toolStart = func(name string) error {
		if original, ok := p.aliases[name]; ok {
			name = original
		}
		return emit(fn, provider.EventToolStart, name)
	}
	ticker := time.NewTicker(300 * time.Millisecond)
	defer ticker.Stop()
	events := 0
	notice := &waiting{}
	for {
		select {
		case <-ctx.Done():
			return nil, events, ctx.Err()
		case <-attemptCtx.Done():
			if ctx.Err() == nil && errors.Is(attemptCtx.Err(), context.DeadlineExceeded) {
				return nil, events, &killed{&transport.TimeoutError{Phase: transport.PhaseRead, Err: fmt.Errorf("The request took longer than its time limit of %s.", span(timeouts.Request))}}
			}
			return nil, events, attemptCtx.Err()
		case o := <-result:
			taken = true
			if o.first != nil {
				if err := opens(fn, o.first); err != nil {
					if o.response != nil {
						o.response.Body.Close()
					}
					return nil, 0, err
				}
			}
			if o.err != nil {
				return nil, 0, &transport.SentError{URL: p.url, Bytes: size, Err: transport.Timed(o.err, transport.PhaseConnect)}
			}
			response = o.response
			defer response.Body.Close()
			if err := opens(fn, response.Header); err != nil {
				return nil, 0, err
			}
			if response.StatusCode < 200 || response.StatusCode >= 300 {
				data, _ := io.ReadAll(io.LimitReader(response.Body, transport.ErrorBodyLimit))
				return nil, 0, p.refused.HTTP(response.StatusCode, data, response.Header)
			}
			kind := strings.ToLower(response.Header.Get("Content-Type"))
			if strings.Contains(kind, "application/json") && !strings.Contains(kind, "event-stream") {
				data, err := io.ReadAll(response.Body)
				if err != nil {
					return nil, 0, err
				}
				reply, _, err := c.answer(p, response, data)
				if err == nil {
					err = transport.Replay(reply, fn)
				}
				return reply, 1, err
			}
			go read(transport.NewEvents(response.Body), frames, attemptCtx)
		case now := <-ticker.C:
			if err := notice.poll(now, clocks, w, p, fn, attempt); err != nil {
				return nil, events, err
			}
			elapsed, attemptElapsed := now.Sub(clocks.call), now.Sub(clocks.attempt)
			switch {
			case w.firstEventOn && clocks.event.IsZero() && attemptElapsed > w.firstEvent:
				log.Warn().Msgf("Codex stream did not produce a parsed stream event within TTFB cutoff (%.0fs > %.0fs, model=%s). Backend "+
					"accepted the connection but did not send any stream events. Killing connection so the retry loop can reconnect.",
					attemptElapsed.Seconds(), w.firstEvent.Seconds(), p.model)
				p.knowledge.Observe(attemptElapsed, 0)
				return nil, events, kill(fmt.Sprintf("%s sent nothing in its first %s. Connecting again. %s", p.model, span(attemptElapsed),
					transport.SilentHint), &transport.CutError{Text: fmt.Sprintf("%s sent nothing in its first %s, past the first output wait of %s. "+
					"Raise First response timeout in /settings under Connections › OpenAI responses API if it needs longer.", p.model,
					span(attemptElapsed), span(w.firstEvent)), Unanswered: true})
			case w.progress > 0 && !clocks.event.IsZero() && clocks.progress.IsZero() && attemptElapsed > w.progress:
				log.Warn().Msgf("Codex stream produced lifecycle events but no substantive model progress for %.0fs (threshold %.0fs, "+
					"model=%s, context=~%s tokens). Reconnecting.", attemptElapsed.Seconds(), w.progress.Seconds(), p.model,
					strs.Thousands(w.tokens))
				return nil, events, kill(fmt.Sprintf("The reply from %s opened but made no progress for %s. Connecting again.", p.model,
					span(attemptElapsed)), &transport.CutError{Text: fmt.Sprintf("The reply from %s made no progress for %s, past the limit of %s.",
					p.model, span(attemptElapsed), span(w.progress))})
			case w.idleOn && !clocks.event.IsZero() && (!w.afterProgress || !clocks.progress.IsZero()) && now.Sub(clocks.event) > w.idle:
				idle := now.Sub(clocks.event)
				point := "it began"
				if w.afterProgress {
					point = "the model began writing"
				}
				log.Warn().Msgf("Codex stream did not produce any SSE events for %.0fs after %s (threshold %.0fs, model=%s, context=~%s tokens). "+
					"Killing connection so the retry loop can reconnect.", idle.Seconds(), point, w.idle.Seconds(), p.model,
					strs.Thousands(w.tokens))
				p.knowledge.Observe(0, idle)
				return nil, events, kill(fmt.Sprintf("The reply from %s went quiet for %s after %s. Connecting again.", p.model, span(idle), point),
					&transport.CutError{Text: fmt.Sprintf("The reply from %s went quiet for %s after %s, past the silence limit of %s. Raise Idle "+
						"timeout in /settings under Connections › OpenAI responses API if it needs longer.", p.model, span(idle), point, span(w.idle))})
			case w.stale != transport.Forever && elapsed > w.stale:
				log.Warn().Msgf("Non-streaming API call stale for %.0fs (threshold %.0fs), %s. model=%s context=~%s tokens. Killing "+
					"connection.", elapsed.Seconds(), w.stale.Seconds(), strs.Count(events, "event"), p.model, strs.Thousands(w.tokens))
				// The limit holds the whole call, so it can cut a reply whose events came: only one that sent none is unanswered
				stall := &transport.StallError{Silence: elapsed, Model: p.model, Limit: w.stale, Unanswered: events == 0, Setting: w.setting}
				status := fmt.Sprintf("%s was still answering after %s, past the limit for a whole reply. The request is stopped.", p.model,
					span(elapsed))
				if stall.Unanswered {
					p.knowledge.Observe(attemptElapsed, 0)
					status = fmt.Sprintf("%s sent nothing for %s. The request is stopped. %s", p.model, span(elapsed), transport.SilentHint)
				} else {
					p.knowledge.Observe(0, now.Sub(clocks.event))
				}
				return nil, events, kill(status, stall)
			}
		case f := <-frames:
			if f.err != nil {
				if !errors.Is(f.err, io.EOF) {
					return nil, events, f.err
				}
				if !a.terminal && a.short() {
					return nil, events, p.refused.Closed()
				}
				reply, err := c.finish(p, a.result(), response.Header)
				if err == nil {
					paced()
				}
				return reply, events, err
			}
			// A frame without data is no event, such as the comment line a backend sends to keep a quiet stream open, so it is passed over
			data := strings.TrimSpace(f.frame.Data)
			if data == "" || data == "[DONE]" {
				continue
			}
			var event map[string]any
			if json.Unmarshal([]byte(data), &event) != nil || event == nil {
				return nil, events, transport.FrameError(data, response.Header)
			}
			if _, ok := event["type"]; !ok && f.frame.Event != "" {
				event["type"] = f.frame.Event
			}
			now := time.Now()
			if clocks.event.IsZero() {
				log.Info().Msgf("Codex stream first parsed event at %.3f (attempt=%d/%d, model=%s)", float64(now.UnixNano())/1e9, attempt+1,
					physicalRetries+1, p.model)
			}
			if firstAt.IsZero() {
				firstAt = now
			} else {
				gap = max(gap, now.Sub(clocks.event))
			}
			clocks.event = now
			events++
			if progress(event) {
				if clocks.progress.IsZero() {
					log.Info().Msgf("Codex stream first substantive progress at %.3f (attempt=%d/%d, model=%s)",
						float64(now.UnixNano())/1e9, attempt+1, physicalRetries+1, p.model)
				}
				clocks.progress = now
				if w.afterProgress {
					clocks.retry = time.Time{}
				}
			}
			_ = emit(fn, provider.EventActivity, "receiving the reply")
			done, err := a.feed(event)
			if err != nil {
				return nil, events, err
			}
			if done {
				drain(frames, p, c.r.config)
				cancel()
				assembled := a.result()
				if state, _ := assembled["status"].(string); state == "incomplete" || state == "failed" || state == "cancelled" {
					log.Warn().Msgf("Codex Responses stream terminal status=%s (incomplete_details=%v, error=%v, streamed_chars=%d).",
						state, assembled["incomplete_details"], assembled["error"], len(fmt.Sprint(assembled["output_text"])))
				}
				reply, err := c.finish(p, assembled, response.Header)
				if err == nil {
					paced()
				}
				return reply, events, err
			}
		}
	}
}

// answer reads a Responses object the provider sent whole, and the object as it decoded: a body that is no JSON, the error the object
// carries, or its reply. A Responses object that failed or was cancelled carries its error too, which finish reads with its state
func (c *client) answer(p *prepared, response *http.Response, data []byte) (*provider.Response, map[string]any, error) {
	var whole map[string]any
	if json.Unmarshal(data, &whole) != nil {
		return nil, nil, transport.FrameError(string(data), response.Header)
	}
	failed := softFailure(whole, lower(whole["status"])) != nil
	if object, ok := whole["error"].(map[string]any); !failed && (ok && len(object) > 0 || whole["error"] != nil && !ok) {
		return nil, whole, p.refused.HTTP(response.StatusCode, data, response.Header)
	}
	reply, err := c.finish(p, whole, response.Header)
	return reply, whole, err
}

// Reads a stream's frames until it ends or the attempt is cut
func read(events *transport.Events, frames chan<- frame, ctx context.Context) {
	for {
		f, err := events.Next()
		select {
		case frames <- frame{f, err}:
		case <-ctx.Done():
			return
		}
		if err != nil {
			return
		}
	}
}

// Waits for a stream that gave its final answer to close, as long as transports.stream_drain_timeout allows, so a relay that holds it open
// can't wedge the turn
func drain(frames <-chan frame, p *prepared, fallback *config.Config) {
	cfg := p.cfg
	if cfg == nil {
		cfg = fallback
	}
	budget := cfg.GetDuration(transportconfig.StreamDrainTimeout)
	if budget <= 0 {
		return
	}
	timer := time.NewTimer(budget)
	defer timer.Stop()
	for {
		select {
		case f := <-frames:
			if f.err != nil {
				return
			}
		case <-timer.C:
			log.Warn().Msgf("Codex Responses stream remained open %.1fs after a terminal response (%s); shut down its socket. model=%s",
				budget.Seconds(), transportconfig.StreamDrainTimeout, p.model)
			return
		}
	}
}

// What the user was last shown of a silent call
type waiting struct {
	beat         time.Time
	phase, label string
	labelled     bool
	near, shown  bool
}

// Liveness and wait lines of a silent call: a heartbeat every thirty seconds, a line naming what it waits on after a minute, cleared once
// the model makes progress
func (n *waiting) poll(now time.Time, clocks *clocks, w watchdogs, p *prepared, fn provider.StreamFunc, attempt int) error {
	last := clocks.attempt
	if !clocks.event.IsZero() {
		last = clocks.event
	}
	if n.shown && !clocks.progress.IsZero() && clocks.progress.After(n.beat) {
		n.shown = false
		if err := emit(fn, provider.EventWait, ""); err != nil {
			return err
		}
	}
	if !n.beat.IsZero() && now.Sub(n.beat) < 30*time.Second {
		return nil
	}
	n.beat = now
	silence := now.Sub(last)
	if silence < time.Minute {
		return emit(fn, provider.EventActivity, fmt.Sprintf("waiting for the provider to answer, %s so far", span(silence)))
	}
	phase := "post_event"
	switch {
	case clocks.event.IsZero() && attempt > 0:
		phase = "reconnect"
	case clocks.event.IsZero():
		phase = "first_event"
	case clocks.progress.IsZero():
		phase = "pre_progress"
	}
	var deadline *transport.Deadline
	if w.stale != transport.Forever {
		deadline = &transport.Deadline{Label: "wall-clock stale", Remaining: w.stale - now.Sub(clocks.call)}
	}
	near := deadline != nil && deadline.Remaining <= 15*time.Second
	label := ""
	if deadline != nil {
		label = deadline.Label
	}
	if n.phase == phase && n.labelled == (deadline != nil) && n.label == label && !(near && !n.near) {
		return emit(fn, provider.EventActivity, fmt.Sprintf("waiting for the provider to answer, %s so far", span(silence)))
	}
	n.phase, n.label, n.labelled, n.shown = phase, label, deadline != nil, true
	n.near = n.near || near
	return emit(fn, provider.EventWait, transport.WaitText(p.model, silence, phase, deadline))
}

// Reply of a Responses object, its tool calls sent on as they end when nothing streamed them
func (c *client) finish(p *prepared, response map[string]any, header http.Header) (*provider.Response, error) {
	r, err := normalize(p, response, p.issuer, p.model, p.recovering)
	if soft, ok := errors.AsType[*softFailed](err); ok {
		return nil, soft.classified(p.refused)
	}
	if err != nil {
		return nil, p.refused.Empty(err.Error(), err)
	}
	reply := &provider.Response{Message: r.message(), FinishReason: r.finish, Header: header, Exhausted: r.exhausted}
	identified(p, reply, response, header)
	return reply, nil
}

// identified gives the reply what its Responses object says of it: the model that served it, its id, who served it behind a router, the
// tokens it used, and the reasoning count its encrypted reasoning is billed at when it is replayed
func identified(p *prepared, reply *provider.Response, response map[string]any, header http.Header) {
	// A reply is read from a 2xx answer alone, so a header naming the deployment that served it names the model
	model, _ := response["model"].(string)
	reply.Model = transport.Served(header, http.StatusOK, model, slices.Concat(p.spec.ServedHeaders, p.hosted.ServedHeaders))
	reply.ID, _ = response["id"].(string)
	reply.Upstream = transport.Upstream(response)
	if usage, ok := response["usage"].(map[string]any); ok {
		reply.Usage = usageOf(usage, response["service_tier"])
		// A replay of the reply's encrypted reasoning is billed at the reasoning count the provider reports for it here
		reply.Message.ReasoningTokens = reply.Usage.Reasoning
	}
}

// Tokens of a Responses usage object, the cached and written input taken out of the input. The writes are split by the lifetime they were
// written for where the object names it, as cache_write_tokens_details does with ttl_30m_tokens and ttl_12h_tokens, and they count at least
// what that split adds up to
func usageOf(u map[string]any, tier any) *provider.Usage {
	count := func(paths ...[]string) int64 {
		for _, path := range paths {
			var v any = u
			for _, key := range path {
				m, _ := v.(map[string]any)
				v = m[key]
			}
			if n, ok := v.(float64); ok && n > 0 {
				return int64(n)
			}
		}
		return 0
	}
	input := count([]string{"input_tokens"})
	read := count([]string{"input_tokens_details", "cached_tokens"})
	write := count([]string{"input_tokens_details", "cache_write_tokens"}, []string{"input_tokens_details", "cache_creation_tokens"})
	var writes provider.Writes
	split := int64(0)
	for i, lifetime := range provider.WriteTiers {
		writes[i] = count([]string{"input_tokens_details", "cache_write_tokens_details", "ttl_" + lifetime + "_tokens"})
		split += writes[i]
	}
	write = max(write, split)
	tierName, _ := tier.(string)
	return &provider.Usage{Input: max(input-read-write, 0), CacheRead: read, CacheWrite: write, Output: count([]string{"output_tokens"}),
		Reasoning: count([]string{"output_tokens_details", "reasoning_tokens"}, []string{"completion_tokens_details", "reasoning_tokens"}),
		Tier:      strings.ToLower(tierName), Writes: writes}
}

// Length of time in words, rounded to whole seconds
func span(d time.Duration) string {
	return strs.Span(max(d.Round(time.Second), time.Second))
}
