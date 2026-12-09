package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/tools"
)

// latest is a store that answers the read of the newest result of a tool with the text a test gives it, when the check the tool hands
// over accepts it, and keeps what each read asked
type latest struct {
	sessions.Store
	text  string
	asked []string
}

func (l *latest) Stores() map[string]sessions.Store { return map[string]sessions.Store{"sqlite": l} }

func (l *latest) LatestResult(_ context.Context, id, tool string, longest int, valid func(text string) bool) (string, bool, error) {
	l.asked = append(l.asked, fmt.Sprintf("%s %s %d", id, tool, longest))
	if l.text == "" || !valid(l.text) {
		return "", false, nil
	}
	return l.text, true, nil
}

// The tool over the store as the storage the settings select
func todoOver(t *testing.T, store *latest) registrant {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	host := sessions.New(cfg, nil)
	host.Register(store)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	return registrant{config: cfg, sessions: &host.Registry}
}

// The list the tool goes on from is the one the store's newest result of the tool holds, read through the store's own read of the
// session's lineage at most the largest result long: a result without a list under todos never counts, a list whose revision is 0 or
// less reads as none, and a write goes on from the revision read
func TestTheListIsTheNewestResultTheStoreKeeps(t *testing.T) {
	store := &latest{}
	r := todoOver(t, store)
	read := func() Result {
		t.Helper()
		var got Result
		if err := json.Unmarshal([]byte(r.handle(t.Context(), &tools.Call{SessionID: "s1", RawArgs: "{}"})), &got); err != nil {
			t.Fatal(err)
		}
		return got
	}
	if got := read(); len(got.Todos) != 0 || got.Revision != 0 {
		t.Fatalf("a session with no result read %+v", got)
	}
	if want := []string{"s1 " + Name + " " + fmt.Sprint(resultChars)}; !slices.Equal(store.asked, want) {
		t.Fatalf("the store was asked %q, want %q", store.asked, want)
	}
	store.text = `{"todos": [{"id": "1", "content": "Write the plan", "status": "in_progress"}], "revision": 3}`
	if got := read(); len(got.Todos) != 1 || got.Todos[0].Content != "Write the plan" || got.Revision != 3 || got.Summary.InProgress != 1 {
		t.Fatalf("the newest list read %+v", got)
	}
	store.text = `{"todos": [{"id": "1", "content": "Write the plan", "status": "pending"}]}`
	if got := read(); len(got.Todos) != 1 || got.Revision != 1 {
		t.Fatalf("a list without a revision read %+v, want revision 1", got)
	}
	for _, text := range []string{`{"error": "the todos could not be read"}`, `{"todos": "none"}`, `not json "todos"`} {
		store.text = text
		if got := read(); len(got.Todos) != 0 || got.Revision != 0 {
			t.Fatalf("the result %s read as the list %+v", text, got)
		}
	}
	store.text = `{"todos": [{"id": "1", "content": "Write the plan", "status": "pending"}], "revision": 0}`
	if got := read(); len(got.Todos) != 0 || got.Revision != 0 {
		t.Fatalf("a list of revision 0 read %+v", got)
	}
	store.text = `{"todos": [{"id": "1", "content": "Write the plan", "status": "in_progress"}], "revision": 3}`
	written := r.handle(t.Context(), &tools.Call{SessionID: "s1",
		RawArgs: `{"todos": [{"id": "1", "content": "Write the plan", "status": "completed"}], "merge": true}`})
	var got Result
	if err := json.Unmarshal([]byte(written), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Todos) != 1 || got.Todos[0].Status != "completed" || got.Revision != 4 {
		t.Fatalf("a write over revision 3 gave %+v", got)
	}
	// What a compaction puts back is the list the store keeps, its items still to do
	if carried := r.Carried(nil, "s1"); !strings.HasPrefix(carried, carriedHeader) ||
		!strings.Contains(carried, "- [>] 1. Write the plan (in_progress)") {
		t.Fatalf("the list was carried as %q", carried)
	}
	store.text = `{"todos": [{"id": "1", "content": "Write the plan", "status": "completed"}], "revision": 4}`
	if carried := r.Carried(nil, "s1"); carried != "" {
		t.Fatalf("a list with nothing left to do was carried as %q", carried)
	}
}

// A read of a transcript with previews keeps the results whole, since they draw the card of the task list (upstream WHOLE_CARD_TOOL_NAMES,
// persistence/conversation/messages.py)
func TestTodoResultsStayWholeInPreviews(t *testing.T) {
	defs := registrant{}.Tools()
	if len(defs) != 1 || defs[0].Name != Name {
		t.Fatalf("the plugin declares %d tools, want %s", len(defs), Name)
	}
	if p := defs[0].Preview; !p.Whole || p.Long || len(p.Bodies) > 0 || len(p.Scalars) > 0 {
		t.Errorf("%s previews its results as %+v, want them whole", Name, p)
	}
}
