package empty

import (
	"math/big"
	"math/rand/v2"
	"time"
)

const (
	// Times a streak of replies with nothing in them is asked again while an attempt costs less than the threshold, and once one costs as
	// much
	Retries = 3
	Costly  = 1
	// Times a reply of reasoning alone is asked to go on to its answer before it counts as nothing
	Prefills = 2
	// First wait before a reply is asked again, doubled with each retry up to the longest, each up to half as long again at random
	first   = 5 * time.Second
	longest = time.Minute
	jitter  = 0.5
)

// Dollars one attempt must cost for the streak to be asked again once alone, while no setting says
var Threshold = big.NewRat(1, 4)

// One reply in a streak that came back with nothing in it
type Attempt struct {
	// Model and provider that answered, and why the model said it stopped
	Model, Provider, Finish string
	// Counted reports that the reply included its token usage, and Nothing that the usage was zero tokens, reasoning included
	Counted, Nothing bool
	// Something of the reply was seen as it came, such as its reasoning, though it ended with nothing
	Seen bool
}

// The replies with nothing in them of one reply of the agent, in a row, and what they cost
type Streak struct {
	attempts []Attempt
	cost     *big.Rat
	retries  int
}

// Records one reply with nothing in it at its cost, nil where it is not known. A streak not asked again yet starts again
func (s *Streak) Record(attempt Attempt, cost *big.Rat) {
	if s.retries == 0 {
		s.attempts, s.cost = nil, nil
	}
	s.attempts = append(s.attempts, attempt)
	if cost != nil && cost.Sign() > 0 {
		if s.cost == nil {
			s.cost = new(big.Rat)
		}
		s.cost = new(big.Rat).Add(s.cost, cost)
	}
}

// Counts one more time the streak was asked again, and gives the count
func (s *Streak) Retried() int {
	s.retries++
	return s.retries
}

// Times the streak was asked again so far
func (s *Streak) Retries() int {
	return s.retries
}

// A reply with something in it, or a fallback taking over, ends the streak
func (s *Streak) Reset() {
	s.attempts, s.cost, s.retries = nil, nil, 0
}

// What the replies of the streak cost in dollars together, nil where nothing of it is known
func (s *Streak) Cost() *big.Rat {
	if s.cost == nil || s.cost.Sign() <= 0 {
		return nil
	}
	return s.cost
}

// Deterministic reports whether the same request keeps returning the same empty reply, so retrying will not help: two or more replies, all
// from the same model, provider and finish reason, where each reported zero generated tokens, or none reported its usage and nothing from
// any reply was seen while it streamed. It returns false while the guard is off.
func (s *Streak) Deterministic(on bool) bool {
	if !on || len(s.attempts) < 2 {
		return false
	}
	head := s.attempts[0]
	same, counted, unseen := true, true, true
	for _, a := range s.attempts {
		same = same && a.Model == head.Model && a.Provider == head.Provider && a.Finish == head.Finish
		counted = counted && a.Counted && a.Nothing
		unseen = unseen && !a.Counted && !a.Seen
	}
	return same && (counted || unseen)
}

// Times a streak whose last reply cost the amount is asked again: Retries, Costly where one attempt costs the threshold or more; Retries
// while the guard is off or the cost is not known
func Budget(on bool, cost, threshold *big.Rat) int {
	if !on || cost == nil || threshold == nil || threshold.Sign() <= 0 {
		return Retries
	}
	if cost.Cmp(threshold) >= 0 {
		return Costly
	}
	return Retries
}

// Limit returns the dollar threshold, or Threshold for a number that is not finite or not above zero.
func Limit(usd float64) *big.Rat {
	limit := new(big.Rat)
	if limit.SetFloat64(usd) == nil || limit.Sign() <= 0 {
		return Threshold
	}
	return limit
}

// Wait before the retry of the count, counted from 1: 5 seconds doubled with each up to a minute, up to half as long again at random
func Wait(n int) time.Duration {
	delay := min(first<<min(max(n-1, 0), 8), longest)
	return delay + time.Duration(rand.Float64()*jitter*float64(delay))
}
