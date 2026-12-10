package reach

import (
	"maps"
	"testing"
)

// Setting keys modified by model switches.
const (
	provider = "agent.provider"
	model    = "agent.model"
	effort   = "agent.reasoning_effort"
	once     = "agent.model_once"
)

// Returns own overlaid with change, deleting keys mapped to nil.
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
		{"default when no flags given", false, false, false, true, Session, false},
		{"--global", true, false, false, true, Global, false},
		{"--session overrides profile default", false, true, false, true, Session, false},
		{"--once", false, false, true, true, Once, false},
		{"--once with --global", true, false, true, true, "", true},
		{"--once with no model", false, false, true, false, "", true},
		{"--global with no model", true, false, false, false, "", true},
		{"--session without model, e.g. /model --reasoning high --session", false, true, false, false, Session, false},
	}
	for _, c := range cases {
		got, err := Of(c.global, c.session, c.once, c.named, Session)
		if got != c.want || (err != nil) != c.refused {
			t.Errorf("%s: %q, %v; want %q, refused %v", c.name, got, err, c.want, c.refused)
		}
	}
	if Default(false, false) != Session || Default(true, false) != Global || Default(false, true) != Global {
		t.Fatal("Default returned unexpected scope")
	}
}

func TestEachReachChangesWhatItReaches(t *testing.T) {
	own := map[string]any{provider: "openrouter", model: "a", once: Kept{Values: map[string]any{model: "c"}}.String()}
	values := map[string]any{provider: "anthropic", model: "b"}

	chat := Pick(Session, values, once)
	if got := applied(own, chat.Own); got[provider] != "anthropic" || got[model] != "b" || got[once] != nil || len(chat.Profile) != 0 {
		t.Fatalf("Session pick left own=%v profile=%v; want model b, cleared once, empty profile", got, chat.Profile)
	}

	profile := Pick(Global, values, once)
	if profile.Profile[provider] != "anthropic" || profile.Profile[model] != "b" {
		t.Fatalf("Global pick wrote profile=%v", profile.Profile)
	}
	if got := applied(own, profile.Own); len(got) != 0 {
		t.Fatalf("Global pick left own=%v; want empty", got)
	}

	next := Pick(Once, map[string]any{model: "b", effort: "high"}, once)
	got := applied(own, next.Own)
	if got[provider] != "openrouter" || got[model] != "a" || len(next.Profile) != 0 {
		t.Fatalf("Once pick mutated current session settings: %v", got)
	}
	kept, ok := Read(got[once].(string))
	if !ok || kept.Taken || kept.Values[model] != "b" || kept.Values[effort] != "high" {
		t.Fatalf("Once record = %+v", kept)
	}
}

func TestOnceIsTakenAndRestored(t *testing.T) {
	// Session has its own provider and model, but no own reasoning effort.
	own := map[string]any{provider: "openrouter", model: "a"}
	waiting := applied(own, Pick(Once, map[string]any{model: "b", effort: "high"}, once).Own)
	kept, _ := Read(waiting[once].(string))

	during := applied(waiting, kept.Take(waiting, once))
	if during[model] != "b" || during[effort] != "high" || during[provider] != "openrouter" {
		t.Fatalf("during = %v; want model b, effort high, provider openrouter", during)
	}
	taken, ok := Read(during[once].(string))
	if !ok || !taken.Taken || taken.Before[model] != "a" {
		t.Fatalf("taken record = %+v; want Taken=true and Before[model]=a", taken)
	}
	if _, held := taken.Before[effort]; held {
		t.Fatal("taken record unexpectedly recorded prior effort")
	}

	after := applied(during, taken.Restore(once))
	if !maps.Equal(after, own) {
		t.Fatalf("after restore = %v; want %v", after, own)
	}
}

func TestOnceOverAChatThatHeldNothing(t *testing.T) {
	waiting := applied(map[string]any{}, Pick(Once, map[string]any{provider: "anthropic", model: "b"}, once).Own)
	kept, _ := Read(waiting[once].(string))
	during := applied(waiting, kept.Take(waiting, once))
	taken, _ := Read(during[once].(string))
	if after := applied(during, taken.Restore(once)); len(after) != 0 {
		t.Fatalf("after restore = %v; want empty", after)
	}
}

func TestRecordsThatDoNotRead(t *testing.T) {
	for _, text := range []string{"", "{", `{"values":{}}`, "null"} {
		if _, ok := Read(text); ok {
			t.Errorf("Read(%q) succeeded, want false", text)
		}
	}
}
