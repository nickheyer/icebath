package server

import (
	"context"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	configv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/config/v1"
)

// treeFixture loads a profile whose top-level area holds a nested section, a section two deep, a section that joins the area, and an
// area of its own with a section under it, besides a setting a picker sets beside another, an internal, a custom and a table setting
// whose entries declare groups of fields.
func treeFixture(t *testing.T) (*service, *config.Config) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	cfg.Register(config.Sections{
		{Key: "home", Title: "Home", About: "Home settings", Settings: []config.Setting{
			{Key: "home.name", Title: "Name", About: "Name of the home.", Default: ""},
			{Key: "home.provider", Title: "Provider", About: "Provider of the model.", Default: ""},
			{Key: "home.model", Title: "Model", About: "Model the agent talks to.", Default: "", Picks: "pair"},
			{Key: "home.cursor", Title: "Cursor", About: "Where the last scan stopped.", Default: "", Internal: true},
			{Key: "home.servers", Title: "Servers", About: "Servers the agent reaches.", Default: map[string]any{}, Custom: true},
			{Key: "home.api", Title: "Interfaces", About: "Interfaces the agent calls.", Default: map[string]any{}, Entry: &config.Entry{
				Noun: "interface", Fields: []config.Setting{
					{Key: "command", Title: "Command", Default: ""},
					{Key: "oauth.client_id", Title: "Client", Default: ""},
					{Key: "oauth.extra.scope", Title: "Scope", Default: ""},
					{Key: "retry_policy.tries", Title: "Tries", Default: 3},
				}}},
		}},
		{Key: "home.part", Parent: "home", Title: "Part", About: "Part settings", Settings: []config.Setting{
			{Key: "home.part.size", Title: "Size", About: "Size of the part.", Default: 1},
		}},
		{Key: "home.part.deep", Parent: "home.part", Title: "Deep", About: "Deep settings", Settings: []config.Setting{
			{Key: "home.part.deep.wait", Title: "Wait", About: "How long a call waits.", Default: 30 * time.Second},
		}},
		{Key: "home.joined", Parent: "home", Title: "Joined", About: "Joined settings", Into: "home", Settings: []config.Setting{
			{Key: "home.joined.flag", Title: "Flag", About: "Whether the flag is up.", Default: false},
		}},
		{Key: "home.zone", Parent: "home", Title: "Zone", About: "Zone settings", Area: true, Settings: []config.Setting{
			{Key: "home.zone.word", Title: "Word", About: "Word of the zone.", Default: "hello"},
		}},
		{Key: "home.zone.inner", Parent: "home.zone", Title: "Inner", About: "Inner settings", Settings: []config.Setting{
			{Key: "home.zone.inner.count", Title: "Count", About: "How many there are.", Default: 2},
		}},
	})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	host := owning(config.Picker{Kind: "pair", Choices: nothing, Beside: func(key string) []string {
		if key == "home.model" {
			return []string{"home.provider"}
		}
		return nil
	}})
	return &service{config: cfg, providers: &provider.Registry{}, host: host}, cfg
}

func listedSection(t *testing.T, listed *configv1.ListResponse, key string) *configv1.Section {
	t.Helper()
	for _, section := range listed.GetSections() {
		if section.GetKey() == key {
			return section
		}
	}
	t.Fatalf("List has no section %s", key)
	return nil
}

// TestListSaysTheFactsOfTheSectionTree verifies what List adds about the section tree: the area each section belongs to, the settings
// a person edits in it and below it and how many of those are changed, the titles above it, where each setting is listed, whether it is
// changed, the setting whose picker sets it, the groups of fields an entry declares, and the titles of the scopes.
func TestListSaysTheFactsOfTheSectionTree(t *testing.T) {
	s, cfg := treeFixture(t)
	ctx := context.Background()
	for key, value := range map[string]any{"home.provider": "vendor-a", "home.part.deep.wait": 60, "home.zone.inner.count": 5,
		"home.api": map[string]any{"prod": map[string]any{"command": "run"}, "api.prod": map[string]any{"command": "npx"}}} {
		if err := cfg.Set(key, value); err != nil {
			t.Fatal(err)
		}
	}
	listed, err := s.List(ctx, &configv1.ListRequest{Entries: true})
	if err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]struct {
		area           string
		total, changed int32
		trail          []string
	}{
		// Home lists its name, its model, its table and the flag of the section joined to it, and counts Part and Deep below it. The
		// provider is set beside the model, and the cursor and the servers are no settings a person edits there. The model is changed
		// with its provider, the table holds an entry and the wait below is set.
		"home":            {area: "home", total: 6, changed: 3},
		"home.part":       {area: "home", total: 2, changed: 1, trail: []string{"Home"}},
		"home.part.deep":  {area: "home", total: 1, changed: 1, trail: []string{"Home", "Part"}},
		"home.joined":     {area: "home", trail: []string{"Home"}},
		"home.zone":       {area: "home.zone", total: 2, changed: 1},
		"home.zone.inner": {area: "home.zone", total: 1, changed: 1, trail: []string{"Zone"}},
	} {
		section := listedSection(t, listed, key)
		if section.GetAreaOf() != want.area || section.GetTotal() != want.total || section.GetChanged() != want.changed ||
			!slices.Equal(section.GetTrail(), want.trail) {
			t.Errorf("section %s = area %q, %d of %d changed, trail %v; want area %q, %d of %d changed, trail %v", key, section.GetAreaOf(),
				section.GetChanged(), section.GetTotal(), section.GetTrail(), want.area, want.changed, want.total, want.trail)
		}
	}
	for key, want := range map[string]struct {
		place, coveredBy string
		changed          bool
	}{
		"home.name":                     {place: "home"},
		"home.provider":                 {place: "home", coveredBy: "home.model", changed: true},
		"home.model":                    {place: "home", changed: true},
		"home.joined.flag":              {place: "home"},
		"home.part.deep.wait":           {place: "home.part.deep", changed: true},
		"home.api.prod.command":         {changed: true},
		"home.api.prod.oauth.client_id": {},
	} {
		setting := listedSetting(t, listed, key)
		if setting.GetPlace() != want.place || setting.GetCoveredBy() != want.coveredBy || setting.GetChanged() != want.changed {
			t.Errorf("setting %s = place %q, covered by %q, changed %v; want %q, %q, %v", key, setting.GetPlace(), setting.GetCoveredBy(),
				setting.GetChanged(), want.place, want.coveredBy, want.changed)
		}
	}
	// The fields of an entry whose name holds a dot are listed under the name with the dot escaped, the fields of a group included.
	dotted := "home.api." + config.Escape("api.prod")
	for _, key := range []string{dotted + ".command", dotted + ".oauth.client_id", dotted + ".oauth.extra.scope"} {
		if field := listedSetting(t, listed, key); field.GetEntryOf() != "home.api" {
			t.Errorf("field %s is listed as an entry of %q, want home.api", key, field.GetEntryOf())
		}
	}
	var groups [][2]string
	for _, group := range listedSetting(t, listed, "home.api").GetEntry().GetGroups() {
		groups = append(groups, [2]string{group.GetValue(), group.GetTitle()})
	}
	if want := [][2]string{{"oauth", "Oauth"}, {"oauth.extra", "Extra"}, {"retry_policy", "Retry policy"}}; !slices.Equal(groups, want) {
		t.Errorf("home.api entry groups = %v, want %v", groups, want)
	}
	if scopes := listed.GetScopes(); len(scopes) != 2 || scopes[0].GetScope() != configv1.Scope_SCOPE_PROFILE ||
		scopes[0].GetTitle() != "This profile" || scopes[1].GetScope() != configv1.Scope_SCOPE_GLOBAL || scopes[1].GetTitle() != "Every profile" ||
		scopes[0].GetDescription() == "" || scopes[1].GetDescription() == "" {
		t.Errorf("List scopes = %v, want this profile and every profile, each described", scopes)
	}
}

// TestGetSaysWhereASettingIsListedAndWhatSetsIt verifies that Get answers the same facts about one setting that List does.
func TestGetSaysWhereASettingIsListedAndWhatSetsIt(t *testing.T) {
	s, cfg := treeFixture(t)
	ctx := context.Background()
	got := func(key string) *configv1.Setting {
		t.Helper()
		answer, err := s.Get(ctx, &configv1.GetRequest{Key: key})
		if err != nil {
			t.Fatal(err)
		}
		return answer.GetSetting()
	}
	if provider := got("home.provider"); provider.GetCoveredBy() != "home.model" || provider.GetChanged() || provider.GetPlace() != "home" {
		t.Errorf("Get(home.provider) = covered by %q, changed %v, place %q; want home.model, unchanged, home", provider.GetCoveredBy(),
			provider.GetChanged(), provider.GetPlace())
	}
	if model := got("home.model"); model.GetChanged() || model.GetCoveredBy() != "" {
		t.Errorf("Get(home.model) = changed %v, covered by %q; want unchanged and covered by nothing", model.GetChanged(), model.GetCoveredBy())
	}
	if err := cfg.Set("home.provider", "vendor-a"); err != nil {
		t.Fatal(err)
	}
	// A model whose provider beside it was chosen is changed, though its own value is the default.
	if model := got("home.model"); !model.GetChanged() {
		t.Error("Get(home.model) is unchanged, want it changed with the provider set beside it")
	}
	if flag := got("home.joined.flag"); flag.GetPlace() != "home" {
		t.Errorf("Get(home.joined.flag) place = %q, want the area its section joins", flag.GetPlace())
	}
	if err := cfg.Set("home.api", map[string]any{"prod": map[string]any{"command": "run"}}); err != nil {
		t.Fatal(err)
	}
	if field := got("home.api.prod.command"); field.GetPlace() != "" || !field.GetChanged() || field.GetEntryOf() != "home.api" {
		t.Errorf("Get(home.api.prod.command) = place %q, changed %v, entry of %q; want no place, changed, entry of home.api", field.GetPlace(),
			field.GetChanged(), field.GetEntryOf())
	}
}

// TestOptionsSayWhatAChoiceSetsBesideIt verifies that a choice of a picker that sets other settings beside its own says the value each
// of them takes as single-line YAML that Set takes as it is, a text that reads as a toggle quoted.
func TestOptionsSayWhatAChoiceSetsBesideIt(t *testing.T) {
	s, _ := optionsFixture(t, owning(config.Picker{Kind: "pair", Beside: func(string) []string { return []string{"home.provider"} },
		Choices: func(context.Context, *config.Config, config.PickerQuery) (config.PickerResult, error) {
			return config.PickerResult{Options: []config.PickerOption{
				{Value: "model-a", Sets: map[string]any{"home.provider": "vendor-a"}},
				{Value: "model-b", Sets: map[string]any{"home.provider": "yes"}},
				{Value: "model-c"},
			}}, nil
		}}), config.Section{Key: "home", Title: "Home", Settings: []config.Setting{
		{Key: "home.provider", Title: "Provider", Default: ""},
		{Key: "home.model", Title: "Model", Default: "", Picks: "pair"},
	}})
	answer, err := s.Options(context.Background(), &configv1.OptionsRequest{Key: "home.model"})
	if err != nil {
		t.Fatal(err)
	}
	for value, want := range map[string]string{"model-a": "vendor-a", "model-b": `"yes"`, "model-c": ""} {
		option := optionByValue(answer.GetOptions(), value)
		if option == nil || option.GetSets()["home.provider"] != want {
			t.Errorf("option %s = %v, want it to set home.provider to %q", value, option, want)
		}
	}
}

// TestFindFindsASettingByTheWordsOfWhatItSetsBesideIt verifies that a setting is found by the words of the settings its picker sets
// together with it.
func TestFindFindsASettingByTheWordsOfWhatItSetsBesideIt(t *testing.T) {
	s, _ := treeFixture(t)
	answer, err := s.Find(context.Background(), &configv1.FindRequest{Query: "provider"})
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	for _, hit := range answer.GetHits() {
		keys = append(keys, hit.GetKey())
	}
	if !slices.Contains(keys, "home.model") || !slices.Contains(keys, "home.provider") {
		t.Errorf("Find(provider) = %v, want the provider and the model whose picker sets it", keys)
	}
}
