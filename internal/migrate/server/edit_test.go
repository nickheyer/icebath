package server

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/client"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/migrate"
	migrateconfig "github.com/lotekrelay/icebath/v2/internal/migrate/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	migratev1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/migrate/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/migrate/v1/migratev1connect"
)

// editing serves MigrateService over a program "notes" that takes a pasted export holding a setting that conflicts with the profile,
// a fresh setting and a refused one, all of the option "settings", in a default profile that takes no snapshot before an import.
func editing(t *testing.T) (*service, *server.Server, *config.Config) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(filepath.Join(dir, "icebath"))
	t.Cleanup(func() { cfg.Close() })
	srv := server.New(cfg)
	mg := migrate.New(cfg, nil, nil)
	fits := map[string]migrate.Fit{
		"setting/a": {State: migrate.Differs, Held: "a is y", Settles: []migrate.Settle{migrate.Rename, migrate.Replace}},
		"setting/b": {State: migrate.Fresh},
		"setting/r": {State: migrate.Refused, Why: "Not allowed here."},
	}
	mg.Register(migrate.Landers{{Kind: migrate.Setting{}.Kind(),
		Plan: func(_ context.Context, _ *config.Config, thing migrate.Thing) migrate.Fit { return fits[thing.Key] },
		Land: func(_ context.Context, _ *config.Config, thing migrate.Thing, _ migrate.Settle) (migrate.Landed, error) {
			return migrate.Landed{Did: migrate.Added, Name: thing.Key, Said: "Added " + thing.Title + "."}, nil
		}}})
	read := func(context.Context, *config.Config, migrate.Place, migrate.Ask) (migrate.Setup, error) {
		var things []migrate.Thing
		for _, key := range []string{"a", "b", "r"} {
			things = append(things, migrate.Thing{Key: "setting/" + key, Title: "Setting " + key, Option: "settings",
				Value: migrate.Setting{Key: key, Value: key}})
		}
		return migrate.Setup{Things: things}, nil
	}
	options := []migrate.Option{{ID: "settings", Title: "Settings"}}
	mg.Register(migrate.Sources{{Name: "notes", Title: "Notes app", Pasted: true, Prompt: "Export everything.", Options: options,
		Find: func(*config.Config) []migrate.Place { return nil }, Read: read},
		{Name: "tool", Title: "Tool", Options: options, Read: read,
			Find: func(*config.Config) []migrate.Place {
				return []migrate.Place{{Path: filepath.Join(dir, ".tool"), Label: "home"}}
			}}})
	Register(srv, cfg, mg)
	t.Cleanup(func() { srv.Close() })
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Change(migrateconfig.Snapshot, false); err != nil {
		t.Fatal(err)
	}
	return &service{config: cfg, migrate: mg}, srv, cfg
}

// itemOf returns the item of plan whose key is key.
func itemOf(t *testing.T, plan *migratev1.PlanResponse, key string) *migratev1.Item {
	t.Helper()
	at := slices.IndexFunc(plan.GetItems(), func(item *migratev1.Item) bool { return item.GetKey() == key })
	if at < 0 {
		t.Fatalf("the plan has no item %s", key)
	}
	return plan.GetItems()[at]
}

// TestEditAppliesThePlanRulesAndKeepsNoDraft verifies that MigrateService.Edit takes a conflicting item with the first resolution it
// offers, settles and turns a part off by the plan's rules, answers with the edited Ask and the plan it makes, refuses a refused item,
// an unknown key, an unknown option and an unnamed edit with a sentence, and that Apply refuses a plan with nothing selected.
func TestEditAppliesThePlanRulesAndKeepsNoDraft(t *testing.T) {
	s, _, _ := editing(t)
	ctx := context.Background()
	ask := &migratev1.Ask{Source: "notes", Text: "the export"}
	edit := func(kind migratev1.EditKind, key, option, settle string) (*migratev1.EditResponse, error) {
		return s.Edit(ctx, &migratev1.EditRequest{Profile: "default", Ask: ask, Key: key, Kind: kind, Option: option, Settle: settle})
	}
	taken, err := edit(migratev1.EditKind_EDIT_KIND_TAKE, "setting/a", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if choice := taken.GetAsk().GetChoices()["setting/a"]; !choice.GetTake() || choice.GetSettle() != "rename" {
		t.Errorf("the Ask after taking a conflicting item chooses %v, want it taken and renamed", choice)
	}
	if item := itemOf(t, taken.GetPlan(), "setting/a"); !item.GetComes() || item.GetSettle() != "rename" ||
		!strings.Contains(taken.GetSaid(), "under a new name") {
		t.Errorf("the plan after taking a conflicting item = %v, said %q", item, taken.GetSaid())
	}
	ask = taken.GetAsk()
	settled, err := edit(migratev1.EditKind_EDIT_KIND_SETTLE, "setting/a", "", "")
	if err != nil || itemOf(t, settled.GetPlan(), "setting/a").GetSettle() != "replace" {
		t.Fatalf("settling the next way = %v, %v, want replace", settled, err)
	}
	for _, refused := range []struct {
		kind              migratev1.EditKind
		key, option, want string
	}{
		{migratev1.EditKind_EDIT_KIND_TAKE, "setting/r", "", "Not allowed here."},
		{migratev1.EditKind_EDIT_KIND_TAKE, "setting/none", "", "no item setting/none"},
		{migratev1.EditKind_EDIT_KIND_SETTLE, "setting/b", "", "no conflict to resolve"},
		{migratev1.EditKind_EDIT_KIND_PART, "", "sessions", "no option named sessions"},
	} {
		if _, err := edit(refused.kind, refused.key, refused.option, ""); connect.CodeOf(err) != connect.CodeFailedPrecondition ||
			!strings.Contains(err.Error(), refused.want) {
			t.Errorf("edit %v of %s%s = %v, want FailedPrecondition saying %q", refused.kind, refused.key, refused.option, err, refused.want)
		}
	}
	if _, err := edit(migratev1.EditKind_EDIT_KIND_UNSPECIFIED, "setting/a", "", ""); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("an unnamed edit = %v, want InvalidArgument", err)
	}
	off, err := edit(migratev1.EditKind_EDIT_KIND_PART, "setting/b", "", "")
	if err != nil || !slices.Contains(off.GetAsk().GetWithout(), "settings") || len(off.GetAsk().GetChoices()) != 0 {
		t.Fatalf("turning the settings part off = %v, %v", off, err)
	}
	for _, item := range off.GetPlan().GetItems() {
		if item.GetComes() {
			t.Errorf("%s comes after its part was turned off", item.GetKey())
		}
	}
	err = s.Apply(ctx, &migratev1.ApplyRequest{Profile: "default", Ask: off.GetAsk()}, migratev1connect.MigrateServiceApplyServerStream{})
	if connect.CodeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), "No item of the plan is selected") {
		t.Errorf("Apply with nothing selected = %v, want FailedPrecondition", err)
	}
}

// TestTakeOfAConflictingItemImportsIt verifies that /migrate run with --take of an item that conflicts with the profile imports it with
// the first resolution it offers, where taking it used to keep the profile's value and import nothing.
func TestTakeOfAConflictingItemImportsIt(t *testing.T) {
	s, _, cfg := editing(t)
	profiled := cfg.In("default")
	v := &Verbs{migrate: s.migrate}
	said, err := v.Run(context.Background(), profiled, From{Own: true, Here: true}, "run tool --take setting/a --leave setting/b")
	if err != nil || !strings.Contains(said, "1 item succeeded") {
		t.Fatalf("/migrate run tool --take setting/a = %q, %v, want the conflicting item imported", said, err)
	}
	record, err := migrate.Read(profiled)
	if err != nil {
		t.Fatal(err)
	}
	last, ok := record.Last("tool", filepath.Join(filepath.Dir(cfg.Dir()), ".tool"))
	if !ok || last.Things["setting/a"].Landed == nil || last.Things["setting/b"].Landed != nil {
		t.Fatalf("import record = %+v, want setting/a landed and setting/b left", last)
	}
	if _, err := v.Run(context.Background(), profiled, From{Own: true, Here: true}, "plan tool --settle setting/a=merge"); err == nil ||
		!strings.Contains(err.Error(), "cannot be settled by merge") {
		t.Errorf("/migrate plan with a way the item does not offer = %v, want it refused", err)
	}
	if said, err := v.Run(context.Background(), profiled, From{Own: true, Here: true}, "plan tool --settle setting/a=replace"); err != nil ||
		!strings.Contains(said, "overwriting a is y") {
		t.Errorf("/migrate plan --settle setting/a=replace = %q, %v, want it replacing the profile's value", said, err)
	}
}

// TestWatchSendsTheRecordThenEachChange verifies that MigrateService.Watch sends what the import record holds, then listed, then each
// import as it is written, until it is done.
func TestWatchSendsTheRecordThenEachChange(t *testing.T) {
	s, srv, cfg := editing(t)
	local := migratev1connect.NewMigrateServiceClient(client.InProcess(srv.Services, client.NewIdentity("default")))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stream, err := local.Watch(ctx, &migratev1.WatchRequest{Profile: "default"})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	received := make(chan *migratev1.WatchResponse, 16)
	go func() {
		defer close(received)
		for {
			got, err := stream.Receive()
			if err != nil {
				return
			}
			received <- got
		}
	}()
	next := func(what string) *migratev1.WatchResponse {
		t.Helper()
		select {
		case got, ok := <-received:
			if !ok {
				t.Fatalf("the watch ended before %s", what)
			}
			return got
		case <-time.After(10 * time.Second):
			t.Fatalf("no message came for %s", what)
		}
		return nil
	}
	if first := next("the end of the record"); !first.GetListed() {
		t.Fatalf("first message of an empty record = %v, want listed", first)
	}
	ask := migrate.Ask{Source: "notes", Text: "the export", Choices: map[string]migrate.Choice{"setting/a": {Take: true}}}
	if _, err := s.migrate.Apply(t.Context(), cfg.In("default"), ask, "", nil); err != nil {
		t.Fatal(err)
	}
	for {
		imported := next("the import").GetImported()
		if imported == nil {
			t.Fatal("a message other than an import came while importing")
		}
		if imported.GetSource() != "notes" {
			t.Fatalf("import = %v, want one from notes", imported)
		}
		if imported.GetState() == migrate.Done {
			if imported.GetLanded() != 2 {
				t.Errorf("finished import = %v, want 2 items landed", imported)
			}
			break
		}
	}
}
