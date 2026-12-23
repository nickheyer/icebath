package server

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	configv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/config/v1"
)

// findFixture loads a profile whose sections nest three deep, with a custom, an internal and a paired setting, a table with declared
// fields, numbers and durations in units, and an area of its own.
func findFixture(t *testing.T) (*service, *config.Config) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	cfg.Register(config.Sections{
		{Key: "net", Title: "Network", About: "Addresses and servers", Group: config.GroupAbilities, Settings: []config.Setting{
			{Key: "net.port", Title: "Port", About: "Port the server listens on.", Default: 8080, Counts: config.Plain},
			{Key: "net.servers", Title: "Servers", About: "Servers the agent reaches.", Default: map[string]any{}, Custom: true,
				Domain: &config.Domain{Domain: "net", Service: "icebath.net.v1.NetService", RPCs: []string{"List"}, Label: "Servers"}},
			{Key: "net.cursor", Title: "Cursor", About: "Where the last scan stopped.", Default: "", Internal: true},
			{Key: "net.provider", Title: "Provider", About: "Provider of the model.", Default: ""},
			{Key: "net.model", Title: "Model", About: "Model the agent talks to.", Default: "", Picks: "pair"},
			{Key: "net.api", Title: "Interfaces", About: "Interfaces the agent calls.", Default: map[string]any{}, Entry: &config.Entry{
				Noun: "interface", Fields: []config.Setting{
					{Key: "command", Title: "Command", Default: ""},
					{Key: "oauth.client_id", Title: "Client", Default: ""},
				}}},
		}},
		{Key: "net.inner", Parent: "net", Title: "Inner", About: "Inner settings", Settings: []config.Setting{
			{Key: "net.inner.size", Title: "Size", About: "Largest message.", Default: 0, Counts: config.Bytes},
			{Key: "net.inner.share", Title: "Share", About: "Part of the budget.", Default: 0.5, Counts: config.Share},
		}},
		{Key: "net.inner.deep", Parent: "net.inner", Title: "Deep", About: "Deep settings", Settings: []config.Setting{
			{Key: "net.inner.deep.wait", Title: "Wait", About: "How long a call waits.", Default: 30 * time.Second},
		}},
		{Key: "misc", Title: "Miscellany", About: "Everything else", Group: config.GroupMore, Settings: []config.Setting{
			{Key: "misc.word", Title: "Word", About: "Network word of the day.", Default: "hello"},
			{Key: "misc.network", Title: "Network name", About: "Name the network shows.", Default: ""},
		}},
	})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	host := owning(config.Picker{Kind: "pair", Choices: nothing, Beside: func(key string) []string {
		if key == "net.model" {
			return []string{"net.provider", "net.model"}
		}
		return nil
	}})
	return &service{config: cfg, providers: &provider.Registry{}, host: host}, cfg
}

func listedSetting(t *testing.T, listed *configv1.ListResponse, key string) *configv1.Setting {
	t.Helper()
	for _, setting := range listed.GetSettings() {
		if setting.GetKey() == key {
			return setting
		}
	}
	t.Fatalf("List has no setting %s", key)
	return nil
}

// TestListSaysTheMaskTheUnitsAndThePairs verifies what List and Get add to each setting: the mask a secret shows, the text and unit tag
// a number or duration is typed in, and the keys a picker sets together with a setting.
func TestListSaysTheMaskTheUnitsAndThePairs(t *testing.T) {
	s, cfg := findFixture(t)
	ctx := context.Background()
	for key, value := range map[string]any{"net.inner.size": 2048, "net.inner.deep.wait": 5400} {
		if err := cfg.Set(key, value); err != nil {
			t.Fatal(err)
		}
	}
	listed, err := s.List(ctx, &configv1.ListRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if listed.GetMask() != config.Hidden {
		t.Errorf("List mask = %q, want %q", listed.GetMask(), config.Hidden)
	}
	for key, want := range map[string][2]string{
		"net.inner.size":      {"2", "KiB"},
		"net.inner.share":     {"50", "%"},
		"net.inner.deep.wait": {"90m", "s"},
		"net.port":            {"8080", ""},
		"misc.word":           {"", ""},
	} {
		setting := listedSetting(t, listed, key)
		if setting.GetInput() != want[0] || setting.GetInputTag() != want[1] {
			t.Errorf("%s input = %q %q, want %q %q", key, setting.GetInput(), setting.GetInputTag(), want[0], want[1])
		}
	}
	if model := listedSetting(t, listed, "net.model"); !slices.Equal(model.GetPicker().GetBeside(), []string{"net.provider"}) {
		t.Errorf("net.model picker beside = %v, want the provider only", model.GetPicker().GetBeside())
	}
	if port := listedSetting(t, listed, "net.port"); port.GetPicker() != nil {
		t.Errorf("net.port picker = %v, want none", port.GetPicker())
	}
	got, err := s.Get(ctx, &configv1.GetRequest{Key: "net.inner.size"})
	if err != nil {
		t.Fatal(err)
	}
	if got.GetMask() != config.Hidden || got.GetSetting().GetInput() != "2" || got.GetSetting().GetInputTag() != "KiB" {
		t.Errorf("Get(net.inner.size) = mask %q, input %q %q", got.GetMask(), got.GetSetting().GetInput(), got.GetSetting().GetInputTag())
	}
}

// TestFindRanksSectionsBeforeSettings verifies the search: every word must be held, sections come before settings, an exact title
// before a title that holds the query before a description that does, a custom setting is found and says so, a setting is found by the
// titles of the sections above it, and internal settings and entry fields are never found.
func TestFindRanksSectionsBeforeSettings(t *testing.T) {
	s, _ := findFixture(t)
	ctx := context.Background()
	found := func(query string) []*configv1.Hit {
		t.Helper()
		answer, err := s.Find(ctx, &configv1.FindRequest{Query: query})
		if err != nil {
			t.Fatal(err)
		}
		return answer.GetHits()
	}
	keys := func(hits []*configv1.Hit) []string {
		var out []string
		for _, hit := range hits {
			out = append(out, hit.GetKey())
		}
		return out
	}
	network := found("network name")
	if got := keys(network); !slices.Equal(got, []string{"misc.network"}) {
		t.Errorf("Find(network name) = %v, want the one setting that holds both words", got)
	}
	titled := found("network")
	if len(titled) < 3 || titled[0].GetKey() != "net" || titled[0].GetKind() != configv1.HitKind_HIT_KIND_SECTION || titled[0].GetRank() != 0 {
		t.Fatalf("Find(network) = %v, want the section with the exact title first", keys(titled))
	}
	var settings []*configv1.Hit
	for _, hit := range titled {
		if hit.GetKind() == configv1.HitKind_HIT_KIND_SETTING {
			settings = append(settings, hit)
		}
	}
	if len(settings) < 2 || settings[0].GetKey() != "misc.network" || settings[0].GetRank() != 1 || settings[1].GetKey() != "misc.word" ||
		settings[1].GetRank() != 2 {
		t.Errorf("Find(network) settings = %v, want the title that holds the word, then the description", keys(settings))
	}
	if hits := found("reaches"); len(hits) != 1 || hits[0].GetKey() != "net.servers" || !hits[0].GetCustom() || hits[0].GetSection() != "net" {
		t.Errorf("Find(reaches) = %v, want the custom setting marked custom in section net", hits)
	}
	if hits := found("cursor"); len(hits) != 0 {
		t.Errorf("Find(cursor) = %v, want no internal setting", keys(hits))
	}
	if got := keys(found("client")); slices.ContainsFunc(got, func(key string) bool { return strings.HasPrefix(key, "net.api.") }) {
		t.Errorf("Find(client) = %v, want no entry field", got)
	}
	if got := keys(found("deep wait")); !slices.Equal(got, []string{"net.inner.deep.wait"}) {
		t.Errorf("Find(deep wait) = %v, want the setting whose section and title hold both words", got)
	}
	if got := keys(found("inner deep")); len(got) < 1 || got[0] != "net.inner.deep" {
		t.Errorf("Find(inner deep) = %v, want the section under Inner first", got)
	}
	if hits := found("nothing holds this"); len(hits) != 0 {
		t.Errorf("Find(nothing holds this) = %v, want nothing", keys(hits))
	}
	if hits := found(""); len(hits) == 0 || hits[0].GetKind() != configv1.HitKind_HIT_KIND_SECTION {
		t.Errorf("Find() = %v, want every section first", keys(hits))
	}
}
