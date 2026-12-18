package empty

import (
	"math"
	"math/big"
	"testing"
	"time"
)

func dollars(text string) *big.Rat {
	r, _ := new(big.Rat).SetString(text)
	return r
}

// zero returns an empty-reply attempt with zero generated tokens.
func zero() Attempt {
	return Attempt{Model: "vendor/model-a", Provider: "openrouter", Finish: "stop", Counted: true, Nothing: true}
}

// streak records attempts in sequence, incrementing the retry count after each.
func streak(s *Streak, attempts ...Attempt) {
	for _, a := range attempts {
		s.Record(a, nil)
		s.Retried()
	}
}

func TestDeterministic(t *testing.T) {
	unseen := Attempt{Model: "m", Provider: "p", Finish: "stop"}
	seen := Attempt{Model: "m", Provider: "p", Finish: "stop", Seen: true}
	generated := zero()
	generated.Nothing = false
	length := zero()
	length.Finish = "length"
	other := zero()
	other.Model = "vendor/model-b"
	cases := []struct {
		name     string
		on       bool
		attempts []Attempt
		want     bool
	}{
		{"two zero-output attempts with same signature", true, []Attempt{zero(), zero()}, true},
		{"single attempt", true, []Attempt{zero()}, false},
		{"uncounted with no streamed output", true, []Attempt{unseen, unseen}, true},
		{"uncounted with streamed reasoning fails open", true, []Attempt{seen, seen}, false},
		{"mixed counted and uncounted fails open", true, []Attempt{zero(), unseen}, false},
		{"non-zero generated tokens fail open", true, []Attempt{generated, generated}, false},
		{"zero then generated tokens fails open", true, []Attempt{zero(), generated}, false},
		{"changed finish reason fails open", true, []Attempt{zero(), length}, false},
		{"changed model fails open", true, []Attempt{zero(), other}, false},
		{"guard disabled", false, []Attempt{zero(), zero()}, false},
	}
	for _, c := range cases {
		var s Streak
		streak(&s, c.attempts...)
		if got := s.Deterministic(c.on); got != c.want {
			t.Errorf("%s: deterministic %v, want %v", c.name, got, c.want)
		}
	}
}

func TestNewStreakClearsTheLast(t *testing.T) {
	var s Streak
	streak(&s, zero(), zero())
	if !s.Deterministic(true) {
		t.Fatal("first streak should be deterministic")
	}
	s.Reset()
	s.Record(zero(), nil)
	if s.Deterministic(true) || s.Retries() != 0 {
		t.Fatalf("after Reset(), Deterministic=%v Retries=%d, want false and 0", s.Deterministic(true), s.Retries())
	}
}

func TestBudgetAtEachCost(t *testing.T) {
	five := dollars("5.00")
	cases := []struct {
		name      string
		on        bool
		cost      *big.Rat
		threshold *big.Rat
		want      int
	}{
		{"unknown cost", true, nil, Threshold(), Retries},
		{"above threshold", true, dollars("0.80"), Threshold(), Costly},
		{"exact threshold", true, dollars("0.25"), Threshold(), Costly},
		{"below threshold", true, dollars("0.01"), Threshold(), Retries},
		{"custom higher threshold", true, dollars("0.80"), five, Retries},
		{"guard disabled", false, dollars("9.99"), Threshold(), Retries},
	}
	for _, c := range cases {
		if got := Budget(c.on, c.cost, c.threshold); got != c.want {
			t.Errorf("%s: budget %d, want %d", c.name, got, c.want)
		}
	}
}

func TestLimitFallsBack(t *testing.T) {
	for _, usd := range []float64{math.NaN(), math.Inf(1)} {
		if got := Limit(usd); got.Cmp(big.NewRat(1, 4)) != 0 {
			t.Errorf("Limit(%v) = %v, want default 0.25", usd, got)
		}
	}
	if got := Limit(1.5); got.Cmp(dollars("1.5")) != 0 {
		t.Fatalf("Limit(1.5) = %v, want 1.5", got)
	}
	// Changing a returned default leaves the next default at 0.25.
	Limit(math.NaN()).SetInt64(9)
	if got := Limit(math.NaN()); got.Cmp(big.NewRat(1, 4)) != 0 {
		t.Errorf("Limit(NaN) after a caller changed an earlier default = %v, want 0.25", got)
	}
}

func TestStreakCost(t *testing.T) {
	var s Streak
	s.Record(zero(), dollars("1.10"))
	s.Retried()
	s.Record(zero(), dollars("1.23"))
	if got := s.Cost(); got == nil || got.Cmp(dollars("2.33")) != 0 {
		t.Fatalf("Cost() = %v, want 2.33", got)
	}
	var unknown Streak
	unknown.Record(zero(), nil)
	unknown.Retried()
	unknown.Record(zero(), nil)
	if got := unknown.Cost(); got != nil {
		t.Fatalf("unknown Cost() = %v, want nil", got)
	}
	s.Reset()
	s.Record(zero(), dollars("1.00"))
	if got := s.Cost(); got == nil || got.Cmp(dollars("1.00")) != 0 {
		t.Fatalf("Cost() after Reset() = %v, want 1.00", got)
	}
}

func TestWaits(t *testing.T) {
	for n, step := range map[int]time.Duration{1: 5 * time.Second, 2: 10 * time.Second, 3: 20 * time.Second, 5: time.Minute, 9: time.Minute} {
		for range 50 {
			if wait := Wait(n); wait < step || wait > step+step/2 {
				t.Fatalf("wait %d took %v, want %v to %v", n, wait, step, step+step/2)
			}
		}
	}
}
