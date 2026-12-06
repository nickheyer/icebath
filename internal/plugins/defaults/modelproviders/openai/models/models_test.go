package models

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/provider"
)

// listing is a Codex listing reply written for the tests, with models no provider has.
const listing = `{"models": [
  {"slug": "model-b", "display_name": "Model B", "description": "The second model.", "visibility": "list", "priority": 2,
   "context_window": 300000, "max_context_window": 600000, "effective_context_window_percent": 95, "auto_compact_token_limit": 250000,
   "supported_reasoning_levels": [{"effort": "low", "description": "Quick"}, {"effort": "high", "description": "Deep"}],
   "default_reasoning_level": "low", "input_modalities": ["text", "image"], "shell_type": "unified_exec", "apply_patch_tool_type": "freeform",
   "tool_mode": "code_mode_only", "web_search_tool_type": "text", "supported_in_api": true, "support_verbosity": true, "default_verbosity": "low",
   "truncation_policy": {"mode": "tokens", "limit": 10000}, "service_tiers": [{"id": "priority", "name": "Fast", "description": "Faster"}],
   "additional_speed_tiers": ["fast"], "available_access_programs": {"cyber": ["standard", "program-a"]},
   "upgrade": {"model": "model-a", "migration_markdown": "Move on.", "retirement_at": "2099-01-01T00:00:00Z"}},
  {"slug": "model-a", "display_name": "Model A", "visibility": "list", "priority": 1, "context_window": 400000,
   "supported_reasoning_levels": [{"effort": "none"}, {"effort": "medium"}], "service_tiers": [], "upgrade": null},
  {"slug": "model-c", "visibility": "hide", "priority": 3, "context_window": 200000, "max_context_window": 200000}
]}`

func decoded(t *testing.T, raw string) []any {
	t.Helper()
	var reply map[string]any
	if err := json.Unmarshal([]byte(raw), &reply); err != nil {
		t.Fatal(err)
	}
	entries, _ := reply["models"].([]any)
	return entries
}

func TestRows(t *testing.T) {
	rows := Rows(decoded(t, listing))
	if ids := []string{rows[0].ID, rows[1].ID, rows[2].ID}; !slices.Equal(ids, []string{"model-a", "model-b", "model-c"}) {
		t.Fatalf("rows are not in the listing's priority order: %v", ids)
	}
	b := rows[1]
	if b.Title != "Model B" || b.Kind != "chat" || b.Window != 300000 || b.Largest != 600000 || b.Usable != 0.95 || b.CompactAt != 250000 {
		t.Fatalf("model-b sizes are wrong: %+v", b)
	}
	if b.Rank != 2 || b.Hidden || !b.Deprecated || b.Tools != provider.Yes || !b.Takes("image") {
		t.Fatalf("model-b facts are wrong: %+v", b)
	}
	if !slices.Equal(b.Reasoning.Efforts, []string{"low", "high"}) || b.Reasoning.Default != "low" || !b.Reasoning.Takes {
		t.Fatalf("model-b reasoning is wrong: %+v", b.Reasoning)
	}
	if tiers, stated := StatedTiers(b); !stated || !slices.Equal(tiers, []string{"priority"}) {
		t.Fatalf("model-b tiers are wrong: %v %v", tiers, stated)
	}
	if mode, ok := b.TierMode("priority"); !ok || mode.Body["service_tier"] != "priority" {
		t.Fatalf("model-b priority mode is wrong: %+v", b.Modes)
	}
	if !slices.Contains(Programs(b, "cyber"), "program-a") {
		t.Fatalf("model-b access programs are wrong: %v", b.Extra[ExtraAccessPrograms])
	}
	for _, key := range []string{ExtraDescription, ExtraShellType, ExtraApplyPatchTool, ExtraToolMode, ExtraWebSearchTool, ExtraSupportedInAPI,
		ExtraSupportVerbosity, ExtraDefaultVerbosity, ExtraTruncationPolicy, ExtraUpgrade, ExtraReasoningLevels} {
		if _, ok := b.Extra[key]; !ok {
			t.Fatalf("model-b lacks %s in Extra: %v", key, b.Extra)
		}
	}
	a := rows[0]
	if a.Deprecated || a.Largest != 0 || !a.Reasoning.Toggle || a.Tools != provider.Unknown {
		t.Fatalf("model-a facts are wrong: %+v", a)
	}
	if tiers, stated := StatedTiers(a); !stated || len(tiers) != 0 {
		t.Fatalf("model-a states an empty tier list: %v %v", tiers, stated)
	}
	if c := rows[2]; !c.Hidden || c.Largest != 0 {
		t.Fatalf("model-c facts are wrong: %+v", c)
	}
}

func TestCLIRows(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "models_cache.json"), []byte(listing), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte("model = \"model-b\"\n[other]\nmodel = \"model-z\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	rows := cliRows(home)
	if len(rows) != 3 {
		t.Fatalf("the cached listing gave %d rows", len(rows))
	}
	for _, row := range rows {
		if row.Extra[FromCLI] != true {
			t.Fatalf("%s is not marked as read from the Codex CLI", row.ID)
		}
		if row.Default != (row.ID == "model-b") {
			t.Fatalf("%s default is %v", row.ID, row.Default)
		}
	}
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte("model = 'model-d'\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	rows = cliRows(home)
	if last := rows[len(rows)-1]; last.ID != "model-d" || !last.Default {
		t.Fatalf("the pinned model is not added: %+v", last)
	}
}
