package sessions

import (
	"encoding/json"
	"errors"
	"slices"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Verify pinned tool definitions preserve exact bytes, order, duplicates, and case, while nil clears the pin.
func TestSessionsContractToolPinsKeepTheirBytes(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	id := configSession(t, st, "", nil)
	for _, pin := range []string{`["terminal","read_file","terminal","Read_File"]`, `[]`,
		`{"version": "v1", "tools": [{"type": "function", "function": {"name": "terminal"}}]}`} {
		if err := st.PinTools(ctx, id, json.RawMessage(pin)); err != nil {
			t.Fatal(err)
		}
		if got, err := st.PinnedTools(ctx, id); err != nil || string(got) != pin {
			t.Fatalf("pin %s read back as %s, %v", pin, got, err)
		}
	}
	if err := st.PinTools(ctx, id, nil); err != nil {
		t.Fatal(err)
	}
	if got, err := st.PinnedTools(ctx, id); err != nil || got != nil {
		t.Fatalf("cleared pin returned %s, %v", got, err)
	}
}

// Verify Update merges model_config keys, deletes nil keys, and rejects unknown IDs with ErrNotFound.
func TestSessionsContractSettingsMergeKeyByKey(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	id := configSession(t, st, "", `{"a":1}`)
	if err := st.Update(ctx, id, sessions.Change{ModelConfig: map[string]any{"b": 2}}); err != nil {
		t.Fatal(err)
	}
	if a, b := settingOf(t, st, id, "a"), settingOf(t, st, id, "b"); a != "1" || b != "2" {
		t.Fatalf("merged settings: a=%s b=%s", a, b)
	}
	if err := st.Update(ctx, id, sessions.Change{ModelConfig: map[string]any{"a": nil}}); err != nil {
		t.Fatal(err)
	}
	if a, b := settingOf(t, st, id, "a"), settingOf(t, st, id, "b"); a != "" || b != "2" {
		t.Fatalf("after deleting a: a=%s b=%s", a, b)
	}
	if err := st.Update(ctx, "sessions-missing", sessions.Change{ModelConfig: map[string]any{"x": 1}}); !errors.Is(err, sessions.ErrNotFound) {
		t.Fatalf("update missing ID = %v, want ErrNotFound", err)
	}
	if _, err := st.Get(ctx, "sessions-missing"); !errors.Is(err, sessions.ErrNotFound) {
		t.Fatalf("update created missing session: %v", err)
	}
	if got := settingOf(t, st, "sessions-missing", "x"); got != "" {
		t.Fatalf("missing session returned setting %s", got)
	}
}

// Verify SetModel with a provider stores the chosen route and a subsequent switch without a provider preserves it.
func TestSessionsContractASwitchOnBareSettingsKeepsTheRoute(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	id := configSession(t, st, "model-a", nil)
	route := sessions.Route{Model: "model-b", Provider: "vendor"}
	if err := st.SetModel(ctx, id, route); err != nil {
		t.Fatal(err)
	}
	chosen := func() sessions.Route {
		t.Helper()
		var got sessions.Route
		if err := json.Unmarshal([]byte(settingOf(t, st, id, sessions.ChosenRouteKey)), &got); err != nil {
			t.Fatalf("failed to unmarshal chosen route: %v", err)
		}
		return got
	}
	if got := chosen(); got != route {
		t.Fatalf("chosen route = %+v, want %+v", got, route)
	}
	if err := st.SetModel(ctx, id, sessions.Route{Model: "model-c"}); err != nil {
		t.Fatal(err)
	}
	got, err := st.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if got.GetModel() != "model-c" || got.GetProvider() != "vendor" || chosen() != route {
		t.Fatalf("switch without provider left %q, %q, route %+v", got.GetModel(), got.GetProvider(), chosen())
	}
}

// Verify ReplaceConfig preserves parent and relation lineage regardless of model_config contents.
func TestSessionsContractReplacingSettingsKeepsTheRelation(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	parent := storedSession(t, st, &sessionsv1.Session{})
	sub := storedSession(t, st, &sessionsv1.Session{ParentId: parent, Relation: sessions.RelationSubagent, Source: sessions.SourceSubagent,
		ModelConfig: `{"seed":1}`})
	branch := storedSession(t, st, &sessionsv1.Session{ParentId: parent, Relation: sessions.RelationBranch})
	other := storedSession(t, st, &sessionsv1.Session{})
	targets := func(id string, want ...string) {
		t.Helper()
		if got, err := st.Targets(ctx, id); err != nil || !slices.Equal(got, want) {
			t.Fatalf("Targets(%s) = %v, %v, want %v", id, got, err, want)
		}
	}
	targets(parent, parent, sub)
	for _, c := range []struct {
		id     string
		config map[string]any
		model  string
	}{{sub, map[string]any{"after": 2}, "model-b"}, {branch, map[string]any{}, ""}, {sub, map[string]any{"_delegate_from": other, "after": 3}, ""}} {
		if err := st.ReplaceConfig(ctx, c.id, c.config, c.model); err != nil {
			t.Fatal(err)
		}
	}
	for id, relation := range map[string]string{sub: sessions.RelationSubagent, branch: sessions.RelationBranch} {
		got, err := st.Get(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if got.GetRelation() != relation || got.GetParentId() != parent {
			t.Fatalf("after replace %s has relation %q from %q, want %q from %s", id, got.GetRelation(), got.GetParentId(), relation,
				parent)
		}
	}
	if got := settingOf(t, st, sub, "after"); got != "3" {
		t.Fatalf("subagent after=%s, want 3", got)
	}
	targets(parent, parent, sub)
	targets(other, other)
}
