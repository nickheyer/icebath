package promptcache

import (
	"fmt"
	"strings"
	"time"
)

// LineExtras is what the context line tells beside the window: an adaptive tier still on 5m, the route's learned rule as DisplayRule
// gives it, and keep-alives stopped after misses
type LineExtras struct {
	Pending    bool
	Learned    string
	WarmingOff bool
}

// Line returns the prompt cache line of /context: warm until the guaranteed end, maybe warm until the estimated end, expired and how long
// ago, or unknown and why. It is empty for a session that never touched a cache
func Line(w *Window, extras LineExtras, now time.Time) string {
	if w == nil {
		return ""
	}
	parts := []string{cacheLine(w, now)}
	if extras.Pending {
		parts = append(parts, "Tier: 5m until the 5-minute cache first expires, then 1h.")
	}
	if extras.Learned != "" {
		parts = append(parts, "Learned: "+extras.Learned+".")
	}
	if extras.WarmingOff {
		parts = append(parts, "Keep-alives: off, they missed the cache.")
	}
	return strings.Join(parts, " ")
}

func cacheLine(w *Window, now time.Time) string {
	if w.Confidence == Unsure || w.Estimated.IsZero() && !Warm(w, now) {
		switch w.Reason {
		case reasonRotated, reasonCompacted, reasonRouteChanged:
			return "Prompt cache: unknown (the route, session or context changed since the last cached request)."
		case ReasonRuntime:
			return "Prompt cache: unknown (this runtime sets its own cache options, which icebath cannot see)."
		case reasonStorage:
			return "Prompt cache: unknown (the session store could not be read)."
		}
		return "Prompt cache: unknown (this provider does not publish how long it keeps its cache)."
	}
	facts := w.Tier + ", " + string(w.Confidence)
	switch {
	case Warm(w, now):
		return fmt.Sprintf("Prompt cache: warm until %s (%s left; %s).", clockTime(w.Guaranteed), Duration(w.Guaranteed.Sub(now)), facts)
	case !Cold(w, now):
		return fmt.Sprintf("Prompt cache: may still be warm until %s (at most %s more; %s).", clockTime(w.Estimated),
			Duration(w.Estimated.Sub(now)), facts)
	}
	return fmt.Sprintf("Prompt cache: expired %s ago (%s), so the next message processes the whole prompt again.", Duration(now.Sub(w.Estimated)),
		facts)
}

// UsageLine returns the prompt cache line of /usage from what WarmUntil read, empty when nothing is known
func UsageLine(until time.Time, state State, now time.Time) string {
	switch state {
	case Live:
		if remaining := until.Sub(now); remaining > 0 {
			return fmt.Sprintf("Prompt cache: live, %s left (until %s)", Duration(remaining), clockTime(until))
		}
		fallthrough
	case Gone:
		return "Prompt cache: cold (the next message processes the whole prompt again)"
	}
	return ""
}

// TimeLeft returns the time left beside a live status: whole minutes, and <1m in the last minute
func TimeLeft(until, now time.Time) string {
	remaining := int64(until.Sub(now) / time.Second)
	if remaining < 60 {
		return "<1m"
	}
	hours, minutes := remaining/3600, remaining/60%60
	switch {
	case hours > 0 && minutes > 0:
		return fmt.Sprintf("%dh %dm", hours, minutes)
	case hours > 0:
		return fmt.Sprintf("%dh", hours)
	}
	return fmt.Sprintf("%dm", minutes)
}

// Duration returns a span in seconds, minutes and seconds, or hours and minutes, zero for a span that passed
func Duration(d time.Duration) string {
	seconds := max(0, int64(d/time.Second))
	if seconds < 60 {
		return fmt.Sprintf("%ds", seconds)
	}
	minutes, rest := seconds/60, seconds%60
	if minutes < 60 {
		if rest > 0 {
			return fmt.Sprintf("%dm %ds", minutes, rest)
		}
		return fmt.Sprintf("%dm", minutes)
	}
	hours, minutes := minutes/60, minutes%60
	if minutes > 0 {
		return fmt.Sprintf("%dh %dm", hours, minutes)
	}
	return fmt.Sprintf("%dh", hours)
}

func clockTime(t time.Time) string {
	return t.Local().Format("15:04")
}
