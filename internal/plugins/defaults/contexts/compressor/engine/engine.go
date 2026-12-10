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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/contexts"
	contextsconfig "github.com/nickheyer/icebath/v2/internal/contexts/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Aux task the summaries run as, and its setting of the context window of its model, when what icebath knows of it is wrong
const (
	Task      = "compression"
	AuxWindow = "context_length"
)

// Summaries prepared in the background at once, over every session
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

// Settings the compressor follows, as the session's profile sets them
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
	// The base leaves the shares inside the table as written, so each is held to the declared field's bounds here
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
		log.Warn().Msg("compression.checkpoint_required is enabled: post-turn micro-compaction is disabled for this agent so every lossy " +
			"rewrite passes through the checkpoint-gated compressor.")
		s.micro = false
	}
	return s
}

// Built in context engine: prunes old tool results, keeps the head and the tail and summarises the middle
type compressor struct {
	contexts.Base
	mu sync.Mutex

	s       settings
	store   sessions.Store
	session string
	route   provider.Route
	bound   bool
	window  int
	reserve int
	// start is the window share that the model's provider declares, which replaces the Start at setting. announced is the Provider start
	// change that this engine last checked against the profile's notices.
	start     float64
	announced startChange

	// Trigger share after the per model table, then after the floor of small windows, and the trigger and budgets in tokens
	basePercent float64
	percent     float64
	threshold   int
	tailBudget  int
	maxSummary  int
	// Window of the summarising model when it is below the trigger, which then holds the trigger down
	auxCeiling int

	// Prompt and output of the newest call as the provider counted them, -1 for the prompt right after a compaction
	lastPrompt     int
	lastCompletion int
	lastReal       int
	// Rough size the transcript had right after the last compaction, and whether the provider's count of it is still awaited
	roughAfter   contexts.Sized
	awaitingReal bool
	omitsUsage   bool
	// The next real count is the first after a compaction, which tells whether it cleared the trigger
	verify       bool
	compressions int
	savings      float64

	// Body of the summary the next one updates, and whether the summarised region held a turn of the user
	previous string
	hasUser  *bool
	// The configured summarising model failed, so summaries run on the main model until one succeeds
	fallenBack bool
	lastError  string
	// Summarising model that failed while the main model stood in, and how
	auxFailedModel string
	auxFailure     string
	lastAuxModel   string
	// When the summary being built started, which the time to its call is counted from
	building time.Time

	timeoutFailures    int
	truncationFailures int
	overloadAborts     int
	overloadDegraded   bool
	// Failures of the summary that abort a compression whatever the settings say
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

	// Outcome of the last attempt
	aborted         bool
	feasibilitySkip bool
	fallbackUsed    bool
	dropped         int
	madeProgress    bool
	aggressive      bool

	pruneRearm contexts.Sized
	// Early trim runway the last prune moves to once its messages are stored, 0 while no prune waits
	pendingRearm contexts.Sized
	// Early trim runway before the attempt, put back when its result is not stored
	rearmBefore contexts.Sized
	reclaimed   string
	// Whether the summarising model was checked to take what the trigger lets through, and the last thing told of it
	feasible bool
	told     string
	// The check of the summarising model running, closed once it ended, nil when none runs, and the end of the caller that started it. probe
	// counts the routes the engine was bound to and the checks given up, so a check of a route the engine left takes no effect
	probing chan struct{}
	prober  <-chan struct{}
	probe   uint64

	// Generation of the newest compression attempt, which each Compress claims. An attempt whose context ended or that a later one took
	// the place of writes nothing more
	attempt uint64
	// Times the engine took what another engine stored or another session holds, which a snapshot taken before puts back only in part
	rebased uint64
	// Local changes of each value the session keeps in the store, store writes queued in order and whether a caller runs them, and notices
	// for the user told once the lock is let go
	changed  [durables]uint64
	effects  []*effect
	draining bool
	notices  []string

	env *contexts.Env
	// The counter of the bound session, a counterHolder
	counting atomic.Value
	// Slots of the summaries prepared in the background, shared by every session
	slots chan struct{}
	// Bounds of the engine's waits (bounds)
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
		// A check of the summarising model that runs for the route left takes no effect
		c.auxCeiling, c.feasible = 0, false
		c.probe++
	}
	var notice *startChange
	if !c.bound || changed || env.Window != c.window || env.Reserve != c.reserve || env.StartShare != c.start || !sameSettings(s, c.s) {
		c.s, c.route, c.window, c.reserve, c.start = s, env.Route, env.Window, env.Reserve, env.StartShare
		c.rebudget()
		notice = c.announce()
	}
	// What a new route starts over is stored for the session bound now, never for the one left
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

// Derives the trigger and the budgets from the window, the model's share and the caps
func (c *compressor) rebudget() {
	c.basePercent = c.sharePercent(true)
	c.percent = effectivePercent(c.window, c.basePercent)
	c.threshold = c.triggerAt(c.basePercent)
	c.tailBudget = c.computeTailBudget()
	c.maxSummary = min(int(float64(c.window)*0.05), summaryTokensCeiling)
	c.logInit()
}

// Configured cap of the trigger held to the window, 0 for none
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

// Protected tail budget: a clamped window of the recency in lean mode, a share of the trigger otherwise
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
		// No count can judge the compaction before, so its verdict is settled as a reply with usage settles it: later counts are not
		// charged to it, and the estimate no longer waits on a count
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

// Pairs the provider's count with the verdict of the last compaction: one that left the request over the trigger strikes the guard
// against compressions that can't help, one under it clears the strikes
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
	// A check that fails here is run again by the compression
	if tokens >= minimumWindow {
		c.mu.Lock()
		env := c.env
		c.mu.Unlock()
		if err := c.feasibility(ctx, env); err != nil {
			log.Debug().Err(err).Msg("The check of the summary model's window is left to the next compression")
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

// Wait after a compression could not be stored, the first rung of the timeout ladder
const splitFailureCooldown = 60 * time.Second

func (c *compressor) Settled(outcome contexts.Outcome) {
	c.mu.Lock()
	elsewhere := false
	switch {
	// The rewrite of a micro pass settles that pass alone and is never a summary's
	case outcome.Finished:
		c.microSettled(outcome)
	case outcome.Elsewhere:
		if elsewhere = outcome.Stored; elsewhere {
			c.compactedElsewhere(outcome.Size)
		}
	default:
		c.settled(outcome)
	}
	c.mu.Unlock()
	ctx, cancel := c.detached()
	defer cancel()
	c.flush(ctx)
	if elsewhere {
		c.tookElsewhere(ctx)
	}
}

// Settles the result of the last Compress. Called with the lock held
func (c *compressor) settled(outcome contexts.Outcome) {
	// A summary counts once, so no later settlement counts it again
	made := c.madeProgress
	c.madeProgress = false
	switch {
	case outcome.Unchanged:
		c.structuralNoOp("compaction returned the transcript unchanged (no_progress)", 0)
	// The runway comes back in memory alone, as the attempt never stored the one it set aside
	case outcome.Refused:
		c.rejected()
		c.pruneRearm = c.rearmBefore
	// A store the session moved on from fails as any other store does, never as a summary that would grow the transcript
	case outcome.Failure != "" || outcome.Stale:
		c.pruneRearm = c.rearmBefore
		c.holdOff(splitFailureCooldown, "The session could not be split after its summary: "+
			cmp.Or(outcome.Failure, "the session changed while it was summarized"))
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

// Takes a compaction of the session another engine made and stored as one of its own would leave it: the provider's count of what is
// left awaited and checked against the trigger, the backoff of a transcript that could not change lifted, the rolling summary and the trim
// runway started over, and the summary to build on read back from the transcript. tookElsewhere then reads the wait and streaks that engine
// stored. Called with the lock held
func (c *compressor) compactedElsewhere(tokens contexts.Sized) {
	c.roughAfter = tokens
	c.lastPrompt, c.lastCompletion = -1, 0
	c.awaitingReal, c.verify = true, true
	c.backoffUntil = time.Time{}
	c.compressions++
	c.micro.resetCursor()
	c.pruneRearm, c.pendingRearm, c.reclaimed = contexts.Sized{}, contexts.Sized{}, ""
	// The stored runway and the credit of the trims before the compaction are cleared as a compaction of this engine clears them
	c.clearRunway()
	c.previous, c.hasUser = "", nil
	c.rebased++
}

// Reads the wait and the streaks another engine stored with the compaction it stored, those changed here while the store was read left as
// they are. Called without the lock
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
			// A prune stored without its settings in the same write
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
	// A compression still running for the session that ended writes nothing more
	c.attempt++
	c.rebased++
	c.resetSession()
}

// Forgets what belongs to the session's conversation: the summary it builds on, the failures, streaks and the prepared summary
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
		status.Lines = append(status.Lines, fmt.Sprintf("The summary model is set aside after %s in a row that fell back to a short stand-in.",
			strs.Count(c.fallbackStreak, "summary")))
	}
	return status
}

// Bookkeeping of the compressor an attempt changes, kept to put back when the attempt is given up before it is stored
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
	// Times the engine was rebased, and the local changes of the overload count, when the snapshot was taken
	rebased, overload uint64
	// Store and session the guards were read from
	store   sessions.Store
	session string
}

// Puts the attempt's bookkeeping back as it was before, for a compression given up before it was stored. A compaction another engine
// stored, or another session the engine took, since the snapshot keeps what it set: the summary to build on, the count of compactions, the
// verdict awaited and the trim runway stay, and the guards come back only on the session they were read from. Of what the session stores,
// only the failure cooldown and an overload count the attempt moved are written back, as no attempt changes the rest
func (c *compressor) Snapshot() func() {
	ctx, cancel := c.detached()
	defer cancel()
	// The stored cooldown and counters are read exactly as they are, so the rollback puts them back as they were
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
			// The overload count comes back only when the attempt moved it, as the store counted it before the attempt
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
		// The rolling summary is not put back: a summary that started it over leaves the next pass to read it back from the transcript
		if c.rebased == saved.rebased {
			c.previous, c.hasUser, c.compressions, c.verify = saved.previous, saved.hasUser, saved.compressions, saved.verify
			// The attempt set the runway aside in memory alone, so it comes back there
			c.pruneRearm = saved.pruneRearm
		}
		c.mu.Unlock()
		ctx, cancel := c.detached()
		defer cancel()
		c.flush(ctx)
	}
}
