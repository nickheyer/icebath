package prompt

import (
	"slices"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	promptconfig "github.com/lotekrelay/icebath/v2/internal/prompt/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
)

// partSections is a prompt with an empty tier, out of tier order, and with text that Join trims.
var partSections = []Section{
	{Tier: Turn, Name: "time", Text: "It is noon."},
	{Tier: Identity, Name: "identity", Text: "  You are model-a.  "},
	{Tier: Kept, Name: "memory", Text: "The user likes tea."},
	{Tier: Stable, Name: "advice", Text: "Be brief."},
	{Tier: Project, Name: "context files", Text: " "},
}

func TestAJoinedPromptIsCutBackIntoItsTiers(t *testing.T) {
	whole, spans := Join(partSections), Spans(partSections)
	for name, c := range map[string]struct {
		keep []Tier
		want string
	}{
		"every tier":           {Tiers, whole},
		"the static tiers":     {Static, Prefix(partSections)},
		"the identity tier":    {[]Tier{Identity}, "You are model-a."},
		"the stable tier":      {[]Tier{Stable}, "Be brief."},
		"all but the static":   {[]Tier{Project, Kept, Turn}, "The user likes tea.\n\nIt is noon."},
		"all but the identity": {[]Tier{Stable, Project, Kept, Turn}, "Be brief.\n\nThe user likes tea.\n\nIt is noon."},
		"the ends":             {[]Tier{Turn, Identity}, "You are model-a.\n\nIt is noon."},
		"an empty tier":        {[]Tier{Project}, ""},
		"no tier":              {nil, ""},
	} {
		if got, ok := Cut(whole, spans, c.keep); !ok || got != c.want {
			t.Errorf("Cut keeping %s = %q, %v, want %q", name, got, ok, c.want)
		}
	}
	for name, spans := range map[string][]int{
		"no spans":         nil,
		"too few spans":    spans[:4],
		"a span too long":  {spans[0], spans[1], spans[2], spans[3], spans[4] + 1},
		"a span too short": {spans[0] - 1, spans[1], spans[2], spans[3], spans[4]},
		"a negative span":  {-1, spans[1], spans[2], spans[3], spans[4]},
		"a missing tier":   {spans[0], spans[1], spans[2], 0, spans[4]},
	} {
		if got, ok := Cut(whole, spans, Tiers); ok {
			t.Errorf("Cut with %s = %q, want it refused", name, got)
		}
	}
	if got, ok := Cut("", Spans(nil), Tiers); !ok || got != "" {
		t.Errorf("Cut of an empty prompt = %q, %v", got, ok)
	}
	// The identity is a tier of its own ahead of the advice, and a section that names no tier is advice.
	if got := Prefix(partSections); got != "You are model-a.\n\nBe brief." {
		t.Errorf("static prefix = %q, want the identity ahead of the advice", got)
	}
	if got := Join([]Section{{Text: "Be brief."}, {Tier: Identity, Text: "You are model-a."}}); got != "You are model-a.\n\nBe brief." {
		t.Errorf("prompt of a section with no tier = %q, want it after the identity", got)
	}
	if (Section{}).Tier != Stable {
		t.Errorf("tier of a section that names none = %v, want the stable tier", Section{}.Tier)
	}
}

type partSpecs struct{}

func (partSpecs) Specs() []provider.Spec {
	return []provider.Spec{{Name: "acme", BaseURL: "https://acme.test/v1", Mode: provider.ModeChatCompletions, Auth: provider.AuthAPIKey}}
}

func TestAProviderReceivesThePartsItsSettingNamesOrItsKindAccepts(t *testing.T) {
	cfg := config.New(t.TempDir())
	t.Cleanup(func() { cfg.Close() })
	providers := provider.New(cfg)
	providers.Register(partSpecs{})
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	if _, err := providers.Add(cfg, "acme", "", "", ""); err != nil {
		t.Fatal(err)
	}
	names := func(sections []Section) []string {
		var out []string
		for _, section := range sections {
			out = append(out, section.Name)
		}
		return out
	}
	key := providerconfig.Key + ".acme." + providerconfig.PromptParts
	keep := func(parts ...string) {
		t.Helper()
		if err := cfg.Set(key, append([]string{}, parts...)); err != nil {
			t.Fatal(err)
		}
	}
	// A plain route to the provider, and a route resolved to a service that refuses the identity and kept parts of the prompt.
	plain := provider.Route{Provider: "acme"}
	refusing := provider.Route{Provider: "acme", Resolved: &provider.Spec{PromptRefused: []string{Kept.String(), Identity.String()}}}
	check := func(when string, route provider.Route, want []Tier, sent []string) {
		t.Helper()
		if got := Received(cfg, route); !slices.Equal(got, want) {
			t.Errorf("Received %s = %v, want %v", when, got, want)
		}
		if got := names(Sent(partSections, Unsent(cfg, route))); !slices.Equal(got, sent) {
			t.Errorf("sections sent %s = %v, want %v", when, got, sent)
		}
	}
	every := []string{"time", "identity", "memory", "advice", "context files"}
	// With the setting empty the service decides: every part, or every part it does not refuse.
	check("before any setting", plain, Tiers, every)
	check("before any setting to a refusing service", refusing, []Tier{Stable, Project, Turn}, []string{"time", "advice", "context files"})
	// The setting names the parts whatever the service refuses, and its order does not matter: tiers come back in assembly order.
	keep(Turn.String(), Identity.String())
	check("with two parts named", plain, []Tier{Identity, Turn}, []string{"time", "identity"})
	check("with two parts named to a refusing service", refusing, []Tier{Identity, Turn}, []string{"time", "identity"})
	keep(Stable.String())
	check("with the advice named", plain, []Tier{Stable}, []string{"advice"})
	// None sends no part, even beside a part.
	keep(promptconfig.None)
	check("with none named", plain, nil, nil)
	keep(Project.String(), promptconfig.None)
	check("with none named beside a part", refusing, nil, nil)
	// A name that is no part of the prompt names nothing, so a settings file written by hand cannot send more than it lists.
	keep("everything", Kept.String())
	check("with an unknown part named", plain, []Tier{Kept}, []string{"memory"})
	keep("everything")
	check("with only an unknown part named", plain, nil, nil)
	// Emptying the setting gives the choice back to the service.
	keep()
	check("with the setting emptied", plain, Tiers, every)
	check("with the setting emptied to a refusing service", refusing, []Tier{Stable, Project, Turn}, []string{"time", "advice", "context files"})
	// One provider's setting leaves the others alone, as it does a route with no provider or no settings.
	keep(promptconfig.None)
	check("for another provider", provider.Route{Provider: "other"}, Tiers, every)
	check("for no provider", provider.Route{}, Tiers, every)
	if got := Received(nil, plain); !slices.Equal(got, Tiers) {
		t.Errorf("Received with no settings = %v, want every tier", got)
	}
	if got := Unsent(nil, refusing); !slices.Equal(got, []Tier{Identity, Kept}) {
		t.Errorf("Unsent to a refusing service with no settings = %v, want the identity and kept tiers", got)
	}
}
