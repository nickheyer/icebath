package auxiliary

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	auxiliaryconfig "github.com/lotekrelay/icebath/v2/internal/auxiliary/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// said builds a test response with the given text.
func said(text string) *provider.Response {
	return &provider.Response{FinishReason: "stop", Message: &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: text}}
}

// Verify OneShot strips outer code fences, omits blank system prompts, and renders templates.
func TestOneShotAsksAndUnfencesTheAnswer(t *testing.T) {
	cfg := settled(t, nil)
	c, wire := helperClient(cfg, &Registry{}, said("```text\nfeat(cli): add the flag\n```\n"), said("plain answer"), said("fix: x"))
	got, err := c.OneShot(context.Background(), OneShot{Instructions: "Write a commit subject.", Input: "diff --git a/x b/x"})
	if err != nil || got != "feat(cli): add the flag" {
		t.Fatalf("unexpected OneShot result: %q, %v", got, err)
	}
	if asked := wire.asked[0].Messages; len(asked) != 2 || asked[0].GetRole() != sessionsv1.Role_ROLE_SYSTEM ||
		asked[0].GetText() != "Write a commit subject." || asked[1].GetText() != "diff --git a/x b/x" {
		t.Fatalf("unexpected messages: %v", asked)
	}
	if got, err := c.OneShot(context.Background(), OneShot{Instructions: " \n\u001f", Input: "just the input"}); err != nil || got != "plain answer" {
		t.Fatalf("unexpected result with blank instructions: %q, %v", got, err)
	}
	if asked := wire.asked[1].Messages; len(asked) != 1 || asked[0].GetRole() != sessionsv1.Role_ROLE_USER {
		t.Fatalf("expected 1 user message for blank instructions, got %v", asked)
	}
	got, err = c.OneShot(context.Background(), OneShot{Template: commitTemplate, Instructions: "ignored", Input: "ignored",
		Vars: map[string]string{"diff": "diff --git a/y b/y\n+added"}})
	if err != nil || got != "fix: x" {
		t.Fatalf("unexpected template result: %q, %v", got, err)
	}
	if asked := wire.asked[2].Messages; len(asked) != 2 || asked[0].GetText() != commitInstructions || asked[1].GetText() == "ignored" {
		t.Fatalf("unexpected template messages: %v", asked)
	}
}

// Verify OneShot rejects empty prompts and unknown templates without calling the provider.
func TestOneShotRefusesBeforeAnyCall(t *testing.T) {
	cfg := settled(t, nil)
	c, wire := helperClient(cfg, &Registry{}, said("never"))
	for _, o := range []OneShot{{}, {Instructions: "  ", Input: "\n\t"}, {Instructions: "\u001c\u001d\u001e", Input: "\u0085"}} {
		if _, err := c.OneShot(context.Background(), o); !errors.Is(err, ErrNoPrompt) {
			t.Errorf("OneShot(%+v) error = %v, want ErrNoPrompt", o, err)
		}
	}
	_, err := c.OneShot(context.Background(), OneShot{Template: "no_such_template", Input: "x"})
	var unknown *UnknownTemplate
	if !errors.As(err, &unknown) || unknown.Name != "no_such_template" ||
		err.Error() != `Unknown prompt template "no_such_template". Specify a built-in or plugin template.` {
		t.Fatalf("unexpected error for unknown template: %v", err)
	}
	if len(wire.asked) != 0 {
		t.Fatalf("expected 0 provider calls, got %d", len(wire.asked))
	}
}

// Verify Unfence removes only an outer code fence across line break variants.
func TestUnfenceTakesOffOnlyAWholeFence(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"```\ncode\n```":                  "code",
		"```go\nx := 1\n```":              "x := 1",
		"```\r\na\r\n```":                 "a",
		"```\n a \n```  ":                 "a",
		"```python\nprint(1)\n```\n":      "print(1)",
		"``` a ```":                       "a",
		"```\na\n```\nb\n```":             "a\n```\nb",
		"```\nopen fence":                 "```\nopen fence",
		"```":                             "```",
		"text ```x```":                    "text ```x```",
		"```\nnot closed\n``` with words": "```\nnot closed\n``` with words",
		"plain":                           "plain",
		"```\n\n\n```":                    "",
		"```\u000ba\u000c```":             "a",
	} {
		if got := Unfence(in); got != want {
			t.Errorf("Unfence(%q) = %q, want %q", in, got, want)
		}
	}
}

// Verify jsonIn extracts the first valid JSON value across raw text, fences, and prose prefixes.
func TestJSONInTriesEachBraceAndBracketInOrder(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		`{"a":1}`:                               `{"a":1}`,
		"  [1, 2] \n":                           `[1, 2]`,
		"```json\n{\"a\": 1}\n```":              `{"a": 1}`,
		"Sure:\n```\n[\"x\"]\n```\nDone.":       `["x"]`,
		`the set {not json} then {"a": [1, 2]}`: `{"a": [1, 2]}`,
		`list [x] and {"b":true} and more`:      `{"b":true}`,
		`{"a":1} and words after`:               `{"a":1}`,
		`{"a":1}{"b":2}`:                        `{"a":1}`,
		"```\nnot json\n``` but {\"c\":3} here": `{"c":3}`,
		`a [ then [1]`:                          `[1]`,
	} {
		got, ok := jsonIn(in)
		if !ok || string(got) != want {
			t.Errorf("jsonIn(%q) = %q (%v), want %q", in, got, ok, want)
		}
		if ok && !json.Valid(got) {
			t.Errorf("jsonIn(%q) returned invalid JSON: %s", in, got)
		}
	}
	for _, in := range []string{"", "no json here", `[1, 2`, `{"a":`, "{ [ } ]"} {
		if got, ok := jsonIn(in); ok {
			t.Errorf("jsonIn(%q) = %q, want false", in, got)
		}
	}
}

// floored registers test tasks with various timeout floors and inheritance configurations.
type floored struct{}

func (floored) Tasks() []Task {
	return []Task{{Name: "w4_slow", Least: 5 * time.Minute}, {Name: "w4_child", Inherit: "w4_slow"}, {Name: "w4_long", Timeout: 600,
		Least: 5 * time.Minute}, {Name: "w4_plain", Timeout: 45}, {Name: "w4_set", Least: 2 * time.Minute}}
}

// silentWire blocks until context cancellation and counts requests reached.
type silentWire struct{ reached atomic.Int32 }

func (w *silentWire) Factories() map[provider.APIMode]provider.Factory {
	return map[provider.APIMode]provider.Factory{provider.ModeChatCompletions: func(route provider.Route) (provider.Client, error) {
		return silentCall{wire: w, route: route}, nil
	}}
}

type silentCall struct {
	wire  *silentWire
	route provider.Route
}

func (c silentCall) Route() provider.Route { return c.route }

func (c silentCall) Stream(ctx context.Context, _ *provider.Request, _ provider.StreamFunc) (*provider.Response, error) {
	c.wire.reached.Add(1)
	<-ctx.Done()
	return nil, context.Cause(ctx)
}

// Verify task timeout floors override smaller settings (and inherit to child tasks), while explicit caller Timeouts override floors.
func TestTheFloorHoldsAgainstTheSettingButNotTheCaller(t *testing.T) {
	set := Task{Name: "w4_set"}
	cfg := settled(t, func(cfg *config.Config) {
		cfg.Register(config.Sections{{Key: auxiliaryconfig.Key, Title: "Helper models", Settings: []config.Setting{
			{Key: set.Key(auxiliaryconfig.Timeout), Title: "Time limit", Default: 20 * time.Second},
		}}})
	})
	tasks := &Registry{}
	tasks.Register(floored{})
	wires, silent := &transport.Registry{}, &silentWire{}
	wires.Register(silent)
	c := &Client{Tasks: tasks, Config: cfg, Providers: &provider.Registry{}, Transports: wires, Main: mainRoute}
	for task, want := range map[string]time.Duration{"w4_slow": 5 * time.Minute, "w4_child": 5 * time.Minute, "w4_long": 10 * time.Minute,
		"w4_plain": 45 * time.Second, "w4_set": 2 * time.Minute, "w4_unknown": 30 * time.Second} {
		if got := c.Timeout(task); got != want {
			t.Errorf("Timeout(%s) = %s, want %s", task, got, want)
		}
	}
	began := time.Now()
	_, err := c.OneShot(context.Background(), OneShot{Task: "w4_slow", Input: "hi", Timeout: 40 * time.Millisecond})
	// Use a generous upper bound well below the 5m floor to avoid flaking on busy hosts.
	if err == nil || silent.reached.Load() == 0 || time.Since(began) > time.Minute {
		t.Fatalf("caller timeout 40ms reached model %d times and took %s (err=%v)",
			silent.reached.Load(), time.Since(began), err)
	}
}
