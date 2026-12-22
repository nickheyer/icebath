package slashmatch

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
)

// names returns hit names joined by commas.
func names(hits []Hit) string {
	out := make([]string, len(hits))
	for i, hit := range hits {
		out[i] = hit.Name
	}
	return strings.Join(out, ",")
}

// slotted formats slots as comma-separated words and <hole> placeholders.
func slotted(slots []Slot) string {
	out := make([]string, len(slots))
	for i, slot := range slots {
		out[i] = slot.Word
		if slot.Hole != "" {
			out[i] = "<" + slot.Hole + ">"
		}
	}
	return strings.Join(out, ",")
}

func TestAQueryIsTrimmedStrippedOfSlashesAndLowered(t *testing.T) {
	for in, want := range map[string]string{" /Model ": "model", "//help": "help", "plain": "plain"} {
		if got := Normalize(in); got != want {
			t.Errorf("%q gave %q, want %q", in, got, want)
		}
	}
	if got := Tokens("Commit & Push"); !slices.Equal(got, []string{"commit & push", "commit", "push"}) {
		t.Errorf("tokens %q", got)
	}
}

func TestAnEntryIsScoredByTheTierOfItsNamesThenItsDescription(t *testing.T) {
	item := Item{Name: "recaps", Label: "recaps", Aliases: []string{"recap", "summary"}, About: "Turn session recaps on/off"}
	for _, c := range []struct {
		query string
		want  float64
	}{
		{"recaps", 0}, {"summary", 0}, {"rec", 1}, {"caps", 2}, {"recap", 0}, {"zzz", math.Inf(1)},
	} {
		if got := Score(item, c.query); got != c.want {
			t.Errorf("%q scored %v, want %v", c.query, got, c.want)
		}
	}
	if got := Score(Item{Name: "recap", About: "Turn session recaps on/off"}, "recap"); got != 0 {
		t.Errorf("name match score = %v, want 0", got)
	}
}

func TestTheListIsRankedAsAlphasIs(t *testing.T) {
	apps := []Item{{Name: "help", About: "Show available commands"}, {Name: "clock", About: "Start a countdown timer"},
		{Name: "models", About: "Select a model"}}
	for _, c := range []struct {
		name, query string
		items       []Item
		want        string
	}{
		{"empty query preserves order", "/", apps, "help,clock,models"},
		{"description match", "/timer", apps, "clock"},
		{"name outranks description and non-matches are dropped", "/model", append([]Item{{Name: "gallery", About: "model picker widget"}}, apps...),
			"models,gallery"},
		{"same-tier items preserve order", "/mod", []Item{{Name: "mod-b"}, {Name: "mod-a"}}, "mod-b,mod-a"},
		{"prefix match outranks description match", "summ", []Item{{Name: "summon"},
			{Name: "recaps", About: "Show a summary of the session"}, {Name: "help", About: "Show available commands"}}, "summon,recaps"},
		{"non-matching item dropped", "model", []Item{{Name: "other"}}, ""},
		{"skills sort by tier before usage count", "summ", []Item{{Name: "notes", About: "Write a summary of a meeting", Kind: Skill, Uses: 50},
			{Name: "summarize", About: "Condense text", Kind: Skill, Uses: 1}}, "summarize,notes"},
		{"browsed skills sort by usage count", "", []Item{{Name: "summarize", Kind: Skill, Uses: 1}, {Name: "notes", Kind: Skill, Uses: 50}},
			"notes,summarize"},
		{"skills tied on tier and usage sort by name", "", []Item{{Name: "beta", Kind: Skill, Uses: 3}, {Name: "alpha", Kind: Skill, Uses: 3}},
			"alpha,beta"},
		{"unused bundled skill excluded from browsing", "", []Item{{Name: "shipped", Kind: Skill, Bundled: true},
			{Name: "used", Kind: Skill, Bundled: true, Uses: 2}, {Name: "own", Kind: Skill}}, "used,own"},
		{"unused bundled skill found by search", "ship", []Item{{Name: "shipped", Kind: Skill, Bundled: true}}, "shipped"},
		{"commands precede skills regardless of tier", "deploy", []Item{{Name: "deploy", Kind: Skill},
			{Name: "ship", About: "Deploy the app"}}, "ship,deploy"},
	} {
		if got := names(Rank(c.items, c.query)); got != c.want {
			t.Errorf("%s: %q ranked %q, want %q", c.name, c.query, got, c.want)
		}
	}
}

func TestTheListKeepsEveryCommandWhenBrowsingAndCapsTheRest(t *testing.T) {
	var items []Item
	for i := range 40 {
		items = append(items, Item{Name: fmt.Sprintf("reg%d", i)})
	}
	if ranked := Rank(items, ""); len(ranked) != 40 || ranked[39].Name != "reg39" {
		t.Fatalf("browsing returned %d commands, want 40", len(ranked))
	}
	for i := range 40 {
		items = append(items, Item{Name: fmt.Sprintf("plugin%d", i), Kind: Extra})
	}
	ranked := Rank(items, "")
	if len(ranked) != 70 || ranked[40].Name != "plugin0" || ranked[69].Name != "plugin29" {
		t.Fatalf("browsing returned %d rows, first extra = %s", len(ranked), ranked[40].Name)
	}
	var searched []Item
	for i := range 40 {
		searched = append(searched, Item{Name: fmt.Sprintf("cmd%d", i)})
	}
	if ranked := Rank(searched, "cmd"); len(ranked) != Limit {
		t.Fatalf("search returned %d commands, want %d", len(ranked), Limit)
	}
}

func TestAnAliasThatFindsTheQueryBetterIsNamed(t *testing.T) {
	hits := Rank([]Item{{Name: "compress", Aliases: []string{"compact"}, About: "Shorten the conversation"}}, "compa")
	if len(hits) != 1 || hits[0].Alias != "compact" || hits[0].Score != 1 {
		t.Fatalf("hits %+v", hits)
	}
	if hits := Rank([]Item{{Name: "compress", Aliases: []string{"compact"}}}, "comp"); hits[0].Alias != "" {
		t.Fatalf("unexpected alias %q when name matched equally well", hits[0].Alias)
	}
}

func TestSkillsStackUpToFiveDistinctOnes(t *testing.T) {
	known := func(token string) (string, bool) { return token, token != "" && token != "nope" }
	for _, c := range []struct {
		tokens []string
		want   string
		more   bool
	}{
		{nil, "a", true},
		{[]string{"/b", "/c"}, "a,b,c", true},
		{[]string{"/b", "/c", "/d", "/e"}, "a,b,c,d,e", false},
		{[]string{"/b", "/a"}, "a,b", false},
		{[]string{"/b", "nope"}, "a,b", false},
	} {
		seen, more := Stack("a", c.tokens, known)
		if strings.Join(seen, ",") != c.want || more != c.more {
			t.Errorf("%q stacked %q %v, want %q %v", c.tokens, seen, more, c.want, c.more)
		}
	}
}

func TestTheUsageSaysWhatComesNext(t *testing.T) {
	for _, c := range []struct {
		usage string
		words []string
		want  string
	}{
		{"[on|off|toggle]", nil, "on,off,toggle"},
		{"[on|off|toggle]", []string{"maybe"}, ""},
		{"[list|pop [n]|drop [n]|clear]", []string{"pop"}, "<n>"},
		{"[list|pop [n]|drop [n]|clear]", []string{"pop", "2"}, ""},
		{"[@profile] [enable|disable <tool or group>...|search <words>|place <place>|<group>]", nil,
			"<@profile>,enable,disable,search,place,<group>"},
		{"[@profile] [enable|disable <tool or group>...|search <words>|place <place>|<group>]", []string{"@work"},
			"enable,disable,search,place,<group>"},
		{"[@profile] [enable|disable <tool or group>...|search <words>|place <place>|<group>]", []string{"enable", "web", "browser"},
			"<tool or group>"},
		{"<json|md|html> [filename] [redact]", []string{"MD"}, "<filename>,redact"},
		{"[here [N] | focus topic] [--preview] [--aggressive]", nil, "here,focus,--preview,--aggressive"},
		{"[here [N] | focus topic] [--preview] [--aggressive]", []string{"here"}, "<N>,--preview,--aggressive"},
		{"[interval] <prompt> [--times N] | status | pause", nil, "<interval>,<prompt>,status,pause"},
		{"[n]", nil, "<n>"},
		{"[all]", nil, "all"},
		{"[model|reset] [--provider name] [--global|--session|--once]", nil, "<model>,reset,--provider,--global,--session,--once"},
		{"[model|reset] [--provider name] [--global|--session|--once]", []string{"--provider"}, "<name>"},
		{"[model|reset] [--provider name] [--global|--session|--once]", []string{"model-a", "--provider", "openai"},
			"--global,--session,--once"},
		{"[session|always] [all]", nil, "session,always,all"},
		{"[lines] | pending | delete <address>\u2026 [@profile]", []string{"delete", "a", "b"}, "<address>,<@profile>"},
		{"[@profile] [words to search]", nil, "<@profile>,<words to search>"},
		{"[@profile] [service or words to search]", []string{"@work"}, "<service or words to search>"},
		{"[password manager, key or words to search]", nil, "<password manager, key or words to search>"},
		{"[fix] [live] [offline] [area or check\u2026] [@profile]", []string{"fix", "a", "b"}, "<area or check>,<@profile>"},
		{"[n | fork n]", nil, "<n>,fork"},
		{"[n | fork n]", []string{"fork"}, "<n>"},
		{"[here [N] | focus topic] [--preview]", []string{"focus"}, "<topic>"},
		{"[reset [--force]]", []string{"reset"}, "--force"},
		{"[characters]", nil, "<characters>"},
		{"", nil, ""},
	} {
		if got := slotted(Next(c.usage, c.words)); got != c.want {
			t.Errorf("%q after %q offered %q, want %q", c.usage, c.words, got, c.want)
		}
	}
}

func TestTheWordsOfALineSplitAtTheOneBeingTyped(t *testing.T) {
	if done, typing := Words("enable web"); !slices.Equal(done, []string{"enable"}) || typing != "web" {
		t.Errorf("done %q typing %q", done, typing)
	}
	if done, typing := Words("enable web "); !slices.Equal(done, []string{"enable", "web"}) || typing != "" {
		t.Errorf("done %q typing %q after a space", done, typing)
	}
}

// TestTheUsageSaysWhetherAnArgumentIsNeeded verifies that a usage needs an argument when no way of reading it accepts nothing.
func TestTheUsageSaysWhetherAnArgumentIsNeeded(t *testing.T) {
	for usage, want := range map[string]bool{"": false, "[instruction]": false, "<words>": true, "[@profile] <words>": true,
		"[list|add <name>]": false, "add|remove <name>": true, "on|off": true, "[n | fork n]": false, "[@profile] [list|save ...]": false,
		"<json|md|html>": true} {
		if got := Required(usage); got != want {
			t.Errorf("Required(%q) = %v, want %v", usage, got, want)
		}
	}
}
