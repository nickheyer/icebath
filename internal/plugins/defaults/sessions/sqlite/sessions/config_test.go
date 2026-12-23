package sessions

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// keyNames is a test registrant supplying model settings keys for indexing.
type keyNames []string

func (keyNames) Stores() map[string]sessions.Store { return nil }

func (k keyNames) KeyedConfig() []string { return k }

// configSession creates a session on the default profile with the given model and raw model_config value.
func configSession(t *testing.T, st *store, model string, cell any) string {
	t.Helper()
	created, err := st.Create(t.Context(), &sessionsv1.Session{Profile: "default", Source: "app", Model: model})
	if err != nil {
		t.Fatal(err)
	}
	fencedExec(t, st, `UPDATE sessions SET model_config = ? WHERE id = ?`, cell, created.GetId())
	return created.GetId()
}

// settingOf returns the raw JSON stored under key in the session's model_config.
func settingOf(t *testing.T, st *store, id, key string) string {
	t.Helper()
	value, err := st.ConfigValue(t.Context(), id, key)
	if err != nil {
		t.Fatal(err)
	}
	return string(value)
}

// invalidParams reports whether err is a ReasonInvalidParams refusal.
func invalidParams(err error) bool {
	refusal, ok := fault.Refused(err)
	return ok && refusal.Reason == fault.ReasonInvalidParams
}

// Verify key index creation orders goalKey first, deduplicates keys, and skips empty registry entries.
func TestKeyIndexes(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	st.registry.Register(keyNames{"inbox", "in-box", goalKey, "", "drafts", "inbox"})
	if keys := st.indexedKeys(); !slices.Equal(keys, []string{"", goalKey, "drafts", "in-box", "inbox"}) {
		t.Fatalf("indexedKeys = %v", keys)
	}
	want := []string{keyIndex(goalKey), keyIndex("drafts"), keyIndex("inbox")}
	if got := keyIndexes(st.indexedKeys()...); !slices.Equal(got, want) {
		t.Errorf("keyIndexes = %q, want %q", got, want)
	}
	if keys := (&store{}).indexedKeys(); keys != nil {
		t.Errorf("nil registry indexedKeys = %v, want nil", keys)
	}
	if got := keyIndexes(); !slices.Equal(got, []string{keyIndex(goalKey)}) {
		t.Errorf("empty keyIndexes = %q", got)
	}
	statement := keyIndex("inbox")
	for _, part := range []string{"CREATE INDEX IF NOT EXISTS idx_sessions_key_inbox ON sessions(started_at DESC) WHERE ",
		`'$.inbox') IS NOT NULL AND COALESCE(end_reason, '') <> 'compression';`} {
		if !strings.Contains(statement, part) {
			t.Errorf("index statement %q missing %q", statement, part)
		}
	}
}

// Verify keys differing only in case share one index while Holding still distinguishes them.
func TestKeysDifferingInCaseAloneGetNoIndex(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	st.registry.Register(keyNames{"inbox", "Inbox", "_GOAL"})
	if got := keyedIndexes(st.indexedKeys()...); !slices.Equal(got, []string{goalKey, "Inbox"}) {
		t.Fatalf("keyedIndexes = %v", got)
	}
	held := map[string]string{"Inbox": configSession(t, st, "", `{"Inbox":1}`), "inbox": configSession(t, st, "", `{"inbox":1}`),
		"_GOAL": configSession(t, st, "", `{"_GOAL":1}`)}
	for key, want := range held {
		listed, err := st.Holding(ctx, &sessionsv1.Filter{Profile: "default", IncludeEmpty: true}, key)
		if err != nil {
			t.Fatalf("Holding(%s) failed: %v", key, err)
		}
		if len(listed) != 1 || listed[0].GetId() != want {
			t.Errorf("Holding(%s) = %v, want [%s]", key, listed, want)
		}
	}
}

// Verify Keyed and RecentKeyed ordering, filtering, and validation.
func TestKeyedListings(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	ids := map[string]string{}
	for _, c := range []struct {
		name, cell, extra string
		started           float64
	}{
		{"old", `{"inbox":{"n":1}}`, "", 100},
		{"hidden", `{"inbox":true}`, ", archived = 1, hidden = 1, source = 'subagent'", 200},
		{"compressed", `{"inbox":"copy"}`, ", ended_at = 301, end_reason = 'compression'", 300},
		{"other", `{"inbox":0}`, ", profile = 'work'", 400},
		{"null", `{"inbox":null}`, "", 500},
		{"corrupt", `{"inbox":`, "", 600},
		{"none", `{"keep":1}`, "", 700},
		{"new", `{"inbox":[]}`, "", 800},
	} {
		ids[c.name] = configSession(t, st, "", c.cell)
		fencedExec(t, st, `UPDATE sessions SET started_at = ?`+c.extra+` WHERE id = ?`, c.started, ids[c.name])
	}
	named := func(names ...string) []string {
		out := make([]string, len(names))
		for i, name := range names {
			out[i] = ids[name]
		}
		return out
	}
	for _, c := range []struct {
		label string
		list  func() ([]string, error)
		want  []string
	}{
		{"every profile", func() ([]string, error) { return st.Keyed(ctx, "", "inbox") }, named("new", "other", "compressed", "hidden", "old")},
		{"one profile", func() ([]string, error) { return st.Keyed(ctx, "default", "inbox") }, named("new", "compressed", "hidden", "old")},
		{"recent of every profile", func() ([]string, error) { return st.RecentKeyed(ctx, "", "inbox", 3) }, named("new", "other", "hidden")},
		{"recent of one profile", func() ([]string, error) { return st.RecentKeyed(ctx, "default", "inbox", 10) }, named("new", "hidden", "old")},
		{"unowned key", func() ([]string, error) { return st.Keyed(ctx, "", "drafts") }, nil},
		{"zero limit", func() ([]string, error) { return st.RecentKeyed(ctx, "", "inbox", 0) }, nil},
		{"negative limit", func() ([]string, error) { return st.RecentKeyed(ctx, "", "inbox", -1) }, nil},
	} {
		got, err := c.list()
		if err != nil {
			t.Fatalf("%s: %v", c.label, err)
		}
		if !slices.Equal(got, c.want) {
			t.Errorf("%s = %v, want %v", c.label, got, c.want)
		}
	}
	for _, key := range []string{"", "in-box", "inbox') IS NULL OR ('"} {
		if _, err := st.Keyed(ctx, "", key); !invalidParams(err) {
			t.Errorf("Keyed accepted invalid key %q: %v", key, err)
		}
		if _, err := st.RecentKeyed(ctx, "", key, 5); !invalidParams(err) {
			t.Errorf("RecentKeyed accepted invalid key %q: %v", key, err)
		}
	}
}

// Verify recentKeyed uses the partial index created by keyIndexes.
func TestRecentKeyedReadsAlongTheKeyIndex(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	for _, statement := range keyIndexes("inbox") {
		fencedExec(t, st, statement)
	}
	for i, cell := range []string{`{"inbox":1}`, `{"keep":1}`, `{"inbox":2}`} {
		id := configSession(t, st, "", cell)
		fencedExec(t, st, `UPDATE sessions SET started_at = ? WHERE id = ?`, float64(100*(i+1)), id)
	}
	for _, profiled := range []bool{false, true} {
		args := []any{10}
		want, err := st.RecentKeyed(ctx, "", "inbox", 10)
		if profiled {
			args = []any{"default", 10}
			want, err = st.RecentKeyed(ctx, "default", "inbox", 10)
		}
		if err != nil {
			t.Fatal(err)
		}
		if len(want) != 2 {
			t.Fatalf("RecentKeyed = %v", want)
		}
		query := strings.Replace(recentKeyed("inbox", profiled), "FROM sessions", "FROM sessions INDEXED BY "+keyIndexName("inbox"), 1)
		rows, err := readDB(t, st).QueryContext(ctx, query, args...)
		if err != nil {
			t.Fatalf("indexed query failed: %v", err)
		}
		got, err := collect(rows)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(got, want) {
			t.Errorf("indexed query = %v, RecentKeyed = %v", got, want)
		}
	}
}

// Verify the store creates key indexes on open and Holding uses them while preserving rescued index parity.
func TestStoreMakesAndReadsAlongTheKeyIndexes(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	st.registry.Register(keyNames{"inbox"})
	live := configSession(t, st, "", `{"_goal":1,"inbox":1}`)
	ended := configSession(t, st, "", `{"_goal":2,"inbox":2}`)
	configSession(t, st, "", `{"keep":1}`)
	fencedExec(t, st, `UPDATE sessions SET ended_at = started_at, end_reason = 'compression' WHERE id = ?`, ended)
	indexes := firstColumn(t, readDB(t, st), `SELECT name FROM sqlite_master WHERE type = 'index' AND tbl_name = 'sessions' ORDER BY name`)
	if !slices.Contains(indexes, keyIndexName(goalKey)) || !slices.Contains(indexes, keyIndexName("inbox")) {
		t.Fatalf("session indexes = %v", indexes)
	}
	if slices.Contains(indexes, "idx_sessions_goal") {
		t.Errorf("unexpected second goal index in %v", indexes)
	}
	ids := func(list []*sessionsv1.Session) []string {
		out := make([]string, 0, len(list))
		for _, session := range list {
			out = append(out, session.GetId())
		}
		slices.Sort(out)
		return out
	}
	both := []string{live, ended}
	slices.Sort(both)
	for _, key := range []string{goalKey, "inbox"} {
		listed, err := st.Holding(ctx, &sessionsv1.Filter{Profile: "default", IncludeEmpty: true}, key)
		if err != nil {
			t.Fatalf("Holding(%s) failed: %v", key, err)
		}
		if got := ids(listed); !slices.Equal(got, []string{live}) {
			t.Errorf("Holding(%s) = %v, want [%s]", key, got, live)
		}
		named, err := st.Holding(ctx, &sessionsv1.Filter{Ids: both, IncludeEmpty: true}, key)
		if err != nil {
			t.Fatal(err)
		}
		if got := ids(named); !slices.Equal(got, both) {
			t.Errorf("Holding(ids, %s) = %v, want %v", key, got, both)
		}
	}
	source := filepath.Join(t.TempDir(), "source.db")
	if err := declaredDB(t, "file:"+source).Close(); err != nil {
		t.Fatal(err)
	}
	output := filepath.Join(t.TempDir(), "rescued.db")
	if _, _, err := (&store{registry: st.registry}).copyCanonical(ctx, source, output, 1000, false, quiet); err != nil {
		t.Fatal(err)
	}
	rescued := openDB(t, "file:"+output)
	if reasons, err := layoutDrift(ctx, rescued, st.indexedKeys()...); err != nil || len(reasons) != 0 {
		t.Errorf("rescued copy layout drift: %v, %v", reasons, err)
	}
	reasons, err := layoutDrift(ctx, rescued)
	if err != nil || !slices.ContainsFunc(reasons, func(reason string) bool { return strings.Contains(reason, keyIndexName("inbox")) }) {
		t.Errorf("layoutDrift without store keys = %v, %v", reasons, err)
	}
}

// Verify UpdateAtTip writes to the continuation chain tip, deletes on nil, propagates errors, and ignores missing IDs.
func TestUpdateAtTipWritesTheConversationTip(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, parent, _, _ := compressionStore(t, `{"keep":1,"inbox":{"n":1}}`, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "hello"})
	child, err := st.Continue(ctx, parent, compressionRevision(t, st, parent), &sessionsv1.Session{}, []*sessionsv1.Message{compressionSummary("so far")})
	if err != nil {
		t.Fatal(err)
	}
	bump := func(current json.RawMessage) (any, error) {
		var held struct {
			N int `json:"n"`
		}
		if err := json.Unmarshal(current, &held); err != nil {
			return nil, err
		}
		return map[string]int{"n": held.N + 1}, nil
	}
	tip, err := st.UpdateAtTip(ctx, parent, "inbox", bump)
	if err != nil || tip != child.GetId() {
		t.Fatalf("UpdateAtTip = %q, %v, want %s", tip, err, child.GetId())
	}
	if got := settingOf(t, st, child.GetId(), "inbox"); got != `{"n":2}` {
		t.Errorf("tip value = %s, want {\"n\":2}", got)
	}
	if got := settingOf(t, st, parent, "inbox"); got != `{"n":1}` {
		t.Errorf("compressed parent value = %s, want {\"n\":1}", got)
	}
	if got := settingOf(t, st, child.GetId(), "keep"); got != "1" {
		t.Errorf("sibling key value = %s, want 1", got)
	}
	stop := errors.New("edit failed")
	if _, err := st.UpdateAtTip(ctx, child.GetId(), "inbox", func(json.RawMessage) (any, error) { return nil, stop }); !errors.Is(err, stop) {
		t.Errorf("edit error = %v, want %v", err, stop)
	}
	if got := settingOf(t, st, child.GetId(), "inbox"); got != `{"n":2}` {
		t.Errorf("failed edit modified value to %s", got)
	}
	var seen []string
	if _, err := st.UpdateAtTip(ctx, parent, "drafts", func(current json.RawMessage) (any, error) {
		seen = append(seen, string(current))
		return current, nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(seen) == 0 || seen[len(seen)-1] != "" || settingOf(t, st, child.GetId(), "drafts") != "" {
		t.Errorf("unset key saw %q and stored %q", seen, settingOf(t, st, child.GetId(), "drafts"))
	}
	if tip, err := st.UpdateAtTip(ctx, parent, "inbox", func(json.RawMessage) (any, error) { return nil, nil }); err != nil || tip != child.GetId() {
		t.Fatalf("delete wrote %q, %v", tip, err)
	}
	if got := settingOf(t, st, child.GetId(), "inbox"); got != "" {
		t.Errorf("deleted key left %s", got)
	}
	if tip, err := st.UpdateAtTip(ctx, "missing", "inbox", bump); err != nil || tip != "" {
		t.Errorf("missing session returned %q, %v", tip, err)
	}
	if _, err := st.Get(ctx, "missing"); !errors.Is(err, sessions.ErrNotFound) {
		t.Errorf("update created missing session: %v", err)
	}
	if tip, err := st.UpdateAtTip(ctx, "", "inbox", bump); err != nil || tip != "" {
		t.Errorf("empty id returned %q, %v", tip, err)
	}
}

// Verify UpdateAtTip replaces non-object or malformed model_config values cleanly.
func TestUpdateAtTipStartsOverFromUnreadableSettings(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	for _, cell := range []any{nil, "", "   ", "{not json", `{"model": "x"`, "[1, 2]", "null"} {
		id := configSession(t, st, "", cell)
		var read json.RawMessage
		if _, err := st.UpdateAtTip(ctx, id, "inbox", func(current json.RawMessage) (any, error) {
			read = current
			return map[string]bool{"seen": true}, nil
		}); err != nil {
			t.Fatalf("%v: %v", cell, err)
		}
		if read != nil {
			t.Errorf("cell %v saw %s", cell, read)
		}
		if got := fencedText(t, st, `SELECT model_config FROM sessions WHERE id = ?`, id); got != `{"inbox":{"seen":true}}` {
			t.Errorf("cell %v became %s", cell, got)
		}
	}
}

// Verify PatchAtTip writes each key to the tip and ignores empty patches or missing IDs.
func TestPatchAtTip(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, parent, _, _ := compressionStore(t, `{"keep":1,"gone":true}`, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "hello"})
	child, err := st.Continue(ctx, parent, compressionRevision(t, st, parent), &sessionsv1.Session{}, []*sessionsv1.Message{compressionSummary("so far")})
	if err != nil {
		t.Fatal(err)
	}
	tip, err := st.PatchAtTip(ctx, parent, map[string]any{"added": map[string]int{"n": 1}, "gone": nil, "raw": json.RawMessage(`[1,2]`)})
	if err != nil || tip != child.GetId() {
		t.Fatalf("PatchAtTip = %q, %v", tip, err)
	}
	for key, want := range map[string]string{"added": `{"n":1}`, "gone": "", "raw": "[1,2]", "keep": "1"} {
		if got := settingOf(t, st, child.GetId(), key); got != want {
			t.Errorf("tip[%s] = %s, want %s", key, got, want)
		}
	}
	if got := settingOf(t, st, parent, "gone"); got != "true" {
		t.Errorf("compressed parent gone = %s, want true", got)
	}
	before := fencedText(t, st, `SELECT model_config FROM sessions WHERE id = ?`, child.GetId())
	for _, c := range []struct {
		id    string
		patch map[string]any
	}{{parent, nil}, {parent, map[string]any{}}, {"", map[string]any{"x": 1}}, {"missing", map[string]any{"x": 1}}} {
		if tip, err := st.PatchAtTip(ctx, c.id, c.patch); err != nil || tip != c.id {
			t.Errorf("PatchAtTip(%q, %v) gave %q, %v", c.id, c.patch, tip, err)
		}
	}
	if after := fencedText(t, st, `SELECT model_config FROM sessions WHERE id = ?`, child.GetId()); after != before {
		t.Errorf("noop patch modified tip from %s to %s", before, after)
	}
	if _, err := st.Get(ctx, "missing"); !errors.Is(err, sessions.ErrNotFound) {
		t.Errorf("patch created missing session: %v", err)
	}
}

// Verify ConfigValue returns raw JSON for set keys and empty for unset, null, corrupt, or missing values.
func TestConfigValue(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	for _, c := range []struct {
		cell any
		want string
	}{
		{"{not json", ""}, {`{"model": "x"`, ""}, {nil, ""}, {"", ""}, {"   ", ""}, {"[1, 2]", ""}, {"null", ""}, {`{"model": null}`, ""},
		{`{"model": "x"}`, `"x"`}, {`{"model": {"deep": [1, 2]}}`, `{"deep": [1, 2]}`},
	} {
		id := configSession(t, st, "", c.cell)
		if got := settingOf(t, st, id, "model"); got != c.want {
			t.Errorf("ConfigValue(%v) = %q, want %q", c.cell, got, c.want)
		}
	}
	if got := settingOf(t, st, "missing", "model"); got != "" {
		t.Errorf("missing session ConfigValue = %q", got)
	}
}

// Verify ReplaceConfig replaces model_config, preserves or updates model, and clears empty configs.
func TestReplaceConfig(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	id := configSession(t, st, "model-a", `{"old":1,"gone":true}`)
	if err := st.ReplaceConfig(ctx, id, map[string]any{"fresh": "yes"}, ""); err != nil {
		t.Fatal(err)
	}
	got, err := st.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if got.GetModel() != "model-a" || got.GetModelConfig() != `{"fresh":"yes"}` {
		t.Errorf("replace without model got %q and %s", got.GetModel(), got.GetModelConfig())
	}
	if err := st.ReplaceConfig(ctx, id, map[string]any{"cwd": "/b"}, "vendor/model-b"); err != nil {
		t.Fatal(err)
	}
	if got, err = st.Get(ctx, id); err != nil {
		t.Fatal(err)
	}
	if got.GetModel() != "vendor/model-b" || got.GetModelConfig() != `{"cwd":"/b"}` {
		t.Errorf("replace with model got %q and %s", got.GetModel(), got.GetModelConfig())
	}
	if err := st.ReplaceConfig(ctx, id, map[string]any{}, ""); err != nil {
		t.Fatal(err)
	}
	if cell := fencedText(t, st, `SELECT COALESCE(model_config, 'NULL') FROM sessions WHERE id = ?`, id); cell != "NULL" {
		t.Errorf("empty replace left %s", cell)
	}
	if err := st.ReplaceConfig(ctx, id, map[string]any{"bad": make(chan int)}, ""); !invalidParams(err) {
		t.Errorf("non-JSON config accepted: %v", err)
	}
	if err := st.ReplaceConfig(ctx, "missing", map[string]any{"x": 1}, "model-a"); !errors.Is(err, sessions.ErrNotFound) {
		t.Errorf("replace on missing session = %v", err)
	}
	if _, err := st.Get(ctx, "missing"); !errors.Is(err, sessions.ErrNotFound) {
		t.Errorf("replace created missing session: %v", err)
	}
}

// Verify SetLock and SetModel update model, provider, base URL, chosen route, and lock cleanup.
func TestSetModelAndLock(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	id := configSession(t, st, "model-a", `{"keep":1}`)
	if err := st.SetLock(ctx, id, sessions.RuntimeLock{Model: "model-b", Provider: "vendor", Source: "picker", Confirmed: true}); err != nil {
		t.Fatal(err)
	}
	var lock sessions.RuntimeLock
	if err := json.Unmarshal([]byte(settingOf(t, st, id, sessions.ModelLockKey)), &lock); err != nil {
		t.Fatal(err)
	}
	if lock.Model != "model-b" || lock.Provider != "vendor" || lock.Source != "picker" || !lock.Confirmed || lock.Updated <= 0 || lock.Options == nil {
		t.Errorf("stored lock = %+v", lock)
	}
	if model := fencedText(t, st, `SELECT model FROM sessions WHERE id = ?`, id); model != "model-b" {
		t.Errorf("lock with model left %q", model)
	}
	if err := st.SetLock(ctx, id, sessions.RuntimeLock{Provider: "vendor"}); err != nil {
		t.Fatal(err)
	}
	if model := fencedText(t, st, `SELECT model FROM sessions WHERE id = ?`, id); model != "model-b" {
		t.Errorf("lock without model changed model to %q", model)
	}

	route := sessions.Route{Model: "model-c", Provider: "custom", BaseURL: "https://model.example.test/v1", Mode: "chat_completions"}
	if err := st.SetModel(ctx, id, route); err != nil {
		t.Fatal(err)
	}
	got, err := st.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if got.GetModel() != "model-c" || got.GetProvider() != "custom" || got.GetBaseUrl() != route.BaseURL {
		t.Errorf("switch got %q, %q, %q", got.GetModel(), got.GetProvider(), got.GetBaseUrl())
	}
	var chosen sessions.Route
	if err := json.Unmarshal([]byte(settingOf(t, st, id, sessions.ChosenRouteKey)), &chosen); err != nil || chosen != route {
		t.Errorf("chosen route = %+v, %v, want %+v", chosen, err, route)
	}
	if held := settingOf(t, st, id, sessions.ModelLockKey); held != "" || settingOf(t, st, id, "keep") != "1" {
		t.Errorf("after switch lock = %s, config = %s", held, got.GetModelConfig())
	}

	// Switching to a provider without a base URL clears any prior base URL.
	if err := st.SetModel(ctx, id, sessions.Route{Model: "model-d", Provider: "other"}); err != nil {
		t.Fatal(err)
	}
	if got, err = st.Get(ctx, id); err != nil {
		t.Fatal(err)
	}
	if got.GetProvider() != "other" || got.GetBaseUrl() != "" {
		t.Errorf("switch without base URL left %q, %q", got.GetProvider(), got.GetBaseUrl())
	}
	if err := json.Unmarshal([]byte(settingOf(t, st, id, sessions.ChosenRouteKey)), &chosen); err != nil ||
		chosen != (sessions.Route{Model: "model-d", Provider: "other"}) {
		t.Errorf("chosen route = %+v, %v", chosen, err)
	}

	// Without a provider, the existing route stays while the lock is still cleared.
	if err := st.SetLock(ctx, id, sessions.RuntimeLock{Model: "model-e"}); err != nil {
		t.Fatal(err)
	}
	if err := st.SetModel(ctx, id, sessions.Route{Model: "model-f", BaseURL: "https://ignored.example.test"}); err != nil {
		t.Fatal(err)
	}
	if got, err = st.Get(ctx, id); err != nil {
		t.Fatal(err)
	}
	if got.GetModel() != "model-f" || got.GetProvider() != "other" || got.GetBaseUrl() != "" {
		t.Errorf("switch without provider left %q, %q, %q", got.GetModel(), got.GetProvider(), got.GetBaseUrl())
	}
	if err := json.Unmarshal([]byte(settingOf(t, st, id, sessions.ChosenRouteKey)), &chosen); err != nil || chosen.Model != "model-d" {
		t.Errorf("switch without provider changed chosen route to %+v, %v", chosen, err)
	}
	if held := settingOf(t, st, id, sessions.ModelLockKey); held != "" {
		t.Errorf("switch without provider kept lock %s", held)
	}
	if err := st.SetModel(ctx, id, sessions.Route{}); err != nil {
		t.Fatal(err)
	}
	if model := fencedText(t, st, `SELECT model FROM sessions WHERE id = ?`, id); model != "" {
		t.Errorf("empty model switch left %q", model)
	}
	if err := st.SetModel(ctx, "missing", route); !errors.Is(err, sessions.ErrNotFound) {
		t.Errorf("SetModel(missing) = %v", err)
	}
	if err := st.SetLock(ctx, "missing", lock); !errors.Is(err, sessions.ErrNotFound) {
		t.Errorf("SetLock(missing) = %v", err)
	}
}

// Verify model switches flush queued usage deltas first so prior models are not restored.
func TestModelSwitchesLandAfterTheUsageQueuedBeforeThem(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st := usageStore(t)
	before := sessions.BillingRoute{Model: "model-x", HasModel: true, Provider: "provider-x", BaseURL: "https://x.example"}
	parkUsage(t, st)
	for _, c := range []struct {
		name            string
		switched        func(id string) error
		model, provider string
		base            string
	}{
		{"model switch", func(id string) error {
			return st.SetModel(ctx, id, sessions.Route{Model: "model-c", Provider: "provider-c", BaseURL: "https://c.example"})
		}, "model-c", "provider-c", "https://c.example"},
		{"config replacement", func(id string) error {
			return st.ReplaceConfig(ctx, id, map[string]any{"keep": 1}, "model-r")
		}, "model-r", "provider-x", "https://x.example"},
		{"runtime lock", func(id string) error {
			return st.SetLock(ctx, id, sessions.RuntimeLock{Model: "model-l", Provider: "vendor"})
		}, "model-l", "provider-x", "https://x.example"},
	} {
		id := configSession(t, st, "model-a", nil)
		queue(t, st, id, usageCall(before, 3, 1, 1, 0))
		if err := c.switched(id); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		// Any un-flushed delta still queued here would overwrite the switched model as the first accounted call.
		flushed(t, st)
		got, err := st.Get(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if got.GetModel() != c.model || got.GetProvider() != c.provider || got.GetBaseUrl() != c.base || got.GetUsage().GetApiCalls() != 1 {
			t.Errorf("after %s: got %q, %q, %q, %d calls", c.name, got.GetModel(), got.GetProvider(), got.GetBaseUrl(),
				got.GetUsage().GetApiCalls())
		}
	}
}

// Verify PinTools deduplicates pinned definitions by hash and cleans up unreferenced rows.
func TestPinTools(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	first, second := configSession(t, st, "", nil), configSession(t, st, "", nil)
	tools := json.RawMessage(`[ {"name": "read",  "parameters": {}} ]`)
	for _, id := range []string{first, second} {
		if err := st.PinTools(ctx, id, tools); err != nil {
			t.Fatal(err)
		}
		if pinned, err := st.PinnedTools(ctx, id); err != nil || string(pinned) != string(tools) {
			t.Errorf("PinnedTools(%s) = %s, %v", id, pinned, err)
		}
	}
	hash := fencedText(t, st, `SELECT tools_hash FROM sessions WHERE id = ?`, first)
	if hash == "" || fencedText(t, st, `SELECT tools_hash FROM sessions WHERE id = ?`, second) != hash {
		t.Fatal("expected shared tools_hash across both sessions")
	}
	count := func() string {
		return fencedText(t, st, `SELECT COUNT(*) FROM system_prompts WHERE hash = ?`, hash)
	}
	if err := st.PinTools(ctx, first, nil); err != nil {
		t.Fatal(err)
	}
	if pinned, err := st.PinnedTools(ctx, first); err != nil || pinned != nil {
		t.Errorf("cleared pin returned %s, %v", pinned, err)
	}
	if count() != "1" {
		t.Error("tool definitions removed while still referenced by another session")
	}
	if err := st.PinTools(ctx, second, json.RawMessage{}); err != nil {
		t.Fatal(err)
	}
	if count() != "0" {
		t.Error("unreferenced tool definitions were not deleted")
	}
	if err := st.PinTools(ctx, first, json.RawMessage(`[{"name":`)); !invalidParams(err) {
		t.Errorf("invalid JSON was pinned: %v", err)
	}
	if err := st.PinTools(ctx, "missing", tools); !errors.Is(err, sessions.ErrNotFound) {
		t.Errorf("PinTools(missing) = %v", err)
	}
	if _, err := st.PinnedTools(ctx, "missing"); !errors.Is(err, sessions.ErrNotFound) {
		t.Errorf("PinnedTools(missing) = %v", err)
	}
}

// Verify SetDirectory increments git_metadata_generation, preserves or clears git metadata, and ignores empty or missing inputs.
func TestSetDirectory(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	id := configSession(t, st, "", nil)
	facts := func() [3]string {
		got, err := st.Get(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return [3]string{got.GetDirectory(), got.GetGitBranch(), got.GetGitRoot()}
	}
	var last int64
	for _, c := range []struct {
		dir, branch, root string
		replace           bool
		want              [3]string
	}{
		{"/w", "main", "/w", false, [3]string{"/w", "main", "/w"}},
		{"/w", "", "", false, [3]string{"/w", "main", "/w"}},
		{"/w", " dev ", "", false, [3]string{"/w", "dev", "/w"}},
		{"/elsewhere", "", "", false, [3]string{"/elsewhere", "", ""}},
		{"/w", "main", "/w", false, [3]string{"/w", "main", "/w"}},
		{"/w", "", "", true, [3]string{"/w", "", ""}},
		{"/w", "main", "/w", false, [3]string{"/w", "main", "/w"}},
		{"/w", "dev", "", true, [3]string{"/w", "dev", ""}},
		{"/v", "b", "/v", true, [3]string{"/v", "b", "/v"}},
		{"/u", "", "", true, [3]string{"/u", "", ""}},
	} {
		generation, err := st.SetDirectory(ctx, id, c.dir, c.branch, c.root, c.replace)
		if err != nil {
			t.Fatal(err)
		}
		if generation <= last {
			t.Errorf("SetDirectory(%q, %q, %q, %v) returned generation %d after %d", c.dir, c.branch, c.root, c.replace, generation, last)
		}
		last = generation
		if got := facts(); got != c.want {
			t.Errorf("SetDirectory(%q, %q, %q, %v) = %q, want %q", c.dir, c.branch, c.root, c.replace, got, c.want)
		}
	}
	for _, c := range [][2]string{{"missing", "/w"}, {"", "/w"}, {id, ""}} {
		if generation, err := st.SetDirectory(ctx, c[0], c[1], "main", "/w", true); err != nil || generation != 0 {
			t.Errorf("SetDirectory(%q, %q) returned %d, %v", c[0], c[1], generation, err)
		}
	}
	if _, err := st.Get(ctx, "missing"); !errors.Is(err, sessions.ErrNotFound) {
		t.Errorf("SetDirectory created missing session: %v", err)
	}
	if got := facts(); got != [3]string{"/u", "", ""} {
		t.Errorf("rejected call modified session to %q", got)
	}
}

// Verify PublishGit writes only when directory and generation match the current session state.
func TestPublishGit(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	id := configSession(t, st, "", nil)
	older, err := st.SetDirectory(ctx, id, "/w", "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	current, err := st.SetDirectory(ctx, id, "/w", "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	branch := func() string { return fencedText(t, st, `SELECT git_branch FROM sessions WHERE id = ?`, id) }
	if wrote, err := st.PublishGit(ctx, id, "/w", older, "stale", ""); err != nil || wrote || branch() != "" {
		t.Errorf("superseded generation wrote %v, %v, branch = %q", wrote, err, branch())
	}
	if wrote, err := st.PublishGit(ctx, id, "/elsewhere", current, "stale", ""); err != nil || wrote || branch() != "" {
		t.Errorf("mismatched directory wrote %v, %v, branch = %q", wrote, err, branch())
	}
	if wrote, err := st.PublishGit(ctx, id, "/w", current, "fresh", " /w "); err != nil || !wrote {
		t.Fatalf("current generation write = %v, %v", wrote, err)
	}
	if branch() != "fresh" || fencedText(t, st, `SELECT git_repo_root FROM sessions WHERE id = ?`, id) != "/w" {
		t.Errorf("current generation left branch = %q", branch())
	}
	if wrote, err := st.PublishGit(ctx, id, "/w", current, "", "/other"); err != nil || !wrote || branch() != "fresh" {
		t.Errorf("root-only probe wrote %v, %v, branch = %q", wrote, err, branch())
	}
	for _, c := range []struct {
		id, dir    string
		generation int64
		branch     string
	}{{id, "/w", current, " "}, {id, "/w", 0, "b"}, {id, "/w", -1, "b"}, {"", "/w", current, "b"}, {id, "", current, "b"}, {"missing", "/w", 1, "b"}} {
		if wrote, err := st.PublishGit(ctx, c.id, c.dir, c.generation, c.branch, ""); err != nil || wrote {
			t.Errorf("PublishGit(%q, %q, %d, %q) wrote %v, %v", c.id, c.dir, c.generation, c.branch, wrote, err)
		}
	}
	if branch() != "fresh" {
		t.Errorf("rejected probe changed branch to %q", branch())
	}
}
