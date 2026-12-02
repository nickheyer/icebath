package outages

import (
	"cmp"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Waits before each run again of a job whose model could not be reached, alpha's 5, 15 and 30 minutes
var Rungs = []time.Duration{5 * time.Minute, 15 * time.Minute, 30 * time.Minute}

const (
	// Time a hold lasts past the moment the provider said it takes requests again, so the runs it held land after it reopened
	Slack = 60 * time.Second
	// File of a profile's cron folder the holds of its providers are kept in
	File = "holds.json"
)

// How a failed run is taken: one that may be run again later, one that holds its provider's jobs, or neither
type Failure int

const (
	Other Failure = iota
	// The provider could not be reached before the model answered a call of the run, so running it again repeats nothing it did
	Unreachable
	// The provider limits the account until a time it named
	Limited
)

// A run again the job waits for after its model could not be reached: the rung, counted from 1, when it runs, and the schedule it was set
// for, as the job's file keeps it under alpha's key
type Retry struct {
	Attempt int       `json:"attempt"`
	At      time.Time `json:"at"`
	Expr    string    `json:"expr,omitempty"`
}

// When a job whose run could not reach its model runs again, the rungs taken so far given: the next rung from now; false once every rung
// was taken, for a job with no next run, and when its next run comes at or before the rung, as that run is its run again then
func Rung(taken int, next, now time.Time) (time.Time, bool) {
	if taken < 0 || taken >= len(Rungs) || next.IsZero() {
		return time.Time{}, false
	}
	at := now.Add(Rungs[taken])
	if !next.After(at) {
		return time.Time{}, false
	}
	return at, true
}

// Rungs the job's ladder took, none for no retry
func (r *Retry) Taken() int {
	if r == nil {
		return 0
	}
	return r.Attempt
}

// Whether the fire of the occurrence is the run again the retry waits for, the schedule the same as it was set for
func (r *Retry) Fires(fired time.Time, expr string) bool {
	return r != nil && !fired.IsZero() && r.At.Equal(fired) && r.Expr == expr
}

// What a run that ended does to the job's ladder: the retry it waits for next, nil for none, and the rungs taken when the ladder ended on
// this failure, none while it goes on and for any other run. A run that could not reach its model takes the next rung while the ladder
// may (on, the job recurring and not done) and the rung comes before the job's next run; any other run ends the ladder
func Plan(current *Retry, failure Failure, may bool, next, now time.Time, expr string) (*Retry, int) {
	if failure != Unreachable || !may {
		return nil, 0
	}
	taken := current.Taken()
	at, ok := Rung(taken, next, now)
	if !ok {
		return nil, taken
	}
	return &Retry{Attempt: taken + 1, At: at, Expr: expr}, 0
}

// The retry as a line a person reads under its job: when it runs, and the try it is of those there are
func (r *Retry) Said() string {
	return "The model could not be reached, so it runs again at " + r.At.Local().Format(time.DateTime) + ", try " + strconv.Itoa(r.Attempt) +
		" of " + strconv.Itoa(len(Rungs)) + "."
}

// What the person is told with the failure once the ladder ended after the rungs it took
func Spent(taken int) string {
	waits := make([]string, 0, min(taken, len(Rungs)))
	for _, rung := range Rungs[:min(taken, len(Rungs))] {
		waits = append(waits, strconv.Itoa(int(rung.Minutes())))
	}
	return "icebath ran it again " + strs.Count(taken, "time") + ", after " + strs.And(waits) +
		" minutes, and the model still could not be reached. It runs again at its next time."
}

// A provider's limit that holds the jobs which run on it: until when and since when, the job whose run met it, the kind of failure and the
// error it met, and whether that job ran on the main model's provider, so the jobs that follow the main model are held with it
type Hold struct {
	Provider string    `json:"provider"`
	Until    time.Time `json:"until"`
	Since    time.Time `json:"since"`
	Job      string    `json:"job,omitempty"`
	Kind     string    `json:"kind,omitempty"`
	Error    string    `json:"error,omitempty"`
	Main     bool      `json:"main,omitempty"`
}

// The hold as a line a person reads under a job it holds: the provider and when it lifts
func (h *Hold) Said() string {
	return "Held by the limit of " + h.Provider + " until " + h.Until.Local().Format(time.DateTime) + ", so its runs wait for it."
}

// The end of a hold for a provider that said it takes requests again at the moment given
func Until(resets time.Time) time.Time {
	return resets.Add(Slack)
}

// The holds of a profile's providers, one for each provider
type Book struct {
	Holds []*Hold `json:"holds"`
}

// The book the file's bytes keep, empty for none or for bytes that are not one; a hold with no provider or no end is dropped
func Read(data []byte) *Book {
	b := &Book{}
	if len(data) > 0 && json.Unmarshal(data, b) != nil {
		return &Book{}
	}
	b.Holds = slices.DeleteFunc(b.Holds, func(h *Hold) bool { return h == nil || h.Provider == "" || h.Until.IsZero() })
	return b
}

// Bytes of the book for its file
func (b *Book) Bytes() []byte {
	if b.Holds == nil {
		b.Holds = []*Hold{}
	}
	data, _ := json.MarshalIndent(b, "", "  ")
	return append(data, '\n')
}

// The hold of the provider, nil for none
func (b *Book) Of(provider string) *Hold {
	for _, h := range b.Holds {
		if h.Provider == provider {
			return h
		}
	}
	return nil
}

// Holds the provider's jobs as the hold says, the holds whose end passed dropped first: a hold the provider has already lasts to the later
// end, and holds the main model's jobs once either did. The hold as it is after, and whether it is new or lasts longer than it did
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

// The hold that holds a job now: the hold of the provider it names; for a job that names none and follows the main model, a hold of the
// main model's provider; nil while none does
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

// Holds still on at the moment, the soonest to end first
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

// Lifts the provider's hold, true when it had one
func (b *Book) Lift(provider string) bool {
	before := len(b.Holds)
	b.Holds = slices.DeleteFunc(b.Holds, func(h *Hold) bool { return h.Provider == provider })
	return len(b.Holds) != before
}

// Drops the holds whose end passed
func (b *Book) prune(now time.Time) {
	b.Holds = slices.DeleteFunc(b.Holds, func(h *Hold) bool { return !now.Before(h.Until) })
}

// Whether the job whose run met a limit gets one run made up as the hold ends, alpha's recovery fire under the job's misfire rule: the
// missed run is made up (catch-up on), the run was a fire of its schedule rather than one by hand, none was made up for this limit
// already, and its next run is outside the hold and at least half its cadence past the end, so waiting for it would leave the work undone
// a long while
func Recovery(next, end time.Time, cadence time.Duration, catchUp, fired, parked bool) bool {
	if !catchUp || !fired || parked || cadence <= 0 || next.IsZero() || next.Before(end) {
		return false
	}
	return next.Sub(end) >= cadence/2
}

// What the person is told with the failure that started a hold, alpha's notice: how long the provider's window stays closed, the moment
// the job is held through, and the other jobs held with it; for a job that runs once, the other jobs alone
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
