package auxiliary

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	auxiliaryconfig "github.com/nickheyer/icebath/v2/internal/auxiliary/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/transport"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// A reply of the helper model with the text
func said(text string) *provider.Response {
	return &provider.Response{FinishReason: "stop", Message: &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: text}}
}

// A one-shot answers from the model's text without the code fence that wraps it whole, sends blank instructions as no system message, and
// renders a template into the instructions and input it asks with
func TestOneShotAsksAndUnfencesTheAnswer(t *testing.T) {
	cfg := settled(t, nil)
	c, wire := helperClient(cfg, &Registry{}, said("```text\nfeat(cli): add the flag\n```\n"), said("plain answer"), said("fix: x"))
	got, err := c.OneShot(context.Background(), OneShot{Instructions: "Write a commit subject.", Input: "diff --git a/x b/x"})
	if err != nil || got != "feat(cli): add the flag" {
		t.Fatalf("the one-shot answered %q, %v", got, err)
	}
	if asked := wire.asked[0].Messages; len(asked) != 2 || asked[0].GetRole() != sessionsv1.Role_ROLE_SYSTEM ||
		asked[0].GetText() != "Write a commit subject." || asked[1].GetText() != "diff --git a/x b/x" {
		t.Fatalf("the one-shot asked %v", asked)
	}
	if got, err := c.OneShot(context.Background(), OneShot{Instructions: " \n\u001f", Input: "just the input"}); err != nil || got != "plain answer" {
		t.Fatalf("a one-shot with blank instructions answered %q, %v", got, err)
	}
	if asked := wire.asked[1].Messages; len(asked) != 1 || asked[0].GetRole() != sessionsv1.Role_ROLE_USER {
		t.Fatalf("blank instructions were sent as %v", asked)
	}
	got, err = c.OneShot(context.Background(), OneShot{Template: commitTemplate, Instructions: "ignored", Input: "ignored",
		Vars: map[string]string{"diff": "diff --git a/y b/y\n+added"}})
	if err != nil || got != "fix: x" {
		t.Fatalf("the template one-shot answered %q, %v", got, err)
	}
	if asked := wire.asked[2].Messages; len(asked) != 2 || asked[0].GetText() != commitInstructions || asked[1].GetText() == "ignored" {
		t.Fatalf("the template asked %v", asked)
	}
}

// A one-shot with nothing to ask, or naming a template nothing registered, is refused before any model is called
func TestOneShotRefusesBeforeAnyCall(t *testing.T) {
	cfg := settled(t, nil)
	c, wire := helperClient(cfg, &Registry{}, said("never"))
	for _, o := range []OneShot{{}, {Instructions: "  ", Input: "\n\t"}, {Instructions: "\u001c\u001d\u001e", Input: "\u0085"}} {
		if _, err := c.OneShot(context.Background(), o); !errors.Is(err, ErrNoPrompt) {
			t.Errorf("%+v was refused with %v", o, err)
		}
	}
	_, err := c.OneShot(context.Background(), OneShot{Template: "no_such_template", Input: "x"})
	var unknown *UnknownTemplate
	if !errors.As(err, &unknown) || unknown.Name != "no_such_template" ||
		err.Error() != "There is no prompt template named no_such_template. Name one that icebath or a plugin brings." {
		t.Fatalf("an unknown template was refused with %v", err)
	}
	if len(wire.asked) != 0 {
		t.Fatalf("a refused one-shot called the model %d times", len(wire.asked))
	}
}

// Unfence takes off one fence that wraps the whole text and nothing else, at every kind of line break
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
			t.Errorf("%q unfences to %q, want %q", in, got, want)
		}
	}
}

// The first whole JSON value of an answer: the answer, a fence's body, then each brace or bracket in order, so a stray one in the words
// before the value never hides it; words after it are dropped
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
			t.Errorf("%q holds %q (%v), want %q", in, got, ok, want)
		}
		if ok && !json.Valid(got) {
			t.Errorf("%q gave a value that is no JSON: %s", in, got)
		}
	}
	for _, in := range []string{"", "no json here", `[1, 2`, `{"a":`, "{ [ } ]"} {
		if got, ok := jsonIn(in); ok {
			t.Errorf("%q holds %q", in, got)
		}
	}
}

// Tasks of the floor tests: one with a floor above its default limit, one that inherits it, one whose default is above it, and one with no
// floor
type floored struct{}

func (floored) Tasks() []Task {
	return []Task{{Name: "w4_slow", Least: 5 * time.Minute}, {Name: "w4_child", Inherit: "w4_slow"}, {Name: "w4_long", Timeout: 600,
		Least: 5 * time.Minute}, {Name: "w4_plain", Timeout: 45}, {Name: "w4_set", Least: 2 * time.Minute}}
}

// A wire whose model never answers until the call's context ends, counting the calls that reached it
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

// A task's time limit is its setting, never below the floor it declares, and an inheriting task keeps its base's floor; a caller that names
// its own time is held to it, floor and all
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
			t.Errorf("the time limit of %s is %s, want %s", task, got, want)
		}
	}
	began := time.Now()
	_, err := c.OneShot(context.Background(), OneShot{Task: "w4_slow", Input: "hi", Timeout: 40 * time.Millisecond})
	// The bound is far above any pause of a loaded machine and far below the five minute floor, which the call would have waited out
	if err == nil || silent.reached.Load() == 0 || time.Since(began) > time.Minute {
		t.Fatalf("a caller's own 40ms on a task with a 5 minute floor reached the model %d times and ended after %s with %v",
			silent.reached.Load(), time.Since(began), err)
	}
}
