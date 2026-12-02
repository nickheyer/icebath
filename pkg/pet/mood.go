package pet

import (
	"regexp"
	"time"
)

// How long a pet shows how something that just happened went, such as a reply that ended, before it goes back to what it does
const Beat = 1600 * time.Millisecond

// What moves a pet: what the session it watches is doing, and when things last happened in it
type Signals struct {
	// A reply is under way, it waits on the person for an approval or an answer, it runs a tool, it thinks before it writes
	Busy, Waiting, Tool, Thinking bool
	// When a reply last ended well, when one failed, when the person last wrote something fond to it and when anything last happened in
	// it; zero for never
	Ended, Failed, Cheered, Last time.Time
	// The reply that ended last left every task of its list done
	Finished bool
}

// State the signals show at the moment, the most telling first: a failure, joy, a reply that ended well, a wait on the person, a tool at
// work, thinking, any work; asleep once nothing happened for as long as sleep, never for no sleep; idle otherwise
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

// Words of affection or thanks aimed at the agent, hearts and the less than three among them, but not a broken heart
var fond = regexp.MustCompile(`(?i)\bgood\s*bot\b|\bi\s*(?:love|luv)\s*(?:you|u|ya)\b|\b(?:love|luv)\s*(?:you|u|ya)\b|\bily(?:sm)?\b|` +
	`\bthank\s*(?:you|u)\b|\b(?:thanks|thx|tysm|ty)\b|<3+|[❤♥🥰😍😘💕💖💗💞💛💜💚💙💓💘💝🩷]`)

// Whether a message a person wrote is fond of the agent, which makes a pet jump for joy
func Fond(text string) bool {
	return fond.MatchString(text)
}
