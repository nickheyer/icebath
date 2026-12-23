package models

import (
	"context"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/provider"
)

// TestModelGuards verifies the built-in model guard rules.
func TestModelGuards(t *testing.T) {
	limits := func(model string, price provider.Price, priced bool) (Warning, bool) {
		return Costly(model, price, priced, "models.dev", 20, 100)
	}
	if w, ok := limits("vendor/model-a", provider.Price{Input: "20.0", Output: "100.0"}, true); ok {
		t.Fatalf("expected limit price not to warn: %+v", w)
	}
	if w, ok := limits("vendor/model-b", provider.Price{Input: "20.01", Output: "1.0"}, true); !ok || w.Kind != Expensive ||
		!strings.Contains(w.Text, "$20.01") {
		t.Fatalf("expected input price over limit to warn: %+v %v", w, ok)
	}
	if w, ok := limits("vendor/model-c", provider.Price{Input: "1.00", Output: "100.01"}, true); !ok ||
		!strings.Contains(w.Text, "$100.01") {
		t.Fatalf("expected output price over limit to warn: %+v %v", w, ok)
	}
	// Untrusted prices (such as unclaimed endpoint /models responses) do not trigger cost guards.
	if w, ok := limits("vendor/model-d", provider.Price{Input: "25.0", Output: "125.0"}, false); ok {
		t.Fatalf("expected untrusted price not to warn: %+v", w)
	}
	if w, ok := limits("vendor/model-e", provider.Price{}, false); ok {
		t.Fatalf("expected unpriced model not to warn: %+v", w)
	}
	if w, ok := limits("vendor/model-f", provider.Price{Input: "50.0", Output: "200.0", Threshold: 200000,
		Above: &provider.Price{Input: "100.0", Output: "300.0"}}, true); !ok || !strings.Contains(w.Text, "200,000") ||
		!strings.Contains(w.Text, "$300.00") || !w.Lasting {
		t.Fatalf("long-context price warning mismatch: %+v %v", w, ok)
	}
	if _, ok := limits("", provider.Price{Input: "50", Output: "200"}, true); ok {
		t.Fatal("expected empty model not to warn")
	}

	if w, ok := Retiring("vendor/model-a", provider.Facts{ID: "vendor/model-a", Deprecated: true}); !ok || w.Kind != Deprecated ||
		!strings.Contains(w.Text, "vendor/model-a") || !w.Lasting {
		t.Fatalf("deprecated model warning mismatch: %+v %v", w, ok)
	}
	if _, ok := Retiring("vendor/model-b", provider.Facts{ID: "vendor/model-b"}); ok {
		t.Fatal("expected non-deprecated model not to warn")
	}

	if _, ok := Switching(0, 100_000, "vendor/model-a", "vendor/model-b"); ok {
		t.Fatal("expected unmeasured session not to warn")
	}
	if _, ok := Switching(-1, 100_000, "vendor/model-a", "vendor/model-b"); ok {
		t.Fatal("expected negative token count not to warn")
	}
	if _, ok := Switching(5_000, 100_000, "vendor/model-a", "vendor/model-b"); ok {
		t.Fatal("expected session below threshold not to warn")
	}
	if w, ok := Switching(100_001, 100_000, "vendor/model-a", "vendor/model-b"); !ok || w.Kind != Switch || !strings.Contains(w.Text, "100,001") ||
		w.Lasting {
		t.Fatalf("session above threshold warning mismatch: %+v %v", w, ok)
	}
	if _, ok := Switching(200_000, 100_000, "vendor/model-a", "vendor/model-a"); ok {
		t.Fatal("expected same-model switch not to warn")
	}
	if _, ok := Switching(200_000, 100_000, "", "vendor/model-b"); !ok {
		t.Fatal("expected switch with empty previous model to warn")
	}
	if _, ok := Switching(200_000, 10_000, "vendor/model-a", "vendor/model-b"); !ok {
		t.Fatal("expected switch above lower threshold to warn")
	}
	if _, ok := Switching(1_000_000_000, 0, "vendor/model-a", "vendor/model-b"); ok {
		t.Fatal("expected disabled threshold (0) not to warn")
	}

	cost := Warning{Kind: Expensive, Title: "Expensive model", Text: "COST BLOCK", Lasting: true}
	policy := Warning{Kind: Deprecated, Title: "Deprecated model", Text: "POLICY BLOCK", Lasting: true, Unasked: true}
	both := Guarded{Warnings: []Warning{cost, policy}, Token: "t"}
	if text := both.Text(); !strings.Contains(text, "COST BLOCK") || !strings.Contains(text, "POLICY BLOCK") || !strings.Contains(text, "\n\n") {
		t.Fatalf("combined warning text mismatch: %q", text)
	}
	if (Guarded{Warnings: []Warning{policy}}).Title() != "Deprecated model" || both.Title() == cost.Title {
		t.Fatal("unexpected warning titles for single and multiple warnings")
	}
	if got := both.Kinds(); len(got) != 2 || got[0] != Expensive || got[1] != Deprecated {
		t.Fatalf("unexpected kinds: %v", got)
	}
	if !both.Confirmed("t") || both.Confirmed("") || both.Confirmed("u") {
		t.Fatal("confirmation token validation failed")
	}
	if stopping := both.Stopping(); len(stopping) != 1 || stopping[0].Kind != Deprecated {
		t.Fatalf("unexpected stopping warnings: %+v", stopping)
	}
	policy.Never = true
	if never := (Guarded{Warnings: []Warning{cost, policy}}); len(never.Never()) != 1 || never.Lasting() || len(never.Stopping()) != 0 {
		t.Fatal("unexpected Never/Lasting/Stopping behavior")
	}

	panicked := guardFunc(func(context.Context, *Env, Pick) []Warning { panic("bad guard") })
	if got := guarding(context.Background(), panicked, nil, Pick{Route: provider.Route{Model: "vendor/model-a"}}); len(got) != 0 {
		t.Fatalf("expected panicking guard to return empty slice, got %+v", got)
	}
}

// guardFunc adapts a function to Guard for testing panic recovery.
type guardFunc func(ctx context.Context, env *Env, pick Pick) []Warning

func (f guardFunc) Guard(ctx context.Context, env *Env, pick Pick) []Warning {
	return f(ctx, env, pick)
}
