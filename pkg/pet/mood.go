package pet

import "time"

// Beat is the display duration for transient event states (failures, cheers, completed turns).
const Beat = 1600 * time.Millisecond

// Signals captures the current session state and event timestamps driving pet mood.
type Signals struct {
	// Active session flags: generating a reply, awaiting user input, running a tool, or reasoning.
	Busy, Waiting, Tool, Thinking bool
	// Timestamps for the last successful reply, failure, user praise, and any activity; zero if never.
	Ended, Failed, Cheered, Last time.Time
	// True if the most recent completed turn finished all tasks.
	Finished bool
}

// Mood derives the highest-priority pet State from s at time now, transitioning to Asleep after sleep inactivity if sleep > 0.
func Mood(s Signals, now time.Time, sleep time.Duration) State {
	recent := func(at time.Time) bool { return !at.IsZero() && now.Sub(at) < Beat && !now.Before(at) }
	switch {
	case recent(s.Failed):
		return Failed
	case recent(s.Cheered), recent(s.Ended) && s.Finished:
		return Jump
	case recent(s.Ended):
		return Wave
	case s.Waiting:
		return Waiting
	case s.Tool:
		return Run
	case s.Thinking:
		return Review
	case s.Busy:
		return Run
	case sleep > 0 && !s.Last.IsZero() && now.Sub(s.Last) >= sleep:
		return Asleep
	}
	return Idle
}

// Matches expressions of praise, gratitude, or heart emojis (excluding broken hearts), compiled on first use.
var fond = lazyRegexp(`(?i)\bgood\s*bot\b|\bi\s*(?:love|luv)\s*(?:you|u|ya)\b|\b(?:love|luv)\s*(?:you|u|ya)\b|\bily(?:sm)?\b|` +
	`\bthank\s*(?:you|u)\b|\b(?:thanks|thx|tysm|ty)\b|<3+|[❤♥🥰😍😘💕💖💗💞💛💜💚💙💓💘💝🩷]`)

// Fond reports whether text contains praise or affection that triggers a Jump reaction.
func Fond(text string) bool {
	return fond().MatchString(text)
}
