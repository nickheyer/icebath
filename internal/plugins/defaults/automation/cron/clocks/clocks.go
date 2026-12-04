package clocks

import (
	"cmp"
	"errors"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const (
	// Name of the scheduler's own clock in this process
	Builtin = "builtin"
	// How long a claim of a fire holds before one no run holds is let go of, alpha's 300 seconds
	Life = 5 * time.Minute
	// How early before its time a fire still owns the occurrence, the skew between clocks alpha tolerates. One earlier fires off its time
	Skew = time.Minute
	// How late a job that runs once is still fired here when the outside clock deciding for it never fired it, alpha's 120 seconds
	Once = 2 * time.Minute
	// Longest a tick's wait grows to while the open files run out, alpha's 15 minutes
	Backoff = 15 * time.Minute
)

// A clock as the choice of the one deciding for a profile sees it
type Clock struct {
	Name, Title string
	// The scheduler's own clock in this process
	Inside bool
	// It decides by itself. Why it can't decide now, and why it stopped of late, each empty for none
	Runs           bool
	Lacks, Failing string
}

// The clock a setting names, lower case, the built-in for none and for the names alpha takes for it
func Named(setting string) string {
	switch name := strings.ToLower(strings.TrimSpace(setting)); name {
	case "", "in-process", "inprocess":
		return Builtin
	default:
		return name
	}
}

// The outside clock of the name among those given, nil when none is
func Find(clocks []Clock, name string) *Clock {
	for i := range clocks {
		if clocks[i].Name == name && !clocks[i].Inside {
			return &clocks[i]
		}
	}
	return nil
}

// The clock that decides for a profile whose setting names the clock given, found among those here or nil, and why that one does not when
// it doesn't: it is not here, decides nothing by itself, can't decide now, or stopped of late. The built-in clock decides in its place
func Choose(named string, builtin Clock, found *Clock) (Clock, string) {
	if named == Builtin {
		return builtin, ""
	}
	if found == nil {
		return builtin, "The scheduler " + named + " is not available because its plugin is off, stopped or removed, so icebath's built-in clock " +
			"runs the jobs."
	}
	title := cmp.Or(found.Title, found.Name)
	switch {
	case !found.Runs:
		return builtin, "The scheduler " + title + " does not schedule jobs itself, so icebath's built-in clock runs the jobs."
	case found.Lacks != "":
		return builtin, strs.Full(found.Lacks) + " icebath's built-in clock runs the jobs in the meantime."
	case found.Failing != "":
		return builtin, "The scheduler " + title + " stopped: " + strs.Lower(strs.Full(found.Failing)) + " icebath's built-in clock runs the " +
			"jobs until it is started again."
	}
	return *found, ""
}

// A claim of a fire of a job: when, by what, and the occurrence of its schedule it fires, zero for a fire by hand or off its time
type Claim struct {
	At         time.Time `json:"at"`
	By         string    `json:"by"`
	Occurrence time.Time `json:"occurrence,omitzero"`
}

// What a claim is made by: the computer, the process and a token unique to the claim, as alpha writes it
func Claimant(host string, pid int, token string) string {
	return cmp.Or(host, "localhost") + ":" + strconv.Itoa(pid) + ":" + token
}

// The computer and the process that made a claim, false for one that names no process
func Owner(by string) (string, int, bool) {
	parts := strings.Split(by, ":")
	if len(parts) < 2 {
		return "", 0, false
	}
	pid, err := strconv.Atoi(parts[1])
	if err != nil || pid <= 0 {
		return "", 0, false
	}
	return parts[0], pid, true
}

// Whether the claim holds its fire at the moment: made within its life, by a process not known to have ended
func (c *Claim) Live(now time.Time, dead bool) bool {
	if c == nil || c.At.IsZero() {
		return false
	}
	age := now.Sub(c.At)
	return age >= 0 && age < Life && !dead
}

// How a claim of a fire of a job goes, the job on, or forced, and no claim or run holding it: the occurrence of its schedule it fires,
// zero for a fire by hand, a forced one, and one that comes Skew or more before its time, which fires off its time and leaves the schedule
// as it is. Refused for a job with no next run that is not fired by hand, and for an occurrence fired already, past which the job's next
// run is to be moved
func Fire(next, fired, now time.Time, force, manual bool) (time.Time, bool) {
	if force || manual {
		return time.Time{}, true
	}
	if next.IsZero() {
		return time.Time{}, false
	}
	if next.Sub(now) >= Skew {
		return time.Time{}, true
	}
	if fired.Equal(next) {
		return time.Time{}, false
	}
	return next, true
}

// Whether a run an outside clock let pass unfired is fired here: at least the grace late, a grace of zero or less firing none. A job that
// runs once only while it is no more than Once late
func Misfired(next, now time.Time, grace time.Duration, recurring bool) bool {
	if grace <= 0 || next.IsZero() {
		return false
	}
	late := now.Sub(next)
	if late < grace {
		return false
	}
	return recurring || late <= Once
}

// How long the next tick waits: the period while ticks go well, doubled for each tick in a row the open files ran out in, up to Backoff
func Wait(period time.Duration, failures int) time.Duration {
	if failures <= 0 {
		return period
	}
	wait := period
	for range failures - 1 {
		if wait *= 2; wait >= Backoff {
			return Backoff
		}
	}
	return min(wait, Backoff)
}

// Moment of the next tick on a fixed rate: the last tick's moment plus the wait, so the time a tick takes is not added to the period; from
// now when a tick ran past it, so the ticks missed are not made up in a burst
func Next(last, now time.Time, wait time.Duration) time.Time {
	next := last.Add(wait)
	if next.Before(now) {
		return now.Add(wait)
	}
	return next
}

// Whether the error says the open files ran out
func Exhausted(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, syscall.EMFILE) || errors.Is(err, syscall.ENFILE) {
		return true
	}
	text := strings.ToLower(err.Error())
	return strings.Contains(text, "too many open files") || strings.Contains(text, "emfile")
}
