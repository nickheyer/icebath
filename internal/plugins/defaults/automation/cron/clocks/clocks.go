package clocks

import (
	"cmp"
	"errors"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const (
	// Builtin is the scheduler's in-process clock name.
	Builtin = "builtin"
	// Life is how long a fire claim remains valid before an inactive claim expires.
	Life = 5 * time.Minute
	// Skew is the early-fire tolerance window for claiming a scheduled occurrence.
	Skew = time.Minute
	// Once is the maximum lateness for firing a missed one-time job when an external scheduler fails to fire it.
	Once = 2 * time.Minute
	// Backoff is the maximum tick retry delay during file descriptor exhaustion.
	Backoff = 15 * time.Minute
)

// Clock describes an available scheduling clock for a profile.
type Clock struct {
	Name, Title string
	// Inside is true when using the built-in in-process clock.
	Inside bool
	// Runs is true if the clock actively schedules runs, and Lacks and Failing report unavailability or recent errors.
	Runs           bool
	Lacks, Failing string
}

// Named normalizes a scheduler setting value, mapping empty and legacy in-process names to Builtin.
func Named(setting string) string {
	switch name := strings.ToLower(strings.TrimSpace(setting)); name {
	case "", "in-process", "inprocess":
		return Builtin
	default:
		return name
	}
}

// Find returns the external clock matching name, or nil if not found.
func Find(clocks []Clock, name string) *Clock {
	for i := range clocks {
		if clocks[i].Name == name && !clocks[i].Inside {
			return &clocks[i]
		}
	}
	return nil
}

// Choose selects the active clock for named, falling back to builtin with a user-facing reason if unavailable or failing.
func Choose(named string, builtin Clock, found *Clock) (Clock, string) {
	if named == Builtin {
		return builtin, ""
	}
	if found == nil {
		return builtin, "The scheduler " + named + " is unavailable because its plugin is off, stopped, or removed, so icebath's built-in clock " +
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
			"jobs until it restarts."
	}
	return *found, ""
}

// Claim records a scheduler's lock on a job execution and optional scheduled occurrence.
type Claim struct {
	At         time.Time `json:"at"`
	By         string    `json:"by"`
	Occurrence time.Time `json:"occurrence,omitzero"`
}

// Claimant formats a claim owner identifier from hostname, process ID, and unique token.
func Claimant(host string, pid int, token string) string {
	return cmp.Or(host, "localhost") + ":" + strconv.Itoa(pid) + ":" + token
}

// Owner parses the hostname and PID from a claimant string, returning false if invalid.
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

// Live reports whether the claim is still within its TTL and owned by a living process.
func (c *Claim) Live(now time.Time, dead bool) bool {
	if c == nil || c.At.IsZero() {
		return false
	}
	age := now.Sub(c.At)
	return age >= 0 && age < Life && !dead
}

// Fire determines whether a job can fire and returns the claimed occurrence (zero for manual, forced, or early fires).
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

// Misfired reports whether an external scheduler has left a due run unfired past grace, bounded by Once for one-time jobs.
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

// Wait computes the next tick interval with exponential backoff up to Backoff during consecutive EMFILE/ENFILE failures.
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

// Next returns the next fixed-rate tick time, resetting from now if the previous tick overran.
func Next(last, now time.Time, wait time.Duration) time.Time {
	next := last.Add(wait)
	if next.Before(now) {
		return now.Add(wait)
	}
	return next
}

// Exhausted reports whether err indicates process or system file descriptor exhaustion.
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
