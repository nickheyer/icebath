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

// An attempt of the model that said it took a prompt and generated nothing
func zero() Attempt {
	return Attempt{Model: "anthropic/claude-fable-5", Provider: "openrouter", Finish: "stop", Counted: true, Nothing: true}
}

// Records the attempts in a row, each asked again after it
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
	other.Model = "openai/gpt-5"
	cases := []struct {
		name     string
		on       bool
		attempts []Attempt
		want     bool
	}{
		{"two zero output attempts of one signature", true, []Attempt{zero(), zero()}, true},
		{"a single attempt never", true, []Attempt{zero()}, false},
		{"no usage and nothing seen as it came", true, []Attempt{unseen, unseen}, true},
		{"no usage with reasoning seen fails open", true, []Attempt{seen, seen}, false},
		{"usage on one and not the other fails open", true, []Attempt{zero(), unseen}, false},
		{"tokens generated fail open", true, []Attempt{generated, generated}, false},
		{"zero then generated fails open", true, []Attempt{zero(), generated}, false},
		{"a finish reason that changed fails open", true, []Attempt{zero(), length}, false},
		{"a model that changed fails open", true, []Attempt{zero(), other}, false},
		{"the guard turned off", false, []Attempt{zero(), zero()}, false},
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
		t.Fatal("the first streak is not deterministic")
	}
	s.Reset()
	s.Record(zero(), nil)
	if s.Deterministic(true) || s.Retries() != 0 {
		t.Fatalf("a new streak kept the last one's attempts or %d retries", s.Retries())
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
		{"cost not known", true, nil, Threshold, Retries},
		{"an attempt costing more than the threshold", true, dollars("0.80"), Threshold, Costly},
		{"an attempt costing the threshold exactly", true, dollars("0.25"), Threshold, Costly},
		{"an attempt below the threshold", true, dollars("0.01"), Threshold, Retries},
		{"a threshold of the settings above the cost", true, dollars("0.80"), five, Retries},
		{"the guard turned off", false, dollars("9.99"), Threshold, Retries},
	}
	for _, c := range cases {
		if got := Budget(c.on, c.cost, c.threshold); got != c.want {
			t.Errorf("%s: budget %d, want %d", c.name, got, c.want)
		}
	}
}

func TestLimitFallsBack(t *testing.T) {
	for _, usd := range []float64{0, -1, math.NaN(), math.Inf(1)} {
		if got := Limit(usd); got.Cmp(big.NewRat(1, 4)) != 0 {
			t.Errorf("a threshold of %v gave %v, want the default 0.25", usd, got)
		}
	}
	if got := Limit(1.5); got.Cmp(dollars("1.5")) != 0 {
		t.Fatalf("a threshold of 1.5 gave %v", got)
	}
}

func TestStreakCost(t *testing.T) {
	var s Streak
	s.Record(zero(), dollars("1.10"))
	s.Retried()
	s.Record(zero(), dollars("1.23"))
	if got := s.Cost(); got == nil || got.Cmp(dollars("2.33")) != 0 {
		t.Fatalf("the streak cost %v, want 2.33", got)
	}
	var unknown Streak
	unknown.Record(zero(), nil)
	unknown.Retried()
	unknown.Record(zero(), nil)
	if got := unknown.Cost(); got != nil {
		t.Fatalf("a streak of unknown cost cost %v", got)
	}
	s.Reset()
	s.Record(zero(), dollars("1.00"))
	if got := s.Cost(); got == nil || got.Cmp(dollars("1.00")) != 0 {
		t.Fatalf("a new streak cost %v, want 1.00 of its own", got)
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
