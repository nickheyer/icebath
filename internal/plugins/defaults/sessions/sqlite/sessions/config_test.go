package sessions

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// keyNames is a registrant that keeps no store and names model settings keys for the store to keep an index of
type keyNames []string

func (keyNames) Stores() map[string]sessions.Store { return nil }

func (k keyNames) KeyedConfig() []string { return k }

// configSession makes a session on the default profile with the model and the model settings cell, which is stored as given, NULL for
// nil, and returns its id
func configSession(t *testing.T, st *store, model string, cell any) string {
	t.Helper()
	created, err := st.Create(t.Context(), &sessionsv1.Session{Profile: "default", Source: "app", Model: model})
	if err != nil {
		t.Fatal(err)
	}
	fencedExec(t, st, `UPDATE sessions SET model_config = ? WHERE id = ?`, cell, created.GetId())
	return created.GetId()
}

// settingOf returns the JSON the key holds in the session model settings as ConfigValue reads it, and fails the test when the read fails
func settingOf(t *testing.T, st *store, id, key string) string {
	t.Helper()
	value, err := st.ConfigValue(t.Context(), id, key)
	if err != nil {
		t.Fatal(err)
	}
	return string(value)
}

// invalidParams reports whether the error is a refusal of the request's shape
func invalidParams(err error) bool {
	refusal, ok := fault.Refused(err)
	return ok && refusal.Reason == fault.ReasonInvalidParams
}

// The goal's index comes first, then one index for each key a registrant names that a JSON path can hold, each once, and a store made
// without a registry names no key beside the goal
func TestKeyIndexes(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	st.registry.Register(keyNames{"inbox", "in-box", goalKey, "", "drafts", "inbox"})
	if keys := st.indexedKeys(); !slices.Equal(keys, []string{"", goalKey, "drafts", "in-box", "inbox"}) {
		t.Fatalf("the store reads the keys %v", keys)
	}
	want := []string{keyIndex(goalKey), keyIndex("drafts"), keyIndex("inbox")}
	if got := keyIndexes(st.indexedKeys()...); !slices.Equal(got, want) {
		t.Errorf("the key indexes are %q, want %q", got, want)
	}
	if keys := (&store{}).indexedKeys(); keys != nil {
		t.Errorf("a store without a registry names %v", keys)
	}
	if got := keyIndexes(); !slices.Equal(got, []string{keyIndex(goalKey)}) {
		t.Errorf("with no key named the store makes %q", got)
	}
	statement := keyIndex("inbox")
	for _, part := range []string{"CREATE INDEX IF NOT EXISTS idx_sessions_key_inbox ON sessions(started_at DESC) WHERE ",
		`'$.inbox') IS NOT NULL AND COALESCE(end_reason, '') <> 'compression';`} {
		if !strings.Contains(statement, part) {
			t.Errorf("the index statement %q lacks %q", statement, part)
		}
	}
}

// A key that differs in letter case alone from the goal key or from a key sorted before it gets no index of its own, because SQLite reads
// index names without regard to case, and Holding reads such a key without an index and finds the sessions that hold it
func TestKeysDifferingInCaseAloneGetNoIndex(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	st.registry.Register(keyNames{"inbox", "Inbox", "_GOAL"})
	if got := keyedIndexes(st.indexedKeys()...); !slices.Equal(got, []string{goalKey, "Inbox"}) {
		t.Fatalf("the store keeps an index of the keys %v", got)
	}
	held := map[string]string{"Inbox": configSession(t, st, "", `{"Inbox":1}`), "inbox": configSession(t, st, "", `{"inbox":1}`),
		"_GOAL": configSession(t, st, "", `{"_GOAL":1}`)}
	for key, want := range held {
		listed, err := st.Holding(ctx, &sessionsv1.Filter{Profile: "default", IncludeEmpty: true}, key)
		if err != nil {
			t.Fatalf("Holding can't read %s: %v", key, err)
		}
		if len(listed) != 1 || listed[0].GetId() != want {
			t.Errorf("Holding lists %v for %s, want %s alone", listed, key, want)
		}
	}
}

// Keyed lists every session that holds a value under the key, newest started first, archived, hidden, subagent and compressed sessions
// included, and RecentKeyed the newest live ones up to the limit; a key holding null and a cell that is not JSON hold nothing
// (upstream session_ids_with_model_config_key and recent_model_config_key_ids)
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
		{"a key nobody holds", func() ([]string, error) { return st.Keyed(ctx, "", "drafts") }, nil},
		{"a limit of 0", func() ([]string, error) { return st.RecentKeyed(ctx, "", "inbox", 0) }, nil},
		{"a limit below 0", func() ([]string, error) { return st.RecentKeyed(ctx, "", "inbox", -1) }, nil},
	} {
		got, err := c.list()
		if err != nil {
			t.Fatalf("%s: %v", c.label, err)
		}
		if !slices.Equal(got, c.want) {
			t.Errorf("%s lists %v, want %v", c.label, got, c.want)
		}
	}
	for _, key := range []string{"", "in-box", "inbox') IS NULL OR ('"} {
		if _, err := st.Keyed(ctx, "", key); !invalidParams(err) {
			t.Errorf("Keyed takes the key %q: %v", key, err)
		}
		if _, err := st.RecentKeyed(ctx, "", key, 5); !invalidParams(err) {
			t.Errorf("RecentKeyed takes the key %q: %v", key, err)
		}
	}
}

// The listing of the newest live sessions holding a key states the condition of the key's index word for word, so SQLite can read it
// along that index, with and without a profile, and the read gives what RecentKeyed gives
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
			t.Fatalf("RecentKeyed lists %v", want)
		}
		query := strings.Replace(recentKeyed("inbox", profiled), "FROM sessions", "FROM sessions INDEXED BY "+keyIndexName("inbox"), 1)
		rows, err := readDB(t, st).QueryContext(ctx, query, args...)
		if err != nil {
			t.Fatalf("the listing can't read along the key index: %v", err)
		}
		got, err := collect(rows)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(got, want) {
			t.Errorf("along the index the listing reads %v, and RecentKeyed gives %v", got, want)
		}
	}
}

// The store makes the goal's key index and the index of each key a registrant names when it opens the file, and no other index of the
// goal. Holding reads such a key along its index and leaves out a session that ended for compression, which a listing by ids still names.
// A rescued copy holds the same indexes, so the check of its layout finds no drift with the store's keys and names the extra index without
// them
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
		t.Fatalf("the store made the session indexes %v", indexes)
	}
	if slices.Contains(indexes, "idx_sessions_goal") {
		t.Errorf("the store keeps a second index of the goal: %v", indexes)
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
			t.Fatalf("Holding can't read %s along its index: %v", key, err)
		}
		if got := ids(listed); !slices.Equal(got, []string{live}) {
			t.Errorf("Holding lists %v for %s, want the live session alone", got, key)
		}
		named, err := st.Holding(ctx, &sessionsv1.Filter{Ids: both, IncludeEmpty: true}, key)
		if err != nil {
			t.Fatal(err)
		}
		if got := ids(named); !slices.Equal(got, both) {
			t.Errorf("Holding by ids lists %v for %s, want %v", got, key, both)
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
		t.Errorf("the rescued copy drifts by %v, %v", reasons, err)
	}
	reasons, err := layoutDrift(ctx, rescued)
	if err != nil || !slices.ContainsFunc(reasons, func(reason string) bool { return strings.Contains(reason, keyIndexName("inbox")) }) {
		t.Errorf("without the store's keys the check names %v, %v", reasons, err)
	}
}

// An update of a conversation-wide key lands on the tip of the compression chain, which it finds in the same write, while the session
// that ended for compression keeps its copy; the edit reads what the tip holds, a nil result drops the key, an error of the edit comes
// back as it is with nothing written, and a session the store does not have gives no tip (upstream update_conversation_model_config_value
// and test_onboarding_advance_contract)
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
		t.Fatalf("UpdateAtTip wrote %q, %v, want the continuation %s", tip, err, child.GetId())
	}
	if got := settingOf(t, st, child.GetId(), "inbox"); got != `{"n":2}` {
		t.Errorf("the tip holds %s", got)
	}
	if got := settingOf(t, st, parent, "inbox"); got != `{"n":1}` {
		t.Errorf("the session that ended for compression holds %s, want its copy", got)
	}
	if got := settingOf(t, st, child.GetId(), "keep"); got != "1" {
		t.Errorf("the other key of the tip holds %s", got)
	}
	stop := errors.New("the edit can't read the value")
	if _, err := st.UpdateAtTip(ctx, child.GetId(), "inbox", func(json.RawMessage) (any, error) { return nil, stop }); !errors.Is(err, stop) {
		t.Errorf("the edit's error came back as %v", err)
	}
	if got := settingOf(t, st, child.GetId(), "inbox"); got != `{"n":2}` {
		t.Errorf("a failed edit left %s", got)
	}
	var seen []string
	if _, err := st.UpdateAtTip(ctx, parent, "drafts", func(current json.RawMessage) (any, error) {
		seen = append(seen, string(current))
		return current, nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(seen) == 0 || seen[len(seen)-1] != "" || settingOf(t, st, child.GetId(), "drafts") != "" {
		t.Errorf("an unset key read %q and stayed %q", seen, settingOf(t, st, child.GetId(), "drafts"))
	}
	if tip, err := st.UpdateAtTip(ctx, parent, "inbox", func(json.RawMessage) (any, error) { return nil, nil }); err != nil || tip != child.GetId() {
		t.Fatalf("a drop wrote %q, %v", tip, err)
	}
	if got := settingOf(t, st, child.GetId(), "inbox"); got != "" {
		t.Errorf("a nil result left %s", got)
	}
	if tip, err := st.UpdateAtTip(ctx, "missing", "inbox", bump); err != nil || tip != "" {
		t.Errorf("a missing session gave %q, %v", tip, err)
	}
	if _, err := st.Get(ctx, "missing"); !errors.Is(err, sessions.ErrNotFound) {
		t.Errorf("the update made the missing session: %v", err)
	}
	if tip, err := st.UpdateAtTip(ctx, "", "inbox", bump); err != nil || tip != "" {
		t.Errorf("an empty id gave %q, %v", tip, err)
	}
}

// Settings that are not a JSON object, a JSON null among them, hold no value, so the edit reads nothing and its value replaces the cell
// whole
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
			t.Errorf("the cell %v read %s", cell, read)
		}
		if got := fencedText(t, st, `SELECT model_config FROM sessions WHERE id = ?`, id); got != `{"inbox":{"seen":true}}` {
			t.Errorf("the cell %v became %s", cell, got)
		}
	}
}

// A patch at the tip writes each key in a write of its own at the tip and drops a key given nil; an empty patch, an empty id and a session
// the store does not have write nothing and give back the id (upstream patch_model_config_at_tip)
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
		t.Fatalf("PatchAtTip wrote %q, %v", tip, err)
	}
	for key, want := range map[string]string{"added": `{"n":1}`, "gone": "", "raw": "[1,2]", "keep": "1"} {
		if got := settingOf(t, st, child.GetId(), key); got != want {
			t.Errorf("the tip holds %s under %s, want %s", got, key, want)
		}
	}
	if got := settingOf(t, st, parent, "gone"); got != "true" {
		t.Errorf("the session that ended for compression holds %s under gone", got)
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
		t.Errorf("a patch that writes nothing changed the tip from %s to %s", before, after)
	}
	if _, err := st.Get(ctx, "missing"); !errors.Is(err, sessions.ErrNotFound) {
		t.Errorf("the patch made the missing session: %v", err)
	}
}

// A read of one key gives its JSON, and nothing for a key that is not set, a key holding null, settings that are not a JSON object and a
// session the store does not have (upstream get_model_config_value and test_model_config_corrupt_contract)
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
			t.Errorf("the cell %v reads %q, want %q", c.cell, got, c.want)
		}
	}
	if got := settingOf(t, st, "missing", "model"); got != "" {
		t.Errorf("a missing session reads %q", got)
	}
}

// A replace takes the settings whole, keeps the model when none is given and sets the model column alone when one is, and an empty config
// keeps no settings (upstream replace_session_config)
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
		t.Errorf("after a replace without a model the session has %q and %s", got.GetModel(), got.GetModelConfig())
	}
	if err := st.ReplaceConfig(ctx, id, map[string]any{"cwd": "/b"}, "vendor/model-b"); err != nil {
		t.Fatal(err)
	}
	if got, err = st.Get(ctx, id); err != nil {
		t.Fatal(err)
	}
	if got.GetModel() != "vendor/model-b" || got.GetModelConfig() != `{"cwd":"/b"}` {
		t.Errorf("after a replace with a model the session has %q and %s", got.GetModel(), got.GetModelConfig())
	}
	if err := st.ReplaceConfig(ctx, id, map[string]any{}, ""); err != nil {
		t.Fatal(err)
	}
	if cell := fencedText(t, st, `SELECT COALESCE(model_config, 'NULL') FROM sessions WHERE id = ?`, id); cell != "NULL" {
		t.Errorf("an empty replace kept %s", cell)
	}
	if err := st.ReplaceConfig(ctx, id, map[string]any{"bad": make(chan int)}, ""); !invalidParams(err) {
		t.Errorf("settings that are not JSON were taken: %v", err)
	}
	if err := st.ReplaceConfig(ctx, "missing", map[string]any{"x": 1}, "model-a"); !errors.Is(err, sessions.ErrNotFound) {
		t.Errorf("a replace of a missing session gave %v", err)
	}
	if _, err := st.Get(ctx, "missing"); !errors.Is(err, sessions.ErrNotFound) {
		t.Errorf("the replace made the missing session: %v", err)
	}
}

// A lock is kept with the time it was stored and sets the model it names; a model switch with a provider writes the whole route, keeps it
// under the chosen route key with its model and drops the lock; a switch without a provider leaves the route and still drops the lock
// (upstream set_runtime_lock and update_model)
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
		t.Errorf("the lock is stored as %+v", lock)
	}
	if model := fencedText(t, st, `SELECT model FROM sessions WHERE id = ?`, id); model != "model-b" {
		t.Errorf("a lock with a model left the model %q", model)
	}
	if err := st.SetLock(ctx, id, sessions.RuntimeLock{Provider: "vendor"}); err != nil {
		t.Fatal(err)
	}
	if model := fencedText(t, st, `SELECT model FROM sessions WHERE id = ?`, id); model != "model-b" {
		t.Errorf("a lock without a model changed the model to %q", model)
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
		t.Errorf("after a switch the session has %q, %q, %q", got.GetModel(), got.GetProvider(), got.GetBaseUrl())
	}
	var chosen sessions.Route
	if err := json.Unmarshal([]byte(settingOf(t, st, id, sessions.ChosenRouteKey)), &chosen); err != nil || chosen != route {
		t.Errorf("the chosen route is %+v, %v, want %+v", chosen, err, route)
	}
	if held := settingOf(t, st, id, sessions.ModelLockKey); held != "" || settingOf(t, st, id, "keep") != "1" {
		t.Errorf("after a switch the lock is %s and the other settings %s", held, got.GetModelConfig())
	}

	// A provider without an address clears the address, so the address of the provider before never takes the new model
	if err := st.SetModel(ctx, id, sessions.Route{Model: "model-d", Provider: "other"}); err != nil {
		t.Fatal(err)
	}
	if got, err = st.Get(ctx, id); err != nil {
		t.Fatal(err)
	}
	if got.GetProvider() != "other" || got.GetBaseUrl() != "" {
		t.Errorf("a switch to a provider without an address left %q, %q", got.GetProvider(), got.GetBaseUrl())
	}
	if err := json.Unmarshal([]byte(settingOf(t, st, id, sessions.ChosenRouteKey)), &chosen); err != nil ||
		chosen != (sessions.Route{Model: "model-d", Provider: "other"}) {
		t.Errorf("the chosen route is %+v, %v", chosen, err)
	}

	// Without a provider the route stays, and the lock goes all the same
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
		t.Errorf("a switch without a provider left %q, %q, %q", got.GetModel(), got.GetProvider(), got.GetBaseUrl())
	}
	if err := json.Unmarshal([]byte(settingOf(t, st, id, sessions.ChosenRouteKey)), &chosen); err != nil || chosen.Model != "model-d" {
		t.Errorf("a switch without a provider moved the chosen route to %+v, %v", chosen, err)
	}
	if held := settingOf(t, st, id, sessions.ModelLockKey); held != "" {
		t.Errorf("a switch without a provider kept the lock %s", held)
	}
	if err := st.SetModel(ctx, id, sessions.Route{}); err != nil {
		t.Fatal(err)
	}
	if model := fencedText(t, st, `SELECT model FROM sessions WHERE id = ?`, id); model != "" {
		t.Errorf("a switch to no model left %q", model)
	}
	if err := st.SetModel(ctx, "missing", route); !errors.Is(err, sessions.ErrNotFound) {
		t.Errorf("a switch of a missing session gave %v", err)
	}
	if err := st.SetLock(ctx, "missing", lock); !errors.Is(err, sessions.ErrNotFound) {
		t.Errorf("a lock of a missing session gave %v", err)
	}
}

// A usage delta queued before a switch of the model lands before the switch, so as the session's first accounted call it never brings back
// the model and provider the switch replaced: a switch, a replacement of the settings with a model and a lock with a model each keep their
// own model (upstream test_replace_session_config_after_usage_delta_lands_on_flushed_state)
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
		{"a switch", func(id string) error {
			return st.SetModel(ctx, id, sessions.Route{Model: "model-c", Provider: "provider-c", BaseURL: "https://c.example"})
		}, "model-c", "provider-c", "https://c.example"},
		{"a replacement of the settings", func(id string) error {
			return st.ReplaceConfig(ctx, id, map[string]any{"keep": 1}, "model-r")
		}, "model-r", "provider-x", "https://x.example"},
		{"a lock", func(id string) error {
			return st.SetLock(ctx, id, sessions.RuntimeLock{Model: "model-l", Provider: "vendor"})
		}, "model-l", "provider-x", "https://x.example"},
	} {
		id := configSession(t, st, "model-a", nil)
		queue(t, st, id, usageCall(before, 3, 1, 1, 0))
		if err := c.switched(id); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		// A delta still queued here would land now, after the switch, as the first accounted call
		flushed(t, st)
		got, err := st.Get(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if got.GetModel() != c.model || got.GetProvider() != c.provider || got.GetBaseUrl() != c.base || got.GetUsage().GetApiCalls() != 1 {
			t.Errorf("after %s the session has %q, %q, %q and %d calls", c.name, got.GetModel(), got.GetProvider(), got.GetBaseUrl(),
				got.GetUsage().GetApiCalls())
		}
	}
}

// Pinned tool definitions come back byte for byte, are kept once however many sessions pin them, and go from the store once no session
// pins them (upstream update_tool_pin)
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
			t.Errorf("the pin of %s reads %s, %v", id, pinned, err)
		}
	}
	hash := fencedText(t, st, `SELECT tools_hash FROM sessions WHERE id = ?`, first)
	if hash == "" || fencedText(t, st, `SELECT tools_hash FROM sessions WHERE id = ?`, second) != hash {
		t.Fatal("the two pins are not kept as one")
	}
	count := func() string {
		return fencedText(t, st, `SELECT COUNT(*) FROM system_prompts WHERE hash = ?`, hash)
	}
	if err := st.PinTools(ctx, first, nil); err != nil {
		t.Fatal(err)
	}
	if pinned, err := st.PinnedTools(ctx, first); err != nil || pinned != nil {
		t.Errorf("a dropped pin reads %s, %v", pinned, err)
	}
	if count() != "1" {
		t.Error("the definitions went while a session still pins them")
	}
	if err := st.PinTools(ctx, second, json.RawMessage{}); err != nil {
		t.Fatal(err)
	}
	if count() != "0" {
		t.Error("the definitions stayed once no session pins them")
	}
	if err := st.PinTools(ctx, first, json.RawMessage(`[{"name":`)); !invalidParams(err) {
		t.Errorf("definitions that are not JSON were pinned: %v", err)
	}
	if err := st.PinTools(ctx, "missing", tools); !errors.Is(err, sessions.ErrNotFound) {
		t.Errorf("a pin of a missing session gave %v", err)
	}
	if _, err := st.PinnedTools(ctx, "missing"); !errors.Is(err, sessions.ErrNotFound) {
		t.Errorf("the pin of a missing session read %v", err)
	}
}

// Each directory change claims a newer git generation; the same directory keeps the git facts a failed probe did not give, another
// directory or a move replaces both, and a missing session claims nothing (upstream update_cwd)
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
			t.Errorf("SetDirectory(%q, %q, %q, %v) claimed %d after %d", c.dir, c.branch, c.root, c.replace, generation, last)
		}
		last = generation
		if got := facts(); got != c.want {
			t.Errorf("SetDirectory(%q, %q, %q, %v) left %q, want %q", c.dir, c.branch, c.root, c.replace, got, c.want)
		}
	}
	for _, c := range [][2]string{{"missing", "/w"}, {"", "/w"}, {id, ""}} {
		if generation, err := st.SetDirectory(ctx, c[0], c[1], "main", "/w", true); err != nil || generation != 0 {
			t.Errorf("SetDirectory(%q, %q) claimed %d, %v", c[0], c[1], generation, err)
		}
	}
	if _, err := st.Get(ctx, "missing"); !errors.Is(err, sessions.ErrNotFound) {
		t.Errorf("SetDirectory made the missing session: %v", err)
	}
	if got := facts(); got != [3]string{"/u", "", ""} {
		t.Errorf("a claim that wrote nothing changed the session to %q", got)
	}
}

// A probe's facts land only while the directory and the generation it was given are still the session's, and never when it has nothing
// to write or its generation can't be one (upstream publish_git_metadata)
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
		t.Errorf("a superseded claim wrote %v, %v, leaving %q", wrote, err, branch())
	}
	if wrote, err := st.PublishGit(ctx, id, "/elsewhere", current, "stale", ""); err != nil || wrote || branch() != "" {
		t.Errorf("a probe of another directory wrote %v, %v, leaving %q", wrote, err, branch())
	}
	if wrote, err := st.PublishGit(ctx, id, "/w", current, "fresh", " /w "); err != nil || !wrote {
		t.Fatalf("the current claim wrote %v, %v", wrote, err)
	}
	if branch() != "fresh" || fencedText(t, st, `SELECT git_repo_root FROM sessions WHERE id = ?`, id) != "/w" {
		t.Errorf("the current claim left %q", branch())
	}
	if wrote, err := st.PublishGit(ctx, id, "/w", current, "", "/other"); err != nil || !wrote || branch() != "fresh" {
		t.Errorf("a probe with the root alone wrote %v, %v and left the branch %q", wrote, err, branch())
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
		t.Errorf("a refused probe changed the branch to %q", branch())
	}
}
