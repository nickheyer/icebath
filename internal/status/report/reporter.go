package report

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	mathrand "math/rand/v2"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/status"
	statusconfig "github.com/lotekrelay/icebath/v2/internal/status/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const (
	// Report interval until a stored reply sets another, and the bounds a stored reply's Report-Interval is kept within
	every      = 120 * time.Second
	everyLeast = 60 * time.Second
	everyMost  = 600 * time.Second
	// Share of the interval each wait is moved by at random
	jitter = 0.1
	// Wait before the one quick retry of a report that got no usable reply
	quickRetry = 5 * time.Second
	// Cap on a receiver's Retry-After
	retryAfterMost = 600 * time.Second
	// Reply timeouts for a beat and a goodbye; a machine freezes seconds after its suspend is accepted, so a late goodbye is lost anyway
	beatTimeout    = 10 * time.Second
	goodbyeTimeout = 3 * time.Second
	// Silence after a goodbye before the next beat, unless the process learns it is awake
	goodbyeQuiet = 60 * time.Second
	// Whole budget of the last report of a process that is stopping
	stopTimeout = 3 * time.Second
	// Longest wait between checks. Monotonic timers stop while the machine sleeps, so a long timer would resume with its remainder
	// after a wake; checking the wall clock at least this often sends the first report after a wake promptly.
	slice = 5 * time.Second
	// Shortest wait between checks, so a deadline already past cannot spin the loop
	sliceLeast = 10 * time.Millisecond
	// A wait that spans this much more time than it should reads as the machine resuming from a suspend
	resumedGap = 5 * time.Second
)

// rejectedBackoff is the wait after the n-th rejected credential in a row; a stored report resets the count.
var rejectedBackoff = []time.Duration{2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 16 * time.Minute, 32 * time.Minute,
	60 * time.Minute}

// Reporter reports this process's status to the address in statusconfig.ReportURL: a beat about every two minutes, or at the interval
// the receiver's last stored reply set, a goodbye before the machine suspends, and one last beat that says it is not running as the
// process begins to stop. Deadlines are kept on the wall clock so a machine suspend does not stretch them. State is in memory only.
type Reporter struct {
	config *config.Config
	status *status.Status
	// Random identity of this process in its reports, made the first time a report or a health read asks for it
	boot func() string
	// Wakes the loop when Awake, Goodbye, or Stop moved the next beat
	wake chan struct{}
	// Serializes sender lock confirmations so answers cannot land out of order; guards the lock files
	locking sync.Mutex

	mu sync.Mutex
	// Last setting value read, the target it parsed to, and whether reports are on
	raw     string
	target  Target
	enabled bool
	sender  *http.Client
	lock    *lock
	// This process holds the sender lock; standing says once why it does not
	isSender bool
	standing string
	seq      int64
	interval time.Duration
	// Wall-clock deadlines: next beat, last poll, end of a goodbye's quiet minute, end of a wait the receiver asked for
	due, polled, quiet, held time.Time
	// Start of the loop's current wait, or the last goodbye if one went out since, with its monotonic reading
	seen time.Time
	// Body of the one quick retry, if due
	retry      []byte
	rejections int
	// The receiver holds the sender off (a Retry-After or a rejection backoff is running)
	holdsOff bool
	// Goodbyes said and awakes seen, to tell a beat or goodbye it was overtaken
	goodbyes, awakes int
	// Goodbyes still on the wire, closed when each finishes
	flying []chan struct{}
	// Failure kinds already logged, and the kind of the last outcome
	failures map[string]bool
	lastKind string
	last     Outcome
	lastAt   time.Time
	// Life of the running loop, nil while it is not running
	life context.Context
	done bool
	// The process began to stop; parting is closed once its last report is settled, nil when none was attempted
	stopping bool
	parting  chan struct{}
}

// New returns a reporter reading the report address from cfg and the status from su.
func New(cfg *config.Config, su *status.Status) *Reporter {
	return &Reporter{config: cfg, status: su, boot: sync.OnceValue(bootID), wake: make(chan struct{}, 1), interval: every,
		failures: map[string]bool{}}
}

// bootID returns a random identity for this process's reports.
func bootID() string {
	var id [16]byte
	rand.Read(id[:])
	return hex.EncodeToString(id[:])
}

// wall returns the current wall-clock time without its monotonic reading, so comparisons follow host time across a suspend.
func wall() time.Time {
	return time.Now().Round(0)
}

// jittered returns d moved at random by up to the jitter share either way.
func jittered(d time.Duration) time.Duration {
	return time.Duration(float64(d) * (1 - jitter + 2*jitter*mathrand.Float64()))
}

// later returns the later of a and b.
func later(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// Run polls until ctx ends. The waits between polls only bound how soon a due report is noticed; whether one is due is decided on the
// wall clock. When ending reports that the loop ends because the process stops, the last report of a stopping process goes out first
// (unless Stop already sent it) and Run returns once it is settled. A loop ended for any other reason, such as a user stopping or
// restarting the service, says nothing.
func (r *Reporter) Run(ctx context.Context, ending func() bool) error {
	life, cancel := context.WithCancel(context.WithoutCancel(ctx))
	r.mu.Lock()
	r.life, r.done, r.stopping, r.parting = life, false, false, nil
	r.mu.Unlock()
	defer func() {
		// Goodbyes still on the wire would report for a loop that ended.
		cancel()
		r.mu.Lock()
		r.done, r.life, r.isSender = true, nil, false
		held := r.lock
		r.mu.Unlock()
		r.locking.Lock()
		if held != nil {
			held.give()
		}
		r.locking.Unlock()
	}()
	for {
		r.guarded(ctx)
		asked := r.wait()
		r.mu.Lock()
		r.seen = time.Now()
		deadline := r.seen.Add(asked)
		r.mu.Unlock()
		timer := time.NewTimer(asked)
		select {
		case <-ctx.Done():
			timer.Stop()
			if ending() {
				r.Stop()
			}
			r.mu.Lock()
			parting := r.parting
			r.mu.Unlock()
			if parting != nil {
				<-parting
			}
			return nil
		case <-r.wake:
			timer.Stop()
		case <-timer.C:
		}
		if r.resumed(deadline) {
			r.Awake()
		}
	}
}

// resumed reports whether the wait that just ended spanned a machine suspend: the wall clock gained on the monotonic clock (Linux and
// macOS stop it while the machine sleeps), or the wait ended well after its deadline (Windows keeps it running). Time is counted from
// the last goodbye when one went out during the wait, so a stall that ended before the goodbye is not read as waking from the suspend
// that follows it. A forward clock step or a stalled process reads the same, and ends a quiet minute just as early.
func (r *Reporter) resumed(deadline time.Time) bool {
	now := time.Now()
	r.mu.Lock()
	seen := r.seen
	r.mu.Unlock()
	gained := now.Round(0).Sub(seen.Round(0)) - now.Sub(seen)
	return gained >= resumedGap || now.Sub(later(deadline, seen)) >= resumedGap
}

// wait returns how long the loop sleeps before the next poll.
func (r *Reporter) wait() time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.enabled || r.stopping {
		return slice
	}
	return min(max(r.due.Sub(wall()), sliceLeast), slice)
}

// guarded polls, and lets a poll that failed or panicked cost one interval rather than the loop.
func (r *Reporter) guarded(ctx context.Context) {
	r.mu.Lock()
	goodbyes := r.goodbyes
	r.mu.Unlock()
	defer func() {
		if p := recover(); p != nil {
			r.failed(fmt.Sprintf("%T", p), goodbyes)
		}
	}()
	if err := r.poll(ctx); err != nil {
		r.failed(fmt.Sprintf("%T", err), goodbyes)
	}
}

// failed costs one interval for a poll that could not report, unless a goodbye went out during it and set the next beat. It is said once
// per kind of failure, by the kind alone: a failure's text can quote a path or the report address.
func (r *Reporter) failed(kind string, goodbyes int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.goodbyes == goodbyes {
		// Never before a wait that a goodbye's late reply asked for while the poll ran.
		r.due = later(wall().Add(jittered(r.interval)), r.quiet)
	}
	if !r.failures[kind] {
		r.failures[kind] = true
		log.Warn().Str("why", kind).Msg("status report: no report this interval")
	}
}

// retarget reads the report address and, when it changed, starts over with the new target. It returns the lock to give back, if any,
// and whether reports are on. The caller holds r.mu.
func (r *Reporter) retarget(now time.Time) (*lock, bool) {
	raw := strings.TrimSpace(r.config.GetString(statusconfig.ReportURL))
	if raw == r.raw {
		return nil, r.enabled
	}
	old := r.lock
	r.raw, r.lock, r.isSender, r.enabled, r.standing = raw, nil, false, false, ""
	r.interval, r.due, r.held, r.quiet, r.retry, r.rejections, r.holdsOff, r.lastKind = every, now, time.Time{}, time.Time{}, nil, 0,
		false, ""
	if raw == "" {
		return old, false
	}
	target, ok := Parse(raw)
	if !ok {
		log.Warn().Str("setting", statusconfig.ReportURL).Msg("status report: ignoring a malformed report address; it must be an " +
			"absolute https address whose t query parameter holds the credential")
		return old, false
	}
	r.target, r.enabled, r.lock, r.sender = target, true, lockFor(target), client(r.config.Getenv)
	return old, true
}

// drop gives back a lock left by a change of target.
func (r *Reporter) drop(old *lock) {
	if old == nil {
		return
	}
	r.locking.Lock()
	old.give()
	r.locking.Unlock()
}

// poll sends a beat if one is due. It returns an error when the beat could not be built.
func (r *Reporter) poll(ctx context.Context) error {
	now := wall()
	r.mu.Lock()
	old, on := r.retarget(now)
	if on && now.Before(r.polled) {
		// The wall clock stepped back: move every deadline back with it.
		back := r.polled.Sub(now)
		r.due, r.quiet, r.held = r.due.Add(-back), r.quiet.Add(-back), r.held.Add(-back)
	}
	r.polled = now
	if !on || r.stopping || now.Before(r.due) {
		r.mu.Unlock()
		r.drop(old)
		return nil
	}
	goodbyes, flying := r.goodbyes, slices.Clone(r.flying)
	r.mu.Unlock()
	r.drop(old)
	if len(flying) > 0 {
		// A beat waits for a goodbye still on the wire, bounded so a goodbye that hangs cannot silence the beats: a receiver that got
		// them the other way round would store the goodbye last.
		landed(ctx, flying, goodbyeTimeout)
		now = wall()
		r.mu.Lock()
		overtaken := now.Before(r.due) || r.goodbyes != goodbyes
		r.mu.Unlock()
		if overtaken {
			return nil
		}
	}
	if !r.become() {
		r.mu.Lock()
		if r.goodbyes == goodbyes {
			r.due = later(now.Add(jittered(r.interval)), r.quiet)
		}
		r.mu.Unlock()
		return nil
	}
	r.mu.Lock()
	retry, target, sender := r.retry, r.target, r.sender
	r.retry = nil
	r.mu.Unlock()
	body := retry
	if body == nil {
		built, err := r.next(ctx, Beat, 0)
		if err != nil {
			return err
		}
		body = built
	}
	r.mu.Lock()
	superseded := r.goodbyes != goodbyes || r.stopping
	r.mu.Unlock()
	if superseded {
		// A goodbye went out while this beat was prepared, and set the next beat; or the process began to stop, and its last report
		// says so with a sequence number this beat must not outrank.
		return nil
	}
	outcome := post(ctx, sender, target, body, beatTimeout)
	r.mu.Lock()
	r.settle(outcome, body, retry != nil, r.goodbyes != goodbyes)
	r.mu.Unlock()
	return nil
}

// landed waits until every goodbye in flying finished, ctx ends, or limit passes.
func landed(ctx context.Context, flying []chan struct{}, limit time.Duration) {
	timer := time.NewTimer(limit)
	defer timer.Stop()
	for _, done := range flying {
		select {
		case <-done:
		case <-timer.C:
			return
		case <-ctx.Done():
			return
		}
	}
}

// become takes or confirms the sender lock before each report. Confirming each time matters: a sender whose lock was taken over while it
// was stopped, or whose lock file was removed or replaced, finds out here and stands by instead of reporting beside the new sender.
func (r *Reporter) become() bool {
	r.locking.Lock()
	defer r.locking.Unlock()
	r.mu.Lock()
	l, was := r.lock, r.isSender
	r.mu.Unlock()
	if l == nil {
		return false
	}
	held, err := l.confirm()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.done || r.lock != l {
		// The loop ended or the target changed while the lock was being confirmed.
		l.give()
		return false
	}
	if err != nil {
		// A sender keeps sending: no other process can take the lock from this folder either.
		if was {
			return true
		}
		r.standBy(zerolog.WarnLevel, "the status report lock folder is not usable; it must be writable by this user, on a disk with free space")
		return false
	}
	r.isSender = held
	if held {
		r.standing = ""
	} else {
		r.standBy(zerolog.InfoLevel, "another icebath process on this computer is the sender")
	}
	return held
}

// standBy says once per reason why this process is not the sender. The caller holds r.mu.
func (r *Reporter) standBy(level zerolog.Level, why string) {
	if why != r.standing {
		r.standing = why
		log.WithLevel(level).Msg("status report: " + why + "; standing by")
	}
}

// next builds a report of kind, taking the next sequence number unless seq is given.
func (r *Reporter) next(ctx context.Context, kind string, seq int64) ([]byte, error) {
	r.mu.Lock()
	if seq == 0 {
		r.seq++
		seq = r.seq
	}
	r.mu.Unlock()
	return Build(kind, seq, r.boot(), r.status.Health(ctx), true)
}

// Goodbye starts the last report before this machine suspends and returns at once: the caller never waits for the receiver. It is
// one attempt with a short timeout that confirms the sender lock first. It is skipped by a process that is not the sender, while the
// receiver holds the sender off, and once the process has begun to stop: a goodbye then would have the receiver read a sleeping machine.
func (r *Reporter) Goodbye() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.enabled || !r.isSender || r.holdsOff || r.stopping || r.life == nil {
		return
	}
	r.retry = nil
	r.goodbyes++
	r.quiet = wall().Add(goodbyeQuiet)
	// A wall-clock jump the loop sees after its wait counts from here: one that ended before this goodbye was a stall, not this
	// machine resuming from the suspend that follows.
	r.seen = time.Now()
	// The next beat is due as soon as the quiet minute ends, whatever interval the receiver set: a machine that froze beats on waking,
	// and one that never froze says so within a minute. A wait asked for in the goodbye's reply moves it later.
	r.due = r.quiet
	// The sequence number is taken now, below any beat after it, so a goodbye held up past a wake cannot outrank the wake beat.
	r.seq++
	seq, quiet, awakes, life := r.seq, r.quiet, r.awakes, r.life
	done := make(chan struct{})
	r.flying = append(r.flying, done)
	go func() {
		defer func() {
			r.mu.Lock()
			r.flying = slices.DeleteFunc(r.flying, func(c chan struct{}) bool { return c == done })
			r.mu.Unlock()
			close(done)
		}()
		r.sayGoodbye(life, seq, quiet, awakes)
	}()
	r.signal()
}

// sayGoodbye sends one goodbye unless the sender lock is gone, the loop ended, or its quiet minute ended before it was ready.
func (r *Reporter) sayGoodbye(ctx context.Context, seq int64, quiet time.Time, awakes int) {
	// The lock as of now: a sender stopped long enough for another process to take its lock would otherwise say goodbye for the machine
	// that process reports.
	if !r.become() || ctx.Err() != nil {
		log.Debug().Msg("status report: goodbye not sent (not the sender)")
		return
	}
	body, err := r.next(ctx, Goodbye, seq)
	if err != nil {
		log.Debug().Str("why", fmt.Sprintf("%T", err)).Msg("status report: goodbye not sent (it could not be built)")
		return
	}
	r.mu.Lock()
	late := r.awakes != awakes || !wall().Before(quiet)
	target, sender := r.target, r.sender
	r.mu.Unlock()
	if late {
		// The next beat says the process is awake, and this goodbye would say it sleeps.
		log.Debug().Msg("status report: goodbye not sent (held up until its quiet minute had ended)")
		return
	}
	outcome := post(ctx, sender, target, body, goodbyeTimeout)
	r.mu.Lock()
	r.holdAfterGoodbye(outcome)
	r.last, r.lastAt = outcome, wall()
	r.mu.Unlock()
	log.Info().Str("outcome", outcome.Kind).Str("reply", replied(outcome)).Msg("status report: goodbye sent")
}

// Awake ends the quiet minute of the last goodbye: the process is awake, because its suspend was not accepted or its wall clock jumped
// as it does on a resume. The next beat is due now, or once a wait the receiver asked for is over. Without a quiet minute running no
// beat moves.
func (r *Reporter) Awake() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !wall().Before(r.quiet) {
		return
	}
	r.awakes++
	r.quiet, r.due = r.held, r.held
	r.signal()
}

// signal wakes the loop without blocking.
func (r *Reporter) signal() {
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

// Stop tells the reporter that the process began to stop: no beat follows, and the last report of a stopping process goes out at once
// in the background, a beat that says it is not running. It is one attempt within stopTimeout, never retried, with the sender lock
// confirmed first. It is skipped by a process that is not the sender, while the receiver holds the sender off, and in a goodbye's quiet
// minute: a stop then is the machine going to sleep, which the goodbye has said. Run waits for it before it returns, so the process
// exits at most stopTimeout later. Later calls do nothing.
func (r *Reporter) Stop() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stopping {
		return
	}
	r.stopping = true
	r.signal()
	if !r.enabled || !r.isSender || r.holdsOff || r.life == nil || wall().Before(r.quiet) {
		return
	}
	// Above a beat still on the wire, whichever reply comes first.
	r.seq++
	parting := make(chan struct{})
	r.parting = parting
	go r.part(parting, r.seq, r.target, r.sender)
}

// part sends the last report of a stopping process and closes parting once it is settled. Work it gets to only after the deadline is not
// done, so nothing is sent late; a report sent in time may be answered late.
func (r *Reporter) part(parting chan struct{}, seq int64, target Target, sender *http.Client) {
	defer close(parting)
	stop, cancel := context.WithTimeout(context.Background(), stopTimeout)
	defer cancel()
	answer := make(chan bool, 1)
	go func() { answer <- r.become() }()
	select {
	case held := <-answer:
		if !held {
			log.Debug().Msg("status report: stopping not sent (not the sender)")
			return
		}
	case <-stop.Done():
		log.Debug().Msg("status report: stopping not sent (no lock answer in time)")
		return
	}
	health := r.status.Health(stop)
	body, err := Build(Beat, seq, r.boot(), health, false)
	if err != nil || stop.Err() != nil {
		log.Debug().Msg("status report: stopping not sent (status not read in time)")
		return
	}
	// The post's timeout is what is left of the budget, not a full beat timeout more.
	deadline, _ := stop.Deadline()
	outcome := post(stop, sender, target, body, time.Until(deadline))
	r.mu.Lock()
	r.last, r.lastAt = outcome, wall()
	r.mu.Unlock()
	log.Info().Str("outcome", outcome.Kind).Str("reply", replied(outcome)).Msg("status report: stopping sent")
}

// waitAsked returns the wait a reply holds the sender off for: a usable Retry-After on a throttle, or the next step of the backoff on a
// rejection (counted here). Its end is kept, since Awake ends a quiet minute but never a wait the receiver asked for. The caller holds
// r.mu.
func (r *Reporter) waitAsked(outcome Outcome, now time.Time) (time.Duration, bool) {
	var wait time.Duration
	switch {
	case outcome.Kind == Throttled && outcome.RetryAfter > 0:
		wait = min(outcome.RetryAfter, retryAfterMost)
	case outcome.Kind == Rejected:
		r.rejections++
		wait = rejectedBackoff[min(r.rejections, len(rejectedBackoff))-1]
	default:
		return 0, false
	}
	r.held = later(r.held, now.Add(wait))
	return wait, true
}

// holdAfterGoodbye lets a wait asked for in a goodbye's reply hold the next beat as it does after a beat. A goodbye is never retried.
// The caller holds r.mu.
func (r *Reporter) holdAfterGoodbye(outcome Outcome) {
	if _, held := r.waitAsked(outcome, wall()); !held {
		return
	}
	r.holdsOff = true
	r.quiet = later(r.quiet, r.held)
	r.due = later(r.due, r.quiet)
}

// settle sets the next beat from how this one went. afterGoodbye: a goodbye went out while this beat was in flight, and the machine may
// have frozen and woken before its reply came back. The caller holds r.mu.
func (r *Reporter) settle(outcome Outcome, body []byte, retried, afterGoodbye bool) {
	now := wall()
	if outcome.Kind == Stored {
		r.rejections = 0
		// A stored reply without a usable Report-Interval sets the interval back, so a receiver that stops sending one gets the normal
		// interval again without a restart.
		r.interval = every
		if outcome.Interval > 0 {
			r.interval = min(max(outcome.Interval, everyLeast), everyMost)
		}
	}
	wait, held := r.waitAsked(outcome, now)
	if !held {
		wait = jittered(r.interval)
	}
	if outcome.Kind == Failed && !retried && !afterGoodbye {
		// One quick retry of the same report, unless a goodbye went out since: its sequence number is higher, so the receiver would
		// drop the retry.
		wait, r.retry = quickRetry, body
	}
	r.holdsOff = held
	if afterGoodbye && !held {
		r.due = r.quiet
	} else {
		r.due = later(now.Add(wait), r.quiet)
	}
	r.last, r.lastAt = outcome, now
	event := log.Debug()
	if outcome.Kind != r.lastKind {
		event = log.Warn()
		if outcome.Kind == Stored {
			event = log.Info()
		}
	}
	r.lastKind = outcome.Kind
	event.Str("outcome", outcome.Kind).Str("reply", replied(outcome)).Str("next", strs.Rounded(r.due.Sub(now))).Msg("status report sent")
}

// replied names the HTTP status of an outcome, or says no reply came back.
func replied(outcome Outcome) string {
	if outcome.Code == 0 {
		return "no reply"
	}
	return fmt.Sprint(outcome.Code)
}

// currentTarget returns the effective raw report address, whether it is valid, and its parsed Target, reading directly from config when
// the loop is not running or has not yet observed the latest setting value. The caller holds r.mu.
func (r *Reporter) currentTarget() (string, bool, Target) {
	raw, enabled, target := r.raw, r.enabled, r.target
	if r.config == nil {
		return raw, enabled, target
	}
	configured := strings.TrimSpace(r.config.GetString(statusconfig.ReportURL))
	if r.life != nil && !r.polled.IsZero() && configured == raw {
		return raw, enabled, target
	}
	if configured == "" {
		return "", false, Target{}
	}
	parsed, ok := Parse(configured)
	return configured, ok, parsed
}

// Delivery returns a snapshot of report delivery for health reads.
func (r *Reporter) Delivery() *status.Delivery {
	r.mu.Lock()
	defer r.mu.Unlock()
	raw, enabled, _ := r.currentTarget()
	d := &status.Delivery{Enabled: enabled, Sender: r.isSender, Outcome: r.last.Kind, Code: r.last.Code, Last: r.lastAt,
		Interval: r.interval, Boot: r.boot(), Seq: r.seq}
	if enabled && r.life != nil && !r.stopping {
		d.Next = r.due
	}
	now := wall()
	switch {
	case raw == "":
		d.Note = "No report address is set."
	case !enabled:
		d.Note, d.Malformed = "The report address is malformed. It must be an https address whose t parameter holds the access token.", true
	case r.life == nil:
		d.Note = "Reports start when the status report service runs."
	case r.stopping:
		d.Note = "This process is stopping, so no more beats go out."
	case r.standing != "":
		d.Note = strs.Capital(r.standing) + "."
	case r.holdsOff && now.Before(r.held):
		d.Note = "The receiver asked to wait until " + r.held.Local().Format(time.TimeOnly) + "."
	case now.Before(r.quiet):
		d.Note = "Quiet after a goodbye until " + r.quiet.Local().Format(time.TimeOnly) + "."
	}
	return d
}

// Stopping reports whether the process began to stop.
func (r *Reporter) Stopping() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.stopping
}

// Running reports whether the report loop runs.
func (r *Reporter) Running() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.life != nil
}

// Host returns the host name of the report address, or "" when reports are off.
func (r *Reporter) Host() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, enabled, target := r.currentTarget()
	if !enabled {
		return ""
	}
	return target.Host()
}
