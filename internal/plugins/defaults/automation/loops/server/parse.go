package server

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Complete is the reply marker an agent outputs on its own line to end a loop.
const Complete = "LOOP_COMPLETE"

var (
	timesFlag    = lazyRegexp(`\s--times\s+(\S+)`)
	untilFlag    = lazyRegexp(`(?s)\s--until\s+(.+)$`)
	laterFlag    = lazyRegexp(`(^|\s)--later(\s|$)`)
	foreverFlag  = lazyRegexp(`(^|\s)--forever(\s|$)`)
	bareNumber   = lazyRegexp(`^\d+(\.\d+)?$`)
	completeLine = lazyRegexp(`(?im)^\s*LOOP_COMPLETE\s*[.!]?\s*$`)
	digestClock  = lazyRegexp(`\d{1,2}:\d{2}(:\d{2})?`)
	digestDate   = lazyRegexp(`\d{4}-\d{2}-\d{2}`)
	digestSpan   = lazyRegexp(`\b\d+(\.\d+)?\s*(s|sec|secs|seconds|m|min|mins|minutes|h|hr|hrs|hours)\b`)
	digestSpaces = lazyRegexp(`\s+`)
)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// LoopHelp describes /loop usage and subcommands.
const LoopHelp = "/loop [interval] <prompt> [--times N] [--forever] [--later] [--until <condition>]\n" +
	"  /loop 5m check the deploy status       first run now, then every 5 minutes\n" +
	"  /loop every 10m /recap                 loops a slash command\n" +
	"  /loop keep fixing the tests            self-paced mode; backs off when output is unchanged\n" +
	"  /loop 2m poll CI --times 30            stops after 30 runs\n" +
	"  /loop 10m check CI --later --forever   first run in 10 minutes, with no run limit\n" +
	"  /loop 5m watch the queue --until the queue is empty\n" +
	"  /loop every 1.5h summarize the inbox   1.5h, 90min, and 1d spellings work too\n" +
	"/loop status, /loop pause, /loop resume, and /loop stop control it; /loops lists all loops.\n" +
	"Without a loop on the session, those controls reach its heartbeat.\n" +
	"/loop writable <folder>... sets the folders its wakeups may change without asking, /loop writable clear removes them, and\n" +
	"/loop writable shows them. Quote a folder whose name has spaces.\n" +
	"A loop also ends when the agent ends a reply with " + Complete + "."

// HeartbeatHelp describes /heartbeat usage and subcommands.
const HeartbeatHelp = "/heartbeat every <interval> <prompt>, such as /heartbeat every 10m check CI or /heartbeat every 2 hours read the inbox.\n" +
	"The prompt runs once the session has been idle for the interval, and again after each further idle interval.\n" +
	"/heartbeat status, /heartbeat pause, /heartbeat resume, and /heartbeat stop control it; /loops lists all heartbeats.\n" +
	"/heartbeat writable <folder>... sets the folders its wakeups may change without asking, /heartbeat writable clear removes them,\n" +
	"and /heartbeat writable shows them. Quote a folder whose name has spaces.\n" +
	"For a fixed schedule that does not wait for idle time, use /loop <interval> <prompt> --later --forever."

// minHeartbeat is the minimum allowed heartbeat interval.
const minHeartbeat = time.Minute

// intervalOf parses a leading-digit duration token (e.g. 30s, 5m, 1h30m).
func intervalOf(token string) (time.Duration, bool) {
	token = strings.TrimSpace(token)
	if token == "" || !unicode.IsDigit(rune(token[0])) {
		return 0, false
	}
	return runner.Interval(token)
}

// flagged removes every standalone appearance of a word flag from text and reports whether it appeared.
func flagged(text string, flag *regexp.Regexp) (string, bool) {
	found := false
	for flag.MatchString(text) {
		text, found = flag.ReplaceAllString(text, " "), true
	}
	return strings.TrimSpace(text), found
}

// parseLoop extracts the interval, prompt, --times, --until, --later, and --forever flags from a /loop argument string. The word
// flags may appear anywhere; --until takes the rest of the line.
func parseLoop(text string) (LoopSpec, error) {
	var out LoopSpec
	trimmed, later := flagged(strings.TrimSpace(text), laterFlag())
	trimmed, forever := flagged(trimmed, foreverFlag())
	out.Later, out.Forever = later, forever
	raw := " " + trimmed
	if m := timesFlag().FindStringSubmatchIndex(raw); m != nil {
		value := raw[m[2]:m[3]]
		n, err := strconv.Atoi(value)
		if err != nil || n < 1 {
			return out, fmt.Errorf("--times requires a positive integer, got %s.", value)
		}
		out.Times = n
		raw = raw[:m[0]] + raw[m[1]:]
	}
	if m := untilFlag().FindStringSubmatchIndex(raw); m != nil {
		out.Until = strings.TrimSpace(raw[m[2]:m[3]])
		raw = raw[:m[0]]
	}
	raw = strings.TrimSpace(raw)
	first, rest, _ := strings.Cut(raw, " ")
	if strings.EqualFold(first, "every") && strings.TrimSpace(rest) != "" {
		raw = strings.TrimSpace(rest)
		first, rest, _ = strings.Cut(raw, " ")
	}
	if interval, ok := intervalOf(first); ok {
		out.Interval, raw = interval, strings.TrimSpace(rest)
	}
	if raw == "" {
		return out, errors.New("The loop requires a prompt. Use /loop [interval] <prompt>, or /loop help for details.")
	}
	out.Prompt = raw
	return out, nil
}

// parseHeartbeat extracts the interval and prompt from a /heartbeat argument string. The interval may be one word (10m, 1.5h,
// 2hours) or a number and a unit word (90 minutes, 2 hours), with an optional leading "every".
func parseHeartbeat(text string) (time.Duration, string, error) {
	raw := strings.TrimSpace(text)
	if word, rest, _ := strings.Cut(raw, " "); strings.EqualFold(word, "every") {
		raw = strings.TrimSpace(rest)
	}
	first, prompt, _ := strings.Cut(raw, " ")
	interval, ok := runner.Interval(first)
	if !ok && bareNumber().MatchString(first) {
		unit, rest, _ := strings.Cut(strings.TrimSpace(prompt), " ")
		if joined, fits := runner.Interval(first + unit); fits && unit != "" && !unicode.IsDigit(rune(unit[0])) {
			interval, ok, prompt = joined, true, rest
		}
	}
	switch {
	case !ok:
		return 0, "", errors.New("A heartbeat requires an interval, such as /heartbeat every 10m check CI.")
	case interval < minHeartbeat:
		return 0, "", fmt.Errorf("Heartbeat interval must be at least %s.", strs.Span(minHeartbeat))
	case strings.TrimSpace(prompt) == "":
		return 0, "", errors.New("The heartbeat requires a prompt after the interval, such as /heartbeat every 10m check CI.")
	}
	return interval.Truncate(time.Second), strings.TrimSpace(prompt), nil
}

// completed reports whether reply includes the Complete marker on its own line.
func completed(reply string) bool {
	return completeLine().MatchString(reply)
}

// digest hashes reply after stripping timestamps and durations to detect unchanged output in self-paced mode.
func digest(reply string) string {
	text := strings.ToLower(strings.TrimSpace(reply))
	text = digestClock().ReplaceAllString(text, "")
	text = digestDate().ReplaceAllString(text, "")
	text = digestSpan().ReplaceAllString(text, "")
	text = digestSpaces().ReplaceAllString(text, " ")
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

// wakeup formats the prompt sent to the agent for a loop wakeup, leaving slash commands unchanged.
func (l *Loop) wakeup() string {
	if strings.HasPrefix(strings.TrimLeftFunc(l.Prompt, unicode.IsSpace), "/") {
		return strings.TrimSpace(l.Prompt)
	}
	cadence := "in self-paced mode"
	if l.Mode == modeInterval {
		cadence = "every " + strs.Span(l.Interval)
	}
	stop := "When the task is complete, no longer applies, or what you are monitoring has finished, state that clearly and end your reply with " +
		Complete + " on its own line to end the loop."
	condition := ""
	if l.Until != "" {
		condition = "\n\nStop condition: " + l.Until + ". Include evidence when this is met."
		stop = "When that condition is met or the task no longer applies, state that clearly and end your reply with " + Complete +
			" on its own line to end the loop."
	}
	return fmt.Sprintf("Wakeup %d for the user's loop (%s).\n\nTask: %s%s\n\nRun the task now against current state. Re-check files, "+
		"processes, and services rather than relying on earlier wakeups. Summarize briefly what you found or did this time. %s",
		l.Fired, cadence, l.Prompt, condition, stop)
}

// shown returns the compact transcript label for a loop wakeup.
func (l *Loop) shown() string {
	return fmt.Sprintf("Loop, wakeup %d: %s", l.Fired, l.Prompt)
}

// wakeup formats the prompt sent to the agent for a heartbeat wakeup.
func (h *Heartbeat) wakeup() string {
	return fmt.Sprintf("The user's heartbeat triggered after the session was idle for %s.\n\n%s\n\nIf there is nothing useful to do or "+
		"report right now, reply briefly that nothing changed without inventing extra work.", strs.Span(h.Interval), h.Prompt)
}

// shown returns the compact transcript label for a heartbeat wakeup.
func (h *Heartbeat) shown() string {
	return "Heartbeat: " + h.Prompt
}

// cadence formats the loop's schedule as a short phrase.
func (l *Loop) cadence() string {
	if l.Mode == modePaced {
		if l.Delay > 0 {
			return "self-paced, currently every " + strs.Span(l.Delay)
		}
		return "self-paced"
	}
	return "every " + strs.Span(l.Interval)
}

// cadence formats the heartbeat's schedule as a short phrase.
func (h *Heartbeat) cadence() string {
	return "after " + strs.Span(h.Interval) + " of inactivity"
}

// limit returns the loop's run limit, or zero for none, and whether that limit is the profile's default run limit, which pauses the
// loop, rather than a run count asked for, which ends it.
func (l *Loop) limit() (int, bool) {
	if l.Times > 0 {
		return l.Times, false
	}
	return l.MaxTicks, l.MaxTicks > 0
}

// runs formats the loop's run count and stop conditions.
func (l *Loop) runs() string {
	runs := strs.Count(l.Fired, "run") + ", no limit"
	switch {
	case l.Times > 0:
		runs = strs.Number(float64(l.Fired)) + " of " + strs.Count(l.Times, "run")
	case l.MaxTicks > 0:
		runs = strs.Number(float64(l.Fired)) + " of at most " + strs.Count(l.MaxTicks, "run")
	}
	if l.Until != "" {
		runs += ", until " + l.Until
	}
	return runs
}

// status returns a one-line status summary for the loop.
func (l *Loop) status() string {
	if l == nil {
		return "No loop is set. Start one with /loop [interval] <prompt>."
	}
	switch l.Status {
	case active:
		next := "due now"
		if l.Awaiting {
			next = "a wakeup is running"
		} else if left := time.Until(l.Next); left > time.Second {
			next = "next in " + strs.About(left)
		}
		return fmt.Sprintf("Loop active, %s, %s, %s: %s", l.cadence(), l.runs(), next, l.Prompt)
	case paused:
		return fmt.Sprintf("Loop paused, %s, %s%s: %s", l.cadence(), l.runs(), because(l.Reason), l.Prompt)
	}
	return fmt.Sprintf("Loop ended after %s%s: %s", strs.Count(l.Fired, "run"), because(l.Reason), l.Prompt)
}

// status returns a one-line status summary for the heartbeat, given when its session was last used.
func (h *Heartbeat) status(used time.Time) string {
	if h == nil {
		return "No heartbeat is set. Set one with /heartbeat every <interval> <prompt>."
	}
	fired := ""
	if h.Count > 0 {
		fired = ", " + strs.Count(h.Count, "time") + " so far"
	}
	switch h.Status {
	case active:
		when := "due once the session is idle"
		if h.Awaiting {
			when = "a wakeup is running"
		} else if next := time.Until(h.next(used)); next >= time.Second/2 {
			when = "next in about " + strs.About(next)
		}
		return fmt.Sprintf("Heartbeat runs every %s of inactivity, %s%s: %s", strs.Span(h.Interval), when, fired, h.Prompt)
	case paused:
		return fmt.Sprintf("Heartbeat paused, every %s of inactivity%s%s: %s", strs.Span(h.Interval), fired, because(h.Reason), h.Prompt)
	}
	return fmt.Sprintf("Heartbeat ended after %s%s: %s", strs.Count(h.Count, "run"), because(h.Reason), h.Prompt)
}

// anchor returns when idle time starts counting for the heartbeat: its creation, its last wakeup, or its last resume, whichever is
// latest.
func (h *Heartbeat) anchor() time.Time {
	return latest(h.Created, h.Last, h.Resumed)
}

// next returns when the heartbeat fires next, given when its session was last used, or zero while it is inactive or a wakeup runs.
// Use of the session pushes the next wakeup later, because a heartbeat waits for the session to sit idle for its interval.
func (h *Heartbeat) next(used time.Time) time.Time {
	if h == nil || h.Status != active || h.Awaiting || h.Interval <= 0 {
		return time.Time{}
	}
	return latest(h.anchor(), used).Add(h.Interval)
}

func because(reason string) string {
	if reason == "" {
		return ""
	}
	return ", " + strs.Lower(strings.TrimSuffix(reason, "."))
}
