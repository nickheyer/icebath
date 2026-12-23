package sessions

import (
	"math"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
)

// refusedField extracts the invalid_params field name from err, or returns false.
func refusedField(err error) (string, bool) {
	refusal, ok := fault.Refused(err)
	if !ok || refusal.Reason != fault.ReasonInvalidParams {
		return "", false
	}
	return refusal.Field, true
}

// TestTokenCountsValidate verifies negative token counters fail with invalid_params naming their column and zero counters pass.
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

// TestTokenCountsSums verifies Any and Plus on TokenCounts.
func TestTokenCountsSums(t *testing.T) {
	if (TokenCounts{}).Any() || !(TokenCounts{Reasoning: 1}).Any() {
		t.Fatal("Any failed to detect non-zero counter")
	}
	sum := TokenCounts{1, 2, 3, 4, 5}.Plus(TokenCounts{10, 20, 30, 40, 50})
	if sum != (TokenCounts{11, 22, 33, 44, 55}) {
		t.Fatalf("Plus = %+v", sum)
	}
}

// TestUsageDeltaValidate verifies negative call counts and non-finite costs are rejected.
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
		t.Fatalf("valid delta refused: %v", err)
	}
}

// TestUsageDeltaAccounts verifies HasUsage vs Accounts across token, call, estimated cost, and billed cost deltas.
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

// TestUsageDeltaMerge verifies key matching, actual cost accumulation, and non-merging guards for UsageDelta.Merge.
func TestUsageDeltaMerge(t *testing.T) {
	route := &BillingRoute{Model: "model-a", HasModel: true, Provider: "vendor", BaseURL: "https://api.example.test", Mode: "chat"}
	first := UsageDelta{Tokens: TokenCounts{Input: 10, Output: 2}, Calls: 1, Estimated: 0.5, Route: route, Source: "tui", Profile: "default",
		CostStatus: "estimated", Clock: `{"at":1}`}
	second := first
	second.Tokens, second.Estimated = TokenCounts{Input: 4, CacheRead: 1, Reasoning: 3}, 0.25
	second.Route = &BillingRoute{Model: "model-a", HasModel: true, Provider: "vendor", BaseURL: "https://api.example.test", Mode: "chat"}
	merged, ok := first.Merge(second)
	if !ok {
		t.Fatal("equal keys failed to merge")
	}
	if merged.Tokens != (TokenCounts{Input: 14, Output: 2, CacheRead: 1, Reasoning: 3}) || merged.Calls != 2 || merged.Estimated != 0.75 ||
		merged.Actual != nil {
		t.Fatalf("merged = %+v", merged)
	}
	billed, more := 0.4, 0.1
	carried := second
	carried.Actual = &billed
	if merged, _ := first.Merge(carried); merged.Actual == nil || *merged.Actual != 0.4 {
		t.Fatalf("nil + billed merged to %v", merged.Actual)
	}
	both := first
	both.Actual = &more
	if merged, _ := both.Merge(carried); merged.Actual == nil || math.Abs(*merged.Actual-0.5) > 1e-12 || *both.Actual != 0.1 {
		t.Fatalf("billed + billed merged to %v, mutated source to %v", merged.Actual, *both.Actual)
	}
	if merged, _ := both.Merge(second); merged.Actual == nil || *merged.Actual != 0.1 {
		t.Fatalf("billed + nil merged to %v", merged.Actual)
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
			t.Errorf("deltas differing in %s merged unexpectedly", name)
		}
	}
	unnamed, empty := UsageDelta{Calls: 1}, UsageDelta{Calls: 1, Route: &BillingRoute{}}
	if _, ok := unnamed.Merge(empty); !ok {
		t.Error("nil route and zero-value route failed to merge")
	}
	emptyModel := UsageDelta{Calls: 1, Route: &BillingRoute{HasModel: true}}
	if _, ok := unnamed.Merge(emptyModel); ok {
		t.Error("unset model route merged with empty-string model route")
	}
	// Merging must preserve attribution and route-filling semantics across adjacent deltas.
	paid, refund, credit := 0.9, -0.9, 0.2
	for name, pair := range map[string][2]UsageDelta{
		"billed cost then usage":    {{Actual: &paid, Route: route}, {Tokens: TokenCounts{Input: 10}, Calls: 1, Route: route}},
		"usage then billed cost":    {{Tokens: TokenCounts{Input: 10}, Calls: 1, Route: route}, {Actual: &paid, Route: route}},
		"canceling estimated costs": {{Estimated: 0.5, Route: route}, {Estimated: -0.5, Route: route}},
		"canceling billed costs":    {{Actual: &paid, Route: route}, {Actual: &refund, Route: route}},
	} {
		if merged, ok := pair[0].Merge(pair[1]); ok {
			t.Errorf("%s merged to %+v", name, merged)
		}
	}
	if merged, ok := (UsageDelta{Actual: &paid, Route: route}).Merge(UsageDelta{Actual: &credit, Route: route}); !ok ||
		merged.Actual == nil || math.Abs(*merged.Actual-1.1) > 1e-12 || merged.HasUsage() {
		t.Errorf("two billed-only deltas merged to %+v, %v", merged, ok)
	}
	if merged, ok := (UsageDelta{Estimated: 0.5, Route: route}).Merge(UsageDelta{Estimated: -0.25, Route: route}); !ok ||
		merged.Estimated != 0.25 {
		t.Errorf("non-canceling estimates merged to %+v, %v", merged, ok)
	}
}

// TestAuxiliaryCallValidate verifies validation failures for negative counts and non-finite costs.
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
		t.Fatalf("valid AuxiliaryCall refused: %v", err)
	}
}

// TestUsageTotalsQueryValidate verifies negative MinMessages is rejected while 0 and positive values pass.
func TestUsageTotalsQueryValidate(t *testing.T) {
	if got, ok := refusedField((UsageTotalsQuery{MinMessages: -1}).Validate()); !ok || got != "min_message_count" {
		t.Fatalf("negative MinMessages refused %q, %v", got, ok)
	}
	for _, floor := range []int64{0, 1} {
		if err := (UsageTotalsQuery{MinMessages: floor}).Validate(); err != nil {
			t.Fatalf("MinMessages %d refused: %v", floor, err)
		}
	}
}
