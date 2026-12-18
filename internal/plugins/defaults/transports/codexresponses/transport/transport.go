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
	"strconv"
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
	// Registry for cache policy and slot routing.
	registry  *transport.Registry
	config    *config.Config
	providers *provider.Registry
	models    *models.Models
	pool      transport.Pool
	// Per-session replay-disabled flags and per-model warnings.
	replayOff, warned sync.Map
	// Rejected blob digests and single-rejection session markers.
	refused, rejected sync.Map
	// Guards one-time cross-issuer drop warning.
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
				return nil, fmt.Errorf("%s has no base URL configured for %s. Set its Base URL in /providers.", route.Provider, route.Model)
			}
			return &client{r: r, route: route}, nil
		},
	}
}

// Rebuild resets pooled connections after a transient transport failure on this mode.
func (r *registrant) Rebuild(route provider.Route) bool {
	return route.Mode == provider.ModeCodexResponses && r.pool.Reset()
}

// replayKey builds the cache key for encrypted reasoning replay state.
func replayKey(session, issuer, model string) string {
	return session + "\x00" + issuer + "\x00" + model
}

// off reports whether the session no longer replays encrypted reasoning to the endpoint and model.
func (r *registrant) off(key string) bool {
	_, ok := r.replayOff.Load(key)
	return ok
}

// refusedBlob reports whether digest was refused for key.
func (r *registrant) refusedBlob(key, digest string) bool {
	_, ok := r.refused.Load(key + "\x00" + digest)
	return ok
}

// rasters caches recent SVG-to-PNG conversions by content digest.
type rasters struct {
	mu    sync.Mutex
	kept  map[string][]byte
	order []string
}

// rastersKept caps the number of cached SVG rasterizations.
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

// physicalRetries is the number of transport-level reconnect attempts per call.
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
	// Digests of replayed blobs removed during error recovery in this call.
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
		// Handle flex capacity exhaustion: wait once if Retry-After is short, otherwise fall back to standard tier.
		if ok && p.flex && noRoom(failure) {
			if wait := failure.RetryAfter; !recovered["flex_wait"] && wait > 0 && wait <= flexWait {
				recovered["flex_wait"] = true
				transport.Say(fn, provider.EventWait, fmt.Sprintf("Flex tier is at capacity for %s; waiting %s before retrying.",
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
			transport.Say(fn, provider.EventStatus, fmt.Sprintf("Flex tier is at capacity for %s; retrying at standard tier (standard pricing applies).", p.model))
			log.Warn().Str("model", p.model).Msg("Flex tier unavailable; falling back to standard tier")
			continue
		}
		// Fall back to standard tier if the provider rejects flex tier for this model.
		if ok && p.flex && !recovered["flex"] && failure.StatusCode == http.StatusBadRequest && flexRefused(failure) {
			recovered["flex"] = true
			asked = usual(request, known.Facts)
			known.Refuse(provider.TierRefusal("flex"), provider.RemedyDrop)
			transport.Say(fn, provider.EventStatus, fmt.Sprintf("Provider does not support flex tier for %s; retrying at standard tier (standard pricing applies).", p.model))
			log.Warn().Str("model", p.model).Msg("Flex tier rejected for model; falling back to standard tier")
			continue
		}
		if !ok {
			return nil, err
		}
		switch {
		case shaped(failure) && failure.Reason == provider.ReasonEncrypted && c.recoverReplay(fn, asked, p, recovered, cut):
		// Codex backend returns 401 token_expired for unreadable encrypted blobs; strip blobs before refreshing credentials.
		case expiredReplay(failure) && len(p.replayed) > 0 && c.recoverReplay(fn, asked, p, recovered, cut):
		case shaped(failure) && !delivered && known.Taught(err, p.body, allTurns, customTools):
			transport.Say(fn, provider.EventStatus, "Provider rejected part of the request; retrying with updated parameters.")
		default:
			return nil, err
		}
	}
}

// shaped reports whether failure refuses the shape of the request: a 400, 404 or 422 response, or a failure without a status.
func shaped(failure *provider.APIError) bool {
	switch failure.StatusCode {
	case 0, http.StatusBadRequest, http.StatusNotFound, http.StatusUnprocessableEntity:
		return true
	}
	return false
}

// dropped returns the sorted union of cut and withheld blob digests, or nil if empty.
func dropped(cut, withheld map[string]bool) []string {
	all := maps.Clone(cut)
	maps.Copy(all, withheld)
	if len(all) == 0 {
		return nil
	}
	return slices.Sorted(maps.Keys(all))
}

// expiredReplay reports whether failure is a 401 error with code/type/error token_expired.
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

// recoverReplay steps through encrypted-reasoning fallback stages: drop unverified blobs, then drop all replayed blobs once, then disable replay for the session.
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
		log.Warn().Str("model", p.model).Int("items", dropped).Msg("Provider rejected replayed encrypted reasoning; dropping items not minted by " +
			"this endpoint/model and retrying")
		status = fmt.Sprintf("Provider rejected saved reasoning from another provider or model; retrying without %s of it.",
			strs.Count(dropped, "item"))
	case len(p.replayed) > 0 && !rejected:
		for sum := range p.replayed {
			refuse(sum)
		}
		c.r.rejected.Store(key, true)
		recovered["replay_strip"] = true
		log.Warn().Str("model", p.model).Int("items", len(p.replayed)).Msg("Provider rejected session's own encrypted reasoning; dropping " +
			"replayed items and retrying")
		status = fmt.Sprintf("Provider rejected saved reasoning; retrying without %s of it.",
			strs.Count(len(p.replayed), "item"))
	case len(p.replayed) > 0 || recovered["replay_strip"]:
		for sum := range p.replayed {
			refuse(sum)
		}
		c.r.replayOff.Store(key, true)
		log.Warn().Str("model", p.model).Int("items", len(p.replayed)).Msg("Provider rejected encrypted reasoning again; disabling replay for " +
			"this session")
		status = fmt.Sprintf("Provider rejected saved reasoning again; disabling reasoning replay for %s in this session and retrying.", p.model)
	default:
		return false
	}
	transport.Say(fn, provider.EventStatus, status)
	return true
}

// allTurns detects a rejection of reasoning.context and records a drop remedy.
func allTurns(failure *provider.APIError, sent map[string]any, _ provider.Facts) []transport.Lesson {
	reasoning, _ := sent[provider.FieldReasoning].(map[string]any)
	text := strings.ToLower(failure.Message + " " + fmt.Sprint(failure.Err))
	if reasoning["context"] == nil || !strings.Contains(text, "reasoning.context") && !strings.Contains(text, "all_turns") {
		return nil
	}
	return []transport.Lesson{{Field: fieldTurns, Remedy: provider.RemedyDrop}}
}

// Responses input item types that carry custom tool calls and their outputs.
var customItems = []string{"custom_tool_call", "custom_tool_call_output"}

// Words with which a provider refuses a value it does not accept.
var refusing = []string{"unsupported", "not supported", "does not support", "doesn't support", "unknown", "unrecognized", "unrecognised",
	"expected", "invalid", "not valid", "not allowed", "not permitted", "does not match", "doesn't match", "should be", "must be", "not one of"}

var (
	// customNamed matches custom given as a type, tag, value, variant or kind, the words custom tool, or the custom tool call item types.
	customNamed = lazyRegexp(`\b(?:type|tag|value|variant|kind)\W{0,4}custom\b|\bcustom[ _]tools?\b|custom_tool_call`)
	// customQuoted matches custom as a quoted value, including quotes escaped inside a serialized message.
	customQuoted = lazyRegexp("[`'\"]custom\\\\?[`'\"]")
	// placePath matches a dotted, bracketed or slash-separated location in error text under tools or input that starts with an array index.
	placePath = lazyRegexp(`\b(?:tools|input)(?:\[\d+\]|[./]\d+)(?:[./][a-z_]+|\[\d+\])*`)
)

// customTools detects a refusal of Responses custom tools or of replayed custom tool call items and records a drop remedy, so the retry
// declares freeform tools as functions and replays custom tool calls as function calls. The refusal must use refusing words and either
// name the custom type or locate the error at a custom tool or custom tool call item that the request sent.
func customTools(failure *provider.APIError, sent map[string]any, _ provider.Facts) []transport.Lesson {
	declared, items := customAt(sent["tools"], "custom"), customAt(sent["input"], customItems...)
	if len(declared) == 0 && len(items) == 0 {
		return nil
	}
	var words strings.Builder
	words.WriteString(strings.ToLower(failure.Message + " " + fmt.Sprint(failure.Err)))
	wording(failure.Body, &words)
	text := words.String()
	if !slices.ContainsFunc(refusing, func(word string) bool { return strings.Contains(text, word) }) {
		return nil
	}
	named := customNamed().MatchString(text) || customQuoted().MatchString(text) && strings.Contains(text, "tool")
	if !named && !customLocated(failure.Body, declared, items) && !customLocated(failure.Message, declared, items) {
		return nil
	}
	return []transport.Lesson{{Field: fieldCustomTools, Remedy: provider.RemedyDrop}}
}

// customAt returns the positions in list, a tools or input array, of the entries whose type is one of kinds.
func customAt(list any, kinds ...string) map[int]bool {
	at := map[int]bool{}
	mark := func(i int, entry map[string]any) {
		if kind, _ := entry["type"].(string); slices.Contains(kinds, kind) {
			at[i] = true
		}
	}
	switch entries := list.(type) {
	case []map[string]any:
		for i, entry := range entries {
			mark(i, entry)
		}
	case []any:
		for i, raw := range entries {
			entry, _ := raw.(map[string]any)
			mark(i, entry)
		}
	}
	return at
}

// wording appends the provider's own words in node to words: every string except error types, error codes and echoed input values.
func wording(node any, words *strings.Builder) {
	switch typed := node.(type) {
	case map[string]any:
		for key, value := range typed {
			switch strings.ToLower(key) {
			case "type", "code", "input":
				continue
			}
			wording(value, words)
		}
	case []any:
		for _, value := range typed {
			wording(value, words)
		}
	case string:
		words.WriteString(" " + strings.ToLower(typed))
	}
}

// customLocated reports whether a location in node addresses a sent custom tool or custom tool call item. Locations are error params,
// validation locs and paths, schema issues serialized into a message, and locations written in error text. Echoed input values are skipped.
func customLocated(node any, declared, items map[int]bool) bool {
	switch typed := node.(type) {
	case map[string]any:
		for key, value := range typed {
			switch strings.ToLower(key) {
			case "input":
				continue
			case "param", "loc", "path", "field":
				if customPath(segments(value), declared, items) {
					return true
				}
			}
			if customLocated(value, declared, items) {
				return true
			}
		}
	case []any:
		for _, value := range typed {
			if customLocated(value, declared, items) {
				return true
			}
		}
	case string:
		if text := strings.TrimSpace(typed); strings.HasPrefix(text, "[") || strings.HasPrefix(text, "{") {
			var nested any
			if json.Unmarshal([]byte(text), &nested) == nil {
				return customLocated(nested, declared, items)
			}
		}
		for _, place := range placePath().FindAllString(strings.ToLower(typed), -1) {
			if customPath(segments(place), declared, items) {
				return true
			}
		}
	}
	return false
}

// segments splits a location given as a dotted, bracketed or slash-separated string, or as a list of keys and indexes, into lowercase keys.
func segments(value any) []string {
	switch typed := value.(type) {
	case string:
		return strings.FieldsFunc(strings.ToLower(typed), func(r rune) bool { return r == '.' || r == '[' || r == ']' || r == '/' })
	case []any:
		keys := make([]string, 0, len(typed))
		for _, key := range typed {
			keys = append(keys, strings.ToLower(fmt.Sprint(key)))
		}
		return keys
	}
	return nil
}

// customPath reports whether keys address a sent custom tool as a whole, its type or its format, or the type of a sent custom tool call
// item. Locations inside such an entry that any tool or item carries (a name, a description, a call ID) are not custom refusals.
func customPath(keys []string, declared, items map[int]bool) bool {
	for i := 0; i+1 < len(keys); i++ {
		at, err := strconv.Atoi(keys[i+1])
		if err != nil {
			continue
		}
		rest := keys[i+2:]
		typed := len(rest) > 0 && rest[len(rest)-1] == "type"
		switch keys[i] {
		case "tools":
			if declared[at] && (len(rest) == 0 || typed || rest[0] == "format") {
				return true
			}
		case "input":
			if items[at] && typed {
				return true
			}
		}
	}
	return false
}

// flexBound is the timeout floor for flex-tier requests; flexWait is the maximum Retry-After wait before falling back.
const (
	flexBound = 15 * time.Minute
	flexWait  = time.Minute
)

// noRoom reports whether failure is a 429 Resource Unavailable response.
func noRoom(failure *provider.APIError) bool {
	text := strings.ToLower(failure.Code + " " + failure.Type + " " + failure.Message)
	return failure.StatusCode == http.StatusTooManyRequests &&
		(strings.Contains(text, "resource unavailable") || strings.Contains(text, "resource_unavailable"))
}

// flexRefused reports whether a 400 error specifically rejects service_tier or flex.
func flexRefused(failure *provider.APIError) bool {
	text := strings.ToLower(failure.Code + " " + failure.Type + " " + failure.Message + " " + fmt.Sprint(failure.Err))
	return strings.Contains(text, "service_tier") || strings.Contains(text, "flex")
}

// usual returns a shallow copy of request with tier fields removed.
func usual(request *provider.Request, facts provider.Facts) *provider.Request {
	copied := *request
	copied.Extra = facts.WithoutTier(request.Extra)
	return &copied
}

// attempts executes a call with physical stream-drop retries, spilling oversized tool outputs if a drop occurs before any events.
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

// interrupted converts a context cancellation into a WaitedError if no stream events arrived within the stall threshold.
func interrupted(ctx context.Context, clocks *clocks, err error) error {
	waited := time.Since(clocks.call)
	if !clocks.event.IsZero() || waited < transport.InterruptedStall {
		return err
	}
	log.Warn().Msgf("Interrupted provider wait counted as stale after %.0fs with no output.", waited.Seconds())
	return &transport.WaitedError{Waited: waited, Err: ctx.Err()}
}

// killed wraps an error when a watchdog cancels an attempt.
type killed struct{ err error }

func (e *killed) Error() string { return e.err.Error() }

func (e *killed) Unwrap() error { return e.err }

// broken reports whether err is a transient transport/network failure eligible for physical retry.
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

// classify maps an attempt error into a provider-facing error.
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

// spill offloads oversized function_call_output strings to disk when a stream drops before any event.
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
		if !ok || (entry["type"] != "function_call_output" && entry["type"] != "custom_tool_call_output") || !isText {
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

// clocks tracks timing checkpoints across physical attempts.
type clocks struct {
	call, attempt, event, progress, retry time.Time
}

// watchdogs configures per-call and per-attempt stream timeout thresholds.
type watchdogs struct {
	stale time.Duration
	// Config setting describing the stale limit.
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

// firstProgress is the grace period for initial model output on large Codex requests.
const firstProgress = 300 * time.Second

// codexFloor returns the minimum stale timeout for Codex requests based on token count.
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

// set reports whether config key was explicitly configured rather than defaulted.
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
			log.Info().Msgf("Local provider detected (%s): no-event TTFB watchdog raised from %.0fs to %.0fs (%s); set %s for an "+
				"explicit cutoff.", c.route.BaseURL, w.firstEvent.Seconds(), ceiling.Seconds(), transportconfig.LocalStaleTimeout,
				codexconfig.FirstEventTimeout)
			w.firstEvent = ceiling
		}
	}
	observed := p.knowledge.Floor()
	if w.firstEventOn && !explicit {
		w.firstEvent = max(w.firstEvent, effortFloor, observed.FirstEvent)
	}
	// Flex tier requests allow up to 15 minutes unless explicitly capped.
	if p.flex && !w.local {
		if hard := cfg.GetDuration(codexconfig.HardTimeout); w.stale > 0 && (hard <= 0 || hard >= flexBound) {
			w.stale = max(w.stale, flexBound)
		}
		if w.firstEventOn && !explicit {
			w.firstEvent = max(w.firstEvent, flexBound)
		}
	}
	// Unset EventTimeout uses the computed idle limit; 0 disables it.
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

// stopped wraps an error returned by the caller's StreamFunc.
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

// opens emits EventOpened with the response headers.
func opens(fn provider.StreamFunc, header http.Header) error {
	if fn == nil {
		return nil
	}
	if err := fn(provider.StreamEvent{Kind: provider.EventOpened, Header: header}); err != nil {
		return &stopped{err}
	}
	return nil
}

// request builds and signs the HTTP request, optionally zstd-compressing the payload for the official Codex backend.
func (c *client) request(ctx context.Context, p *prepared, plain bool) (*http.Request, []byte, []byte, error) {
	streamed := maps.Clone(p.body)
	streamed["stream"] = true
	payload, err := json.Marshal(streamed)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("failed to build provider request: %w", err)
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
			return nil, nil, nil, fmt.Errorf("failed to sign request to %s: %w", c.route.Provider, err)
		}
	}
	return call, body, payload, nil
}

// bareBadRequest reports whether data is {"detail": "Bad Request"}, returned by Codex when a compressed body fails.
func bareBadRequest(data []byte) bool {
	var answer map[string]any
	if json.Unmarshal(data, &answer) != nil || len(answer) != 1 {
		return false
	}
	detail, ok := answer["detail"].(string)
	return ok && detail == "Bad Request"
}

// send dispatches the HTTP request, retrying once as uncompressed JSON if Codex rejects a compressed body with a bare 400.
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
	log.Warn().Int("bytes", len(plain)).Msg("Codex returned 400 Bad Request for zstd payload; retrying as uncompressed JSON")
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

// once executes a single HTTP/SSE attempt under watchdog timers.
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
	// Keep only plain length so the uncompressed copy can be GC'd after send.
	size := len(plain)
	_ = emit(fn, provider.EventActivity, "waiting for provider response")
	type opened struct {
		response *http.Response
		// Headers from the initial 400 response before uncompressed retry.
		first http.Header
		err   error
	}
	result := make(chan opened, 1)
	go func() {
		// A panic while sending ends this attempt with a *transport.CrashError, which is not retried, instead of ending icebath.
		defer func() {
			if v := recover(); v != nil {
				result <- opened{err: transport.Crashed("sending the request to the provider", v)}
			}
		}()
		response, first, err := c.send(attemptCtx, p, c.r.pool.Client(p.settings, timeouts.Connect, false), call, wire, plain)
		result <- opened{response, first, err}
	}()
	// Close late response body if the attempt exited before reading result.
	taken := false
	defer func() {
		if !taken {
			go func() {
				defer transport.Recovered("closing an abandoned provider response")
				if o := <-result; o.response != nil {
					o.response.Body.Close()
				}
			}()
		}
	}()
	frames := make(chan frame, 32)
	var response *http.Response
	// Track time-to-first-event and max inter-event gap for latency observation.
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
				return nil, events, &killed{&transport.TimeoutError{Phase: transport.PhaseRead, Err: fmt.Errorf("Request exceeded timeout of %s.", span(timeouts.Request))}}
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
				data, err := transport.ReadReply(response.Body, response.Header)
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
				return nil, events, kill(fmt.Sprintf("%s sent no events in the first %s. Reconnecting. %s", p.model, span(attemptElapsed),
					transport.SilentHint), &transport.CutError{Text: fmt.Sprintf("%s sent no events in the first %s (limit %s). "+
					"Raise First response timeout in /settings under Connections › OpenAI responses API if needed.", p.model,
					span(attemptElapsed), span(w.firstEvent)), Unanswered: true})
			case w.progress > 0 && !clocks.event.IsZero() && clocks.progress.IsZero() && attemptElapsed > w.progress:
				log.Warn().Msgf("Codex stream produced lifecycle events but no substantive model progress for %.0fs (threshold %.0fs, "+
					"model=%s, context=~%s tokens). Reconnecting.", attemptElapsed.Seconds(), w.progress.Seconds(), p.model,
					strs.Thousands(w.tokens))
				return nil, events, kill(fmt.Sprintf("%s stream opened but made no output progress for %s. Reconnecting.", p.model,
					span(attemptElapsed)), &transport.CutError{Text: fmt.Sprintf("%s made no output progress for %s (limit %s).",
					p.model, span(attemptElapsed), span(w.progress))})
			case w.idleOn && !clocks.event.IsZero() && (!w.afterProgress || !clocks.progress.IsZero()) && now.Sub(clocks.event) > w.idle:
				idle := now.Sub(clocks.event)
				point := "the stream opened"
				if w.afterProgress {
					point = "output began"
				}
				log.Warn().Msgf("Codex stream did not produce any SSE events for %.0fs after %s (threshold %.0fs, model=%s, context=~%s tokens). "+
					"Killing connection so the retry loop can reconnect.", idle.Seconds(), point, w.idle.Seconds(), p.model,
					strs.Thousands(w.tokens))
				p.knowledge.Observe(0, idle)
				return nil, events, kill(fmt.Sprintf("%s stream stalled for %s after %s. Reconnecting.", p.model, span(idle), point),
					&transport.CutError{Text: fmt.Sprintf("%s stream stalled for %s after %s (idle limit %s). Raise Idle "+
						"timeout in /settings under Connections › OpenAI responses API if needed.", p.model, span(idle), point, span(w.idle))})
			case w.stale != transport.Forever && elapsed > w.stale:
				log.Warn().Msgf("Non-streaming API call stale for %.0fs (threshold %.0fs), %s. model=%s context=~%s tokens. Killing "+
					"connection.", elapsed.Seconds(), w.stale.Seconds(), strs.Count(events, "event"), p.model, strs.Thousands(w.tokens))
				// The stale limit covers the entire call; mark unanswered only when zero events arrived.
				stall := &transport.StallError{Silence: elapsed, Model: p.model, Limit: w.stale, Unanswered: events == 0, Setting: w.setting}
				status := fmt.Sprintf("%s exceeded total response timeout of %s. Request stopped.", p.model,
					span(elapsed))
				if stall.Unanswered {
					p.knowledge.Observe(attemptElapsed, 0)
					status = fmt.Sprintf("%s sent no events for %s. Request stopped. %s", p.model, span(elapsed), transport.SilentHint)
				} else {
					p.knowledge.Observe(0, now.Sub(clocks.event))
				}
				return nil, events, kill(status, stall)
			}
		case f := <-frames:
			if f.err != nil {
				if !errors.Is(f.err, io.EOF) {
					if streamErr, ok := errors.AsType[*transport.StreamError](f.err); ok && streamErr.Header == nil {
						streamErr.Header = response.Header
					}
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
			// Skip SSE comment/keepalive frames with no data.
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
			_ = emit(fn, provider.EventActivity, "receiving response")
			done, err := a.feed(event)
			if err != nil {
				if streamErr, ok := errors.AsType[*transport.StreamError](err); ok && streamErr.Header == nil {
					streamErr.Header = response.Header
				}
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

// answer decodes a non-streaming Responses JSON payload.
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

// read forwards SSE frames to frames until EOF or context cancellation. A panic while decoding the stream ends the attempt with a
// *transport.CrashError, which is not retried, instead of ending icebath.
func read(events *transport.Events, frames chan<- frame, ctx context.Context) {
	defer func() {
		if p := recover(); p != nil {
			select {
			case frames <- frame{err: transport.Crashed("reading the provider's reply", p)}:
			case <-ctx.Done():
			}
		}
	}()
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

// drain waits up to StreamDrainTimeout for the stream to close after a terminal event.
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

// waiting tracks periodic status and wait messages emitted during silent periods.
type waiting struct {
	beat         time.Time
	phase, label string
	labelled     bool
	near, shown  bool
}

// poll emits periodic heartbeat activity and detailed wait status during silent periods.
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
		return emit(fn, provider.EventActivity, fmt.Sprintf("waiting for provider response (%s elapsed)", span(silence)))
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
		return emit(fn, provider.EventActivity, fmt.Sprintf("waiting for provider response (%s elapsed)", span(silence)))
	}
	n.phase, n.label, n.labelled, n.shown = phase, label, deadline != nil, true
	n.near = n.near || near
	return emit(fn, provider.EventWait, transport.WaitText(p.model, silence, phase, deadline))
}

// finish normalizes an assembled or full Responses payload into a provider.Response.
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

// identified populates response metadata (model, ID, upstream, usage, and reasoning tokens) from the response payload and headers.
func identified(p *prepared, reply *provider.Response, response map[string]any, header http.Header) {
	// Only 2xx responses are parsed here, so deployment headers accurately identify the served model.
	model, _ := response["model"].(string)
	reply.Model = transport.Served(header, http.StatusOK, model, slices.Concat(p.spec.ServedHeaders, p.hosted.ServedHeaders))
	reply.ID, _ = response["id"].(string)
	reply.Upstream = transport.Upstream(response)
	if usage, ok := response["usage"].(map[string]any); ok {
		reply.Usage = usageOf(usage, response["service_tier"])
		// Record reported reasoning tokens so future replays can estimate their input cost.
		reply.Message.ReasoningTokens = reply.Usage.Reasoning
	}
}

// usageOf parses a Responses usage object, separating cached reads and TTL-bucketed cache writes from uncached input tokens.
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

// span formats d rounded to the nearest second (minimum 1s).
func span(d time.Duration) string {
	return strs.Span(max(d.Round(time.Second), time.Second))
}
