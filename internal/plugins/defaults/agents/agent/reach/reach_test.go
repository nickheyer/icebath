package reach

import (
	"maps"
	"testing"
)

// Keys of the settings a pick changes, as the agent's settings name them
const (
	provider = "agent.provider"
	model    = "agent.model"
	effort   = "agent.reasoning_effort"
	once     = "agent.model_once"
)

// What the session's own settings are after the change: those it held with the change over them, a nil value letting a key go
func applied(own map[string]any, change map[string]any) map[string]any {
	out := maps.Clone(own)
	for key, value := range change {
		if value == nil {
			delete(out, key)
			continue
		}
		out[key] = value
	}
	return out
}

func TestWords(t *testing.T) {
	cases := []struct {
		name                         string
		global, session, once, named bool
		want                         string
		refused                      bool
	}{
		{"nothing said takes the default", false, false, false, true, Session, false},
		{"--global", true, false, false, true, Global, false},
		{"--session over a default of the profile", false, true, false, true, Session, false},
		{"--once", false, false, true, true, Once, false},
		{"--once with --global", true, false, true, true, "", true},
		{"--once with no model", false, false, true, false, "", true},
		{"--global with no model", true, false, false, false, "", true},
		{"--session with no model, as /model --reasoning high --session", false, true, false, false, Session, false},
	}
	for _, c := range cases {
		got, err := Of(c.global, c.session, c.once, c.named, Session)
		if got != c.want || (err != nil) != c.refused {
			t.Errorf("%s: %q, %v; want %q, refused %v", c.name, got, err, c.want, c.refused)
		}
	}
	if Default(false, false) != Session || Default(true, false) != Global || Default(false, true) != Global {
		t.Fatal("the default reach is not the chat's, or the profile's where switches are saved or the profile has no model")
	}
}

func TestEachReachChangesWhatItReaches(t *testing.T) {
	own := map[string]any{provider: "openrouter", model: "a", once: Kept{Values: map[string]any{model: "c"}}.String()}
	values := map[string]any{provider: "anthropic", model: "b"}

	chat := Pick(Session, values, once)
	if got := applied(own, chat.Own); got[provider] != "anthropic" || got[model] != "b" || got[once] != nil || len(chat.Profile) != 0 {
		t.Fatalf("a pick for the chat left %v and the profile %v; want the chat on b, the waiting pick dropped, the profile untouched", got,
			chat.Profile)
	}

	profile := Pick(Global, values, once)
	if profile.Profile[provider] != "anthropic" || profile.Profile[model] != "b" {
		t.Fatalf("a pick for the profile wrote %v to it", profile.Profile)
	}
	if got := applied(own, profile.Own); len(got) != 0 {
		t.Fatalf("a pick for the profile left the chat holding %v; want it to take the profile's model", got)
	}

	next := Pick(Once, map[string]any{model: "b", effort: "high"}, once)
	got := applied(own, next.Own)
	if got[provider] != "openrouter" || got[model] != "a" || len(next.Profile) != 0 {
		t.Fatalf("a pick for the next reply changed the chat's own model now: %v", got)
	}
	kept, ok := Read(got[once].(string))
	if !ok || kept.Taken || kept.Values[model] != "b" || kept.Values[effort] != "high" {
		t.Fatalf("the record of the pick for the next reply is %+v", kept)
	}
}

func TestOnceIsTakenAndRestored(t *testing.T) {
	// The chat held a provider and a model of its own, no effort of its own
	own := map[string]any{provider: "openrouter", model: "a"}
	waiting := applied(own, Pick(Once, map[string]any{model: "b", effort: "high"}, once).Own)
	kept, _ := Read(waiting[once].(string))

	during := applied(waiting, kept.Take(waiting, once))
	if during[model] != "b" || during[effort] != "high" || during[provider] != "openrouter" {
		t.Fatalf("the reply took up %v; want b at high effort on the chat's provider", during)
	}
	taken, ok := Read(during[once].(string))
	if !ok || !taken.Taken || taken.Before[model] != "a" {
		t.Fatalf("the record as the reply runs is %+v; want it taken, a before it", taken)
	}
	if _, held := taken.Before[effort]; held {
		t.Fatal("the record says the chat held an effort of its own before the pick")
	}

	after := applied(during, taken.Restore(once))
	if !maps.Equal(after, own) {
		t.Fatalf("after the reply the chat holds %v; want %v, as before the pick", after, own)
	}
}

func TestOnceOverAChatThatHeldNothing(t *testing.T) {
	waiting := applied(map[string]any{}, Pick(Once, map[string]any{provider: "anthropic", model: "b"}, once).Own)
	kept, _ := Read(waiting[once].(string))
	during := applied(waiting, kept.Take(waiting, once))
	taken, _ := Read(during[once].(string))
	if after := applied(during, taken.Restore(once)); len(after) != 0 {
		t.Fatalf("after the reply the session holds %v; want nothing of its own, the model of new sessions again", after)
	}
}

func TestRecordsThatDoNotRead(t *testing.T) {
	for _, text := range []string{"", "{", `{"values":{}}`, "null"} {
		if _, ok := Read(text); ok {
			t.Errorf("%q read as a record of a pick", text)
		}
	}
}
