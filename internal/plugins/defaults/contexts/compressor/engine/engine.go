package engine

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/spf13/cast"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/contexts"
	contextsconfig "github.com/lotekrelay/icebath/v2/internal/contexts/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Auxiliary task identifier and context window override setting key for summarization.
const (
	Task      = "compression"
	AuxWindow = "context_length"
)

// preparedPasses caps concurrent background summary preparation across all sessions.
const preparedPasses = 2

type kinds struct {
	slots  chan struct{}
	limits limits
}

func Register(registry *contexts.Registry) {
	registry.Register(kinds{slots: make(chan struct{}, preparedPasses), limits: defaultLimits()})
}

func (k kinds) Kinds() []contexts.Kind {
	return []contexts.Kind{{Name: contextsconfig.Compressor, Title: "Built-in summaries",
		About: "Trim old tool output and summarize the middle of a session", Task: Task,
		New: func() contexts.Engine { return &compressor{slots: k.slots, limits: k.limits} }}}
}

// settings stores resolved compression configuration for the bound profile.
type settings struct {
	enabled         bool
	threshold       float64
	thresholdTokens int
	modelThresholds map[string]float64
	targetRatio     float64
	protectFirst    int
	protectLast     int
	minTailUsers    int
	tailMode        string
	abortOnFailure  bool
	prepareAhead    bool
	pruneTokens     int
	pruneMinChars   int
	pruneMinReclaim int
	micro           bool
	microEvery      int
	microDefrag     int
	providerStart   bool
	startNotice     bool
	checkpoint      bool
}

func read(cfg *config.Config) settings {
	s := settings{
		enabled:         cfg.GetBool(contextsconfig.Enabled),
		threshold:       cast.ToFloat64(cfg.Get(contextsconfig.Threshold)),
		thresholdTokens: cfg.GetInt(contextsconfig.ThresholdTokens),
		modelThresholds: map[string]float64{},
		targetRatio:     cast.ToFloat64(cfg.Get(contextsconfig.TargetRatio)),
		protectFirst:    cfg.GetInt(contextsconfig.ProtectFirstN),
		protectLast:     cfg.GetInt(contextsconfig.ProtectLastN),
		minTailUsers:    cfg.GetInt(contextsconfig.MinTailUsers),
		tailMode:        cfg.GetString(contextsconfig.TailMode),
		abortOnFailure:  cfg.GetBool(contextsconfig.AbortOnFailure),
		prepareAhead:    cfg.GetBool(contextsconfig.PrepareAhead),
		pruneTokens:     cfg.GetInt(contextsconfig.PruneTokens),
		pruneMinChars:   cfg.GetInt(contextsconfig.PruneMinChars),
		pruneMinReclaim: cfg.GetInt(contextsconfig.PruneMinReclaim),
		micro:           cfg.GetBool(contextsconfig.MicroCompact),
		microEvery:      cfg.GetInt(contextsconfig.MicroEveryNTurns),
		microDefrag:     cfg.GetInt(contextsconfig.MicroDefragTokens),
		providerStart:   cfg.GetBool(contextsconfig.ProviderStart),
		startNotice:     cfg.GetBool(contextsconfig.ProviderStartNotice),
		checkpoint:      cfg.GetBool(contextsconfig.CheckpointRequired),
	}
	if s.tailMode != contextsconfig.TailLegacy {
		s.tailMode = contextsconfig.TailLean
	}
	// Validate per-model thresholds against the setting schema because raw table values are not pre-clamped.
	var share config.Setting
	if _, table, _ := cfg.Setting(contextsconfig.ModelThresholds); table.Entry != nil && len(table.Entry.Fields) == 1 {
		share = table.Entry.Fields[0]
	}
	for model, value := range cast.ToStringMap(cfg.Get(contextsconfig.ModelThresholds)) {
		if kept, err := share.Check(value); err == nil && kept != nil {
			if n, ok := kept.(float64); ok {
				s.modelThresholds[model] = n
			} else if n, err := cast.ToFloat64E(kept); err == nil {
				s.modelThresholds[model] = n
			}
		}
	}
	if s.checkpoint && s.micro {
		log.Warn().Msg("compression.checkpoint_required is enabled: disabling post-turn micro-compaction so lossy rewrites go through checkpoint-gated compression.")
		s.micro = false
	}
	return s
}

// compressor is the built-in context engine that prunes tool results, preserves head/tail windows, and summarizes middle turns.
type compressor struct {
	contexts.Base
	mu sync.Mutex
	// archives lists the archive files of the last compaction handed back, removed when it settles without being committed.
	archives []string

	s       settings
	store   sessions.Store
	session string
	route   provider.Route
	bound   bool
	window  int
	reserve int
	// start is the provider-declared compaction threshold fraction; announced tracks the last notified Provider start change.
	start     float64
	announced startChange

	// Computed compaction threshold and token budgets.
	basePercent float64
	percent     float64
	threshold   int
	tailBudget  int
	maxSummary  int
	// auxCeiling caps threshold when the summary model's context window is smaller.
	auxCeiling int

	// Provider-reported token counts from the most recent request (-1 immediately after compaction).
	lastPrompt     int
	lastCompletion int
	lastReal       int
	// Estimated post-compaction size and whether the next provider usage count is pending.
	roughAfter   contexts.Sized
	awaitingReal bool
	omitsUsage   bool
	// verify marks that the next real prompt count should be checked against threshold.
	verify       bool
	compressions int
	savings      float64

	// Previous summary body and whether the compacted region contained user turns.
	previous string
	hasUser  *bool
	// fallenBack routes summaries to the main model after an auxiliary model failure.
	fallenBack bool
	lastError  string
	// Failed auxiliary model and error recorded when falling back to the main model.
	auxFailedModel string
	auxFailure     string
	lastAuxModel   string
	// Timestamp when summary prompt construction started.
	building time.Time

	timeoutFailures    int
	truncationFailures int
	overloadAborts     int
	overloadDegraded   bool
	// Terminal summary failures that abort compression regardless of abortOnFailure.
	terminal map[string]bool

	cooldownUntil    time.Time
	persistFailed    bool
	ineffective      int
	recoveryDeadline time.Time
	backoffUntil     time.Time
	backoffLen       int
	prellmSkips      int
	fallbackStreak   int
	probeAt          time.Time

	// Outcome fields for the most recent Compress attempt.
	aborted         bool
	feasibilitySkip bool
	fallbackUsed    bool
	dropped         int
	madeProgress    bool
	aggressive      bool

	pruneRearm contexts.Sized
	// pendingRearm stores the computed prune rearm threshold until the pruned transcript is persisted.
	pendingRearm contexts.Sized
	// rearmBefore saves pruneRearm for rollback if a compaction fails or is rejected.
	rearmBefore contexts.Sized
	reclaimed   string
	// Feasibility check state and last deduplicated user notice.
	feasible bool
	told     string
	// In-flight feasibility check signal, starter cancellation channel, and generation counter.
	probing chan struct{}
	prober  <-chan struct{}
	probe   uint64

	// Attempt generation counter incremented on each Compress or End call.
	attempt uint64
	// Rebase counter incremented on session/route switches and external compactions.
	rebased uint64
	// Per-durable mutation counters, queued store effects, drain state, and queued notices.
	changed  [durables]uint64
	effects  []*effect
	draining bool
	notices  []string

	env *contexts.Env
	// Atomic counterHolder for lock-free token and image cost reads.
	counting atomic.Value
	// Shared concurrency semaphore for background prepared summaries.
	slots chan struct{}
	// Timeout and backoff bounds.
	limits   limits
	micro    microState
	prepared *preparedState
	record   contexts.Record
	notify   func(string)
}

func (c *compressor) Bind(env *contexts.Env) {
	c.mu.Lock()
	s := read(env.Config)
	changed := c.bound && routeKey(env.Route) != routeKey(c.route)
	sessionChanged := env.Session != c.session || env.Store != c.store
	c.env, c.notify = env, env.Notify
	c.counting.Store(counterHolder{counter: env.Tokens, image: env.Image})
	if changed {
		// Invalidate any in-flight feasibility check for the previous route.
		c.auxCeiling, c.feasible = 0, false
		c.probe++
	}
	var notice *startChange
	if !c.bound || changed || env.Window != c.window || env.Reserve != c.reserve || env.StartShare != c.start || !sameSettings(s, c.s) {
		c.s, c.route, c.window, c.reserve, c.start = s, env.Route, env.Window, env.Reserve, env.StartShare
		c.rebudget()
		notice = c.announce()
	}
	// Switch store and session before resetting route-scoped guards so resets apply to the new session.
	if sessionChanged {
		c.store, c.session = env.Store, env.Session
	}
	if changed {
		c.lastPrompt, c.lastCompletion = 0, 0
		c.resetUsagePairing()
		c.setIneffective(0)
		c.prellmSkips = 0
		c.fallbackStreak = 0
		c.persistFallback()
		c.liftCooldown()
		c.resetOverload()
		c.verify, c.madeProgress = false, false
		c.pruneRearm, c.pendingRearm, c.reclaimed = contexts.Sized{}, contexts.Sized{}, ""
		c.clearRunway()
		c.rebased++
	}
	c.bound = true
	if c.s.prepareAhead && c.prepared == nil {
		c.prepared = &preparedState{}
	}
	if !c.s.prepareAhead && c.prepared != nil {
		c.prepared.discard("prepare ahead turned off")
		c.prepared = nil
	}
	c.mu.Unlock()
	ctx, cancel := c.detached()
	defer cancel()
	c.flush(ctx)
	if sessionChanged {
		c.load(ctx)
	}
	if notice != nil {
		c.tellStart(*notice, env.Config, env.Notify)
	}
}

func sameSettings(a, b settings) bool {
	if len(a.modelThresholds) != len(b.modelThresholds) {
		return false
	}
	for k, v := range a.modelThresholds {
		if b.modelThresholds[k] != v {
			return false
		}
	}
	a.modelThresholds, b.modelThresholds = nil, nil
	return fmt.Sprint(a) == fmt.Sprint(b)
}

func routeKey(route provider.Route) string {
	return strings.Join([]string{route.Provider, route.Model, strings.TrimRight(route.BaseURL, "/"), string(route.Mode)}, "\x00")
}

// rebudget recalculates threshold, tailBudget, and maxSummary from the current window and settings.
func (c *compressor) rebudget() {
	c.basePercent = c.sharePercent(true)
	c.percent = effectivePercent(c.window, c.basePercent)
	c.threshold = c.triggerAt(c.basePercent)
	c.tailBudget = c.computeTailBudget()
	c.maxSummary = min(int(float64(c.window)*0.05), summaryTokensCeiling)
	c.logInit()
}

// cap returns the configured token threshold clamped to window, or 0 if unset.
func (c *compressor) cap() int {
	if c.s.thresholdTokens <= 0 {
		return 0
	}
	return min(c.s.thresholdTokens, c.window)
}

func (c *compressor) logInit() {
	if c.bound {
		return
	}
	log.Info().Msgf("Context compressor initialized: model=%s context_length=%d threshold=%d (%.0f%%) target_ratio=%.0f%% tail_budget=%d "+
		"provider=%s base_url=%s", c.route.Model, c.window, c.threshold, c.percent*100, c.s.targetRatio*100, c.tailBudget,
		orNone(c.route.Provider), orNone(c.route.Shown()))
}

func orNone(s string) string {
	if s == "" {
		return "none"
	}
	return s
}

// computeTailBudget returns the protected tail token budget, clamped to tailMaxContextFraction of window.
func (c *compressor) computeTailBudget() int {
	budget := int(float64(c.threshold) * c.s.targetRatio)
	if c.s.tailMode == contextsconfig.TailLean {
		budget = leanTailBudget(c.window, c.threshold)
	}
	if c.window > 0 {
		budget = min(budget, int(float64(c.window)*tailMaxContextFraction))
	}
	return max(1, budget)
}

func (c *compressor) Observe(usage *provider.Usage) bool {
	c.mu.Lock()
	if usage == nil {
		// Without usage data, clear pending verification so later estimates do not wait on a missing count.
		if c.awaitingReal || c.verify {
			c.lastPrompt, c.lastCompletion = 0, 0
			c.verify, c.awaitingReal = false, false
		}
		c.omitsUsage = true
		c.mu.Unlock()
		return false
	}
	pending := c.verify
	c.lastPrompt, c.lastCompletion = int(usage.Prompt()), int(usage.Output)
	c.realVerdict()
	c.verify, c.awaitingReal = false, false
	cleared := pending && 0 < c.lastPrompt && c.lastPrompt < c.threshold
	c.mu.Unlock()
	ctx, cancel := c.detached()
	defer cancel()
	c.flush(ctx)
	return cleared
}

// realVerdict checks the provider prompt count against threshold and updates the ineffective-compaction counter.
func (c *compressor) realVerdict() {
	if c.lastPrompt <= 0 {
		return
	}
	c.lastReal, c.omitsUsage = c.lastPrompt, false
	if c.lastPrompt < c.threshold {
		c.setIneffective(0)
	}
	if !c.verify {
		return
	}
	if c.lastPrompt >= c.threshold {
		c.setIneffective(c.ineffective + 1)
		log.Warn().Msgf("Compaction did not clear the threshold: %d real tokens still >= %d. The incompressible prompt (system prompt + "+
			"tool schemas) may already exceed it, in which case shrinking messages cannot help. ineffective_compression_count=%d",
			c.lastPrompt, c.threshold, c.ineffective)
		return
	}
	c.setIneffective(0)
}

func (c *compressor) resetUsagePairing() {
	c.lastReal, c.roughAfter = 0, contexts.Sized{}
	c.awaitingReal, c.omitsUsage = false, false
}

func (c *compressor) Defer(tokens int) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if tokens < c.threshold {
		return false
	}
	if c.awaitingReal {
		return true
	}
	if c.lastReal >= c.threshold {
		return false
	}
	return !c.omitsUsage
}

func (c *compressor) Due(ctx context.Context, tokens int) (bool, string) {
	// If feasibility fails here, the next Compress call will re-run the check.
	if tokens >= minimumWindow {
		c.mu.Lock()
		env := c.env
		c.mu.Unlock()
		if err := c.feasibility(ctx, env); err != nil {
			log.Debug().Err(err).Msg("Deferring summary model context window check to next compression")
		}
	}
	c.mu.Lock()
	under := tokens < c.threshold
	c.mu.Unlock()
	if under {
		return false, ""
	}
	if why := c.blocked(ctx, false); why != "" {
		return false, why
	}
	return true, ""
}

func (c *compressor) Compressible(messages []*sessionsv1.Message) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	start := alignForward(messages, c.headSize(messages))
	return start < c.tailCut(messages, start, c.tailBudget, true)
}

func (c *compressor) Announce(_, text string) string {
	return text
}

func (c *compressor) Compressed(previous, next string) {
	if previous == next {
		return
	}
	c.mu.Lock()
	streak, ineffective, overload, probe := c.fallbackStreak, c.ineffective, c.overloadAborts, c.probeAt
	c.session = next
	c.mu.Unlock()
	ctx, cancel := c.detached()
	defer cancel()
	c.load(ctx)
	c.mu.Lock()
	if c.session == next {
		c.fallbackStreak, c.ineffective, c.overloadAborts = streak, ineffective, overload
		c.touch(keptFallback, keptIneffective, keptOverload)
		c.persist()
		c.setProbeAt(probe)
	}
	c.mu.Unlock()
	c.flush(ctx)
}

func (c *compressor) Turn(messages []*sessionsv1.Message) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.liftBackoff(len(messages))
}

// splitFailureCooldown is the cooldown duration after a session split persistence failure.
const splitFailureCooldown = 60 * time.Second

func (c *compressor) Settled(outcome contexts.Outcome) {
	c.mu.Lock()
	elsewhere := false
	switch {
	// Micro-compaction rewrites settle their own pass only, not full compaction state.
	case outcome.Finished:
		c.microSettled(outcome)
	case outcome.Elsewhere:
		if elsewhere = outcome.Stored; elsewhere {
			c.compactedElsewhere(outcome.Size)
		}
	default:
		c.settled(outcome)
	}
	// Archives of a compaction that was not committed point nowhere, so they are removed (archives.go).
	var discarded []string
	if !outcome.Finished && !outcome.Elsewhere {
		if !outcome.Stored {
			discarded = c.archives
		}
		c.archives = nil
	}
	c.mu.Unlock()
	tools.DiscardArchives(discarded)
	ctx, cancel := c.detached()
	defer cancel()
	c.flush(ctx)
	if elsewhere {
		c.tookElsewhere(ctx)
	}
}

// settled updates compressor state for the persistence outcome of the last Compress call. Caller must hold c.mu.
func (c *compressor) settled(outcome contexts.Outcome) {
	// Consume madeProgress once so repeated Settled calls do not double-count.
	made := c.madeProgress
	c.madeProgress = false
	switch {
	case outcome.Unchanged:
		c.structuralNoOp("compaction returned the transcript unchanged (no_progress)", 0)
	// Restore pruneRearm in memory only since this attempt never persisted its new value.
	case outcome.Refused:
		c.rejected()
		c.pruneRearm = c.rearmBefore
	// Stale or failed store commits enter failure cooldown rather than tripping the ineffective guard.
	case outcome.Failure != "" || outcome.Stale:
		c.pruneRearm = c.rearmBefore
		c.holdOff(splitFailureCooldown, "Failed to persist session split after summary: "+
			cmp.Or(outcome.Failure, "session modified during summarization"))
	case outcome.Stored:
		c.roughAfter = outcome.Size
		c.lastPrompt, c.lastCompletion = -1, 0
		c.awaitingReal = true
		c.clearRunway()
		if made {
			c.completed(c.fallbackUsed, c.feasibilitySkip)
		}
	}
}

// compactedElsewhere synchronizes local state after an external engine persisted a compaction for this session. Caller must hold c.mu.
func (c *compressor) compactedElsewhere(tokens contexts.Sized) {
	c.roughAfter = tokens
	c.lastPrompt, c.lastCompletion = -1, 0
	c.awaitingReal, c.verify = true, true
	c.backoffUntil = time.Time{}
	c.compressions++
	c.micro.resetCursor()
	c.pruneRearm, c.pendingRearm, c.reclaimed = contexts.Sized{}, contexts.Sized{}, ""
	// Clear persisted prune rearm and cold credit just as a local compaction does.
	c.clearRunway()
	c.previous, c.hasUser = "", nil
	c.rebased++
}

// tookElsewhere refreshes cooldown and streak counters persisted by an external compaction, preserving newer local mutations.
func (c *compressor) tookElsewhere(ctx context.Context) {
	c.mu.Lock()
	store, session, marks := c.store, c.session, c.changed
	c.mu.Unlock()
	if store == nil || session == "" {
		return
	}
	c.cooldown(ctx, true)
	counters, err := store.Counters(ctx, session)
	if err != nil {
		log.Debug().Str("session", session).Err(err).Msg("compression counters lookup failed")
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.store != store || c.session != session {
		return
	}
	if c.changed[keptFallback] == marks[keptFallback] {
		c.fallbackStreak = counters.Fallback
	}
	if c.changed[keptIneffective] == marks[keptIneffective] {
		c.ineffective = counters.Ineffective
	}
	if c.changed[keptOverload] == marks[keptOverload] {
		c.overloadAborts = counters.Overload
	}
}

func (c *compressor) Pruned(stored, kept bool) {
	c.mu.Lock()
	rearm := c.pendingRearm
	c.pendingRearm = contexts.Sized{}
	if stored {
		c.reclaimed = ""
		if rearm.Tokens != 0 {
			c.pruneRearm = rearm
			c.touch(keptRunway)
			// Persist rearm directly when the message rewrite did not include model config patches.
			if !kept {
				c.storeRunway(c.pruneRearm)
			}
		}
	}
	c.mu.Unlock()
	ctx, cancel := c.detached()
	defer cancel()
	c.flush(ctx)
}

func (c *compressor) TimedOut(failure, kind string, idle time.Duration) {
	c.recordTimeout(failure, kind, idle)
}

func (c *compressor) Start(env *contexts.Env) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.notify = env.Notify
}

func (c *compressor) End([]*sessionsv1.Message) {
	c.mu.Lock()
	defer c.mu.Unlock()
	// Invalidate any in-flight compression attempt for the ended session.
	c.attempt++
	c.rebased++
	c.resetSession()
}

// resetSession clears session-scoped summarization state, guards, and prepared summaries.
func (c *compressor) resetSession() {
	if c.prepared != nil {
		c.prepared.discard("session boundary")
	}
	c.previous, c.hasUser, c.lastError = "", nil, ""
	c.auxFailedModel, c.auxFailure, c.lastAuxModel = "", "", ""
	c.timeoutFailures, c.truncationFailures, c.overloadAborts = 0, 0, 0
	c.overloadDegraded = false
	c.terminal = nil
	c.dropped, c.fallbackUsed, c.feasibilitySkip = 0, false, false
	c.savings = 100
	c.ineffective, c.prellmSkips, c.fallbackStreak = 0, 0, 0
	c.recoveryDeadline, c.backoffUntil, c.probeAt, c.cooldownUntil = time.Time{}, time.Time{}, time.Time{}, time.Time{}
	c.backoffLen = 0
	c.verify, c.madeProgress, c.persistFailed = false, false, false
	c.aborted = false
	c.resetUsagePairing()
	c.pruneRearm, c.pendingRearm, c.reclaimed = contexts.Sized{}, contexts.Sized{}, ""
	c.touch(keptFallback, keptIneffective, keptOverload, keptRecovery, keptCooldown, keptProbe, keptRunway)
}

func (c *compressor) Status() contexts.Status {
	c.mu.Lock()
	defer c.mu.Unlock()
	status := contexts.Status{Prompt: max(c.lastPrompt, 0), Window: c.window, Threshold: c.threshold, Percent: c.percent, Compressions: c.compressions,
		Savings: c.savings, Measured: c.lastPrompt > 0, Blocked: c.blockReasonQuiet(), Awaiting: c.awaitingReal,
		After: c.roughAfter.At(c.imageTokens()), Target: c.s.targetRatio, Stalls: c.timeoutFailures}
	c.edge(&status)
	if without, ok := c.moved(); ok {
		status.Lines = append(status.Lines, fmt.Sprintf("Provider start: %s tokens instead of %s", strs.Thousands(c.threshold), strs.Thousands(without)))
	}
	if c.s.micro && c.micro.passes > 0 {
		status.Lines = append(status.Lines, fmt.Sprintf("Running summary: %s, about %s tokens saved", strs.Count(c.micro.passes, "pass"),
			strs.Thousands(c.micro.saved)))
	}
	if c.fallbackStreak >= 2 {
		status.Lines = append(status.Lines, fmt.Sprintf("Summary model disabled after %s consecutive fallbacks to a deterministic summary.",
			strs.Count(c.fallbackStreak, "summary")))
	}
	return status
}

// kept snapshots compressor state before an attempt so Snapshot's rollback function can undo uncommitted changes.
type kept struct {
	previous                          string
	hasUser                           *bool
	compressions                      int
	savings                           float64
	cooldownUntil                     time.Time
	verify, madeProgress              bool
	persistFailed                     bool
	lastError                         string
	timeoutFailures, truncationFailed int
	dropped                           int
	fallbackUsed, aborted             bool
	terminal                          map[string]bool
	overloadAborts                    int
	overloadDegraded                  bool
	auxFailedModel, auxFailure        string
	lastAuxModel                      string
	fallenBack                        bool
	pruneRearm                        contexts.Sized
	// Snapshot baseline for rebased and local overload counter mutations.
	rebased, overload uint64
	// Store and session associated with the snapshotted guards.
	store   sessions.Store
	session string
}

// Snapshot captures compressor state and returns a rollback function that restores uncommitted attempt changes without clobbering
// external compactions or session switches.
func (c *compressor) Snapshot() func() {
	ctx, cancel := c.detached()
	defer cancel()
	// Read stored cooldown and counters before capturing in-memory state.
	durable, known, counters, counted, store, session := c.storedGuards(ctx)
	c.mu.Lock()
	saved := kept{previous: c.previous, hasUser: c.hasUser, compressions: c.compressions, savings: c.savings, cooldownUntil: c.cooldownUntil,
		verify: c.verify, madeProgress: c.madeProgress, persistFailed: c.persistFailed, lastError: c.lastError, timeoutFailures: c.timeoutFailures,
		truncationFailed: c.truncationFailures, dropped: c.dropped, fallbackUsed: c.fallbackUsed, aborted: c.aborted, terminal: maps.Clone(c.terminal),
		overloadAborts: c.overloadAborts, overloadDegraded: c.overloadDegraded, auxFailedModel: c.auxFailedModel, auxFailure: c.auxFailure,
		lastAuxModel: c.lastAuxModel, fallenBack: c.fallenBack, pruneRearm: c.pruneRearm, rebased: c.rebased, overload: c.changed[keptOverload],
		store: store, session: session}
	c.mu.Unlock()
	return func() {
		c.mu.Lock()
		c.savings, c.madeProgress = saved.savings, saved.madeProgress
		c.dropped, c.fallbackUsed, c.aborted, c.terminal = saved.dropped, saved.fallbackUsed, saved.aborted, saved.terminal
		c.overloadDegraded = saved.overloadDegraded
		c.auxFailedModel, c.auxFailure, c.lastAuxModel, c.fallenBack = saved.auxFailedModel, saved.auxFailure, saved.lastAuxModel, saved.fallenBack
		if c.store == saved.store && c.session == saved.session {
			c.cooldownUntil, c.persistFailed = saved.cooldownUntil, saved.persistFailed
			c.lastError, c.timeoutFailures, c.truncationFailures = saved.lastError, saved.timeoutFailures, saved.truncationFailed
			c.touch(keptCooldown)
			// Roll back overload count only if this attempt incremented it.
			if c.changed[keptOverload] != saved.overload {
				c.overloadAborts = saved.overloadAborts
				if c.rebased != saved.rebased && counted {
					c.overloadAborts = counters.Overload
				}
				c.touch(keptOverload)
				c.storeCounter(sessions.CounterOverload, c.overloadAborts)
			}
			c.restoreCooldown(durable, known)
		}
		// Skip restoring rolling-summary and rearm state if rebased by a route change or external compaction.
		if c.rebased == saved.rebased {
			c.previous, c.hasUser, c.compressions, c.verify = saved.previous, saved.hasUser, saved.compressions, saved.verify
			// Restore pruneRearm in memory only; the store write was not committed.
			c.pruneRearm = saved.pruneRearm
		}
		c.mu.Unlock()
		ctx, cancel := c.detached()
		defer cancel()
		c.flush(ctx)
	}
}
