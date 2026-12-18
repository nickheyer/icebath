package app

import (
	"context"
	"slices"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

func testSettings(t *testing.T) *settings {
	t.Helper()
	kit := &tui.Kit{Env: &cards.Env{Theme: theme.Plain()}}
	s := newSettings(kit, nil, "")
	s.take(&configv1.ListResponse{
		Groups: []*configv1.Group{
			{Id: "app", Title: "This app"},
			{Id: "models", Title: "Models"},
			{Id: "sessions", Title: "Sessions"},
			{Id: "", Title: "More"},
		},
		Sections: []*configv1.Section{
			{Key: "providers", Title: "Providers", Group: "models", Area: true},
			{Key: "agent", Title: "Agent", Group: "models", Area: true},
			{Key: "tokenizers", Title: "Tokenizers", Group: "models", Area: true},
			{Key: "webhooks", Title: "Webhooks", Group: "sessions", Area: true},
			{Key: "langfuse", Title: "Full content", Group: "sessions", Area: true},
			{Key: "general", Title: "General", Group: "app", Area: true},
		},
		Settings: []*configv1.Setting{
			{Key: "providers.default", Section: "providers", Title: "Default", Kind: configv1.Kind_KIND_TEXT, Value: `"a"`, Source: configv1.Source_SOURCE_DEFAULT},
			{Key: "agent.model", Section: "agent", Title: "Model", Kind: configv1.Kind_KIND_TEXT, Value: `"m"`, Source: configv1.Source_SOURCE_DEFAULT},
			{Key: "tokenizers.mode", Section: "tokenizers", Title: "Mode", Kind: configv1.Kind_KIND_TEXT, Value: `"auto"`, Source: configv1.Source_SOURCE_DEFAULT},
			{Key: "webhooks.port", Section: "webhooks", Title: "Port", Kind: configv1.Kind_KIND_NUMBER, Value: "8644", Source: configv1.Source_SOURCE_DEFAULT},
			{Key: "langfuse.enabled", Section: "langfuse", Title: "Enabled", Kind: configv1.Kind_KIND_TOGGLE, Value: "false", Source: configv1.Source_SOURCE_DEFAULT},
			{Key: "general.timezone", Section: "general", Title: "Time zone", Kind: configv1.Kind_KIND_TEXT, Value: `""`, Source: configv1.Source_SOURCE_DEFAULT},
		},
	})
	return s
}

func rowIDs(s *settings, rows []row) []string {
	ids := make([]string, len(rows))
	for i, r := range rows {
		ids[i] = s.idOf(r)
	}
	return ids
}

func TestSettingsSidebarTwoTierAndSearch(t *testing.T) {
	s := testSettings(t)

	// 1. Default collapsed sidebar shows core areas + files + More settings toggle.
	got := rowIDs(s, s.home(false))
	wantCollapsed := []string{"providers", "agent", "general", filesArea, toggleAllArea}
	if !slices.Equal(got, wantCollapsed) {
		t.Fatalf("collapsed sidebar = %v, want %v", got, wantCollapsed)
	}

	// 2. allListed excludes toggleAllArea and includes every real area for the command palette.
	all := rowIDs(s, s.allListed())
	wantAll := []string{"providers", "agent", "tokenizers", "webhooks", "langfuse", "general", filesArea}
	if !slices.Equal(all, wantAll) {
		t.Fatalf("allListed = %v, want %v", all, wantAll)
	}

	// 3. Search finds non-core areas and settings even while collapsed.
	found := s.search("langfuse")
	if !slices.ContainsFunc(found, func(r row) bool { return r.section != nil && r.section.GetKey() == "langfuse" }) {
		t.Fatalf("search('langfuse') did not return langfuse section while sidebar collapsed")
	}

	// 4. Directly pinning a non-core area surfaces it in the collapsed sidebar.
	s.pinned = "webhooks"
	got = rowIDs(s, s.home(false))
	wantPinned := []string{"providers", "agent", "webhooks", "general", filesArea, toggleAllArea}
	if !slices.Equal(got, wantPinned) {
		t.Fatalf("pinned sidebar = %v, want %v", got, wantPinned)
	}

	// 5. Modifying a non-core setting auto-promotes its area even without pinning.
	s.pinned = ""
	for _, st := range s.all {
		if st.GetKey() == "tokenizers.mode" {
			st.Source = configv1.Source_SOURCE_FILE
		}
	}
	s.reindex()
	got = rowIDs(s, s.home(false))
	wantPromoted := []string{"providers", "agent", "tokenizers", "general", filesArea, toggleAllArea}
	if !slices.Equal(got, wantPromoted) {
		t.Fatalf("auto-promoted sidebar = %v, want %v", got, wantPromoted)
	}

	// 6. Toggling showAll expands every area and replaces More settings with Fewer settings.
	toggleRow := s.home(false)[len(got)-1]
	if toggleRow.act == nil || toggleRow.act.verb != "show" {
		t.Fatalf("expected 'show' toggle row, got %+v", toggleRow.act)
	}
	toggleRow.act.run()
	expanded := s.home(false)
	got = rowIDs(s, expanded)
	wantExpanded := []string{"providers", "agent", "tokenizers", "webhooks", "langfuse", "general", filesArea, toggleAllArea}
	if !slices.Equal(got, wantExpanded) {
		t.Fatalf("expanded sidebar = %v, want %v", got, wantExpanded)
	}
	if expanded[len(expanded)-1].act.verb != "hide" {
		t.Fatalf("expected 'hide' toggle row when expanded, got %+v", expanded[len(expanded)-1].act)
	}
}

func TestListingOfEvictsOnEnvContextCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	env := &cards.Env{Ctx: ctx, Theme: theme.Plain()}
	kit := &tui.Kit{Env: env}
	first := listingOf(kit, "work")
	if again := listingOf(kit, "work"); again != first {
		t.Fatal("listingOf returned a different listing before context cancel")
	}
	_ = listingOf(kit, "personal")
	listingsMu.Lock()
	evicted := watchedEnvs[env]
	listingsMu.Unlock()
	if evicted == nil {
		t.Fatal("watchedEnvs did not record env")
	}
	cancel()

	select {
	case <-evicted:
	case <-t.Context().Done():
		t.Fatal("listings and watchedEnvs were not evicted after env.Ctx canceled")
	}
	listingsMu.Lock()
	_, hasWork := listings[listingKey{env, "work"}]
	_, hasPersonal := listings[listingKey{env, "personal"}]
	_, watched := watchedEnvs[env]
	listingsMu.Unlock()
	if hasWork || hasPersonal || watched {
		t.Fatalf("eviction left state: hasWork=%v hasPersonal=%v watched=%v", hasWork, hasPersonal, watched)
	}
}

func TestDottedTableEntryFieldsAndCleared(t *testing.T) {
	kit := &tui.Kit{Env: &cards.Env{Theme: theme.Plain()}}
	s := newSettings(kit, nil, "")
	escaped := config.Escape("api.prod")
	cmdKey := "mcp_servers." + escaped + ".command"
	oauthKey := "mcp_servers." + escaped + ".oauth.client_id"
	cmdSetting := &configv1.Setting{Key: cmdKey, Section: "mcp", EntryOf: "mcp_servers", Title: "Command", Kind: configv1.Kind_KIND_TEXT,
		DefaultValue: `""`}
	oauthSetting := &configv1.Setting{Key: oauthKey, Section: "mcp", EntryOf: "mcp_servers", Title: "Client ID", Kind: configv1.Kind_KIND_TEXT,
		DefaultValue: `""`}
	s.take(&configv1.ListResponse{
		Sections: []*configv1.Section{{Key: "mcp", Title: "MCP", Area: true}},
		Settings: []*configv1.Setting{
			{Key: "mcp_servers", Section: "mcp", Title: "Servers", Kind: configv1.Kind_KIND_TABLE,
				Value: `{"api.prod":{"command":"npx"}}`},
			cmdSetting,
			oauthSetting,
		},
	})

	everyday, rare := s.fields("mcp_servers", "api.prod")
	if len(everyday) != 1 || everyday[0].setting.GetKey() != cmdKey || len(rare) != 0 {
		t.Fatalf("fields(api.prod) = (%v, %v), want command only", everyday, rare)
	}
	if groups := s.entryGroups("mcp_servers", "api.prod"); !slices.Equal(groups, []string{"oauth"}) {
		t.Fatalf("entryGroups(api.prod) = %v, want [oauth]", groups)
	}
	grouped, _ := s.fields("mcp_servers", "api.prod", "oauth")
	if len(grouped) != 1 || grouped[0].setting.GetKey() != oauthKey {
		t.Fatalf("fields(api.prod, oauth) = %v, want oauth.client_id", grouped)
	}
	if all := s.allFields("mcp_servers", "api.prod"); len(all) != 2 {
		t.Fatalf("allFields(api.prod) count = %d, want 2", len(all))
	}
	// Resetting the sole remaining field in a dotted entry preserves the entry by returning DefaultValue instead of "null".
	if got := s.cleared(cmdSetting); got != `""` {
		t.Fatalf("cleared(sole field) = %q, want empty string default", got)
	}
	// When another field exists alongside command, resetting command returns "null".
	s.find("mcp_servers").Value = `{"api.prod":{"command":"npx","oauth":{"client_id":"abc"}}}`
	if got := s.cleared(cmdSetting); got != "null" {
		t.Fatalf("cleared(with sibling) = %q, want null", got)
	}
}
