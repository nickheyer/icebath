package server

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"google.golang.org/protobuf/proto"

	worktreesv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/worktrees/v1"
)

// sentOnce verifies that a request sent twice with the same request ID takes effect once and gets the first answer the second time, and
// that the same request with another request ID, and with none, takes effect again. undo puts back what a request that took effect
// changed, so every request that runs takes effect again and one answered from its receipt leaves what undo put back. effects counts
// what the requests did, or tells whether the change they make is in place.
func sentOnce[T proto.Message](t *testing.T, what string, send func(id string) (T, error), effects func() int, undo func()) {
	t.Helper()
	before := effects()
	first, err := send("request-a")
	if err != nil {
		t.Fatalf("%s: the first request = %v", what, err)
	}
	if effects() == before {
		t.Fatalf("%s: the first request took no effect", what)
	}
	undo()
	held := effects()
	again, err := send("request-a")
	if err != nil || !proto.Equal(first, again) {
		t.Errorf("%s: the request sent again with its request ID = %v, %v, want the first answer %v", what, again, err, first)
	}
	if effects() != held {
		t.Fatalf("%s: the request sent again with its request ID took effect again", what)
	}
	for _, id := range []string{"request-b", ""} {
		held := effects()
		if _, err := send(id); err != nil {
			t.Fatalf("%s: the request with request ID %q = %v, want it run again", what, id, err)
		}
		if effects() == held {
			t.Fatalf("%s: the request with request ID %q took no effect, want it run again", what, id)
		}
		undo()
	}
}

// answeredOnce verifies that a request sent twice with the same request ID gets the first answer the second time, also after change
// took away what the request acts on, and that the same request with another request ID, and with none, runs again and is answered for
// what the first one left.
func answeredOnce[T proto.Message](t *testing.T, what string, send func(id string) (T, error), change func()) {
	t.Helper()
	first, err := send("request-a")
	if err != nil {
		t.Fatalf("%s: the first request = %v", what, err)
	}
	change()
	again, err := send("request-a")
	if err != nil || !proto.Equal(first, again) {
		t.Errorf("%s: the request sent again with its request ID = %v, %v, want the first answer %v", what, again, err, first)
	}
	for _, id := range []string{"request-b", ""} {
		if answer, err := send(id); err == nil && proto.Equal(answer, first) {
			t.Errorf("%s: the request with request ID %q answered %v as the first one did, want it run again", what, id, answer)
		}
	}
}

// gitIn runs git with args in dir and fails the test when git fails.
func gitIn(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

// TestWorktreeChangesAnswerARepeatOnce verifies, for every worktree call that takes a request ID, that a request sent again with the same
// request ID gets the first answer and does nothing twice, and that the same request with another request ID, and with none, acts again.
func TestWorktreeChangesAnswerARepeatOnce(t *testing.T) {
	h := newHarness(t)
	ctx := t.Context()
	// must fails the test when a step that sets up a check was refused.
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	// trees counts the worktrees git lists for the repository of dir, the main one included.
	trees := func(dir string) int {
		t.Helper()
		listed, err := h.client.List(ctx, &worktreesv1.ListRequest{Directory: dir})
		must(err)
		return len(listed.GetLines())
	}
	nothing := func() {}

	made := repository(t)
	sentOnce(t, "Create", func(id string) (*worktreesv1.CreateResponse, error) {
		return h.client.Create(ctx, &worktreesv1.CreateRequest{Directory: made, RequestId: id})
	}, func() int { return trees(made) }, nothing)

	pruned := repository(t)
	gone := filepath.Join(t.TempDir(), "gone")
	// lost adds a worktree of the repository outside it and deletes its folder, so git keeps an entry for a worktree that is gone.
	lost := func() {
		t.Helper()
		gitIn(t, pruned, "worktree", "add", "--detach", gone)
		must(os.RemoveAll(gone))
	}
	lost()
	sentOnce(t, "Prune", func(id string) (*worktreesv1.PruneResponse, error) {
		return h.client.Prune(ctx, &worktreesv1.PruneRequest{Directory: pruned, Sweep: true, TreesOnly: true, RequestId: id})
	}, func() int { return -trees(pruned) }, lost)

	opened := repository(t)
	opener := h.session(t, opened, "testapp")
	opening := func(id string) (*worktreesv1.OpenResponse, error) {
		return h.client.Open(ctx, &worktreesv1.OpenRequest{SessionId: opener.GetId(), RequestId: id})
	}
	before := trees(opened)
	first, err := opening("request-a")
	if err != nil || trees(opened) != before+1 {
		t.Fatalf("the first Open = %v, %v, want one worktree made", first, err)
	}
	again, err := opening("request-a")
	if err != nil || !proto.Equal(first, again) || trees(opened) != before+1 {
		t.Errorf("Open sent again with its request ID = %v, %v, want the first answer %v and no other worktree", again, err, first)
	}
	for _, id := range []string{"request-b", ""} {
		if answer, err := opening(id); err == nil && proto.Equal(answer, first) {
			t.Errorf("Open with request ID %q answered %v as the first one did, want it run again", id, answer)
		}
	}

	entered := repository(t)
	waiting, err := h.client.Create(ctx, &worktreesv1.CreateRequest{Directory: entered, Name: "waiting"})
	must(err)
	enterer := h.session(t, entered, "testapp")
	answeredOnce(t, "Enter", func(id string) (*worktreesv1.EnterResponse, error) {
		return h.client.Enter(ctx, &worktreesv1.EnterRequest{SessionId: enterer.GetId(), Tree: waiting.GetTree(), RequestId: id})
	}, nothing)

	settled := repository(t)
	kept, err := h.client.Create(ctx, &worktreesv1.CreateRequest{Directory: settled, Name: "kept"})
	must(err)
	answeredOnce(t, "Settle", func(id string) (*worktreesv1.SettleResponse, error) {
		return h.client.Settle(ctx, &worktreesv1.SettleRequest{Tree: kept.GetTree(), Choice: "keep", RequestId: id})
	}, nothing)

	finished := repository(t)
	finisher := h.session(t, finished, "testapp")
	_, err = h.client.Open(ctx, &worktreesv1.OpenRequest{SessionId: finisher.GetId(), Name: "finished"})
	must(err)
	answeredOnce(t, "Finish", func(id string) (*worktreesv1.FinishResponse, error) {
		return h.client.Finish(ctx, &worktreesv1.FinishRequest{SessionId: finisher.GetId(), Choice: "keep", RequestId: id})
	}, nothing)

	recreated := repository(t)
	resumed := h.session(t, recreated, "testapp")
	working, err := h.client.Open(ctx, &worktreesv1.OpenRequest{SessionId: resumed.GetId(), Name: "removed"})
	must(err)
	must(os.RemoveAll(working.GetTree().GetPath()))
	answeredOnce(t, "Recreate", func(id string) (*worktreesv1.RecreateResponse, error) {
		return h.client.Recreate(ctx, &worktreesv1.RecreateRequest{SessionId: resumed.GetId(), RequestId: id})
	}, nothing)

	restored := repository(t)
	shelved := &worktreesv1.Tree{Path: filepath.Join(restored, ".worktrees", "shelved"), Branch: "icebath/shelved", Repo: restored}
	gitIn(t, restored, "worktree", "add", "-b", shelved.GetBranch(), shelved.GetPath())
	must(os.WriteFile(filepath.Join(shelved.GetPath(), "notes.txt"), []byte("notes\n"), 0o644))
	_, err = h.client.Settle(ctx, &worktreesv1.SettleRequest{Tree: shelved, Choice: "archive"})
	must(err)
	audited, err := h.client.Audit(ctx, &worktreesv1.AuditRequest{Directory: restored})
	must(err)
	if len(audited.GetArchives()) != 1 {
		t.Fatalf("archives after archiving the worktree = %v, want one", audited.GetArchives())
	}
	name := audited.GetArchives()[0].GetName()
	answeredOnce(t, "Restore", func(id string) (*worktreesv1.RestoreResponse, error) {
		return h.client.Restore(ctx, &worktreesv1.RestoreRequest{Directory: restored, Name: name, RequestId: id})
	}, nothing)
}
