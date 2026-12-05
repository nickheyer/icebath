package models

import (
	"context"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/provider"
)

// TestModelGuards checks the rules behind the host's guards.
func TestModelGuards(t *testing.T) {
	limits := func(model string, price provider.Price, priced bool) (Warning, bool) {
		return Costly(model, price, priced, "models.dev", 20, 100)
	}
	if w, ok := limits("vendor/model-a", provider.Price{Input: "20.0", Output: "100.0"}, true); ok {
		t.Fatalf("a price at the limits warned: %+v", w)
	}
	if w, ok := limits("vendor/model-b", provider.Price{Input: "20.01", Output: "1.0"}, true); !ok || w.Kind != Expensive ||
		!strings.Contains(w.Text, "$20.01") {
		t.Fatalf("an input price past the limit: %+v %v", w, ok)
	}
	if w, ok := limits("vendor/model-c", provider.Price{Input: "1.00", Output: "100.01"}, true); !ok ||
		!strings.Contains(w.Text, "$100.01") {
		t.Fatalf("an output price past the limit: %+v %v", w, ok)
	}
	// A price icebath does not trust, such as one a server at an address no plugin lists for states of itself, is no price
	if w, ok := limits("vendor/model-d", provider.Price{Input: "25.0", Output: "125.0"}, false); ok {
		t.Fatalf("an untrusted price warned: %+v", w)
	}
	if w, ok := limits("vendor/model-e", provider.Price{}, false); ok {
		t.Fatalf("an unpriced model warned: %+v", w)
	}
	if w, ok := limits("vendor/model-f", provider.Price{Input: "50.0", Output: "200.0", Threshold: 200000,
		Above: &provider.Price{Input: "100.0", Output: "300.0"}}, true); !ok || !strings.Contains(w.Text, "200,000") ||
		!strings.Contains(w.Text, "$300.00") || !w.Lasting {
		t.Fatalf("the long-context prices: %+v %v", w, ok)
	}
	if _, ok := limits("", provider.Price{Input: "50", Output: "200"}, true); ok {
		t.Fatal("no model warned")
	}

	if w, ok := Retiring("vendor/model-a", provider.Facts{ID: "vendor/model-a", Deprecated: true}); !ok || w.Kind != Deprecated ||
		!strings.Contains(w.Text, "vendor/model-a") || !w.Lasting {
		t.Fatalf("a deprecated model: %+v %v", w, ok)
	}
	if _, ok := Retiring("vendor/model-b", provider.Facts{ID: "vendor/model-b"}); ok {
		t.Fatal("a model no source marks warned")
	}

	if _, ok := Switching(0, 100_000, "vendor/model-a", "vendor/model-b"); ok {
		t.Fatal("an unmeasured session warned")
	}
	if _, ok := Switching(-1, 100_000, "vendor/model-a", "vendor/model-b"); ok {
		t.Fatal("a session measured below nothing warned")
	}
	if _, ok := Switching(5_000, 100_000, "vendor/model-a", "vendor/model-b"); ok {
		t.Fatal("a session below the threshold warned")
	}
	if w, ok := Switching(100_001, 100_000, "vendor/model-a", "vendor/model-b"); !ok || w.Kind != Switch || !strings.Contains(w.Text, "100,001") ||
		w.Lasting {
		t.Fatalf("a session past the threshold: %+v %v", w, ok)
	}
	if _, ok := Switching(200_000, 100_000, "vendor/model-a", "vendor/model-a"); ok {
		t.Fatal("the model the session runs on warned")
	}
	if _, ok := Switching(200_000, 100_000, "", "vendor/model-b"); !ok {
		t.Fatal("a session without an earlier model did not warn")
	}
	if _, ok := Switching(20_000, 10_000, "vendor/model-a", "vendor/model-b"); !ok {
		t.Fatal("a lower threshold did not warn")
	}
	if _, ok := Switching(1_000_000_000, 0, "vendor/model-a", "vendor/model-b"); ok {
		t.Fatal("a threshold of 0 warned")
	}

	cost := Warning{Kind: Expensive, Title: "Expensive model", Text: "COST BLOCK", Lasting: true}
	policy := Warning{Kind: Deprecated, Title: "Deprecated model", Text: "POLICY BLOCK", Lasting: true, Unasked: true}
	both := Guarded{Warnings: []Warning{cost, policy}, Token: "t"}
	if text := both.Text(); !strings.Contains(text, "COST BLOCK") || !strings.Contains(text, "POLICY BLOCK") || !strings.Contains(text, "\n\n") {
		t.Fatalf("the warnings together: %q", text)
	}
	if (Guarded{Warnings: []Warning{policy}}).Title() != "Deprecated model" || both.Title() == cost.Title {
		t.Fatal("the headings for one warning and for several")
	}
	if got := both.Kinds(); len(got) != 2 || got[0] != Expensive || got[1] != Deprecated {
		t.Fatalf("the kinds: %v", got)
	}
	if !both.Confirmed("t") || both.Confirmed("") || both.Confirmed("u") {
		t.Fatal("a confirmation's token")
	}
	if stopping := both.Stopping(); len(stopping) != 1 || stopping[0].Kind != Expensive {
		t.Fatalf("what stops a run nobody can ask: %+v", stopping)
	}
	policy.Never = true
	if never := (Guarded{Warnings: []Warning{cost, policy}}); len(never.Never()) != 1 || never.Lasting() || len(never.Stopping()) != 2 {
		t.Fatal("a tier the settings never allow")
	}

	panicked := guardFunc(func(context.Context, *Env, Pick) []Warning { panic("bad guard") })
	if got := guarding(context.Background(), panicked, nil, Pick{Route: provider.Route{Model: "vendor/model-a"}}); len(got) != 0 {
		t.Fatalf("a guard that panicked said %+v", got)
	}
}

// A guard made of a function, for the case of one that panics
type guardFunc func(ctx context.Context, env *Env, pick Pick) []Warning

func (f guardFunc) Guard(ctx context.Context, env *Env, pick Pick) []Warning {
	return f(ctx, env, pick)
}
