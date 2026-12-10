package server

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Complete is the reply marker an agent outputs on its own line to end a loop.
const Complete = "LOOP_COMPLETE"

var (
	timesFlag    = regexp.MustCompile(`\s--times\s+(\S+)`)
	untilFlag    = regexp.MustCompile(`(?s)\s--until\s+(.+)$`)
	completeLine = regexp.MustCompile(`(?im)^\s*LOOP_COMPLETE\s*[.!]?\s*$`)
	digestClock  = regexp.MustCompile(`\d{1,2}:\d{2}(:\d{2})?`)
	digestDate   = regexp.MustCompile(`\d{4}-\d{2}-\d{2}`)
	digestSpan   = regexp.MustCompile(`\b\d+(\.\d+)?\s*(s|sec|secs|seconds|m|min|mins|minutes|h|hr|hrs|hours)\b`)
	digestSpaces = regexp.MustCompile(`\s+`)
)

// LoopHelp describes /loop usage and subcommands.
const LoopHelp = "/loop [interval] <prompt> [--times N] [--until <condition>]\n" +
	"  /loop 5m check the deploy status       first run now, then every 5 minutes\n" +
	"  /loop every 10m /recap                 loops a slash command\n" +
	"  /loop keep fixing the tests            self-paced mode; backs off when output is unchanged\n" +
	"  /loop 2m poll CI --times 30            stops after 30 runs\n" +
	"  /loop 5m watch the queue --until the queue is empty\n" +
	"/loop status, /loop pause, /loop resume, and /loop stop control it; /loops lists all loops.\n" +
	"A loop also ends when the agent ends a reply with " + Complete + "."

// HeartbeatHelp describes /heartbeat usage and subcommands.
const HeartbeatHelp = "/heartbeat every <interval> <prompt>, such as /heartbeat every 10m check CI.\n" +
	"/heartbeat status, /heartbeat pause, /heartbeat resume, and /heartbeat stop control it; /loops lists all heartbeats."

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

// loopArgs stores parsed /loop command arguments.
type loopArgs struct {
	interval time.Duration
	prompt   string
	times    int
	until    string
}

// parseLoop extracts the interval, prompt, --times, and --until flags from a /loop argument string.
func parseLoop(text string) (loopArgs, error) {
	raw := " " + strings.TrimSpace(text)
	var out loopArgs
	if m := timesFlag.FindStringSubmatchIndex(raw); m != nil {
		value := raw[m[2]:m[3]]
		n, err := strconv.Atoi(value)
		if err != nil || n < 1 {
			return out, fmt.Errorf("--times requires a positive integer, got %s.", value)
		}
		out.times = n
		raw = raw[:m[0]] + raw[m[1]:]
	}
	if m := untilFlag.FindStringSubmatchIndex(raw); m != nil {
		out.until = strings.TrimSpace(raw[m[2]:m[3]])
		raw = raw[:m[0]]
	}
	raw = strings.TrimSpace(raw)
	first, rest, _ := strings.Cut(raw, " ")
	if strings.EqualFold(first, "every") && strings.TrimSpace(rest) != "" {
		raw = strings.TrimSpace(rest)
		first, rest, _ = strings.Cut(raw, " ")
	}
	if interval, ok := intervalOf(first); ok {
		out.interval, raw = interval, strings.TrimSpace(rest)
	}
	if raw == "" {
		return out, errors.New("The loop requires a prompt. Use /loop [interval] <prompt>, or /loop help for details.")
	}
	out.prompt = raw
	return out, nil
}

// parseHeartbeat extracts the interval and prompt from a /heartbeat argument string.
func parseHeartbeat(text string) (time.Duration, string, error) {
	raw := strings.TrimSpace(text)
	if word, rest, _ := strings.Cut(raw, " "); strings.EqualFold(word, "every") {
		raw = strings.TrimSpace(rest)
	}
	first, prompt, _ := strings.Cut(raw, " ")
	interval, ok := runner.Interval(first)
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
	return completeLine.MatchString(reply)
}

// digest hashes reply after stripping timestamps and durations to detect unchanged output in self-paced mode.
func digest(reply string) string {
	text := strings.ToLower(strings.TrimSpace(reply))
	text = digestClock.ReplaceAllString(text, "")
	text = digestDate.ReplaceAllString(text, "")
	text = digestSpan.ReplaceAllString(text, "")
	text = digestSpaces.ReplaceAllString(text, " ")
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

// runs formats the loop's run count and stop conditions.
func (l *Loop) runs() string {
	runs := strs.Count(l.Fired, "run")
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
		return "No loop is set."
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

// status returns a one-line status summary for the heartbeat.
func (h *Heartbeat) status() string {
	if h == nil {
		return "No heartbeat is set."
	}
	fired := ""
	if h.Count > 0 {
		fired = ", " + strs.Count(h.Count, "time") + " so far"
	}
	if h.Status == active {
		when := "due once the session is idle"
		if next := time.Until(h.anchor().Add(h.Interval)); next >= time.Second/2 {
			when = "next in about " + strs.About(next)
		}
		return fmt.Sprintf("Heartbeat runs every %s of inactivity, %s%s: %s", strs.Span(h.Interval), when, fired, h.Prompt)
	}
	return fmt.Sprintf("Heartbeat paused, every %s of inactivity%s: %s", strs.Span(h.Interval), fired, h.Prompt)
}

// anchor returns the last wakeup time, or creation time if it has not fired yet.
func (h *Heartbeat) anchor() time.Time {
	if h.Last.IsZero() {
		return h.Created
	}
	return h.Last
}

func because(reason string) string {
	if reason == "" {
		return ""
	}
	return ", " + strs.Lower(strings.TrimSuffix(reason, "."))
}
