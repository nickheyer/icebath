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

// What the agent ends a wakeup's reply with to end its loop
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

// What /loop answers when asked for help
const LoopHelp = "/loop [interval] <prompt> [--times N] [--until <condition>]\n" +
	"  /loop 5m check the deploy status       first run now, then every 5 minutes\n" +
	"  /loop every 10m /recap                 loops a slash command\n" +
	"  /loop keep fixing the tests            sets its own pace, waiting longer while nothing changes\n" +
	"  /loop 2m poll CI --times 30            stops after 30 runs\n" +
	"  /loop 5m watch the queue --until the queue is empty\n" +
	"/loop status, /loop pause, /loop resume and /loop stop control it, and /loops shows every loop.\n" +
	"A loop also ends when the agent ends a reply with " + Complete + "."

// What /heartbeat answers when asked for help
const HeartbeatHelp = "/heartbeat every <interval> <prompt>, such as /heartbeat every 10m check CI.\n" +
	"/heartbeat status, /heartbeat pause, /heartbeat resume and /heartbeat stop control it, and /loops shows every heartbeat."

// Shortest interval of a heartbeat, below which it would be a busy loop
const minHeartbeat = time.Minute

// Length of a token that starts with a digit, such as 30s, 5m, 2h or 1h30m; false for words, a bare number or zero
func intervalOf(token string) (time.Duration, bool) {
	token = strings.TrimSpace(token)
	if token == "" || !unicode.IsDigit(rune(token[0])) {
		return 0, false
	}
	return runner.Interval(token)
}

// What /loop was asked for: an interval, none for a loop that sets its own pace, the prompt, how many runs and what ends it
type loopArgs struct {
	interval time.Duration
	prompt   string
	times    int
	until    string
}

// Reads the interval, the prompt and the --times and --until flags of /loop; an error the person reads when it can't
func parseLoop(text string) (loopArgs, error) {
	raw := " " + strings.TrimSpace(text)
	var out loopArgs
	if m := timesFlag.FindStringSubmatchIndex(raw); m != nil {
		value := raw[m[2]:m[3]]
		n, err := strconv.Atoi(value)
		if err != nil || n < 1 {
			return out, fmt.Errorf("--times takes a whole number above zero, not %s.", value)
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
		return out, errors.New("The loop needs a prompt. Write /loop [interval] <prompt>, or /loop help for more.")
	}
	out.prompt = raw
	return out, nil
}

// Interval and prompt of /heartbeat, such as every 10m check CI; an error the person reads below the shortest or without either
func parseHeartbeat(text string) (time.Duration, string, error) {
	raw := strings.TrimSpace(text)
	if word, rest, _ := strings.Cut(raw, " "); strings.EqualFold(word, "every") {
		raw = strings.TrimSpace(rest)
	}
	first, prompt, _ := strings.Cut(raw, " ")
	interval, ok := runner.Interval(first)
	switch {
	case !ok:
		return 0, "", errors.New("A heartbeat needs an interval, such as /heartbeat every 10m check CI.")
	case interval < minHeartbeat:
		return 0, "", fmt.Errorf("A heartbeat comes back at most once a minute. Give an interval of %s or more.", strs.Span(minHeartbeat))
	case strings.TrimSpace(prompt) == "":
		return 0, "", errors.New("The heartbeat needs a prompt after its interval, such as /heartbeat every 10m check CI.")
	}
	return interval.Truncate(time.Second), strings.TrimSpace(prompt), nil
}

// Whether the reply ends the loop with the marker on a line of its own
func completed(reply string) bool {
	return completeLine.MatchString(reply)
}

// Digest of a report with its times and dates left out, so a loop at its own pace knows when nothing changed
func digest(reply string) string {
	text := strings.ToLower(strings.TrimSpace(reply))
	text = digestClock.ReplaceAllString(text, "")
	text = digestDate.ReplaceAllString(text, "")
	text = digestSpan.ReplaceAllString(text, "")
	text = digestSpaces.ReplaceAllString(text, " ")
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

// What the agent is sent at a wakeup; a slash command as it is
func (l *Loop) wakeup() string {
	if strings.HasPrefix(strings.TrimLeftFunc(l.Prompt, unicode.IsSpace), "/") {
		return strings.TrimSpace(l.Prompt)
	}
	cadence := "at its own pace"
	if l.Mode == modeInterval {
		cadence = "every " + strs.Span(l.Interval)
	}
	stop := "When the task is done, no longer applies, or what you watch has finished, say so and end your reply with " + Complete +
		" on a line of its own, which ends the loop."
	condition := ""
	if l.Until != "" {
		condition = "\n\nIt stops once this holds: " + l.Until + ". Show what you found of it."
		stop = "When that holds, or the task no longer applies, say so and end your reply with " + Complete + " on a line of its own, " +
			"which ends the loop."
	}
	return fmt.Sprintf("Wakeup %d of the loop the user set, which comes back %s.\n\nThe task: %s%s\n\nDo the task now against how things "+
		"stand at this moment. Check files, processes and services again rather than trusting what earlier wakeups found. Say briefly "+
		"what you found or did this time. %s", l.Fired, cadence, l.Prompt, condition, stop)
}

// What the transcript shows of a wakeup in place of what the agent is sent
func (l *Loop) shown() string {
	return fmt.Sprintf("Loop, wakeup %d: %s", l.Fired, l.Prompt)
}

// What the agent is sent when the heartbeat comes back
func (h *Heartbeat) wakeup() string {
	return fmt.Sprintf("The heartbeat the user set comes back after the session sat idle for %s, with this to do.\n\n%s\n\nWhen there is "+
		"nothing worth doing or saying for it now, reply in a few words that nothing changed, and invent no work.", strs.Span(h.Interval),
		h.Prompt)
}

// What the transcript shows of a heartbeat in place of what the agent is sent
func (h *Heartbeat) shown() string {
	return "Heartbeat: " + h.Prompt
}

// How often the loop wakes up, in words
func (l *Loop) cadence() string {
	if l.Mode == modePaced {
		if l.Delay > 0 {
			return "at its own pace, now every " + strs.Span(l.Delay)
		}
		return "at its own pace"
	}
	return "every " + strs.Span(l.Interval)
}

// Runs of the loop in words, with its end when it has one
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

// One line of how the loop stands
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
		return fmt.Sprintf("The loop is on, %s, %s, %s: %s", l.cadence(), l.runs(), next, l.Prompt)
	case paused:
		return fmt.Sprintf("The loop is paused, %s, %s%s: %s", l.cadence(), l.runs(), because(l.Reason), l.Prompt)
	}
	return fmt.Sprintf("The loop ended after %s%s: %s", strs.Count(l.Fired, "run"), because(l.Reason), l.Prompt)
}

// One line of how the heartbeat stands
func (h *Heartbeat) status() string {
	if h == nil {
		return "No heartbeat is set. Set one with /heartbeat every <interval> <prompt>."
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
		return fmt.Sprintf("The heartbeat comes back every %s of quiet, %s%s: %s", strs.Span(h.Interval), when, fired, h.Prompt)
	}
	return fmt.Sprintf("The heartbeat is paused, every %s of quiet%s: %s", strs.Span(h.Interval), fired, h.Prompt)
}

// When the heartbeat last came back, or was set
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
