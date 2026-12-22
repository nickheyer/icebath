package empty

import (
	"math/big"
	"math/rand/v2"
	"time"
)

const (
	// Default retry limits for consecutive empty replies: 3 normally, 1 when an attempt reaches the cost threshold.
	Retries = 3
	Costly  = 1
	// Maximum reasoning-only continuations before counting as an empty reply.
	Prefills = 2
	// Exponential backoff parameters for empty-reply retries.
	first   = 5 * time.Second
	longest = time.Minute
	jitter  = 0.5
)

// Threshold returns the default per-attempt USD cost at or above which retries drop to Costly. Each call returns a fresh value, so a
// caller that changes the result never changes the default.
func Threshold() *big.Rat {
	return big.NewRat(1, 4)
}

// Attempt records one empty reply in a retry streak.
type Attempt struct {
	// Model, provider, and finish reason reported for the attempt.
	Model, Provider, Finish string
	// Counted reports whether token usage was included, and Nothing reports zero generated tokens (including reasoning).
	Counted, Nothing bool
	// Seen reports whether any streamed output (such as reasoning) arrived before the empty finish.
	Seen bool
}

// Streak tracks consecutive empty replies and their cumulative cost within a turn.
type Streak struct {
	attempts []Attempt
	cost     *big.Rat
	retries  int
}

// Record appends an empty-reply attempt and adds its cost if known, starting a fresh streak when retries == 0.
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

// Retried increments and returns the retry counter.
func (s *Streak) Retried() int {
	s.retries++
	return s.retries
}

// Retries returns the number of retries recorded in the current streak.
func (s *Streak) Retries() int {
	return s.retries
}

// Reset clears the streak after a non-empty reply or fallback switch.
func (s *Streak) Reset() {
	s.attempts, s.cost, s.retries = nil, nil, 0
}

// Cost returns the cumulative USD cost of the streak, or nil if unknown.
func (s *Streak) Cost() *big.Rat {
	if s.cost == nil || s.cost.Sign() <= 0 {
		return nil
	}
	return s.cost
}

// Deterministic reports whether two or more consecutive empty replies share the same signature and produced zero tokens or no streamed output.
// Returns false when the guard is disabled.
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

// Budget returns the retry limit: Costly if cost meets threshold when enabled, otherwise Retries.
func Budget(on bool, cost, threshold *big.Rat) int {
	if !on || cost == nil || threshold == nil || threshold.Sign() <= 0 {
		return Retries
	}
	if cost.Cmp(threshold) >= 0 {
		return Costly
	}
	return Retries
}

// Limit converts usd to *big.Rat, falling back to Threshold if non-positive or non-finite.
func Limit(usd float64) *big.Rat {
	limit := new(big.Rat)
	if limit.SetFloat64(usd) == nil || limit.Sign() <= 0 {
		return Threshold()
	}
	return limit
}

// Wait returns the jittered backoff delay for 1-based retry n (5s doubling up to 1m, plus up to 50% jitter).
func Wait(n int) time.Duration {
	delay := min(first<<min(max(n-1, 0), 8), longest)
	return delay + time.Duration(rand.Float64()*jitter*float64(delay))
}
