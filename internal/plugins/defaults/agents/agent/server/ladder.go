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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/ladder"
	"github.com/nickheyer/icebath/v2/internal/provider"
	runs "github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Guidance came while the turn waited for a failing provider, so the step is taken again with it
var errSteered = errors.New("Guidance came while icebath waited for the provider, so the step is taken again with it.")

// Kinds of failure the agent waits out, as Outlasted names them
const (
	FailureOverloaded = "overloaded"
	FailureOutage     = "outage"
	FailureLimited    = "limited"
	FailureUnreached  = "unreached"
)

// Ways the waits for a failing provider end, as Outlasted names them
const (
	// The provider answered again
	OutcomeRecovered = "recovered"
	// icebath stopped waiting: its waits were spent, or what it may wait in all, or the provider takes requests again too late
	OutcomeGaveUp = "gave_up"
	// The user stopped the reply, steered it, sent another message or closed the session, or icebath stopped
	OutcomeStopped = "stopped"
)

// Name of each kind of failure that is waited out
var failureNames = map[ladder.Failure]string{ladder.Overloaded: FailureOverloaded, ladder.Outage: FailureOutage, ladder.Limited: FailureLimited,
	ladder.Unreached: FailureUnreached}

// A session that waits for its failing provider to take requests again
type Outage struct {
	Session, Profile string
	// What failed, as a user reads it: "OpenRouter is overloaded"
	Failure string
	// Wait it is in, counted from 1, and the waits it may take
	Wait, Waits int
	// When its waiting began, and when the request is tried again
	Since, Next time.Time
}

// How the waits of a session for its failing provider ended
type Outlasted struct {
	Profile string
	// What failed last, one of the Failure names, and how it ended, one of the Outcome names
	Failure, Outcome string
	// Waits taken, and how long they took in all
	Waits  int
	Waited time.Duration
}

// Sessions that wait for a failing provider now, by session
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

// Sessions of the profile that wait for a failing provider now, every profile's for none, the longest waiting first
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

// Hands over what hears of how each session's waits for a failing provider ended, such as what measures the agent
func (a *Agent) Outlasting(tell func(Outlasted)) {
	a.hearing.mu.Lock()
	defer a.hearing.mu.Unlock()
	a.hearing.outlasted = tell
}

// What a run nobody watches allows the turns of its messages, such as a scheduled job's: when it stops waiting for them, zero for no limit
type unwatched struct {
	until time.Time
	// The feature that sent the run runs it again later when the provider can't be reached before the model answered once, so that
	// outage is not waited out inside the run
	rerun bool
}

type unwatchedKey struct{}

// The context of a run's messages, carrying what the run allows their turns when nobody watches it. The context as it is for a run a person
// follows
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

// Whether a provider that can't be reached is left to the feature that sent the run, which runs it again later: a run that asks so, whose
// turn's model answered no call yet, so running it again repeats nothing it did
func (a *Agent) rerunLater(ctx context.Context, r *run, failure ladder.Failure) bool {
	u := unwatchedOf(ctx)
	if failure != ladder.Unreached || u == nil || !u.rerun {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.spent.calls == r.turnCalls
}

// What the run nobody watches whose message the context is of allows its turn, nil for one a user follows
func unwatchedOf(ctx context.Context) *unwatched {
	u, _ := ctx.Value(unwatchedKey{}).(*unwatched)
	return u
}

// Scope of the turn of a message such a run sent: the message's own scope, then what the run allows the turn
func (u *unwatched) scoped(scope func(context.Context) context.Context) func(context.Context) context.Context {
	return func(ctx context.Context) context.Context {
		if scope != nil {
			ctx = scope(ctx)
		}
		return context.WithValue(ctx, unwatchedKey{}, u)
	}
}

// Whose time limit bounds the waits of a request, as the give-up names it
const (
	limitReply    = "The reply's time limit"
	limitRun      = "The run's time limit"
	limitSubagent = "The subagent's idle limit"
)

// The waits of one request for its failing provider
type climb struct {
	steps *ladder.Ladder
	// Whose time limit bounds the waits, as the give-up names it. Empty for none
	limit string
	// The request runs for work nobody watches, whose own wait in all bounds it
	unwatched bool
	// Last failure waited out
	failure ladder.Failure
	// Number the queue had given its last message as the waiting began, so a message the user sends after it ends the waiting
	since int
	began time.Time
}

// Asks the model as ask does, and when that fails in a way waiting can mend once every retry, every account and every fallback model was
// spent, waits and asks again, on the ladder of waits the settings allow: an overload, an outage, a rate limit, with or without the time it
// lifts, and a failed connection are waited out. A refused key, a refusal of what was asked, a bad request, a model the provider lacks, a
// request too long, credit run out and an empty reply never are. Each try after a wait walks the session's models again, its main model
// first once its own wait after a rate limit is over. Each wait is told once in the session's notices, with what failed, when the request
// is tried again and how the user stops it, and counts down in the line shown while the reply waits. The waiting ends early when the
// reply is stopped, when guidance comes while the turn can take it (the step is taken again with it, errSteered), when the user sends
// another message, which goes next, when the session is closed and when icebath stops. Gives the reply and the route that gave it
func (a *Agent) outlast(ctx context.Context, r *run, settings *config.Config, instance provider.Instance, route provider.Route,
	deadline time.Time, steerable bool, build func(provider.Instance, provider.Route) *provider.Request) (*provider.Response, provider.Route, error) {
	// A call block is the call and the ladder's waits after it, so the recovery rungs start over once for it
	r.recovery.begin()
	// The attempt that went out last, which the request dump of a failure the call ends on is written from
	last := &lastAttempt{}
	build = last.keeping(r.withoutRefused(build))
	var c *climb
	for {
		response, served, err := a.ask(ctx, r, settings, instance, route, steerable, build)
		if err == nil {
			if c != nil {
				label := cmp.Or(a.providerTitle(settings, served.Provider), "The provider")
				a.tell(r, fmt.Sprintf("✓ %s answers again, after icebath waited %s.", label, strs.About(c.steps.Waited())))
				a.outlasted(r, c, OutcomeRecovered)
			}
			return response, served, nil
		}
		// A stop, or guidance that came during a retry's wait, ends the waiting as it ends a wait of the ladder
		if ctx.Err() != nil || errors.Is(err, errSteered) {
			a.outlasted(r, c, OutcomeStopped)
			return nil, served, err
		}
		// A correction of the person stopped the request: nothing to wait out, the step is taken again with it (redirect.go)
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
				Msgf("Stopped waiting for the provider after %s: %s", strs.About(c.steps.Waited()), err)
			a.outlasted(r, c, OutcomeGaveUp)
			a.dumpFailure(r, settings, last, err)
			return nil, served, &outwaited{err: err, label: label, waits: c.steps.Tries(), waited: c.steps.Waited(), why: c.why(stop)}
		}
		c.failure = failure
		last := err
		// A stop, guidance or a closing comes back as the error. Another message of the user as why the waiting ended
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
		// A main route that can't be had before any request goes out moves the session onto its fallback chain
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

// Bounds of the waits of a request of the session, nil when it takes none: as many as Recovery tries says, Recovery wait in all, the
// reply's time limit. For work nobody watches, a subagent or a run such as a scheduled job's, Unattended recovery wait in all when that is
// shorter, none at all when it is zero, and the run's time limit or the subagent's idle limit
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

// Why the ladder stopped, as a sentence the give-up says after how long icebath waited. Empty where the failure says it all
func (c *climb) why(stop ladder.Stop) string {
	setting := "Recovery"
	if c.unwatched {
		setting = "Unattended recovery"
	}
	switch stop {
	case ladder.Spent:
		return "That was every wait Recovery tries allows."
	case ladder.Long:
		return "That is the longest " + setting + " wait allows."
	case ladder.Late:
		return "It takes requests again later than " + setting + " wait lets icebath wait for it."
	case ladder.Due:
		return cmp.Or(c.limit, limitReply) + " leaves no room to wait for it again."
	}
	return ""
}

// Moment by which the subagent must show progress before the agent that delegated to it gives it up, a beat of its heartbeat early: its
// stale window, or its idle limit when shorter, from its last progress
func (c *child) idleUntil() time.Time {
	window := time.Duration(staleIdle) * heartbeatEvery
	if limit := childTimeout(c.cfg); limit > 0 {
		window = min(window, limit)
	}
	return c.fingerprint().last.Add(window - heartbeatEvery)
}

// Waits one wait of the ladder: says once in the session's notices what failed, when the request is tried again and how the user stops
// the waiting, and counts down in the line shown while the reply waits, the session listed among those waiting meanwhile. The waiting ends
// early with the context's error when the reply is stopped or icebath stops, errSteered when guidance comes while the turn can take it, an
// error saying so once the session is closed, and the sentence that says so once the user sent another message, which goes next
func (a *Agent) waitOut(ctx context.Context, r *run, c *climb, failure ladder.Failure, reset, wait time.Duration, label string,
	steerable bool) (string, error) {
	what := strs.Capital(failedWords(failure, label, reset))
	n, most := c.steps.Tries(), c.steps.Most()
	next := time.Now().Add(wait)
	surface := ""
	if th := turningOf(ctx); th != nil {
		surface = th.Platform
	}
	a.tell(r, fmt.Sprintf("⏳ %s. icebath tries again in %s, at %s, wait %d of %d.%s", what, strs.Span(wait.Round(time.Second)),
		next.Local().Format("15:04:05"), n, most, stopHint(surface, c.unwatched)))
	log.Warn().Str("session", r.sessionID()).Str("failure", failureNames[failure]).Int("wait", n).Int("waits", most).
		Msgf("Every retry and fallback failed, waiting %s before trying again", strs.Span(wait.Round(time.Second)))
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
			stopped = fmt.Errorf("The session was closed while icebath waited for %s.", label)
		case steerable && r.guided():
			stopped = errSteered
		case r.newer(c.since):
			cut = fmt.Sprintf("Your next message arrived while icebath waited for %s, so it continues with that message.", label)
		default:
			r.waiting(fmt.Sprintf("⏳ %s. Trying again in %s, wait %d of %d.", what, strs.Span(left.Round(time.Second)), n, most))
			return true
		}
		return false
	})
	if err != nil {
		return "", err
	}
	return cut, stopped
}

// Whether the user sent a message after the one the queue numbered since that waits in the queue now
func (r *run) newer(since int) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.ContainsFunc(r.queue, func(q queued) bool { return q.mine() && q.seq > since })
}

// What failed, as a user reads it, lower case at its start: "OpenRouter is overloaded"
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
	return "icebath can't reach " + label
}

// How the user stops the waiting where the session is shown, as a sentence after the notice. None for work nobody watches
func stopHint(surface string, unwatched bool) string {
	switch {
	case unwatched, surface == "cron":
		return ""
	case surface == "" || surface == "tui" || surface == "cli" || surface == "acp":
		return " Stop the reply to stop waiting."
	case surface == "api_server" || surface == "mcp":
		return " Cancel the request to stop waiting."
	}
	return " Send /stop to stop waiting."
}

// How a request that failed is waited out, and the wait the provider gave before it takes requests again, zero when it named none: a rate
// limit, an overload, an outage on the provider's side and a failed connection are waited out, nothing else, nor what a plugin, a hook or
// the classifier's verdict says no retry mends, nor a request a smaller context cures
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

// Wait the provider gave before it takes requests again, in its reply or in the words of its refusal. Zero when it named none
func resetOf(failure *provider.APIError) time.Duration {
	if failure.RetryAfter > 0 {
		return failure.RetryAfter
	}
	if delay, ok := credentials.Delay(failure.Message); ok && delay > 0 {
		return delay
	}
	return 0
}

// Whether the provider said it is overloaded: HTTP 503 or 529, or its words
func overloaded(failure *provider.APIError) bool {
	if failure.StatusCode == 503 || failure.StatusCode == 529 {
		return true
	}
	words := strings.ToLower(failure.Message + " " + failure.Type + " " + failure.Code)
	return strings.Contains(words, "overloaded") || strings.Contains(words, "over capacity")
}

// Has the session walk its models again after a wait: back on its main model once its own wait after a rate limit is over, otherwise on the
// fallback it runs on and the chain from its first entry after it. The stalled streams counted against its requests forgotten
func (a *Agent) rested(ctx context.Context, r *run) {
	a.restore(ctx, r)
	r.mu.Lock()
	if f := r.failover; f != nil {
		f.tried = nil
	}
	r.mu.Unlock()
	a.transports.Rested(r.sessionID())
}

// Tells what hears of it how the waits of the session ended, for waits that were taken
func (a *Agent) outlasted(r *run, c *climb, outcome string) {
	if c == nil || c.steps.Tries() == 0 {
		return
	}
	a.hearing.mu.Lock()
	tell := a.hearing.outlasted
	a.hearing.mu.Unlock()
	if tell != nil {
		tell(Outlasted{Profile: r.profileName(), Failure: failureNames[c.failure], Outcome: outcome, Waits: c.steps.Tries(),
			Waited: c.steps.Waited()})
	}
}

// A request icebath stopped waiting on: the last failure, with how long icebath waited and tried again and why it stopped
type outwaited struct {
	err   error
	label string
	waits int
	// Time the waits took in all, as they were set out
	waited time.Duration
	// Why the waiting ended, a whole sentence. Empty when the failure says it all
	why string
}

func (o *outwaited) Unwrap() error { return o.err }

func (o *outwaited) Error() string {
	text := o.why
	if o.waits > 0 {
		text = strings.TrimSpace(fmt.Sprintf("icebath waited %s and tried again %s, and %s still failed. %s", strs.About(o.waited),
			strs.Count(o.waits, "time"), o.label, o.why))
	}
	if text == "" {
		return o.err.Error()
	}
	return text + "\n\n" + o.err.Error()
}
