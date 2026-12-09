package server

import (
	"cmp"
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/auxiliary"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/contexts"
	contextsconfig "github.com/nickheyer/icebath/v2/internal/contexts/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsconfig "github.com/nickheyer/icebath/v2/internal/sessions/config"
	"github.com/nickheyer/icebath/v2/internal/tokenizers"
	tokenizersconfig "github.com/nickheyer/icebath/v2/internal/tokenizers/config"
	"github.com/nickheyer/icebath/v2/internal/tools"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Lines the session shows while its context is compacted and once it is done
const (
	compactionStatus  = "Summarizing older messages to make room for the reply."
	compactionDone    = "✓ Older messages are summarized. The reply continues."
	overflowRetryHint = "Type /new to start a new session, or /compress to try summarizing again."
	// Reply of a turn whose compression timed out while the request was over the window
	compressionTimeoutReply = "Summarizing older messages took too long and made no room, but no message was lost. Start a new session with " +
		"/new, or check the summary model with /settings summaries, then try /compress."
	// Reply of a turn whose compaction left only the reference handoff to answer
	handoffSkipReply = "Older messages were summarized. The last reply was already complete, so the agent waits for your next message."
	// Failure texts a turn ends with when the session can't be made to fit
	overflowCopy = "This session has grown too long for %s, and icebath couldn't summarize enough of it. Start a new session with /new, " +
		"which keeps this one, or try /compress again.\nA model with a bigger context window also works."
	tooLargeCopy = "This session, including its attachments, is too large to send to %s, and icebath couldn't shrink it enough. " +
		"Start a new session with /new, which keeps this one, or try /compress again."
	disabledCopy = "This session is too long for %s, and Shorten long sessions is off, which /settings shorten long sessions turns on. Type " +
		"/compress to summarize it now, /new to start a new session, or pick a model with a bigger context window."
	rejectionCopy = "The model server refused this request as too large, though the session only uses about %s out of the %s tokens that icebath " +
		"expects %s to read, so summarizing would not help. Another request on the same server may have been using its room, or the server " +
		"runs %s with a smaller context window.\nWait a moment and send /retry. If it keeps happening, check the context size set on the server."
	// Replies of a turn whose compression was held off for a moment, which does not count against its attempts
	transientReply = "Summarizing older messages is paused for a moment after an attempt failed. Send your message again shortly, or type " +
		"/compress to try now."
	lockedReply = "This session's older messages are being summarized right now. Send your message again in a moment."
)

func preflightStatus(tokens, threshold int) string {
	return fmt.Sprintf("The session holds about %s tokens, past the %s at which it is summarized. Summarizing older messages now, which can "+
		"take a moment.", strs.Thousands(tokens), strs.Thousands(threshold))
}

func preAPIStatus(tokens int) string {
	return fmt.Sprintf("The session holds about %s tokens, close to what the model can read. Summarizing older messages before the next step.",
		strs.Thousands(tokens))
}

func idleStatus(idle time.Duration, tokens int) string {
	return fmt.Sprintf("The session was idle for %s, so its older messages, about %s tokens, are summarized before the reply.", strs.About(idle),
		strs.Thousands(tokens))
}

func retryTooLargeStatus(tokens, attempt, limit int) string {
	return fmt.Sprintf("The session, at about %s tokens, is too large for the model. Summarizing older messages, try %d of %d.", strs.Thousands(tokens),
		attempt, limit)
}

func retryMessagesStatus(before, after int) string {
	return fmt.Sprintf("Summarized %s into %s. Trying again.", strs.Count(before, "message"), strs.Number(float64(after)))
}

func retryTokensStatus(before, after int) string {
	return "Shrank the session from about " + strs.Thousands(before) + " to about " + strs.Thousands(after) + " tokens. Trying again."
}

// Notice of a session over the trigger whose compression is held off
func blockedWarning(tokens, threshold int, reason string) string {
	return "⚠ The session holds about " + strs.Thousands(tokens) + " tokens, past the " + strs.Thousands(threshold) + " at which it is " +
		"summarized, but summarizing is held off " + heldOff(reason) + ", and the model may stop answering. Type /compress to try now, or /new " +
		"to start a new session."
}

// Why summarizing is held off, to follow "held off": a pause after a failure, a longer one after summaries that made little room, a stop
// after summaries that made none, or the rest of a reply that spent its attempts. Any other reason is the summary engine's own
func heldOff(reason string) string {
	kind, value, _ := strings.Cut(reason, ":")
	left := ""
	if n, err := strconv.ParseFloat(value, 64); err == nil && n > 0 {
		left = " for " + strs.About(time.Duration(n*float64(time.Second)))
	}
	switch kind {
	case "cooldown":
		return left + " after an attempt failed"
	case "structural_backoff":
		return left + " because the last summaries made little room"
	case "ineffective":
		return "because the last summaries made no room"
	case "attempts_exhausted":
		if n, err := strconv.Atoi(value); err == nil && n > 0 {
			return "for the rest of this reply after " + strs.Count(n, "attempt")
		}
		return "for the rest of this reply"
	}
	return "by the summary engine"
}

// How one session's context is kept within its model's window, beside its engine: what the turn spent on it and what it was told
type compaction struct {
	// Compressions the turn ran, which max_attempts bounds
	attempts int
	// Request size the last compression before a model call left, 0 when none ran since that call
	pressure int
	// The passes before a model call stopped shrinking the request, so the turn makes no more of them
	blocked bool
	// The provider refused the request for its size and it was compressed, so the next one is checked before it goes
	overflow bool
	// The last compression gave up for want of progress or time
	timedOut bool
	// Compressions in a row the watchdog gave up on, which no stored compression has cleared since
	stalls int
	// Why the last automatic compression did not run: lock:<holder> while another one runs, transient:<reason> while a cooldown or backoff
	// holds it off. Empty when it ran
	deferred string
	// Kind of the last overflow warning, given once until compression runs again
	warned string
	// Last summary failure the session was told of
	told string
	// When the session last did anything, for the compaction of a session resumed after a long pause
	active time.Time
	// The provider refused its own compaction of the session, so this session no longer asks for it
	nativeOff bool
	// Output cap a refusal of too large an output clamped the next request to, 0 for none
	outputCap int
	// A compression of the session runs now, and the compaction status it shows
	running bool
	status  string
	// The prompt of the turn is to be built again, a compaction having changed what the model holds
	rebuild bool
	// Longest side the pictures of the turn's requests are shrunk to after a provider refused one as too large, 0 for none
	shrink int
	// The pictures of tool results are left out of the turn's requests, the request staying too large with them
	stripTools bool
	// The provider's count of the newest request with the messages it priced, which later sizes start from. nil when none holds since the
	// last change of the messages under it
	usage *contexts.Anchor
	// What counts tokens for the model of the session's newest step, nil before its first
	counter contexts.Counter
}

// Takes the host that counts tokens with each model's own tokenizer
func (a *Agent) Counts(host *tokenizers.Tokenizers) {
	a.tokenizers = host
}

// What counts tokens for the route's model, nil where no host counts them
func (a *Agent) counter(settings *config.Config, route provider.Route) contexts.Counter {
	if a.tokenizers == nil {
		return nil
	}
	return a.tokenizers.Counter(settings, route)
}

// How the tokens of a model of the profile are counted, a sentence: with its own tokenizer, named. Estimated until its tokenizer is
// downloaded. Or estimated, as none of it is published
func (a *Agent) Counting(ctx context.Context, settings *config.Config, name, model string) string {
	instance, ok := a.providers.Instance(settings, name)
	if !ok || a.tokenizers == nil {
		return "Estimated from the length of the text."
	}
	route, err := a.looking()(instance, model)
	if err != nil {
		return "Estimated from the length of the text."
	}
	if by := a.tokenizers.Counter(settings, route).By(); by != "" {
		return "Counted with the model's own tokenizer, " + by + "."
	}
	switch {
	case len(a.tokenizers.Tokenizers(ctx, settings, route)) == 0:
	case !settings.GetBool(tokenizersconfig.Fetch):
		return "Estimated from the text length because Offer downloads is off under Tokenizers."
	default:
		return "Estimated until you agree to download the model's tokenizer, which the session asks at your next message."
	}
	return "Estimated from the text length because this model has no published tokenizer."
}

// What counts tokens for the model of the session's newest step
func (r *run) counted() contexts.Counter {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.cx.counter
}

// Window of the route's model, as icebath knows the model
func (a *Agent) window(ctx context.Context, settings *config.Config, route provider.Route) int {
	if host := a.models.Host(); host != nil && route.Model != "" {
		return host.ContextLength(ctx, settings, route)
	}
	return 0
}

// facts returns everything known about the route's model: what its provider's listing, the profile's overrides, the provider's replies and
// refusals and the models.dev registry state. It is the zero value with the model's id when no models host is registered or the route has
// no model.
func (a *Agent) facts(ctx context.Context, settings *config.Config, route provider.Route) provider.Facts {
	if host := a.models.Host(); host != nil && route.Model != "" {
		return host.Facts(ctx, settings, route)
	}
	return provider.Facts{ID: route.Model}
}

// learn records a fact that the route provider's reply or refusal taught about the route's model. Every later request on the route, in
// this session and in later ones, starts from it.
func (a *Agent) learn(settings *config.Config, route provider.Route, change func(learned *provider.Facts)) {
	if host := a.models.Host(); host != nil && route.Model != "" {
		host.Learn(settings, route, change)
	}
}

// What the session's engine works with for a step of its turn on the route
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
	r.mu.Lock()
	id, oneshot, native := r.sessionID(), r.oneshot, !r.cx.nativeOff
	r.cx.counter = counter
	r.mu.Unlock()
	return &contexts.Env{
		Tokens:     counter,
		Config:     settings,
		Session:    id,
		Store:      store,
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
	}
}

// Engine of the session bound to the env, opened the first time. nil when no engine is registered, and for a route whose provider keeps
// the session's messages itself within the model's window, such as the Codex app
func (a *Agent) engine(r *run, env *contexts.Env) contexts.Engine {
	if a.contexts == nil || a.transports.Holds(env.Route) {
		return nil
	}
	engine := a.contexts.Engine(env.Session)
	if engine == nil {
		engine = a.contexts.Open(env)
		if env.Config.GetBool(contextsconfig.CheckpointRequired) && !a.contexts.Checkpointed(env.Config) {
			log.Warn().Msgf("%s is on but this profile's memory service does not save session checkpoints, so summaries are disabled. "+
				"Turn %s off, or pick a memory service that saves checkpoints in /memory.", contextsconfig.CheckpointRequired,
				contextsconfig.CheckpointRequired)
		}
	} else {
		engine.Bind(env)
	}
	return engine
}

// activity shows what the session's context compaction does, empty once it is done, and the windows then see the session's other activity
// (activityNow). A line marked as a row, and with progress notices on any line, is kept in the transcript as well.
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

// Clears what the session showed it does besides the reply, once the turn goes on
func (a *Agent) settle(r *run, settings *config.Config) {
	a.activity(r, settings, "", false)
}

// Warns once per kind that the session is over the trigger while its compression is held off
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
		a.waitsOn(r, "Summarizing is held off "+heldOff(reason)+".")
	}
	a.tell(r, blockedWarning(tokens, threshold, reason))
}

// Warns once per window that a session with compression off is over the model's window
func (a *Agent) warnUncompressed(r *run, tokens, window int) {
	key := fmt.Sprint("uncompressed:", window)
	r.mu.Lock()
	if r.cx.warned == key {
		r.mu.Unlock()
		return
	}
	r.cx.warned = key
	r.mu.Unlock()
	a.tell(r, fmt.Sprintf("⚠ This session holds about %s tokens, more than the %s the model can read, and Shorten long sessions is off. Type "+
		"/compress to summarize it, or /new to start a new session.", strs.Thousands(tokens), strs.Thousands(window)))
}

// Lets the overflow warnings be given again, once compression runs
func (r *run) rearm() {
	r.mu.Lock()
	r.cx.warned = ""
	r.mu.Unlock()
}

// Records what the session waits on, which the session list shows
func (a *Agent) waitsOn(r *run, text string) {
	store, err := a.store()
	if err != nil {
		return
	}
	if err := store.Update(a.ctx, r.sessionID(), sessions.Change{Activity: &text}); err != nil {
		log.Debug().Str("session", r.sessionID()).Err(err).Msg("Could not record what the session waits on")
	}
}

// Size of a request in tokens, as requestCount gives it
func requestTokens(counter contexts.Counter, system []*sessionsv1.Message, messages []*sessionsv1.Message, definitions []map[string]any) int {
	n, _ := requestCount(counter, system, messages, definitions)
	return n
}

// Size of a request in tokens: the system prompt, the messages and the tool definitions, counted with the model's own tokenizer where
// the counter has it, otherwise estimated. Whether it was counted
func requestCount(counter contexts.Counter, system []*sessionsv1.Message, messages []*sessionsv1.Message, definitions []map[string]any) (int,
	bool) {
	text := ""
	for _, m := range system {
		text += contexts.Text(m) + "\n"
	}
	if counter != nil {
		if n, exact := counter.Request(strings.TrimSuffix(text, "\n"), messages, definitions); exact {
			return n, true
		}
	}
	return contexts.Size(text, messages, definitions), false
}

// Longest the provider is waited for to count a request a decision rests on
const measureWait = 10 * time.Second

// Size of a request in tokens for a decision that rests on the exact number: the provider's count where Ask the provider is on and the
// provider counts requests, otherwise the count from the model's own tokenizer. The estimate given and false where neither counted it
func (a *Agent) measured(ctx context.Context, settings *config.Config, route provider.Route, system, messages []*sessionsv1.Message,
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
	count := a.tokenizers.Measure(ctx, settings, route, tokenizers.Request{System: strings.TrimSuffix(text, "\n"), Messages: messages,
		Tools: definitions})
	if count.How == tokenizers.Estimated {
		return estimate, false
	}
	return count.Tokens, true
}

// System messages of the request with the note that earlier turns were compacted, when the history holds a summary
func noted(system, history []*sessionsv1.Message) []*sessionsv1.Message {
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

// Whether a compression cut the request enough to count: fewer messages, or a twentieth fewer tokens
func shrank(messagesBefore, messagesAfter, tokensBefore, tokensAfter int) bool {
	return messagesAfter < messagesBefore || tokensBefore > 0 && float64(tokensAfter) < float64(tokensBefore)*0.95
}

// Whether another pass before a model call is worth it: still over the trigger after a pass that cut a twentieth of the request
func another(before, after, threshold int) bool {
	return after >= threshold && before > 0 && float64(after) < float64(before)*0.95
}

// Once for each profile a turn runs on in this process, collects the saved tool results that removed sessions pointed at and no message
// names any more, which a collection after a delete left when it could not finish, then deletes the saved tool results of the profile
// older than its sessions are kept, and at least a day, that no message of any session, profile or visibility names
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
		tools.CollectSpill(a.ctx, settings, store)
		tools.Sweep(a.ctx, settings, retention, store)
	}()
}
