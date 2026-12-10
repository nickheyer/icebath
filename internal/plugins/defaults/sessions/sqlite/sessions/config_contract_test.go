package sessions

import (
	"encoding/json"
	"errors"
	"slices"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// A pin is the definitions byte for byte: a list of names keeps its order, its repeats and its case, an empty list is a pin of its own and
// a versioned document stays whole, while nil drops the pin (upstream test_tool_pin_is_stored_and_returned_whole)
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
			t.Fatalf("the pin %s reads %s, %v", pin, got, err)
		}
	}
	if err := st.PinTools(ctx, id, nil); err != nil {
		t.Fatal(err)
	}
	if got, err := st.PinnedTools(ctx, id); err != nil || got != nil {
		t.Fatalf("a dropped pin reads %s, %v", got, err)
	}
}

// A change merges model settings key by key and a nil value drops its key, and a change of an id the store does not have is not found,
// creates nothing and reads no setting (upstream test_model_config_patch_merge_and_delete)
func TestSessionsContractSettingsMergeKeyByKey(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	id := configSession(t, st, "", `{"a":1}`)
	if err := st.Update(ctx, id, sessions.Change{ModelConfig: map[string]any{"b": 2}}); err != nil {
		t.Fatal(err)
	}
	if a, b := settingOf(t, st, id, "a"), settingOf(t, st, id, "b"); a != "1" || b != "2" {
		t.Fatalf("after a merge the settings hold a %s and b %s", a, b)
	}
	if err := st.Update(ctx, id, sessions.Change{ModelConfig: map[string]any{"a": nil}}); err != nil {
		t.Fatal(err)
	}
	if a, b := settingOf(t, st, id, "a"), settingOf(t, st, id, "b"); a != "" || b != "2" {
		t.Fatalf("after a nil value the settings hold a %s and b %s", a, b)
	}
	if err := st.Update(ctx, "sessions-missing", sessions.Change{ModelConfig: map[string]any{"x": 1}}); !errors.Is(err, sessions.ErrNotFound) {
		t.Fatalf("a merge into an id the store does not have gave %v, want not found", err)
	}
	if _, err := st.Get(ctx, "sessions-missing"); !errors.Is(err, sessions.ErrNotFound) {
		t.Fatalf("the merge made the missing session: %v", err)
	}
	if got := settingOf(t, st, "sessions-missing", "x"); got != "" {
		t.Fatalf("the missing session reads the setting %s", got)
	}
}

// A switch with a provider on a session with no model settings keeps the chosen route as the only setting, and a later switch without a
// provider leaves that route as it is (upstream test_update_session_model_null_model_config_with_provider,
// test_update_session_model_without_provider_preserves_existing)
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
			t.Fatalf("the chosen route is unreadable: %v", err)
		}
		return got
	}
	if got := chosen(); got != route {
		t.Fatalf("the chosen route is %+v, want %+v", got, route)
	}
	if err := st.SetModel(ctx, id, sessions.Route{Model: "model-c"}); err != nil {
		t.Fatal(err)
	}
	got, err := st.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if got.GetModel() != "model-c" || got.GetProvider() != "vendor" || chosen() != route {
		t.Fatalf("a switch without a provider left %q, %q and the route %+v", got.GetModel(), got.GetProvider(), chosen())
	}
}

// Replacing the model settings whole never changes how a session came from its parent, because the relation holds it: a subagent session
// keeps its parent and its place in its parent's delete through any settings, and settings that name another session as a parent make it
// no subagent of that session, while a branch stays a branch with no settings (upstream
// test_replace_session_config_lineage_follows_the_written_markers, read through the relation that replaces upstream's markers)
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
			t.Fatalf("after the replace %s reads the relation %q from %q, want %q from %s", id, got.GetRelation(), got.GetParentId(), relation,
				parent)
		}
	}
	if got := settingOf(t, st, sub, "after"); got != "3" {
		t.Fatalf("the subagent session holds after %s, want the replaced settings", got)
	}
	targets(parent, parent, sub)
	targets(other, other)
}
