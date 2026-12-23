package board

import (
	"database/sql"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	kanbanconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
)

// pinSpecs declares the provider kind the registry test adds providers of.
type pinSpecs struct{}

func (pinSpecs) Specs() []provider.Spec {
	return []provider.Spec{{Name: "acme", DisplayName: "Acme", BaseURL: "https://acme.test/v1", Mode: provider.ModeChatCompletions,
		Auth: provider.AuthAPIKey}}
}

// hostedBoards creates a Boards instance backed by a temporary directory with a runner behind it, which a write that tells a task's
// hooks of a change needs (tx.fire), and the provider registry of its settings, which the tasks' pins follow.
func hostedBoards(t *testing.T) (*Boards, *provider.Provider) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	stores := sessions.New(cfg, nil)
	kanbanconfig.Register(cfg)
	host := runner.New(cfg, nil, &stores.Registry, nil)
	providers := provider.New(cfg)
	providers.Register(pinSpecs{})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	b := New(cfg, nil, host, nil, nil)
	providers.Register(Pins{Boards: b})
	t.Cleanup(func() {
		b.Close()
		host.Close()
		stores.Close()
		cfg.Close()
	})
	return b, providers
}

// A provider renamed and then removed through the provider registry is followed by the tasks pinned to it, told as every follower of a
// provider change is.
func TestAProviderChangedThroughTheRegistryIsFollowedByTasks(t *testing.T) {
	ctx := t.Context()
	b, providers := hostedBoards(t)
	settings := b.config.In("default")
	if _, err := providers.Add(settings, "acme", "beta", "", ""); err != nil {
		t.Fatal(err)
	}
	store, err := b.Open(Default)
	if err != nil {
		t.Fatal(err)
	}
	created, err := store.Create(ctx, Spec{Title: "Pinned to beta", Assignee: "default", Model: "vendor/model-a", Provider: "beta"})
	if err != nil {
		t.Fatal(err)
	}
	pin := func() [2]string {
		t.Helper()
		task, err := store.Task(ctx, created.Task.ID)
		if err != nil {
			t.Fatal(err)
		}
		return [2]string{task.Provider, task.Model}
	}
	if err := providers.Rekey(ctx, settings, "beta", "gamma"); err != nil {
		t.Fatal(err)
	}
	if pin() != [2]string{"gamma", "vendor/model-a"} {
		t.Fatalf("after beta became gamma the task pins %v", pin())
	}
	removed, err := providers.Remove(ctx, settings, "gamma")
	if err != nil {
		t.Fatal(err)
	}
	if pin() != [2]string{} || !slices.Contains(removed.Named, "1 kanban task") {
		t.Fatalf("after gamma was removed the task pins %v and the removal names %v as cleared", pin(), removed.Named)
	}
}

// A task pinned to a provider its assignee's profile renames is pinned to it under its new name, and one pinned to a provider the profile
// removes is unpinned, model and provider both, so it runs on its assignee's default model. A task pinned to another provider, or
// assigned to another profile, whose providers are its own, is left as it is. Following the same change again changes nothing, and each
// task that changed says so in its log.
func TestATaskPinnedToAProviderFollowsItsRenameAndRemoval(t *testing.T) {
	ctx := t.Context()
	b, _ := hostedBoards(t)
	store, err := b.Open(Default)
	if err != nil {
		t.Fatal(err)
	}
	made := map[string]string{}
	for name, spec := range map[string]Spec{
		"pinned":    {Title: "Pinned to beta", Assignee: "default", Model: "vendor/model-a", Provider: "beta"},
		"elsewhere": {Title: "Pinned to acme", Assignee: "default", Model: "a2", Provider: "acme"},
		"other":     {Title: "Another profile's beta", Assignee: "other", Model: "vendor/model-b", Provider: "beta"},
		"model":     {Title: "Pinned to a model alone", Assignee: "default", Model: "vendor/model-c"},
	} {
		created, err := store.Create(ctx, spec)
		if err != nil {
			t.Fatal(err)
		}
		made[name] = created.Task.ID
	}
	pin := func(name string) [2]string {
		t.Helper()
		task, err := store.Task(ctx, made[name])
		if err != nil {
			t.Fatal(err)
		}
		return [2]string{task.Provider, task.Model}
	}
	pins := Pins{Boards: b}
	settings := b.config.In("default")
	for i := range 2 {
		said, err := pins.Follow(ctx, settings, provider.Change{Provider: "beta", To: "gamma"})
		if err != nil {
			t.Fatal(err)
		}
		var want []string
		if i == 0 {
			want = []string{"1 kanban task"}
		}
		if !slices.Equal(said, want) {
			t.Fatalf("Follow said %v the %d time, want %v", said, i+1, want)
		}
		if pin("pinned") != [2]string{"gamma", "vendor/model-a"} || pin("elsewhere") != [2]string{"acme", "a2"} ||
			pin("other") != [2]string{"beta", "vendor/model-b"} {
			t.Fatalf("after beta became gamma the tasks pin %v, %v, %v", pin("pinned"), pin("elsewhere"), pin("other"))
		}
	}
	for range 2 {
		if _, err := pins.Follow(ctx, settings, provider.Change{Provider: "gamma"}); err != nil {
			t.Fatal(err)
		}
		if pin("pinned") != [2]string{} || pin("elsewhere") != [2]string{"acme", "a2"} {
			t.Fatalf("after gamma was removed the tasks pin %v, %v, want the first unpinned", pin("pinned"), pin("elsewhere"))
		}
	}
	// An account change and a change of no provider, also one to a name, which only a file edited by hand holds, change nothing: the task
	// pinned to a model alone, and the one unpinned since, keep what they have.
	for _, change := range []provider.Change{{Provider: "acme", Account: "main", To: "second"}, {}, {To: "zeta"}} {
		if said, err := pins.Follow(ctx, settings, change); err != nil || len(said) != 0 || pin("elsewhere") != [2]string{"acme", "a2"} ||
			pin("model") != [2]string{"", "vendor/model-c"} {
			t.Fatalf("Follow(%+v) = %v, %v and the tasks pin %v, %v, want nothing changed", change, said, err, pin("elsewhere"), pin("model"))
		}
	}
	var logged int
	if err := store.db.Load().QueryRowContext(ctx, `SELECT COUNT(*) FROM task_events WHERE task_id = ? AND kind = ?`, made["pinned"],
		EventModel).Scan(&logged); err != nil {
		t.Fatal(err)
	}
	if logged != 2 {
		t.Fatalf("the task that followed a rename and a removal logged %d model changes, want 2", logged)
	}
}

// A provider change makes no board: the default board nobody used yet gets no database for it.
func TestAProviderChangeMakesNoBoard(t *testing.T) {
	b, _ := hostedBoards(t)
	if said, err := (Pins{Boards: b}).Follow(t.Context(), b.config.In("default"), provider.Change{Provider: "beta"}); err != nil || len(said) != 0 {
		t.Fatalf("Follow = %v, %v, want nothing", said, err)
	}
	if b.Made(Default) {
		t.Fatalf("a provider change made the default board in %s", b.Folder(Default))
	}
}

// The tasks of an archived board follow a provider change in its snapshot, so the board restored later pins the provider by the name it
// has, or nothing once it was removed, and another profile's tasks stay as they are.
func TestTheTasksOfAnArchivedBoardFollowAProviderChange(t *testing.T) {
	ctx := t.Context()
	b, _ := hostedBoards(t)
	if _, _, err := b.Create("side", BoardSpec{}); err != nil {
		t.Fatal(err)
	}
	store, err := b.Open("side")
	if err != nil {
		t.Fatal(err)
	}
	for _, spec := range []Spec{{Title: "Pinned to beta", Assignee: "default", Model: "vendor/model-a", Provider: "beta"},
		{Title: "Another profile's beta", Assignee: "other", Model: "vendor/model-b", Provider: "beta"},
		{Title: "Another profile's gamma", Assignee: "third", Model: "vendor/model-c", Provider: "gamma"}} {
		if _, err := store.Create(ctx, spec); err != nil {
			t.Fatal(err)
		}
	}
	folder, err := b.Remove("side", true)
	if err != nil {
		t.Fatal(err)
	}
	pins := func() map[string][2]string {
		t.Helper()
		uri, err := sqlitex.URI(filepath.Join(folder, "kanban.db"), "mode=ro")
		if err != nil {
			t.Fatal(err)
		}
		db, err := sql.Open("sqlite", uri)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		rows, err := db.QueryContext(ctx, `SELECT assignee, provider, model FROM tasks`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		out := map[string][2]string{}
		for rows.Next() {
			var assignee, named, model string
			if err := rows.Scan(&assignee, &named, &model); err != nil {
				t.Fatal(err)
			}
			out[assignee] = [2]string{named, model}
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return out
	}
	follower := Pins{Boards: b}
	settings := b.config.In("default")
	if _, err := follower.Follow(ctx, settings, provider.Change{Provider: "beta", To: "gamma"}); err != nil {
		t.Fatal(err)
	}
	if got := pins(); got["default"] != [2]string{"gamma", "vendor/model-a"} || got["other"] != [2]string{"beta", "vendor/model-b"} ||
		got["third"] != [2]string{"gamma", "vendor/model-c"} {
		t.Fatalf("after beta became gamma the archived board's tasks pin %v", got)
	}
	if _, err := follower.Follow(ctx, settings, provider.Change{Provider: "gamma"}); err != nil {
		t.Fatal(err)
	}
	if got := pins(); got["default"] != [2]string{} || got["other"] != [2]string{"beta", "vendor/model-b"} ||
		got["third"] != [2]string{"gamma", "vendor/model-c"} {
		t.Fatalf("after gamma was removed the archived board's tasks pin %v", got)
	}
}
