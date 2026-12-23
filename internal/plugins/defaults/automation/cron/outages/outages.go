package outages

import (
	"cmp"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Rungs defines backoff intervals (5m, 15m, 30m) for retrying unreachable model failures.
var Rungs = []time.Duration{5 * time.Minute, 15 * time.Minute, 30 * time.Minute}

// BusyRungs defines the shorter ladder (1m, 5m) for a turn that failed on a locked session store before any tool call: the store already
// outwaited its own write patience by the time the turn gave up.
var BusyRungs = []time.Duration{time.Minute, 5 * time.Minute}

// Causes of a parked retry, as stored on the job and reported to clients.
const (
	CauseUnreachable = "model_unreachable"
	CauseBusy        = "storage_busy"
)

// Ladder returns the backoff intervals for cause, using the unreachable ladder for an unknown cause.
func Ladder(cause string) []time.Duration {
	if cause == CauseBusy {
		return BusyRungs
	}
	return Rungs
}

const (
	// Slack is added after a provider's reported reset timestamp so jobs resume safely after reopening.
	Slack = 60 * time.Second
	// File is the holds store filename inside a profile's cron folder.
	File = "holds.json"
)

// Failure classifies how a failed run affects retries and provider rate-limit delays.
type Failure int

const (
	Other Failure = iota
	// Unreachable means the provider failed before responding, making retries safe without duplicating side effects.
	Unreachable
	// Limited means the provider rate-limited or quota-exhausted the account until a reset time.
	Limited
	// StorageBusy means the turn failed closed on a locked session store before attempting any tool call, so a re-run cannot repeat a
	// side effect.
	StorageBusy
)

// cause names the retry ladder a failure parks on, or empty when it parks none.
func (f Failure) cause() string {
	switch f {
	case Unreachable:
		return CauseUnreachable
	case StorageBusy:
		return CauseBusy
	}
	return ""
}

// Retry tracks a scheduled retry attempt after an unreachable model error.
type Retry struct {
	Attempt int       `json:"attempt"`
	At      time.Time `json:"at"`
	Expr    string    `json:"expr,omitempty"`
	// Cause is CauseUnreachable or CauseBusy: which transient failure parked the retry.
	Cause string `json:"cause,omitempty"`
}

// Rung computes the next unreachable-model retry timestamp given completed retry attempts, returning false if exhausted or if next
// occurs first.
func Rung(taken int, next, now time.Time) (time.Time, bool) {
	return RungOf(CauseUnreachable, taken, next, now)
}

// RungOf is Rung on the ladder of cause.
func RungOf(cause string, taken int, next, now time.Time) (time.Time, bool) {
	rungs := Ladder(cause)
	if taken < 0 || taken >= len(rungs) || next.IsZero() {
		return time.Time{}, false
	}
	at := now.Add(rungs[taken])
	if !next.After(at) {
		return time.Time{}, false
	}
	return at, true
}

// Of returns the cause of the retry, defaulting to CauseUnreachable.
func (r *Retry) Of() string {
	if r != nil && r.Cause == CauseBusy {
		return CauseBusy
	}
	return CauseUnreachable
}

// Steps returns the number of retries on the retry's ladder.
func (r *Retry) Steps() int {
	return len(Ladder(r.Of()))
}

// Taken returns the number of retry rungs completed, or 0 for nil.
func (r *Retry) Taken() int {
	if r == nil {
		return 0
	}
	return r.Attempt
}

// Fires reports whether fired matches this retry's scheduled timestamp under the same schedule expression.
func (r *Retry) Fires(fired time.Time, expr string) bool {
	return r != nil && !fired.IsZero() && r.At.Equal(fired) && r.Expr == expr
}

// Plan returns the next Retry state and exhausted-rung count after a run ends.
// Unreachable failures advance the retry ladder when eligible and before next, and any other outcome resets the ladder.
// Unreachable-model and storage-busy failures advance the ladder of their cause, and the attempt count carries over from the current retry.
func Plan(current *Retry, failure Failure, may bool, next, now time.Time, expr string) (*Retry, int) {
	cause := failure.cause()
	if cause == "" || !may {
		return nil, 0
	}
	taken := current.Taken()
	at, ok := RungOf(cause, taken, next, now)
	if !ok {
		return nil, taken
	}
	return &Retry{Attempt: taken + 1, At: at, Expr: expr, Cause: cause}, 0
}

// Said formats a status line describing the pending retry attempt.
func (r *Retry) Said() string {
	what := "Model unreachable"
	if r.Of() == CauseBusy {
		what = "Session storage busy"
	}
	return what + ", retrying at " + r.At.Local().Format(time.DateTime) + " (attempt " + strconv.Itoa(r.Attempt) +
		" of " + strconv.Itoa(r.Steps()) + ")."
}

// Spent formats the failure notice when all retry rungs were exhausted without reaching the model.
func Spent(taken int) string {
	return SpentOf(CauseUnreachable, taken)
}

// SpentOf formats the failure notice when every rung of the cause's ladder was used without the failure clearing.
func SpentOf(cause string, taken int) string {
	rungs := Ladder(cause)
	waits := make([]string, 0, min(taken, len(rungs)))
	for _, rung := range rungs[:min(taken, len(rungs))] {
		waits = append(waits, strconv.Itoa(int(rung.Minutes())))
	}
	while := "the model remained unreachable"
	if cause == CauseBusy {
		while = "the session storage stayed busy"
	}
	unit := " minutes"
	if len(waits) == 1 && waits[0] == "1" {
		unit = " minute"
	}
	return "Retried " + strs.Count(taken, "time") + " (after " + strs.And(waits) + unit + ") while " + while +
		". Will run at its next scheduled time."
}

// Hold records an active provider rate-limit delay affecting jobs on that provider (or main-model jobs when Main is true).
type Hold struct {
	Provider string    `json:"provider"`
	Until    time.Time `json:"until"`
	Since    time.Time `json:"since"`
	Job      string    `json:"job,omitempty"`
	Kind     string    `json:"kind,omitempty"`
	Error    string    `json:"error,omitempty"`
	Main     bool      `json:"main,omitempty"`
}

// Said formats a status line describing the active provider delay.
func (h *Hold) Said() string {
	return "Delayed by " + h.Provider + " rate limit until " + h.Until.Local().Format(time.DateTime) + "."
}

// Until returns the hold expiration timestamp by adding Slack to resets.
func Until(resets time.Time) time.Time {
	return resets.Add(Slack)
}

// Book stores active provider holds for a profile.
type Book struct {
	Holds []*Hold `json:"holds"`
}

// Read unmarshals a holds Book from JSON, dropping invalid or incomplete entries.
func Read(data []byte) *Book {
	b := &Book{}
	if len(data) > 0 && json.Unmarshal(data, b) != nil {
		return &Book{}
	}
	b.Holds = slices.DeleteFunc(b.Holds, func(h *Hold) bool { return h == nil || h.Provider == "" || h.Until.IsZero() })
	return b
}

// Bytes marshals the holds Book as indented JSON.
func (b *Book) Bytes() []byte {
	if b.Holds == nil {
		b.Holds = []*Hold{}
	}
	data, _ := json.MarshalIndent(b, "", "  ")
	return append(data, '\n')
}

// Book.Of returns the Hold for provider, or nil if none exists.
func (b *Book) Of(provider string) *Hold {
	for _, h := range b.Holds {
		if h.Provider == provider {
			return h
		}
	}
	return nil
}

// Hold records or extends a provider delay after pruning expired entries, returning the active Hold and whether it is new or extended.
func (b *Book) Hold(h Hold, now time.Time) (*Hold, bool) {
	b.prune(now)
	if have := b.Of(h.Provider); have != nil {
		longer := h.Until.After(have.Until)
		if longer {
			have.Until, have.Job, have.Kind, have.Error = h.Until, h.Job, h.Kind, h.Error
		}
		have.Main = have.Main || h.Main
		return have, longer
	}
	if h.Since.IsZero() {
		h.Since = now
	}
	kept := h
	b.Holds = append(b.Holds, &kept)
	return &kept, true
}

// Holding returns the active Hold delaying provider (or main-model delays when provider is empty), or nil if none applies.
func (b *Book) Holding(provider string, now time.Time) *Hold {
	for _, h := range b.Holds {
		if !now.Before(h.Until) {
			continue
		}
		if provider != "" && h.Provider == provider || provider == "" && h.Main {
			return h
		}
	}
	return nil
}

// Active returns all delays still active at now, ordered soonest-expiring first.
func (b *Book) Active(now time.Time) []*Hold {
	var out []*Hold
	for _, h := range b.Holds {
		if now.Before(h.Until) {
			out = append(out, h)
		}
	}
	slices.SortFunc(out, func(x, y *Hold) int { return cmp.Or(x.Until.Compare(y.Until), strings.Compare(x.Provider, y.Provider)) })
	return out
}

// Lift removes the delay for provider and reports whether an active entry existed.
func (b *Book) Lift(provider string) bool {
	before := len(b.Holds)
	b.Holds = slices.DeleteFunc(b.Holds, func(h *Hold) bool { return h.Provider == provider })
	return len(b.Holds) != before
}

// prune removes all expired delays at now.
func (b *Book) prune(now time.Time) {
	b.Holds = slices.DeleteFunc(b.Holds, func(h *Hold) bool { return !now.Before(h.Until) })
}

// Recovery reports whether a delayed job should run a single catch-up execution when the delay expires,
// requiring catch-up enabled, a scheduled fire, no prior recovery for this delay, and a next run at least half a cadence away.
func Recovery(next, end time.Time, cadence time.Duration, catchUp, fired, parked bool) bool {
	if !catchUp || !fired || parked || cadence <= 0 || next.IsZero() || next.Before(end) {
		return false
	}
	return next.Sub(end) >= cadence/2
}

// Notice formats the rate-limit alert message describing the outage duration, delay expiry, and other affected jobs.
func Notice(resets, until, now time.Time, recurring bool, others int) string {
	var lines []string
	if recurring {
		lines = append(lines, fmt.Sprintf("The provider's usage window is closed for about %.1fh. This job is held through %s and resumes at the "+
			"first safe opportunity afterwards. No further alerts are sent while the provider is unavailable.", resets.Sub(now).Hours(),
			until.Format("2006-01-02 15:04 MST")))
	}
	if others > 0 {
		lines = append(lines, strs.Agreeing(others, "other job", "on the same provider is", "on the same provider are")+" held through "+
			until.Format("2006-01-02 15:04 MST")+" too.")
	}
	return strings.Join(lines, " ")
}
