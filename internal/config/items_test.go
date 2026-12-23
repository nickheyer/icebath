package config_test

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

// listed creates a test Config with list settings for each Split mode.
func listed(t *testing.T) (*config.Config, string) {
	t.Helper()
	cfg, dir := setup(t)
	cfg.Register(config.Sections{{Key: "lists", Title: "Lists", Settings: []config.Setting{
		{Key: "lists.names", Title: "Names", Default: []string{}, Env: []string{"LISTS_TEST_NAMES"}},
		{Key: "lists.rules", Title: "Rules", Default: []string{}, Split: config.SplitLines},
		{Key: "lists.args", Title: "Args", Default: []string{}, Split: config.SplitArgs},
		{Key: "lists.people", Title: "People", Default: []string{}, Split: config.SplitCommas},
	}}})
	return cfg, dir
}

// pin writes a managed config.yaml file and reloads cfg.
func pin(t *testing.T, cfg *config.Config, dir, text string) {
	t.Helper()
	managed := filepath.Join(dir, "managed")
	if err := os.MkdirAll(managed, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(managed, "config.yaml"), []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
}

func TestListWrittenAsOneTextSplitsByItsItems(t *testing.T) {
	cfg, dir := listed(t)
	handWrite(t, dir, "lists:\n  names: a, b c\n  rules: |\n    rm -rf *\n\n    git push, then pull\n"+
		"  args: \"--mount 'type=bind,src=/a b,dst=/c' -v\"\n"+
		"  people: |\n    Ada Lovelace <ada@example.com>, +44 20 7946 0000\n    Family Chat\n")
	// Verify splitting behavior for words, lines, shell arguments, and comma-separated names.
	for key, want := range map[string][]string{
		"lists.names":  {"a", "b", "c"},
		"lists.rules":  {"rm -rf *", "git push, then pull"},
		"lists.args":   {"--mount", "type=bind,src=/a b,dst=/c", "-v"},
		"lists.people": {"Ada Lovelace <ada@example.com>", "+44 20 7946 0000", "Family Chat"},
	} {
		if got := cfg.GetStringSlice(key); !reflect.DeepEqual(got, want) {
			t.Fatalf("%s reads as %q rather than %q", key, got, want)
		}
	}
	_, rules, _ := cfg.Setting("lists.rules")
	if cfg.Untaken(rules) || cfg.Invalid(rules) {
		t.Fatal("a list of lines was rejected")
	}
	// JSON arrays preserve their items verbatim.
	other, otherDir := listed(t)
	handWrite(t, otherDir, "lists:\n  names: '[\"x\", \"y z\"]'\n")
	if got := other.GetStringSlice("lists.names"); !reflect.DeepEqual(got, []string{"x", "y z"}) {
		t.Fatalf("JSON list decoded as %q", got)
	}
}

func TestListFieldWrittenAsOneTextSplitsByItsSplit(t *testing.T) {
	cfg, dir := setup(t)
	cfg.Register(config.Sections{{Key: "hooks", Title: "Hooks", Settings: []config.Setting{
		{Key: "hooks.routes", Title: "Routes", Default: map[string]any{}, Entry: &config.Entry{Noun: "route", Fields: []config.Setting{
			{Key: "events", Title: "Events", Default: []string{}},
			{Key: "rules", Title: "Rules", Default: []string{}, Split: config.SplitLines},
		}}},
	}}})
	handWrite(t, dir, "hooks:\n  routes:\n    one:\n      events: push, pull_request\n"+
		"      rules: |\n        rm -rf *\n        git push, then pull\n")
	// List fields inside table records respect their Split setting.
	for path, want := range map[string][]any{
		"one.events": {"push", "pull_request"},
		"one.rules":  {"rm -rf *", "git push, then pull"},
	} {
		if got := config.Dig(cfg.Get("hooks.routes"), path); !reflect.DeepEqual(got, want) {
			t.Fatalf("%s reads as %#v rather than %#v", path, got, want)
		}
	}
	// Typed input parses using the same rules as file values.
	_, rules, _ := cfg.Setting("hooks.routes")
	if got, err := rules.Entry.Fields[1].Input("rm -rf *"); err != nil || !reflect.DeepEqual(got, []any{"rm -rf *"}) {
		t.Fatalf("a typed list of lines is %#v, %v", got, err)
	}
	if got, err := rules.Entry.Fields[0].Input("push, pull_request"); err != nil || !reflect.DeepEqual(got, []any{"push", "pull_request"}) {
		t.Fatalf("a typed list of words is %#v, %v", got, err)
	}
}

func TestTextThatStartsAsJSONIsJSONOrNoList(t *testing.T) {
	t.Setenv("LISTS_TEST_A", "alpha")
	cfg, dir := listed(t)
	handWrite(t, dir, "lists:\n  rules: '[${LISTS_TEST_A}'\n")
	_, rules, _ := cfg.Setting("lists.rules")
	// Invalid JSON lists fall back to default while Deciding preserves the raw value.
	if got := cfg.GetStringSlice("lists.rules"); len(got) != 0 {
		t.Fatalf("invalid JSON list read as %q", got)
	}
	if !cfg.Untaken(rules) || !cfg.Invalid(rules) {
		t.Fatal("invalid JSON list was unexpectedly accepted")
	}
	if got := cfg.Deciding(rules); got != "[${LISTS_TEST_A}" {
		t.Fatalf("Deciding = %v", got)
	}
	// Unset lists omit any deciding source.
	_, args, _ := cfg.Setting("lists.args")
	if cfg.Untaken(args) || cfg.Deciding(args) != nil {
		t.Fatal("unset list unexpectedly reported a deciding value")
	}
}

func TestItemsPairWhatIsWrittenWithWhatIsUsed(t *testing.T) {
	t.Setenv("LISTS_TEST_A", "alpha")
	t.Setenv("LISTS_TEST_PAIR", "one\ntwo")
	t.Setenv("LISTS_TEST_UNSET", "")
	os.Unsetenv("LISTS_TEST_UNSET")
	cfg, dir := listed(t)
	handWrite(t, dir, "lists:\n  rules:\n    - ${LISTS_TEST_UNSET}\n    - ${LISTS_TEST_A}\n    - alpha\n    - true\n    - plain\n")
	// Unset references resolve to nothing, duplicate expansions stay separate, and non-strings preserve Raw.
	want := []config.Item{
		{Raw: "${LISTS_TEST_UNSET}", Written: "${LISTS_TEST_UNSET}"},
		{Raw: "${LISTS_TEST_A}", Written: "${LISTS_TEST_A}", Used: []string{"alpha"}},
		{Raw: "alpha", Written: "alpha", Used: []string{"alpha"}},
		{Raw: true},
		{Raw: "plain", Written: "plain", Used: []string{"plain"}},
	}
	if got := cfg.Items("lists.rules"); !reflect.DeepEqual(got, want) {
		t.Fatalf("the items are\n%#v\nrather than\n%#v", got, want)
	}
	if got := cfg.GetStringSlice("lists.rules"); !reflect.DeepEqual(got, []string{"alpha", "plain"}) {
		t.Fatalf("the list reads as %q", got)
	}
	if !want[1].Is("alpha") || !want[1].Is(" ${LISTS_TEST_A} ") || want[0].Is("") || want[3].Is("true") {
		t.Fatal("an item is not what it is written as or reads as")
	}
	// A single-string list holding a reference expands to multiple resolved items.
	whole, wholeDir := listed(t)
	handWrite(t, wholeDir, "lists:\n  rules: ${LISTS_TEST_PAIR}\n")
	if got, want := whole.Items("lists.rules"), []config.Item{{Raw: "${LISTS_TEST_PAIR}", Written: "${LISTS_TEST_PAIR}",
		Used: []string{"one", "two"}}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("reference string item = %#v", got)
	}
	// Literal single-string lists expand into one item per split part.
	parts, partsDir := listed(t)
	handWrite(t, partsDir, "lists:\n  names: x y\n")
	if got, want := parts.Items("lists.names"), []config.Item{{Raw: "x", Written: "x", Used: []string{"x"}},
		{Raw: "y", Written: "y", Used: []string{"y"}}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("split string items = %#v", got)
	}
}

func TestItemsOfEverySource(t *testing.T) {
	t.Setenv("LISTS_TEST_A", "alpha")
	t.Setenv("LISTS_TEST_UNSET", "")
	os.Unsetenv("LISTS_TEST_UNSET")
	// Managed pins expand against the launch environment; unset references resolve to nothing.
	pinned, pinnedDir := listed(t)
	pin(t, pinned, pinnedDir, "lists:\n  rules:\n    - ${LISTS_TEST_A} *\n    - ${LISTS_TEST_UNSET}\n")
	want := []config.Item{{Raw: "${LISTS_TEST_A} *", Written: "${LISTS_TEST_A} *", Used: []string{"alpha *"}},
		{Raw: "${LISTS_TEST_UNSET}", Written: "${LISTS_TEST_UNSET}"}}
	if got := pinned.Items("lists.rules"); !reflect.DeepEqual(got, want) {
		t.Fatalf("pinned items = %#v", got)
	}
	// Environment variable values are split directly without reference expansion.
	t.Setenv("LISTS_TEST_NAMES", "x, y")
	env, _ := listed(t)
	if got, want := env.Items("lists.names"), []config.Item{{Raw: "x", Written: "x", Used: []string{"x"}},
		{Raw: "y", Written: "y", Used: []string{"y"}}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("env items = %#v", got)
	}
	// Unset lists default to an empty item list.
	if got := env.Items("lists.rules"); len(got) != 0 {
		t.Fatalf("empty default items = %#v", got)
	}
}

func TestReplacedKeepsEveryOtherItemAsItIsHeld(t *testing.T) {
	t.Setenv("LISTS_TEST_A", "alpha")
	cfg, dir := listed(t)
	handWrite(t, dir, "lists:\n  names:\n    - ${LISTS_TEST_A}\n    - old\n    - true\n    - keep\n")
	for _, c := range []struct {
		new  string
		want []any
	}{
		{"new", []any{"${LISTS_TEST_A}", "new", true, "keep"}},
		// Replacing with an existing item removes the old item without duplicating.
		{"keep", []any{"${LISTS_TEST_A}", true, "keep"}},
		{"", []any{"${LISTS_TEST_A}", true, "keep"}},
	} {
		if got, named := cfg.Replaced("lists.names", "old", c.new); !named || !reflect.DeepEqual(got, c.want) {
			t.Fatalf("old replaced by %q is %#v, %v", c.new, got, named)
		}
	}
	// Replacing matches written text, not expanded values.
	if _, named := cfg.Replaced("lists.names", "alpha", "beta"); named {
		t.Fatal("Replaced unexpectedly matched an expanded reference")
	}
}
