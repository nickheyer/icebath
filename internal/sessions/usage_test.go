package sessions

import (
	"math"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
)

// refusedField returns the field of the invalid_params refusal err carries, and false for any other error
func refusedField(err error) (string, bool) {
	refusal, ok := fault.Refused(err)
	if !ok || refusal.Reason != fault.ReasonInvalidParams {
		return "", false
	}
	return refusal.Field, true
}

// TestTokenCountsValidate checks that every counter below zero is refused naming its column, as upstream refuses a negative counter, and
// that zeros pass
func TestTokenCountsValidate(t *testing.T) {
	if err := (TokenCounts{}).Validate(); err != nil {
		t.Fatalf("zero counters refused: %v", err)
	}
	for field, counts := range map[string]TokenCounts{
		"input_tokens":       {Input: -1},
		"output_tokens":      {Output: -1},
		"cache_read_tokens":  {CacheRead: -1},
		"cache_write_tokens": {CacheWrite: -1},
		"reasoning_tokens":   {Reasoning: -1},
	} {
		if got, ok := refusedField(counts.Validate()); !ok || got != field {
			t.Errorf("Validate(%+v) refused %q, %v, want %q", counts, got, ok, field)
		}
	}
}

// TestTokenCountsSums checks Any and Plus
func TestTokenCountsSums(t *testing.T) {
	if (TokenCounts{}).Any() || !(TokenCounts{Reasoning: 1}).Any() {
		t.Fatal("Any does not report a counter above zero")
	}
	sum := TokenCounts{1, 2, 3, 4, 5}.Plus(TokenCounts{10, 20, 30, 40, 50})
	if sum != (TokenCounts{11, 22, 33, 44, 55}) {
		t.Fatalf("Plus = %+v", sum)
	}
}

// TestUsageDeltaValidate checks the refusals of a delta: a negative call count, as upstream refuses it, and a cost that is NaN or an
// infinity
func TestUsageDeltaValidate(t *testing.T) {
	infinite, missing := math.Inf(1), math.NaN()
	for field, delta := range map[string]UsageDelta{
		"input_tokens":       {Tokens: TokenCounts{Input: -5}},
		"api_call_count":     {Calls: -1},
		"estimated_cost_usd": {Estimated: missing},
		"actual_cost_usd":    {Actual: &infinite},
	} {
		if got, ok := refusedField(delta.Validate()); !ok || got != field {
			t.Errorf("Validate(%+v) refused %q, %v, want %q", delta, got, ok, field)
		}
	}
	billed := 0.4
	if err := (UsageDelta{Tokens: TokenCounts{Input: 3}, Calls: 1, Estimated: -0.1, Actual: &billed}).Validate(); err != nil {
		t.Fatalf("a valid delta was refused: %v", err)
	}
}

// TestUsageDeltaAccounts checks upstream's line between usage, which an attribution row records, and accounting, which fills the route:
// a billed cost alone accounts but is not usage, and any estimate other than zero is usage
func TestUsageDeltaAccounts(t *testing.T) {
	billed, none := 0.4, 0.0
	for _, c := range []struct {
		delta           UsageDelta
		usage, accounts bool
	}{
		{UsageDelta{}, false, false},
		{UsageDelta{Actual: &none}, false, false},
		{UsageDelta{Actual: &billed}, false, true},
		{UsageDelta{Calls: 1}, true, true},
		{UsageDelta{Tokens: TokenCounts{CacheWrite: 1}}, true, true},
		{UsageDelta{Estimated: 0.25}, true, true},
		{UsageDelta{Estimated: -0.25}, true, true},
		{UsageDelta{Route: &BillingRoute{Model: "model-a", HasModel: true, Provider: "vendor"}}, false, false},
	} {
		if got := c.delta.HasUsage(); got != c.usage {
			t.Errorf("HasUsage(%+v) = %v", c.delta, got)
		}
		if got := c.delta.Accounts(); got != c.accounts {
			t.Errorf("Accounts(%+v) = %v", c.delta, got)
		}
	}
}

// TestUsageDeltaMerge checks the merge rule of the usage writer: deltas with the same route, cost labels, source, profile, task and clock
// add their counters, calls and estimates, billed costs add only where carried so a run without one stays without one, and a difference
// in any key, the clock included, keeps the deltas apart
func TestUsageDeltaMerge(t *testing.T) {
	route := &BillingRoute{Model: "model-a", HasModel: true, Provider: "vendor", BaseURL: "https://api.example.test", Mode: "chat"}
	first := UsageDelta{Tokens: TokenCounts{Input: 10, Output: 2}, Calls: 1, Estimated: 0.5, Route: route, Source: "tui", Profile: "default",
		CostStatus: "estimated", Clock: `{"at":1}`}
	second := first
	second.Tokens, second.Estimated = TokenCounts{Input: 4, CacheRead: 1, Reasoning: 3}, 0.25
	second.Route = &BillingRoute{Model: "model-a", HasModel: true, Provider: "vendor", BaseURL: "https://api.example.test", Mode: "chat"}
	merged, ok := first.Merge(second)
	if !ok {
		t.Fatal("equal keys did not merge")
	}
	if merged.Tokens != (TokenCounts{Input: 14, Output: 2, CacheRead: 1, Reasoning: 3}) || merged.Calls != 2 || merged.Estimated != 0.75 ||
		merged.Actual != nil {
		t.Fatalf("merged %+v", merged)
	}
	billed, more := 0.4, 0.1
	carried := second
	carried.Actual = &billed
	if merged, _ := first.Merge(carried); merged.Actual == nil || *merged.Actual != 0.4 {
		t.Fatalf("a billed cost after none merged to %v", merged.Actual)
	}
	both := first
	both.Actual = &more
	if merged, _ := both.Merge(carried); merged.Actual == nil || math.Abs(*merged.Actual-0.5) > 1e-12 || *both.Actual != 0.1 {
		t.Fatalf("billed costs merged to %v and changed the first to %v", merged.Actual, *both.Actual)
	}
	if merged, _ := both.Merge(second); merged.Actual == nil || *merged.Actual != 0.1 {
		t.Fatalf("a billed cost followed by none merged to %v", merged.Actual)
	}
	for name, change := range map[string]func(d *UsageDelta){
		"clock":    func(d *UsageDelta) { d.Clock = `{"at":2}` },
		"task":     func(d *UsageDelta) { d.Task = "voice_chat" },
		"source":   func(d *UsageDelta) { d.Source = "cron" },
		"profile":  func(d *UsageDelta) { d.Profile = "work" },
		"status":   func(d *UsageDelta) { d.CostStatus = "included" },
		"origin":   func(d *UsageDelta) { d.CostSource = "provider" },
		"pricing":  func(d *UsageDelta) { d.PricingVersion = "v2" },
		"model":    func(d *UsageDelta) { d.Route = &BillingRoute{Model: "model-b", HasModel: true, Provider: "vendor"} },
		"no route": func(d *UsageDelta) { d.Route = nil },
	} {
		other := second
		change(&other)
		if _, ok := first.Merge(other); ok {
			t.Errorf("deltas that differ in their %s merged", name)
		}
	}
	unnamed, empty := UsageDelta{Calls: 1}, UsageDelta{Calls: 1, Route: &BillingRoute{}}
	if _, ok := unnamed.Merge(empty); !ok {
		t.Error("a delta with no route and one with an empty route did not merge")
	}
	emptyModel := UsageDelta{Calls: 1, Route: &BillingRoute{HasModel: true}}
	if _, ok := unnamed.Merge(emptyModel); ok {
		t.Error("a route with no model merged with one with an empty model")
	}
	// An attribution row counts only a delta with usage, and only a delta that accounts usage fills the session's route, so deltas whose
	// merge would count or fill otherwise than the two in turn stay apart
	paid, refund, credit := 0.9, -0.9, 0.2
	for name, pair := range map[string][2]UsageDelta{
		"a billed cost alone, then usage": {{Actual: &paid, Route: route}, {Tokens: TokenCounts{Input: 10}, Calls: 1, Route: route}},
		"usage, then a billed cost alone": {{Tokens: TokenCounts{Input: 10}, Calls: 1, Route: route}, {Actual: &paid, Route: route}},
		"estimates that cancel out":       {{Estimated: 0.5, Route: route}, {Estimated: -0.5, Route: route}},
		"billed costs that cancel out":    {{Actual: &paid, Route: route}, {Actual: &refund, Route: route}},
	} {
		if merged, ok := pair[0].Merge(pair[1]); ok {
			t.Errorf("%s merged to %+v", name, merged)
		}
	}
	if merged, ok := (UsageDelta{Actual: &paid, Route: route}).Merge(UsageDelta{Actual: &credit, Route: route}); !ok ||
		merged.Actual == nil || math.Abs(*merged.Actual-1.1) > 1e-12 || merged.HasUsage() {
		t.Errorf("two billed costs alone merged to %+v, %v", merged, ok)
	}
	if merged, ok := (UsageDelta{Estimated: 0.5, Route: route}).Merge(UsageDelta{Estimated: -0.25, Route: route}); !ok ||
		merged.Estimated != 0.25 {
		t.Errorf("estimates that leave usage merged to %+v, %v", merged, ok)
	}
}

// TestAuxiliaryCallValidate checks the refusals of a helper call
func TestAuxiliaryCallValidate(t *testing.T) {
	for field, call := range map[string]AuxiliaryCall{
		"reasoning_tokens":   {Tokens: TokenCounts{Reasoning: -2}},
		"api_call_count":     {Calls: -1},
		"estimated_cost_usd": {Estimated: math.Inf(-1)},
		"actual_cost_usd":    {Actual: math.NaN()},
	} {
		if got, ok := refusedField(call.Validate()); !ok || got != field {
			t.Errorf("Validate(%+v) refused %q, %v, want %q", call, got, ok, field)
		}
	}
	if err := (AuxiliaryCall{Model: "model-a", Calls: 1, Tokens: TokenCounts{Input: 5}}).Validate(); err != nil {
		t.Fatalf("a valid call was refused: %v", err)
	}
}

// TestUsageTotalsQueryValidate checks that a message floor below zero is refused, as upstream refuses it, and that zero passes
func TestUsageTotalsQueryValidate(t *testing.T) {
	if got, ok := refusedField((UsageTotalsQuery{MinMessages: -1}).Validate()); !ok || got != "min_message_count" {
		t.Fatalf("a negative floor refused %q, %v", got, ok)
	}
	for _, floor := range []int64{0, 1} {
		if err := (UsageTotalsQuery{MinMessages: floor}).Validate(); err != nil {
			t.Fatalf("floor %d refused: %v", floor, err)
		}
	}
}
