package worktrees

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"

	"github.com/lotekrelay/icebath/v2/internal/config"
	worktreesconfig "github.com/lotekrelay/icebath/v2/internal/worktrees/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	worktreesv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/worktrees/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/worktrees/v1/worktreesv1connect"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// calling answers Status by running do with the context of the call, which the server counts as one from this computer.
type calling struct {
	worktreesv1connect.UnimplementedWorktreeServiceHandler
	do func(ctx context.Context)
}

func (c calling) Status(ctx context.Context, _ *worktreesv1.StatusRequest) (*worktreesv1.StatusResponse, error) {
	c.do(ctx)
	return &worktreesv1.StatusResponse{}, nil
}

// local runs do with the context of an in-process call, the way a client on the server's computer reaches the server.
func local(t *testing.T, do func(ctx context.Context)) {
	t.Helper()
	services := connect.NewServer()
	worktreesv1connect.RegisterWorktreeServiceHandler(services, calling{do: do})
	client := worktreesv1connect.NewWorktreeServiceClient(connect.NewClient(connectinprocess.New(services)))
	if _, err := client.Status(t.Context(), &worktreesv1.StatusRequest{}); err != nil {
		t.Fatal(err)
	}
}

// ownedRepo returns a test host with fetching turned off and a repository whose main branch has one commit.
func ownedRepo(t *testing.T) (*Worktrees, *config.Config, *scratch) {
	t.Helper()
	w, cfg := newTestWorktrees(t)
	if err := cfg.Set(worktreesconfig.Sync, false); err != nil {
		t.Fatal(err)
	}
	s := newScratch(t)
	s.point("refs/heads/main", s.commit("base", "", 48*time.Hour))
	return w, cfg, s
}

// sessionIn creates a session of the default profile working in dir.
func sessionIn(t *testing.T, w *Worktrees, cfg *config.Config, dir string) *sessionsv1.Session {
	t.Helper()
	store, err := w.sessions.Of(cfg)
	if err != nil {
		t.Fatal(err)
	}
	session, err := store.Create(t.Context(), &sessionsv1.Session{Directory: dir, Profile: "default", Source: "testapp"})
	if err != nil {
		t.Fatal(err)
	}
	return session
}

// ownedTree makes a worktree named name in s's repository for a new session working in it, and returns both.
func ownedTree(t *testing.T, w *Worktrees, cfg *config.Config, s *scratch, name string) (Owned, *sessionsv1.Session) {
	t.Helper()
	made := w.create(t.Context(), cfg, s.dir, Request{Name: name, Started: true}, false, func(string) {})
	if made == nil {
		t.Fatalf("create(%s) returned nil", name)
	}
	session := sessionIn(t, w, cfg, made.Path)
	w.Own(cfg, *made, session)
	return *made, session
}

// TestOwnTreeFollowsTheValueInUse verifies a create request that leaves the choice open follows tools.worktrees.own_tree as resolved,
// references included, and a request that chooses overrides it.
func TestOwnTreeFollowsTheValueInUse(t *testing.T) {
	_, cfg := newTestWorktrees(t)
	yes, no := true, false
	if Wanted(cfg, nil) {
		t.Error("Wanted(nil) = true with the default setting, want false")
	}
	if !Wanted(cfg, &yes) || Wanted(cfg, &no) {
		t.Error("Wanted does not follow the request's own choice")
	}
	if err := cfg.Set(worktreesconfig.Own, "${ICEBATH_TEST_OWN_TREE}"); err != nil {
		t.Fatal(err)
	}
	for value, want := range map[string]bool{"true": true, "false": false} {
		t.Setenv("ICEBATH_TEST_OWN_TREE", value)
		if got := Wanted(cfg, nil); got != want {
			t.Errorf("Wanted(nil) with own_tree resolving to %s = %v, want %v", value, got, want)
		}
		if Wanted(cfg, &no) {
			t.Errorf("Wanted(false) with own_tree resolving to %s = true, want the request's false", value)
		}
	}
}

// TestBeginMakesTheTreeANewSessionStartsIn verifies Begin makes a tree from a folder of the repository, that Own gives it to the new
// session, and that the session's data then says it runs in that tree.
func TestBeginMakesTheTreeANewSessionStartsIn(t *testing.T) {
	w, cfg, s := ownedRepo(t)
	yes := true
	var made *Owned
	local(t, func(ctx context.Context) {
		var err error
		if made, err = w.Begin(ctx, cfg, s.dir, &yes, "feature"); err != nil {
			t.Errorf("Begin() error = %v", err)
		}
	})
	if made == nil || !fsx.IsDir(made.Path) || made.Branch != "icebath/feature" || !made.Started {
		t.Fatalf("Begin() = %+v, want a started tree on icebath/feature", made)
	}
	session := sessionIn(t, w, cfg, made.Path)
	w.Own(cfg, *made, session)
	owned := w.Of(cfg, session.GetId())
	if len(owned) != 1 || owned[0].Path != made.Path || !owned[0].Started || owned[0].From == "" {
		t.Fatalf("Of() = %+v, want the started tree with what it branched from", owned)
	}
	w.Mark(session)
	got := session.GetWorktree()
	if got == nil || got.GetPath() != made.Path || got.GetBranch() != made.Branch || !got.GetPresent() || !got.GetStarted() {
		t.Fatalf("Mark() worktree = %v, want the present started tree %s", got, made.Path)
	}
	other := sessionIn(t, w, cfg, s.dir)
	w.Mark(other)
	if other.GetWorktree() != nil {
		t.Errorf("Mark() gave a session outside any tree of its own the worktree %v", other.GetWorktree())
	}
}

// TestBeginRefusesOnlyWhatWasAskedFor verifies a request that asks for a tree outside a repository is refused, the setting alone is not,
// and a caller that is not on the server's computer is refused.
func TestBeginRefusesOnlyWhatWasAskedFor(t *testing.T) {
	w, cfg := newTestWorktrees(t)
	plain := t.TempDir()
	yes := true
	local(t, func(ctx context.Context) {
		if _, err := w.Begin(ctx, cfg, plain, &yes, ""); connect.CodeOf(err) != connect.CodeFailedPrecondition {
			t.Errorf("Begin(asked) outside a repository error = %v, want FailedPrecondition", err)
		}
	})
	if err := cfg.Set(worktreesconfig.Own, true); err != nil {
		t.Fatal(err)
	}
	local(t, func(ctx context.Context) {
		if made, err := w.Begin(ctx, cfg, plain, nil, ""); made != nil || err != nil {
			t.Errorf("Begin(setting) outside a repository = (%v, %v), want no tree and no error", made, err)
		}
	})
	if _, err := w.Begin(t.Context(), cfg, plain, &yes, ""); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Errorf("Begin() from a caller that is not on this computer error = %v, want PermissionDenied", err)
	}
	if made, err := w.Begin(t.Context(), cfg, plain, nil, ""); made != nil || err != nil {
		t.Errorf("Begin(setting) from a caller that is not on this computer = (%v, %v), want no tree and no error", made, err)
	}
}

// TestEndedSettlesByTheServersRule verifies the end of a session removes its clean tree, keeps the one with uncommitted changes, records
// both outcomes, and leaves everything alone when the server stops.
func TestEndedSettlesByTheServersRule(t *testing.T) {
	w, cfg, s := ownedRepo(t)
	clean, session := ownedTree(t, w, cfg, s, "clean")
	if lines := w.Ended(t.Context(), cfg, session.GetId(), endedByStop, ""); len(lines) != 0 || !fsx.IsDir(clean.Path) {
		t.Fatalf("Ended(shutdown) = %v and removed the tree, want nothing done", lines)
	}
	w.Ended(t.Context(), cfg, session.GetId(), "client_close", "")
	if fsx.IsDir(clean.Path) {
		t.Error("Ended() kept the clean tree, want it removed")
	}
	owned := w.Of(cfg, session.GetId())
	if len(owned) != 1 || owned[0].Settled == nil || owned[0].Settled.Outcome != OutcomeRemoved {
		t.Fatalf("Of() after the end = %+v, want the clean tree recorded as removed", owned)
	}

	dirty, other := ownedTree(t, w, cfg, s, "dirty")
	if err := os.WriteFile(filepath.Join(dirty.Path, "work.txt"), []byte("work\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	w.Ended(t.Context(), cfg, other.GetId(), "client_close", "")
	if !fsx.IsDir(dirty.Path) {
		t.Fatal("Ended() removed the tree with uncommitted changes, want it kept")
	}
	owned = w.Of(cfg, other.GetId())
	if len(owned) != 1 || owned[0].Settled == nil || owned[0].Settled.Outcome != OutcomeKept || owned[0].Settled.Reason != "uncommitted changes" {
		t.Fatalf("Of() after the end = %+v, want the tree recorded as kept for its uncommitted changes", owned)
	}
}

// TestEndedHandsTheTreeToTheSessionThatTookItsPlace verifies a session replaced by a new one in the same tree passes the tree on.
func TestEndedHandsTheTreeToTheSessionThatTookItsPlace(t *testing.T) {
	w, cfg, s := ownedRepo(t)
	tree, old := ownedTree(t, w, cfg, s, "carried")
	next := sessionIn(t, w, cfg, tree.Path)
	w.Ended(t.Context(), cfg, old.GetId(), "new_session", next.GetId())
	if !fsx.IsDir(tree.Path) {
		t.Fatal("Ended() removed the tree the replacing session works in")
	}
	if owned := w.Of(cfg, next.GetId()); len(owned) != 1 || owned[0].Path != tree.Path {
		t.Fatalf("Of(replacing session) = %+v, want the tree", owned)
	}
	if owned := w.Of(cfg, old.GetId()); len(owned) != 0 {
		t.Errorf("Of(ended session) = %+v, want none", owned)
	}
}

// TestFinishLeavesChangedTreesPending verifies Finish removes clean trees, marks a tree with work pending, settles a tree by the choice
// given for its path, and refuses a choice it does not know.
func TestFinishLeavesChangedTreesPending(t *testing.T) {
	w, cfg, s := ownedRepo(t)
	first, session := ownedTree(t, w, cfg, s, "first")
	second := w.create(t.Context(), cfg, s.dir, Request{Name: "second", Session: session.GetId()}, false, func(string) {})
	if second == nil {
		t.Fatal("create(second) returned nil")
	}
	if err := os.WriteFile(filepath.Join(first.Path, "work.txt"), []byte("work\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Finish(t.Context(), cfg, session.GetId(), nil, "merge", func(string) {}); err == nil {
		t.Fatal("Finish(merge) error = nil, want the choice refused")
	}
	done, err := w.Finish(t.Context(), cfg, session.GetId(), nil, "", func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	if len(done) != 2 || done[0].Path != second.Path || done[1].Path != first.Path {
		t.Fatalf("Finish() = %+v, want the second tree, then the first", done)
	}
	if fsx.IsDir(second.Path) || done[0].Settled.Outcome != OutcomeRemoved || done[0].Pending != "" {
		t.Errorf("Finish() second tree = %+v, want it removed and not pending", done[0])
	}
	if !fsx.IsDir(first.Path) || done[1].Pending != "dirty" {
		t.Errorf("Finish() first tree = %+v, want it kept and pending for its uncommitted changes", done[1])
	}
	done, err = w.Finish(t.Context(), cfg, session.GetId(), map[string]string{first.Path: ExitDiscard}, "", func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	if fsx.IsDir(first.Path) {
		t.Error("Finish(discard) kept the tree, want it removed")
	}
	if outcome := done[len(done)-1].Settled.Outcome; outcome != OutcomeDiscarded {
		t.Errorf("Finish(discard) outcome = %s, want %s", outcome, OutcomeDiscarded)
	}
	if _, err := w.Finish(t.Context(), cfg, session.GetId(), map[string]string{t.TempDir(): ExitKeep}, "", func(string) {}); err == nil {
		t.Error("Finish() with a path that is not one of the session's trees error = nil, want it refused")
	}
}

// TestDeletedSessionsOwnNothing verifies a deleted session's clean tree goes and its kept tree is owned by nobody, while an archived
// session keeps owning its tree.
func TestDeletedSessionsOwnNothing(t *testing.T) {
	w, cfg, s := ownedRepo(t)
	kept, gone := ownedTree(t, w, cfg, s, "kept")
	if err := os.WriteFile(filepath.Join(kept.Path, "work.txt"), []byte("work\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	archived, shelved := ownedTree(t, w, cfg, s, "shelved")
	w.Deleted(t.Context(), cfg, []string{shelved.GetId()}, deletedByArchive)
	if fsx.IsDir(archived.Path) {
		t.Error("Deleted(archive) kept the clean tree, want it removed")
	}
	if owned := w.Of(cfg, shelved.GetId()); len(owned) != 1 {
		t.Errorf("Of(archived session) = %+v, want it still owning its tree", owned)
	}
	w.Deleted(t.Context(), cfg, []string{gone.GetId()}, "delete")
	if !fsx.IsDir(kept.Path) {
		t.Fatal("Deleted() removed the tree with uncommitted changes")
	}
	if owned := w.Of(cfg, gone.GetId()); len(owned) != 0 {
		t.Errorf("Of(deleted session) = %+v, want none", owned)
	}
}

// TestAbandonRemovesTheTreeAndItsNewBranch verifies a tree made for a session that was never created goes with the branch it made, and
// a branch an earlier worktree left stays.
func TestAbandonRemovesTheTreeAndItsNewBranch(t *testing.T) {
	w, cfg, s := ownedRepo(t)
	fresh := w.create(t.Context(), cfg, s.dir, Request{Name: "fresh", Started: true}, false, func(string) {})
	if fresh == nil {
		t.Fatal("create(fresh) returned nil")
	}
	w.Abandon(*fresh)
	if fsx.Lexists(fresh.Path) {
		t.Error("Abandon() left the tree's folder")
	}
	s.branches(nil, []string{"icebath/fresh"})

	s.point("refs/heads/icebath/earlier", s.commit("earlier work", s.git("rev-parse", "main"), time.Hour))
	earlier := w.create(t.Context(), cfg, s.dir, Request{Name: "earlier", Started: true}, false, func(string) {})
	if earlier == nil {
		t.Fatal("create(earlier) returned nil")
	}
	w.Abandon(*earlier)
	if fsx.Lexists(earlier.Path) {
		t.Error("Abandon() left the tree's folder")
	}
	s.branches([]string{"icebath/earlier"}, nil)
}

// TestChoiceRefusesWhatItDoesNotKnow verifies the choices a worktree can be settled with.
func TestChoiceRefusesWhatItDoesNotKnow(t *testing.T) {
	for _, choice := range []string{"", ExitKeep, ExitArchive, ExitDiscard} {
		if err := Choice(choice); err != nil {
			t.Errorf("Choice(%q) error = %v, want nil", choice, err)
		}
	}
	for _, choice := range []string{"merge", "Keep", "remove"} {
		if err := Choice(choice); err == nil {
			t.Errorf("Choice(%q) error = nil, want it refused", choice)
		}
	}
}
