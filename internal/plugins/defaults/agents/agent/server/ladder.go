package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/ladder"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	runs "github.com/lotekrelay/icebath/v2/internal/runner"
	surfaces "github.com/lotekrelay/icebath/v2/internal/surface"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// errSteered indicates user steering arrived during provider backoff, so the step must be rebuilt.
var errSteered = errors.New("Steering arrived while waiting for the provider, retrying step.")

// Failure classification values reported in Outlasted.
const (
	FailureOverloaded = "overloaded"
	FailureOutage     = "outage"
	FailureLimited    = "limited"
	FailureUnreached  = "unreached"
)

// Wait outcome values reported in Outlasted.
const (
	// Provider responded successfully.
	OutcomeRecovered = "recovered"
	// icebath exhausted waits or budget, or provider reset exceeds the wait limit.
	OutcomeGaveUp = "gave_up"
	// User stopped, steered, sent a new message, closed the session, or server shut down.
	OutcomeStopped = "stopped"
)

// failureName returns the label that Outlasted reports for a ladder failure, and "" for any other failure.
func failureName(failure ladder.Failure) string {
	switch failure {
	case ladder.Overloaded:
		return FailureOverloaded
	case ladder.Outage:
		return FailureOutage
	case ladder.Limited:
		return FailureLimited
	case ladder.Unreached:
		return FailureUnreached
	}
	return ""
}

// Outage describes a session currently waiting for a failing provider to recover.
type Outage struct {
	Session, Profile string
	// User-facing failure summary, e.g. "OpenRouter is overloaded".
	Failure string
	// Current retry attempt (1-based) and maximum retry count.
	Wait, Waits int
	// Time waiting started and scheduled time for the next attempt.
	Since, Next time.Time
}

// Outlasted summarizes the completed backoff wait sequence for a session.
type Outlasted struct {
	Profile string
	// Last failure kind and final outcome (Failure* and Outcome* constants).
	Failure, Outcome string
	// Number of waits performed and total elapsed wait duration.
	Waits  int
	Waited time.Duration
}

// outages tracks sessions currently waiting in provider backoff.
type outages struct {
	mu       sync.Mutex
	sessions map[string]Outage
}

func (o *outages) set(outage Outage) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.sessions == nil {
		o.sessions = map[string]Outage{}
	}
	o.sessions[outage.Session] = outage
}

func (o *outages) drop(session string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	delete(o.sessions, session)
}

// Outages returns active provider outages for profile (or all profiles if empty), oldest first.
func (a *Agent) Outages(profile string) []Outage {
	a.outages.mu.Lock()
	var out []Outage
	for _, outage := range a.outages.sessions {
		if profile == "" || outage.Profile == profile {
			out = append(out, outage)
		}
	}
	a.outages.mu.Unlock()
	slices.SortFunc(out, func(x, y Outage) int { return cmp.Or(x.Since.Compare(y.Since), strings.Compare(x.Session, y.Session)) })
	return out
}

// Outlasting registers a callback invoked when a session's backoff sequence ends.
func (a *Agent) Outlasting(tell func(Outlasted)) {
	a.hearing.mu.Lock()
	defer a.hearing.mu.Unlock()
	a.hearing.outlasted = tell
}

// unwatched holds time limits and rerun policy for unattended runs such as scheduled jobs.
type unwatched struct {
	until time.Time
	// When true, the caller can reschedule later if the provider is unreachable before any model call succeeds.
	rerun bool
}

type unwatchedKey struct{}

// unwatching attaches unattended limits from job to ctx, returning ctx unchanged for interactive runs.
func unwatching(ctx context.Context, job *runs.Run) context.Context {
	if !job.Unattended {
		return ctx
	}
	u := &unwatched{rerun: job.Rerun}
	if job.Limit > 0 {
		u.until = job.Started.Add(job.Limit)
	}
	return context.WithValue(ctx, unwatchedKey{}, u)
}

// rerunLater reports whether an unreachable provider should be deferred to the caller to rerun later.
func (a *Agent) rerunLater(ctx context.Context, r *run, failure ladder.Failure) bool {
	u := unwatchedOf(ctx)
	if failure != ladder.Unreached || u == nil || !u.rerun {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.spent.calls == r.turnCalls
}

// unwatchedOf returns the unattended limits from ctx, or nil if interactive.
func unwatchedOf(ctx context.Context) *unwatched {
	u, _ := ctx.Value(unwatchedKey{}).(*unwatched)
	return u
}

// scoped wraps a context factory so the returned context preserves u.
func (u *unwatched) scoped(scope func(context.Context) context.Context) func(context.Context) context.Context {
	return func(ctx context.Context) context.Context {
		if scope != nil {
			ctx = scope(ctx)
		}
		return context.WithValue(ctx, unwatchedKey{}, u)
	}
}

// Labels for the time limit bounding a backoff wait.
const (
	limitReply    = "The reply time limit"
	limitRun      = "The run time limit"
	limitSubagent = "The subagent idle limit"
)

// climb holds state for one request's provider backoff sequence.
type climb struct {
	steps *ladder.Ladder
	// Active deadline limit label, or empty if none.
	limit string
	// True for unattended runs or subagents, which use RecoveryUnattended.
	unwatched bool
	// Most recent failure kind.
	failure ladder.Failure
	// Queue sequence number at wait start. Newer user messages end the wait.
	since int
	began time.Time
}

// outlast runs ask and, on retryable provider outages or rate limits after retries and fallbacks are exhausted, backs off along the
// configured recovery ladder. It notifies the session, updates countdown status, and stops early on cancellation, steering, new user
// messages, or deadline exhaustion.
func (a *Agent) outlast(ctx context.Context, r *run, settings *config.Config, instance provider.Instance, route provider.Route,
	deadline time.Time, steerable bool, build func(provider.Instance, provider.Route) *provider.Request) (*provider.Response, provider.Route, error) {
	// Reset recovery backoff state for this call block.
	r.recovery.begin()
	// The last request sent is captured so failure dumps reflect what went out.
	last := &lastAttempt{}
	build = last.keeping(r.withoutRefused(build))
	var c *climb
	for {
		response, served, err := a.ask(ctx, r, settings, instance, route, steerable, build)
		if err == nil {
			if c != nil {
				label := cmp.Or(a.providerTitle(settings, served.Provider), "The provider")
				a.tell(r, fmt.Sprintf("%s is responding again after waiting %s.", label, strs.About(c.steps.Waited())))
				a.outlasted(r, c, OutcomeRecovered)
			}
			return response, served, nil
		}
		// Stop waiting immediately on cancellation or steering.
		if ctx.Err() != nil || errors.Is(err, errSteered) {
			a.outlasted(r, c, OutcomeStopped)
			return nil, served, err
		}
		// User correction interrupted the request, so retry the step directly (redirect.go).
		if errors.Is(err, errRedirected) {
			a.outlasted(r, c, OutcomeStopped)
			return nil, served, err
		}
		failure, reset := failureOf(err)
		if c == nil {
			if failure == ladder.Never || a.rerunLater(ctx, r, failure) {
				a.dumpFailure(r, settings, last, err)
				return nil, served, err
			}
			if c = a.climbing(ctx, r, settings, deadline); c == nil {
				a.dumpFailure(r, settings, last, err)
				return nil, served, err
			}
		}
		label := cmp.Or(a.providerTitle(settings, served.Provider), "the provider")
		wait, stop := c.steps.Next(failure, reset, time.Now())
		if stop != ladder.Going {
			log.Warn().Str("session", r.sessionID()).Str("provider", served.Provider).Str("model", served.Model).Int("waits", c.steps.Tries()).
				Msgf("Stopped waiting for provider after %s: %s", strs.About(c.steps.Waited()), err)
			a.outlasted(r, c, OutcomeGaveUp)
			a.dumpFailure(r, settings, last, err)
			return nil, served, &outwaited{err: err, label: label, waits: c.steps.Tries(), waited: c.steps.Waited(), why: c.why(stop)}
		}
		c.failure = failure
		last := err
		// Return stop, steering, or close errors directly, and return newer user message interruptions via cut.
		cut, err := a.waitOut(ctx, r, c, failure, reset, wait, label, steerable)
		switch {
		case err != nil:
			a.outlasted(r, c, OutcomeStopped)
			return nil, served, err
		case cut != "":
			a.outlasted(r, c, OutcomeStopped)
			return nil, served, &outwaited{err: last, label: label, waits: c.steps.Tries(), waited: c.steps.Waited(), why: cut}
		}
		a.rested(ctx, r)
		instance, route, err = a.step(ctx, r)
		// Move to the fallback chain if the main route cannot be resolved.
		if err != nil && a.unroutable(ctx, r, settings, err) {
			instance, route, err = a.step(ctx, r)
		}
		if err != nil {
			a.outlasted(r, c, OutcomeGaveUp)
			return nil, route, err
		}
		a.recordRoute(ctx, r, settings, instance, route)
	}
}

// climbing builds the backoff climb configuration from settings, deadline, and unattended limits, or returns nil if recovery is disabled.
func (a *Agent) climbing(ctx context.Context, r *run, settings *config.Config, deadline time.Time) *climb {
	tries := settings.GetInt(agentconfig.RecoveryTries)
	if tries <= 0 {
		return nil
	}
	c := &climb{began: time.Now()}
	bounds := ladder.Bounds{Tries: tries, Total: settings.GetDuration(agentconfig.RecoveryWait)}
	limit := func(until time.Time, whose string) {
		if !until.IsZero() && (bounds.Until.IsZero() || until.Before(bounds.Until)) {
			bounds.Until, c.limit = until, whose
		}
	}
	limit(deadline, limitReply)
	sub, job := r.subagent(), unwatchedOf(ctx)
	if sub != nil || job != nil {
		c.unwatched = true
		total := settings.GetDuration(agentconfig.RecoveryUnattended)
		if total <= 0 {
			return nil
		}
		if bounds.Total <= 0 || total < bounds.Total {
			bounds.Total = total
		}
	}
	if job != nil {
		limit(job.until, limitRun)
	}
	if sub != nil {
		limit(sub.idleUntil(), limitSubagent)
	}
	r.mu.Lock()
	c.since = r.seq
	r.mu.Unlock()
	c.steps = ladder.New(bounds)
	return c
}

// why explains why the recovery ladder stopped waiting, or empty if self-explanatory.
func (c *climb) why(stop ladder.Stop) string {
	setting := "Recovery"
	if c.unwatched {
		setting = "Unattended recovery"
	}
	switch stop {
	case ladder.Spent:
		return "Maximum Recovery tries reached."
	case ladder.Long:
		return "Maximum " + setting + " wait reached."
	case ladder.Late:
		return "Provider reset exceeds " + setting + " wait."
	case ladder.Due:
		return cmp.Or(c.limit, limitReply) + " leaves no time to retry."
	}
	return ""
}

// idleUntil returns the deadline for a subagent to show progress, one heartbeat before its idle or stale window expires.
func (c *child) idleUntil() time.Time {
	window := time.Duration(staleIdle) * heartbeatEvery
	if limit := childTimeout(c.cfg); limit > 0 {
		window = min(window, limit)
	}
	return c.fingerprint().last.Add(window - heartbeatEvery)
}

// waitOut waits one backoff step, publishing outage state and countdown status while watching for stop, steering, or new user messages.
func (a *Agent) waitOut(ctx context.Context, r *run, c *climb, failure ladder.Failure, reset, wait time.Duration, label string,
	steerable bool) (string, error) {
	what := strs.Capital(failedWords(failure, label, reset))
	n, most := c.steps.Tries(), c.steps.Most()
	next := time.Now().Add(wait)
	surface := ""
	if th := turningOf(ctx); th != nil {
		surface = th.Platform
	}
	a.warn(r, fmt.Sprintf("%s. Retrying in %s (at %s), wait %d of %d.%s", what, strs.Span(wait.Round(time.Second)),
		next.Local().Format("15:04:05"), n, most, stopHint(surface, c.unwatched)))
	log.Warn().Str("session", r.sessionID()).Str("failure", failureName(failure)).Int("wait", n).Int("waits", most).
		Msgf("All retries and fallbacks failed, waiting %s before retrying", strs.Span(wait.Round(time.Second)))
	a.outages.set(Outage{Session: r.sessionID(), Profile: r.profileName(), Failure: what, Wait: n, Waits: most, Since: c.began, Next: next})
	defer func() {
		a.outages.drop(r.sessionID())
		r.waiting("")
	}()
	cut := ""
	var stopped error
	_, err := ladder.Wait(ctx, wait, func(left time.Duration) bool {
		switch {
		case !a.holds(r):
			stopped = fmt.Errorf("The session was closed while waiting for %s.", label)
		case steerable && r.guided():
			stopped = errSteered
		case r.newer(c.since):
			cut = fmt.Sprintf("New message arrived while waiting for %s, continuing with that message.", label)
		default:
			r.waiting(fmt.Sprintf("%s. Retrying in %s, wait %d of %d.", what, strs.Span(left.Round(time.Second)), n, most))
			return true
		}
		return false
	})
	if err != nil {
		return "", err
	}
	return cut, stopped
}

// newer reports whether a user message arrived after sequence since.
func (r *run) newer(since int) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.ContainsFunc(r.queue, func(q queued) bool { return q.mine() && q.seq > since })
}

// failedWords returns a lowercase phrase describing the provider failure.
func failedWords(failure ladder.Failure, label string, reset time.Duration) string {
	switch failure {
	case ladder.Overloaded:
		return label + " is overloaded"
	case ladder.Outage:
		return label + " is failing on its side"
	case ladder.Limited:
		if reset > 0 {
			return label + " is limiting requests until " + time.Now().Add(reset).Local().Format("15:04:05")
		}
		return label + " is limiting requests"
	}
	return "cannot reach " + label
}

// stopHint returns a surface-specific instruction for cancelling a backoff wait.
func stopHint(surface string, unwatched bool) string {
	switch {
	case unwatched, surfaces.IsScheduled(surface):
		return ""
	case surfaces.IsTyped(surface):
		return " Stop the reply to stop waiting."
	case surfaces.IsRequest(surface):
		return " Cancel the request to stop waiting."
	}
	return " Send /stop to stop waiting."
}

// failureOf classifies retryable non-compressible API errors into backoff failure kinds and extracts any reset duration.
func failureOf(err error) (ladder.Failure, time.Duration) {
	failure, ok := errors.AsType[*provider.APIError](err)
	if !ok || !failure.Retryable() || failure.Compressible() || failure.StatusCode == 402 {
		return ladder.Never, 0
	}
	reset := resetOf(failure)
	switch {
	case failure.Kind == provider.ErrRateLimit:
		return ladder.Limited, reset
	case failure.Kind == provider.ErrServer && overloaded(failure):
		return ladder.Overloaded, reset
	case failure.Kind == provider.ErrServer:
		return ladder.Outage, reset
	case failure.Kind == provider.ErrNetwork:
		return ladder.Unreached, reset
	}
	return ladder.Never, 0
}

// resetOf returns the provider's retry-after delay from headers or error text, or 0 if none.
func resetOf(failure *provider.APIError) time.Duration {
	if failure.RetryAfter > 0 {
		return failure.RetryAfter
	}
	if delay, ok := credentials.Delay(failure.Message); ok && delay > 0 {
		return delay
	}
	return 0
}

// overloaded reports whether failure indicates provider overload (HTTP 503/529 or overload message).
func overloaded(failure *provider.APIError) bool {
	if failure.StatusCode == 503 || failure.StatusCode == 529 {
		return true
	}
	words := strings.ToLower(failure.Message + " " + failure.Type + " " + failure.Code)
	return strings.Contains(words, "overloaded") || strings.Contains(words, "over capacity")
}

// rested resets failover state and transport stall counters before retrying the route chain after a backoff wait.
func (a *Agent) rested(ctx context.Context, r *run) {
	a.restore(ctx, r)
	r.mu.Lock()
	if f := r.failover; f != nil {
		f.tried = nil
	}
	r.mu.Unlock()
	a.transports.Rested(r.sessionID())
}

// outlasted invokes the Outlasting callback if any waits occurred.
func (a *Agent) outlasted(r *run, c *climb, outcome string) {
	if c == nil || c.steps.Tries() == 0 {
		return
	}
	a.hearing.mu.Lock()
	tell := a.hearing.outlasted
	a.hearing.mu.Unlock()
	if tell != nil {
		tell(Outlasted{Profile: r.profileName(), Failure: failureName(c.failure), Outcome: outcome, Waits: c.steps.Tries(),
			Waited: c.steps.Waited()})
	}
}

// outwaited wraps the final error with the backoff duration and stop reason.
type outwaited struct {
	err   error
	label string
	waits int
	// Total elapsed wait time.
	waited time.Duration
	// Full sentence explaining why waiting stopped, or empty.
	why string
}

func (o *outwaited) Unwrap() error { return o.err }

func (o *outwaited) Error() string {
	text := o.why
	if o.waits > 0 {
		text = strings.TrimSpace(fmt.Sprintf("Waited %s and retried %s, and %s still failed. %s", strs.About(o.waited),
			strs.Count(o.waits, "time"), o.label, o.why))
	}
	if text == "" {
		return o.err.Error()
	}
	return text + "\n\n" + o.err.Error()
}
