package server

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

type guardedStore struct {
	sessions.Store
	rows         map[string]*sessionsv1.Session
	tip          string
	tipErr       error
	chain        []string
	lineageErr   error
	convMembers  []string
	convErr      error
	footprint    authority.Footprint
	footprintErr error
	delegates    []string
	delegatesErr error
	mutated      int
	pruned       []string
}

func (g *guardedStore) Stores() map[string]sessions.Store {
	return map[string]sessions.Store{"sqlite": g}
}

func (g *guardedStore) Get(_ context.Context, id string) (*sessionsv1.Session, error) {
	if row := g.rows[id]; row != nil {
		return proto.CloneOf(row), nil
	}
	return nil, sessions.ErrNotFound
}

func (g *guardedStore) Tip(_ context.Context, id string) (string, error) {
	if g.tipErr != nil {
		return "", g.tipErr
	}
	if g.tip != "" {
		return g.tip, nil
	}
	return id, nil
}

func (g *guardedStore) Lineage(_ context.Context, _ string) ([]string, error) {
	if g.lineageErr != nil {
		return nil, g.lineageErr
	}
	return slices.Clone(g.chain), nil
}

func (g *guardedStore) Delegates(_ context.Context, _ string) ([]string, error) {
	if g.delegatesErr != nil {
		return nil, g.delegatesErr
	}
	return slices.Clone(g.delegates), nil
}

func (g *guardedStore) CountPrune(context.Context, *sessionsv1.Filter) (*sessionsv1.PruneCounts, error) {
	return &sessionsv1.PruneCounts{Matches: int64(len(g.rows))}, nil
}

func (g *guardedStore) PruneGuarded(_ context.Context, _ *sessionsv1.PruneRequest, allow func(id string) bool) (*sessionsv1.PruneResponse, error) {
	out := &sessionsv1.PruneResponse{}
	for id, row := range g.rows {
		if allow(id) {
			g.pruned = append(g.pruned, id)
			out.DeletedIds = append(out.DeletedIds, id)
			out.Sessions = append(out.Sessions, proto.CloneOf(row))
			out.Deleted++
		}
	}
	return out, nil
}

func (g *guardedStore) Epochs() authority.Epochs             { return guardedEpochs{} }
func (g *guardedStore) Bindings() authority.Bindings         { return guardedBindings{g: g} }
func (g *guardedStore) Runtime() authority.Runtime           { return guardedRuntime{g: g} }
func (g *guardedStore) Coordination() authority.Coordination { return chainedCoordination{} }

type guardedEpochs struct{}

func (guardedEpochs) BeginEpoch(context.Context, string) (authority.Epoch, error) { return 1, nil }
func (guardedEpochs) CurrentEpoch(context.Context) (authority.Epoch, bool, error) {
	return 1, true, nil
}

type guardedBindings struct {
	authority.Bindings
	g *guardedStore
}

func (b guardedBindings) ConversationIDs(context.Context, string) ([]string, error) {
	if b.g.convErr != nil {
		return nil, b.g.convErr
	}
	return slices.Clone(b.g.convMembers), nil
}

type guardedRuntime struct {
	authority.Runtime
	g *guardedStore
}

func (r guardedRuntime) DeleteFootprint(context.Context, string, *authority.OwnerRule) (authority.Footprint, error) {
	if r.g.footprintErr != nil {
		return authority.Footprint{}, r.g.footprintErr
	}
	return r.g.footprint, nil
}

func (r guardedRuntime) Mutate(_ context.Context, _ authority.Epoch, m authority.Mutation) (authority.Mutated, error) {
	r.g.mutated++
	switch cmd := m.Command.(type) {
	case authority.Rename:
		return authority.Mutated{Result: map[string]any{"title": cmd.Title}}, nil
	case authority.Delete:
		return authority.Mutated{Result: map[string]any{"deleted_ids": []any{m.Session}}}, nil
	default:
		return authority.Mutated{Result: map[string]any{"session_id": m.Session}}, nil
	}
}

func guardedService(t *testing.T, store *guardedStore, guard func(context.Context, string) error) *service {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	host := sessions.New(cfg, nil)
	host.Register(store)
	host.Guarding(guard)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	return &service{config: cfg, sessions: host}
}

func TestWriteGuardsFailClosedOnStoreReadErrors(t *testing.T) {
	ctx := t.Context()
	allowAll := func(context.Context, string) error { return nil }
	boom := errors.New("database read failed")

	newStore := func() *guardedStore {
		return &guardedStore{rows: map[string]*sessionsv1.Session{
			"s1": {Id: "s1", Profile: "default", Title: "Base"},
		}}
	}

	t.Run("Lineage error refuses Rename", func(t *testing.T) {
		st := newStore()
		st.lineageErr = boom
		srv := guardedService(t, st, allowAll)
		if _, err := srv.Rename(ctx, &sessionsv1.RenameRequest{Id: "s1", Title: "New"}); !errors.Is(err, boom) {
			t.Fatalf("Rename error = %v, want %v", err, boom)
		}
		if st.mutated != 0 {
			t.Fatalf("Mutate called %d times after Lineage error, want 0", st.mutated)
		}
	})

	t.Run("Tip error refuses Rename", func(t *testing.T) {
		st := newStore()
		st.tipErr = boom
		srv := guardedService(t, st, allowAll)
		if _, err := srv.Rename(ctx, &sessionsv1.RenameRequest{Id: "s1", Title: "New"}); !errors.Is(err, boom) {
			t.Fatalf("Rename error = %v, want %v", err, boom)
		}
		if st.mutated != 0 {
			t.Fatalf("Mutate called %d times after Tip error, want 0", st.mutated)
		}
	})

	t.Run("ConversationIDs error refuses Mark", func(t *testing.T) {
		st := newStore()
		st.convErr = boom
		srv := guardedService(t, st, allowAll)
		if _, err := srv.Mark(ctx, &sessionsv1.MarkRequest{Id: "s1", Pinned: new(true)}); !errors.Is(err, boom) {
			t.Fatalf("Mark error = %v, want %v", err, boom)
		}
		if st.mutated != 0 {
			t.Fatalf("Mutate called %d times after ConversationIDs error, want 0", st.mutated)
		}
	})

	t.Run("DeleteFootprint error refuses Delete and blocks Prune", func(t *testing.T) {
		st := newStore()
		st.footprintErr = boom
		srv := guardedService(t, st, allowAll)
		if _, err := srv.Delete(ctx, &sessionsv1.DeleteRequest{Id: "s1"}); !errors.Is(err, boom) {
			t.Fatalf("Delete error = %v, want %v", err, boom)
		}
		if st.mutated != 0 {
			t.Fatalf("Mutate called %d times after DeleteFootprint error, want 0", st.mutated)
		}
		pruned, err := srv.Prune(ctx, &sessionsv1.PruneRequest{Filter: &sessionsv1.Filter{}, Every: true})
		if err != nil {
			t.Fatal(err)
		}
		if len(st.pruned) != 0 || pruned.GetOwned() != 1 || !slices.Equal(pruned.GetSkipped(), []string{"s1"}) {
			t.Fatalf("Prune with DeleteFootprint error = (%v, pruned=%v), want skipped [s1] and nothing pruned", pruned, st.pruned)
		}
	})

	t.Run("Delegates error refuses Delete and blocks Prune", func(t *testing.T) {
		st := newStore()
		st.delegatesErr = boom
		srv := guardedService(t, st, allowAll)
		if _, err := srv.Delete(ctx, &sessionsv1.DeleteRequest{Id: "s1"}); !errors.Is(err, boom) {
			t.Fatalf("Delete error = %v, want %v", err, boom)
		}
		if st.mutated != 0 {
			t.Fatalf("Mutate called %d times after Delegates error, want 0", st.mutated)
		}
		pruned, err := srv.Prune(ctx, &sessionsv1.PruneRequest{Filter: &sessionsv1.Filter{}, Every: true})
		if err != nil {
			t.Fatal(err)
		}
		if len(st.pruned) != 0 || pruned.GetOwned() != 1 || !slices.Equal(pruned.GetSkipped(), []string{"s1"}) {
			t.Fatalf("Prune with Delegates error = (%v, pruned=%v), want skipped [s1] and nothing pruned", pruned, st.pruned)
		}
	})

	t.Run("ErrNotFound from guard expansion allows writes", func(t *testing.T) {
		st := newStore()
		st.tipErr = sessions.ErrNotFound
		st.lineageErr = sessions.ErrNotFound
		st.convErr = sessions.ErrNotFound
		st.footprintErr = sessions.ErrNotFound
		st.delegatesErr = sessions.ErrNotFound
		srv := guardedService(t, st, allowAll)

		if _, err := srv.Rename(ctx, &sessionsv1.RenameRequest{Id: "s1", Title: "Renamed"}); err != nil {
			t.Fatalf("Rename with ErrNotFound expansion failed: %v", err)
		}
		if _, err := srv.Mark(ctx, &sessionsv1.MarkRequest{Id: "s1", Pinned: new(true)}); err != nil {
			t.Fatalf("Mark with ErrNotFound expansion failed: %v", err)
		}
		if _, err := srv.Delete(ctx, &sessionsv1.DeleteRequest{Id: "s1"}); err != nil {
			t.Fatalf("Delete with ErrNotFound expansion failed: %v", err)
		}
		if st.mutated != 3 {
			t.Fatalf("Mutate called %d times, want 3", st.mutated)
		}
		pruned, err := srv.Prune(ctx, &sessionsv1.PruneRequest{Filter: &sessionsv1.Filter{}, Every: true})
		if err != nil || !slices.Equal(st.pruned, []string{"s1"}) || pruned.GetDeleted() != 1 {
			t.Fatalf("Prune with ErrNotFound expansion = (%v, %v, pruned=%v), want s1 pruned", pruned, err, st.pruned)
		}
	})

	t.Run("guard refusing a chain member refuses the write", func(t *testing.T) {
		st := newStore()
		st.chain = []string{"s1", "s-ancestor"}
		refusal := connect.NewError(connect.CodeFailedPrecondition, "ancestor held")
		srv := guardedService(t, st, func(_ context.Context, id string) error {
			if id == "s-ancestor" {
				return refusal
			}
			return nil
		})
		if _, err := srv.Rename(ctx, &sessionsv1.RenameRequest{Id: "s1", Title: "Blocked"}); !errors.Is(err, refusal) {
			t.Fatalf("Rename when chain member is guarded = %v, want %v", err, refusal)
		}
		if st.mutated != 0 {
			t.Fatalf("Mutate called %d times when chain member refused, want 0", st.mutated)
		}
	})
}
