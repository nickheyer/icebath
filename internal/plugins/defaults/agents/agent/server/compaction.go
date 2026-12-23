package server

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/auxiliary"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/contexts"
	contextsconfig "github.com/lotekrelay/icebath/v2/internal/contexts/config"
	"github.com/lotekrelay/icebath/v2/internal/prompt"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsconfig "github.com/lotekrelay/icebath/v2/internal/sessions/config"
	"github.com/lotekrelay/icebath/v2/internal/status/notices"
	"github.com/lotekrelay/icebath/v2/internal/tokenizers"
	tokenizersconfig "github.com/lotekrelay/icebath/v2/internal/tokenizers/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Status and notice messages emitted during context compaction.
const (
	compactionStatus  = "Summarizing older messages to make room for the reply."
	compactionDone    = "Older messages are summarized. The reply continues."
	overflowRetryHint = "Type /new to start a new session, or /compress to try summarizing again."
	// Reply when compaction timed out while the request exceeded the context window.
	compressionTimeoutReply = "Summarizing older messages timed out without freeing space, though no messages were lost. Start a new session with " +
		"/new, or check the summary model in /settings summaries and try /compress."
	// Reply when compaction left only the reference handoff to answer.
	handoffSkipReply = "Older messages were summarized. The previous reply was already complete, so waiting for your next message."
	// Replies when compaction was temporarily paused without counting against turn attempts.
	transientReply = "Summarizing older messages is paused for a moment after an attempt failed. Send your message again shortly, or type " +
		"/compress to try now."
	lockedReply = "This session's older messages are being summarized right now. Send your message again in a moment."
)

func preflightStatus(tokens, threshold int) string {
	return fmt.Sprintf("The session uses about %s tokens, above the %s threshold. Summarizing older messages now, which may take a moment.",
		strs.Thousands(tokens), strs.Thousands(threshold))
}

func preAPIStatus(tokens int) string {
	return fmt.Sprintf("The session uses about %s tokens, near the model limit. Summarizing older messages before the next step.",
		strs.Thousands(tokens))
}

func idleStatus(idle time.Duration, tokens int) string {
	return fmt.Sprintf("The session was idle for %s, so older messages (about %s tokens) are being summarized before replying.", strs.About(idle),
		strs.Thousands(tokens))
}

func retryTooLargeStatus(tokens, attempt, limit int) string {
	return fmt.Sprintf("The session (about %s tokens) exceeds the model limit. Summarizing older messages, attempt %d of %d.", strs.Thousands(tokens),
		attempt, limit)
}

func retryMessagesStatus(before, after int) string {
	return fmt.Sprintf("Summarized %s into %s. Retrying.", strs.Count(before, "message"), strs.Number(float64(after)))
}

func retryTokensStatus(before, after int) string {
	return "Shrank the session from about " + strs.Thousands(before) + " to about " + strs.Thousands(after) + " tokens. Retrying."
}

// blockedWarning builds a warning when the session exceeds the compaction threshold while compaction is paused.
func blockedWarning(tokens, threshold int, reason string) string {
	// The text comes from the template chat apps match this warning with, so the two cannot drift apart.
	return notices.Blocked(tokens, threshold, heldOff(reason))
}

// heldOff returns the reason compaction is paused (formatted to follow "paused ").
func heldOff(reason string) string {
	kind, value, _ := strings.Cut(reason, ":")
	left := ""
	if n, err := strconv.ParseFloat(value, 64); err == nil && n > 0 {
		left = "for " + strs.About(time.Duration(n*float64(time.Second))) + " "
	}
	switch kind {
	case "cooldown":
		return left + "after a failed attempt"
	case "structural_backoff":
		return left + "because recent summaries freed little space"
	case "ineffective":
		return "because recent summaries freed zero space"
	case "attempts_exhausted":
		if n, err := strconv.Atoi(value); err == nil && n > 0 {
			return "for the rest of this reply after " + strs.Count(n, "attempt")
		}
		return "for the rest of this reply"
	}
	return "by the summary engine"
}

// compaction tracks per-session context compression state, attempts, pricing, and limits.
type compaction struct {
	// Compaction attempts run this turn, bounded by max_attempts.
	attempts int
	// Request token count after the last pre-call compaction, or 0 if none ran.
	pressure int
	// Pre-call compaction stopped reducing size, so further passes are skipped this turn.
	blocked bool
	// Request exceeded context size and was compacted, so re-check before the next call.
	overflow bool
	// Last compaction timed out or stalled.
	timedOut bool
	// Why the last automatic compaction was deferred ("lock:<holder>" or "transient:<reason>"), or "".
	deferred string
	// Last overflow warning kind emitted, cleared after compaction runs.
	warned string
	// Last summary failure message shown to the session.
	told string
	// Last session activity timestamp for idle-resume compaction.
	active time.Time
	// Provider rejected native compaction for this session.
	nativeOff bool
	// Output token cap clamped after a max-output refusal, or 0.
	outputCap int
	// Whether compaction is currently running and its status text.
	running bool
	status  string
	// System prompt needs rebuilding after compaction modified history.
	rebuild bool
	// Max image dimension after an oversized-image refusal, or 0.
	shrink int
	// Strip tool-result images after persistent context overflow.
	stripTools bool
	// Provider token count anchor for the latest priced request, or nil if invalidated.
	usage *contexts.Anchor
	// Token counter for the active session model, or nil.
	counter contexts.Counter
	// Context window cap after a long-context tier refusal, or 0.
	tierCap int
	// Probed context window cap after stepping down from a size refusal, or 0.
	probed int
	// Route key associated with tierCap and probed.
	boundOn string
	// Learned per-image token cost and its associated route key.
	image   contexts.ImageCost
	imageOn string
	// Per-message replayed reasoning token costs on the active route.
	replay replays
	// Tool results with images permanently retired for this session.
	retired contexts.Retired
	// Prompt-cache hit/write count and the last changed-route offload key.
	cached    int
	offloaded offloadKey
	// Session was warned that pruning is paused while summaries require a memory checkpoint.
	withheld bool
}

// offloadKey records the route and cache reply count for the last changed-route offload.
type offloadKey struct {
	route  string
	cached int
}

// replays stores per-message reasoning token costs in storage order and by message ID.
type replays struct {
	stored []int
	byID   map[int64]int
}

// same reports whether two replays values are identical.
func (p replays) same(other replays) bool {
	return slices.Equal(p.stored, other.stored) && maps.Equal(p.byID, other.byID) && (p.byID == nil) == (other.byID == nil)
}

// of aligns replayed reasoning token costs with messages, falling back to text estimation for newer assistant replies.
func (p replays) of(messages []*sessionsv1.Message) []int {
	if p.byID == nil {
		return nil
	}
	out := make([]int, len(messages))
	for i, m := range messages {
		if cost, ok := p.byID[m.GetId()]; ok && m.GetId() > 0 {
			out[i] = cost
		} else if m.GetRole() == sessionsv1.Role_ROLE_ASSISTANT {
			out[i] = contexts.EstimateText(m.GetReasoning())
		}
	}
	return out
}

// pricing bundles the token counter, anchor, image price, and replayed reasoning costs for the current step.
type pricing struct {
	anchor  *contexts.Anchor
	counter contexts.Counter
	image   int
	replay  replays
}

// pricing returns the run's current pricing configuration.
func (r *run) pricing() pricing {
	r.mu.Lock()
	defer r.mu.Unlock()
	return pricing{anchor: r.cx.usage, counter: r.cx.counter, image: r.cx.image.Learned(), replay: r.cx.replay}
}

// priced returns a standalone pricing configuration for route without session state.
func (a *Agent) priced(settings *config.Config, route provider.Route) pricing {
	return pricing{counter: a.counter(settings, route), image: a.imageCost(settings, route)}
}

// price returns the per-image token cost, or the default if unlearned.
func (p pricing) price() int {
	return provider.ImagePrice(p.image)
}

// anchored estimates context size from the provider anchor plus newer tokens, returning (tokens, valid, estimated).
func (p pricing) anchored(history []*sessionsv1.Message) (int, bool, bool) {
	return p.anchor.Counted(history, p.counter, p.price(), p.replay.of(history))
}

// request counts tokens for a full request using the model tokenizer or fallback estimate, returning (tokens, exact).
func (p pricing) request(system, messages []*sessionsv1.Message, definitions []map[string]any) (int, bool) {
	text := ""
	for _, m := range system {
		text += contexts.Text(m) + "\n"
	}
	replayed := p.replay.of(messages)
	if p.counter != nil {
		if n, exact := p.counter.Request(strings.TrimSuffix(text, "\n"), messages, definitions, p.price(), replayed); exact {
			return n, true
		}
	}
	return contexts.Size(text, messages, definitions, p.price(), replayed), false
}

// sized returns a Sized summary covering only messages.
func (p pricing) sized(messages []*sessionsv1.Message) contexts.Sized {
	tokens, _ := p.request(nil, messages, nil)
	return contexts.Sized{Tokens: tokens, Pictures: contexts.Pictures(messages), Image: p.price()}
}

// estimate returns a rough token estimate for messages.
func (p pricing) estimate(messages []*sessionsv1.Message) int {
	return contexts.Estimate(messages, p.price(), p.replay.of(messages))
}

// weigh returns the request token count under the run's current pricing.
func (r *run) weigh(system, messages []*sessionsv1.Message, definitions []map[string]any) int {
	tokens, _ := r.pricing().request(system, messages, definitions)
	return tokens
}

// requestSize estimates the current request token count for stored history.
func (r *run) requestSize(history []*sessionsv1.Message) int {
	p := r.pricing()
	r.mu.Lock()
	built, last := r.system, r.sent
	r.mu.Unlock()
	tokens, _ := contextSize(p, built, last, history)
	return tokens
}

// imageCost returns the learned per-image token cost for route, or 0 if unknown.
func (a *Agent) imageCost(settings *config.Config, route provider.Route) int {
	if host := a.models.Host(); host != nil {
		if cost, ok := host.ImageCost(settings, route); ok {
			return cost
		}
	}
	return 0
}

// priceReplays computes per-message replayed reasoning token costs for the route's transport.
func (a *Agent) priceReplays(ctx context.Context, r *run, store sessions.Store, settings *config.Config, route provider.Route) replays {
	id := r.sessionID()
	if store == nil || a.transports == nil || id == "" {
		return replays{}
	}
	client, err := a.transports.Client(route)
	if err != nil {
		return replays{}
	}
	history, err := store.Messages(ctx, id, sessions.Model)
	if err != nil {
		return replays{}
	}
	costs := transport.ReplayedTokens(ctx, client, &provider.Request{Model: route.Model, Messages: sent(history), Config: settings, SessionID: id})
	if len(costs) != len(history) {
		return replays{}
	}
	out := replays{stored: costs, byID: make(map[int64]int, len(history))}
	for i, m := range history {
		if m.GetId() > 0 {
			out.byID[m.GetId()] = costs[i]
		}
	}
	return out
}

// toolLine returns a tool's custom prune summary line, or ("", false) if unavailable.
func (a *Agent) toolLine(tool string, args map[string]any, content string, length, lines int) (string, bool) {
	if a.tools == nil {
		return "", false
	}
	def, ok := a.tools.Def(tool)
	if !ok || def.Summary == nil {
		return "", false
	}
	return def.Summary(args, content, length, lines), true
}

// Counts sets the tokenizer host used for token counting.
func (a *Agent) Counts(host *tokenizers.Tokenizers) {
	a.tokenizers = host
}

// counter returns the token counter for route, or nil if no tokenizer host is set.
func (a *Agent) counter(settings *config.Config, route provider.Route) contexts.Counter {
	if a.tokenizers == nil {
		return nil
	}
	return a.tokenizers.Counter(settings, route)
}

// Counting describes how tokens are counted for a model (tokenizer name or estimation reason).
func (a *Agent) Counting(ctx context.Context, settings *config.Config, name, model string) string {
	instance, ok := a.providers.Instance(settings, name)
	if !ok || a.tokenizers == nil {
		return "Estimated from text length."
	}
	route, err := a.looking().Route(instance, model)
	if err != nil {
		return "Estimated from text length."
	}
	if by := a.tokenizers.Counter(settings, route).By(); by != "" {
		return "Counted with the model tokenizer (" + by + ")."
	}
	switch {
	case len(a.tokenizers.Tokenizers(ctx, settings, route)) == 0:
	case !settings.GetBool(tokenizersconfig.Fetch):
		return "Estimated from text length because Offer downloads is disabled under Tokenizers."
	default:
		return "Estimated until you confirm downloading the model tokenizer at your next message."
	}
	return "Estimated from text length because this model has no published tokenizer."
}

// window returns the context window length for route.
func (a *Agent) window(ctx context.Context, settings *config.Config, route provider.Route) int {
	if host := a.models.Host(); host != nil && route.Model != "" {
		return host.ContextLength(ctx, settings, route)
	}
	return 0
}

// facts returns known model metadata from listings, overrides, provider responses, and models.dev.
func (a *Agent) facts(ctx context.Context, settings *config.Config, route provider.Route) provider.Facts {
	if host := a.models.Host(); host != nil && route.Model != "" {
		return host.Facts(ctx, settings, route)
	}
	return provider.Facts{ID: route.Model}
}

// learn updates learned model facts from a provider response or refusal for future requests.
func (a *Agent) learn(settings *config.Config, route provider.Route, change func(learned *provider.Facts)) {
	if host := a.models.Host(); host != nil && route.Model != "" {
		host.Learn(settings, route, change)
	}
}

// boundTo clears route-specific window caps when switching to a different route (caller locks r.mu).
func (r *run) boundTo(route provider.Route) {
	if key := routeKey(route); r.cx.boundOn != key {
		r.cx.tierCap, r.cx.probed, r.cx.boundOn = 0, 0, key
	}
}

// contextEnv constructs the contexts.Env for a turn step on route.
func (a *Agent) contextEnv(ctx context.Context, r *run, settings *config.Config, instance provider.Instance, route provider.Route,
	aux *auxiliary.Client) *contexts.Env {
	store, _ := a.store()
	location := time.Local
	if zone, _ := settings.Zone(); zone != nil {
		location = zone
	}
	counter := a.counter(settings, route)
	window := a.window(ctx, settings, route)
	facts := a.facts(ctx, settings, route)
	key := routeKey(route)
	r.mu.Lock()
	bound := r.cx.imageOn == key
	r.mu.Unlock()
	// Refresh image cost once per turn or route change, since in-turn usage updates it directly.
	image := 0
	if !bound {
		image = a.imageCost(settings, route)
	}
	replay := a.priceReplays(ctx, r, store, settings, route)
	r.mu.Lock()
	id, oneshot, native := r.sessionID(), r.oneshot, !r.cx.nativeOff
	r.cx.counter, r.cx.replay = counter, replay
	if !bound && r.cx.imageOn != key {
		// Reset pre-call pressure because image pricing changed with the new route.
		if r.cx.imageOn != "" {
			r.cx.pressure = 0
		}
		r.cx.image.Set(image)
		r.cx.imageOn = key
	}
	// Apply route-scoped tierCap and probed caps even when no default window is published.
	if r.cx.boundOn == routeKey(route) {
		if r.cx.tierCap > 0 && (window <= 0 || r.cx.tierCap < window) {
			window = r.cx.tierCap
		}
		if r.cx.probed > 0 && (window <= 0 || r.cx.probed < window) {
			window = r.cx.probed
		}
	}
	r.mu.Unlock()
	return &contexts.Env{
		Tokens:     counter,
		Config:     settings,
		Session:    id,
		Store:      summaryOf(store, r),
		Aux:        aux,
		Route:      route,
		Window:     window,
		Reserve:    instance.Spec.DefaultMaxTokens,
		StartShare: facts.StartShare(),
		Measure: func(ctx context.Context, route provider.Route) int {
			if host := a.models.Host(); host != nil {
				return host.ContextLength(ctx, settings, route)
			}
			return 0
		},
		Location: location,
		Native:   native && nativeCompaction(settings, route, facts) != nil,
		Ending:   oneshot,
		Notify:   func(text string) { a.tell(r, text) },
		Image:    &r.cx.image,
		Replayed: replay.stored,
		Summary:  a.toolLine,
		Tools:    a.archiveEnv(r, settings),
	}
}

// engine returns or initializes the session's context engine, returning nil for provider-managed routes.
func (a *Agent) engine(r *run, env *contexts.Env) contexts.Engine {
	if a.contexts == nil || a.transports.Holds(env.Route) {
		return nil
	}
	engine := a.contexts.Engine(env.Session)
	if engine == nil {
		engine = a.contexts.Open(env)
		if env.Config.GetBool(contextsconfig.CheckpointRequired) && !a.contexts.Checkpointed(env.Config) {
			log.Warn().Msgf("%s is enabled but this profile's memory service does not save session checkpoints, so summaries are disabled. "+
				"Disable %s, or select a checkpointing memory service in /memory.", contextsconfig.CheckpointRequired,
				contextsconfig.CheckpointRequired)
		}
	} else {
		engine.Bind(env)
	}
	return engine
}

// activity updates the session's compaction status text and notifies watchers, persisting it when row or ProgressNotices is set.
func (a *Agent) activity(r *run, settings *config.Config, text string, row bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if text == r.cx.status {
		return
	}
	r.cx.status = text
	r.publish(activityEvent(r.activityNow()))
	if text != "" && (row || settings.GetBool(contextsconfig.ProgressNotices)) {
		a.notify(r, text)
	}
}

// settle clears the session's compaction status text.
func (a *Agent) settle(r *run, settings *config.Config) {
	a.activity(r, settings, "", false)
}

// warnBlocked emits a one-time warning when the session exceeds its threshold while compaction is paused.
func (a *Agent) warnBlocked(r *run, reason string, tokens, threshold int) {
	kind, _, _ := strings.Cut(cmp.Or(reason, "unknown"), ":")
	r.mu.Lock()
	if r.cx.warned == "blocked:"+kind {
		r.mu.Unlock()
		return
	}
	r.cx.warned = "blocked:" + kind
	r.mu.Unlock()
	if kind == "cooldown" || kind == "ineffective" {
		if store, err := a.store(); err == nil {
			a.stamp(store, r, "Summarizing is paused "+heldOff(reason)+".", sessions.ProvenanceCompressionCooldown)
		}
	}
	a.tell(r, blockedWarning(tokens, threshold, reason))
}

// warnUncompressed emits a one-time warning when a session exceeds the model window with auto-compaction disabled.
func (a *Agent) warnUncompressed(r *run, tokens, window int) {
	key := fmt.Sprint("uncompressed:", window)
	r.mu.Lock()
	if r.cx.warned == key {
		r.mu.Unlock()
		return
	}
	r.cx.warned = key
	r.mu.Unlock()
	a.warn(r, fmt.Sprintf("This session uses about %s tokens, exceeding the %s model limit, and Shorten long sessions is off. Type "+
		"/compress to summarize it, or /new to start a new session.", strs.Thousands(tokens), strs.Thousands(window)))
}

// rearm clears cached overflow warnings after compaction runs.
func (r *run) rearm() {
	r.mu.Lock()
	r.cx.warned = ""
	r.mu.Unlock()
}

// requestTokens returns the estimated or exact token count for a request.
func requestTokens(p pricing, system []*sessionsv1.Message, messages []*sessionsv1.Message, definitions []map[string]any) int {
	n, _ := p.request(system, messages, definitions)
	return n
}

// measureWait is the timeout for provider-side request token counting.
const measureWait = 10 * time.Second

// measured counts request tokens using the provider or model tokenizer, returning (estimate, false) if only an estimate is available.
func (a *Agent) measured(ctx context.Context, r *run, settings *config.Config, route provider.Route, system, messages []*sessionsv1.Message,
	definitions []map[string]any, estimate int) (int, bool) {
	if a.tokenizers == nil {
		return estimate, false
	}
	text := ""
	for _, m := range system {
		text += contexts.Text(m) + "\n"
	}
	ctx, cancel := context.WithTimeout(ctx, measureWait)
	defer cancel()
	p := r.pricing()
	count := a.tokenizers.Measure(ctx, settings, route, tokenizers.Request{System: strings.TrimSuffix(text, "\n"), Messages: messages,
		Tools: definitions}, p.price(), p.replay.of(messages))
	if count.How == tokenizers.Estimated {
		return estimate, false
	}
	return count.Tokens, true
}

// noted appends contexts.CompressionNote to the first system message when history contains a summary
func noted(settings *config.Config, route provider.Route, system, history []*sessionsv1.Message) []*sessionsv1.Message {
	if !slices.Contains(prompt.Received(settings, route), prompt.Stable) {
		return system
	}
	summarised := false
	for _, m := range history {
		if contexts.IsSummary(m) {
			summarised = true
			break
		}
	}
	if !summarised || len(system) == 0 || system[0].GetRole() != sessionsv1.Role_ROLE_SYSTEM || strings.Contains(system[0].GetText(), contexts.CompressionNote) {
		return system
	}
	out := append([]*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_SYSTEM, Text: strings.TrimSpace(system[0].GetText() + "\n\n" + contexts.CompressionNote)}},
		system[1:]...)
	return out
}

// shrank reports whether compaction reduced message count or cut tokens by at least 5%.
func shrank(messagesBefore, messagesAfter, tokensBefore, tokensAfter int) bool {
	return messagesAfter < messagesBefore || tokensBefore > 0 && float64(tokensAfter) < float64(tokensBefore)*0.95
}

// another reports whether another pre-call compaction pass should run.
func another(before, after, threshold int) bool {
	return after >= threshold && before > 0 && float64(after) < float64(before)*0.95
}

// sweep runs once per profile per process to collect orphaned spilled tool results and prune expired files.
func (a *Agent) sweep(settings *config.Config) {
	profile := settings.Profile()
	a.mu.Lock()
	done := a.swept[profile]
	if a.swept == nil {
		a.swept = map[string]bool{}
	}
	a.swept[profile] = true
	a.mu.Unlock()
	if done {
		return
	}
	store, err := a.store()
	if err != nil {
		return
	}
	retention := settings.GetDuration(sessionsconfig.RetentionDays)
	a.working.Add(1)
	go func() {
		defer a.working.Done()
		defer spared("sweeping old tool output")
		tools.CollectSpill(a.ctx, settings, store)
		tools.Sweep(a.ctx, settings, retention, store)
	}()
}
