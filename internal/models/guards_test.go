package models

import (
	"context"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/provider"
)

// The cases of alpha's model_guards_test.go, on the rules the host's guards are made of
func TestModelGuards(t *testing.T) {
	limits := func(model string, price provider.Price, priced bool) (Warning, bool) {
		return Costly(model, price, priced, "models.dev", 20, 100)
	}
	if w, ok := limits("edge/model", provider.Price{Input: "20.0", Output: "100.0"}, true); ok {
		t.Fatalf("a price at the limits warned: %+v", w)
	}
	if w, ok := limits("expensive/input", provider.Price{Input: "20.01", Output: "1.0"}, true); !ok || w.Kind != Expensive ||
		!strings.Contains(w.Text, "$20.01") {
		t.Fatalf("an input price past the limit: %+v %v", w, ok)
	}
	if w, ok := limits("provider/expensive-output", provider.Price{Input: "1.00", Output: "100.01"}, true); !ok ||
		!strings.Contains(w.Text, "$100.01") {
		t.Fatalf("an output price past the limit: %+v %v", w, ok)
	}
	// A price icebath does not trust, such as a server named by address lists of itself, is no price
	if w, ok := limits("vendor/priced-model", provider.Price{Input: "25.0", Output: "125.0"}, false); ok {
		t.Fatalf("an untrusted price warned: %+v", w)
	}
	for _, model := range []string{"openai/gpt-5.5-pro", "OpenAI/GPT-5.5-Pro"} {
		w, ok := limits(model, provider.Price{}, false)
		if !ok || !strings.Contains(w.Text, "Did you mean openai/gpt-5.5?") {
			t.Fatalf("%s unpriced: %+v %v", model, w, ok)
		}
	}
	if w, ok := limits("pricey/model", provider.Price{Input: "50.0", Output: "200.0", Threshold: 200000,
		Above: &provider.Price{Input: "100.0", Output: "300.0"}}, true); !ok || !strings.Contains(w.Text, "200,000") ||
		!strings.Contains(w.Text, "$300.00") || !w.Lasting {
		t.Fatalf("the long-context prices: %+v %v", w, ok)
	}
	if _, ok := limits("", provider.Price{Input: "50", Output: "200"}, true); ok {
		t.Fatal("no model warned")
	}

	if w, ok := Trains("muse-spark-1.2-contributor"); !ok || w.Kind != Training || !strings.Contains(w.Text, "muse-spark-1.2-contributor") ||
		!strings.Contains(strings.ToLower(w.Text), "train") {
		t.Fatalf("the contributor tier: %+v %v", w, ok)
	}
	for _, model := range []string{"muse-spark-1.2", "muse-spark-1.1", "anthropic/claude-opus-4.8", "gpt-5.6-sol", "deepseek-v4-pro", ""} {
		if _, ok := Trains(model); ok {
			t.Fatalf("%q warned of training", model)
		}
	}
	for _, model := range []string{"MUSE-SPARK-1.2-CONTRIBUTOR", "meta/muse-spark-1.3-contributor", "muse-spark-1.2-contributor-free"} {
		if _, ok := Trains(model); !ok {
			t.Fatalf("%q did not warn of training", model)
		}
	}

	if _, ok := Switching(0, 100_000, "old/model", "new/model"); ok {
		t.Fatal("an unmeasured session warned")
	}
	if _, ok := Switching(-1, 100_000, "old/model", "new/model"); ok {
		t.Fatal("a session measured below nothing warned")
	}
	if _, ok := Switching(5_000, 100_000, "old/model", "new/model"); ok {
		t.Fatal("a session below the threshold warned")
	}
	if w, ok := Switching(100_001, 100_000, "old/model", "new/model"); !ok || w.Kind != Switch || !strings.Contains(w.Text, "100,001") ||
		w.Lasting {
		t.Fatalf("a session past the threshold: %+v %v", w, ok)
	}
	if _, ok := Switching(200_000, 100_000, "same/model", "same/model"); ok {
		t.Fatal("the model the session runs on warned")
	}
	if _, ok := Switching(200_000, 100_000, "", "new/model"); !ok {
		t.Fatal("a session of no model before did not warn")
	}
	if _, ok := Switching(20_000, 10_000, "old/model", "new/model"); !ok {
		t.Fatal("a lower threshold did not warn")
	}
	if _, ok := Switching(1_000_000_000, 0, "old/model", "new/model"); ok {
		t.Fatal("a threshold of 0 warned")
	}

	cost := Warning{Kind: Expensive, Title: "Expensive model", Text: "COST BLOCK", Lasting: true}
	policy := Warning{Kind: Training, Title: "Data-training tier", Text: "POLICY BLOCK", Lasting: true, Unasked: true}
	both := Guarded{Warnings: []Warning{cost, policy}, Token: "t"}
	if text := both.Text(); !strings.Contains(text, "COST BLOCK") || !strings.Contains(text, "POLICY BLOCK") || !strings.Contains(text, "\n\n") {
		t.Fatalf("the warnings together: %q", text)
	}
	if (Guarded{Warnings: []Warning{policy}}).Title() != "Data-training tier" || both.Title() == cost.Title {
		t.Fatal("the heading of one warning and of several")
	}
	if got := both.Kinds(); len(got) != 2 || got[0] != Expensive || got[1] != Training {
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
	if got := guarding(context.Background(), panicked, nil, Pick{Route: provider.Route{Model: "anything"}}); len(got) != 0 {
		t.Fatalf("a guard that panicked said %+v", got)
	}
}

// A guard made of a function, for the case of one that panics
type guardFunc func(ctx context.Context, env *Env, pick Pick) []Warning

func (f guardFunc) Guard(ctx context.Context, env *Env, pick Pick) []Warning {
	return f(ctx, env, pick)
}
