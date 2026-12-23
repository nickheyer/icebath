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

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// latest is a mock session store returning a configured LatestResult response when valid accepts it.
type latest struct {
	sessions.Store
	text  string
	asked []string
}

func (l *latest) Stores() map[string]sessions.Store { return map[string]sessions.Store{"sqlite": l} }

func (l *latest) LatestResult(ctx context.Context, id, tool string, longest int, valid func(text string) bool) (string, bool, error) {
	if err := ctx.Err(); err != nil {
		return "", false, err
	}
	l.asked = append(l.asked, fmt.Sprintf("%s %s %d", id, tool, longest))
	if l.text == "" || !valid(l.text) {
		return "", false, nil
	}
	return l.text, true, nil
}

// todoOver creates a registrant backed by store with a default test profile.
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

// TestTheListIsTheNewestResultTheStoreKeeps verifies reading, updating, and carrying forward the latest stored task list.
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
		t.Fatalf("empty session returned %+v", got)
	}
	if want := []string{"s1 " + Name + " " + fmt.Sprint(resultChars)}; !slices.Equal(store.asked, want) {
		t.Fatalf("store.asked = %q, want %q", store.asked, want)
	}
	store.text = `{"todos": [{"id": "1", "content": "Write the plan", "status": "in_progress"}], "revision": 3}`
	if got := read(); len(got.Todos) != 1 || got.Todos[0].Content != "Write the plan" || got.Revision != 3 || got.Summary.InProgress != 1 {
		t.Fatalf("latest list returned %+v", got)
	}
	store.text = `{"todos": [{"id": "1", "content": "Write the plan", "status": "pending"}]}`
	if got := read(); len(got.Todos) != 1 || got.Revision != 1 {
		t.Fatalf("list without revision returned %+v, want revision 1", got)
	}
	for _, text := range []string{`{"error": "the todos could not be read"}`, `{"todos": "none"}`, `not json "todos"`} {
		store.text = text
		if got := read(); len(got.Todos) != 0 || got.Revision != 0 {
			t.Fatalf("invalid result %s returned %+v", text, got)
		}
	}
	store.text = `{"todos": [{"id": "1", "content": "Write the plan", "status": "pending"}], "revision": 0}`
	if got := read(); len(got.Todos) != 0 || got.Revision != 0 {
		t.Fatalf("revision-0 list returned %+v", got)
	}
	store.text = `{"todos": [{"id": "1", "content": "Write the plan", "status": "in_progress"}], "revision": 3}`
	written := r.handle(t.Context(), &tools.Call{SessionID: "s1",
		RawArgs: `{"todos": [{"id": "1", "content": "Write the plan", "status": "completed"}], "merge": true}`})
	var got Result
	if err := json.Unmarshal([]byte(written), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Todos) != 1 || got.Todos[0].Status != "completed" || got.Revision != 4 {
		t.Fatalf("write over revision 3 returned %+v", got)
	}
	// Carried reinjects pending/in_progress items after context compaction.
	if carried := r.Carried(t.Context(), nil, "s1"); !strings.HasPrefix(carried, carriedHeader) ||
		!strings.Contains(carried, "- [>] 1. Write the plan (in_progress)") {
		t.Fatalf("Carried returned %q", carried)
	}
	store.text = `{"todos": [{"id": "1", "content": "Write the plan", "status": "completed"}], "revision": 4}`
	if carried := r.Carried(t.Context(), nil, "s1"); carried != "" {
		t.Fatalf("Carried returned %q when all tasks are completed", carried)
	}
	// A cancelled context passed to handle cancels the store lookup instead of using context.Background.
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if out := r.handle(canceled, &tools.Call{SessionID: "s1", RawArgs: "{}"}); !strings.Contains(out, `"error"`) {
		t.Fatalf("handle(cancelled ctx) = %q, want error result", out)
	}
}

// TestTodoResultsStayWholeInPreviews verifies that todo_list results use whole-card previews.
func TestTodoResultsStayWholeInPreviews(t *testing.T) {
	defs := registrant{}.Tools()
	if len(defs) != 1 || defs[0].Name != Name {
		t.Fatalf("got %d tools, want %s", len(defs), Name)
	}
	if p := defs[0].Preview; !p.Whole || p.Long || len(p.Bodies) > 0 || len(p.Scalars) > 0 {
		t.Errorf("%s preview = %+v, want Preview{Whole: true}", Name, p)
	}
}

// TestEveryStatusHasItsCheckbox verifies the plain-text checkbox each item status shows after compaction, and [?] for any other status.
func TestEveryStatusHasItsCheckbox(t *testing.T) {
	for status, want := range map[string]string{"completed": "[x]", "in_progress": "[>]", "pending": "[ ]", "cancelled": "[~]", "blocked": "[?]"} {
		if got := checkbox(status); got != want {
			t.Errorf("checkbox(%q) = %q, want %q", status, got, want)
		}
	}
}
