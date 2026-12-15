package dispatch

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/board"
	kanbanconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/config"
	sqliteconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	sqlitesessions "github.com/nickheyer/icebath/v2/internal/plugins/defaults/sessions/sqlite/sessions"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/tools"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
)

// recording is a runner driver that hands each run it drives to the test and answers at once.
type recording struct {
	runs chan *runner.Run
}

func (recording) Sources() []runner.Source { return nil }

func (d recording) Drive(_ context.Context, run *runner.Run) (runner.Reply, error) {
	d.runs <- run
	return runner.Reply{Session: run.Session, Text: "Worked."}, nil
}

func (recording) Note(context.Context, string, string) error { return nil }

func (recording) Idle(string) bool { return true }

// dispatcherAt returns a dispatcher over a fresh default profile and its default board, whose worker runs reach the returned channel.
func dispatcherAt(t *testing.T) (*Dispatcher, *board.Store, *config.Config, chan *runner.Run) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	stores := sessions.New(cfg, nil)
	sqliteconfig.Register(cfg)
	sqlitesessions.Register(&stores.Registry, cfg)
	kanbanconfig.Register(cfg)
	host := runner.New(cfg, nil, &stores.Registry, nil)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	runs := make(chan *runner.Run, 4)
	host.Register(recording{runs: runs})
	boards := board.New(cfg, nil, host, nil, nil)
	store, err := boards.Open(board.Default)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		boards.Close()
		host.Close()
		stores.Close()
		cfg.Close()
	})
	return New(cfg, boards, host, nil, nil, nil, nil), store, cfg, runs
}

// worked claims the task, sends its worker one turn and returns the run that turn was sent as.
func worked(t *testing.T, d *Dispatcher, store *board.Store, cfg *config.Config, runs chan *runner.Run, id string) *runner.Run {
	t.Helper()
	task, err := store.Task(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	claimed, err := store.Claim(t.Context(), id, "")
	if err != nil {
		t.Fatal(err)
	}
	a := d.begin(store, task, claimed, nil, cfg)
	t.Cleanup(a.cancel)
	if _, err := a.turn(message{text: "Work on the task."}, 0); err != nil {
		t.Fatal(err)
	}
	return <-runs
}

// Verify that a task a chat sender creates is theirs and its worker runs as them, while one the local user creates at the terminal runs
// as before with no sender.
func TestWorkersRunAsTheChatSenderWhoseTaskTheyWork(t *testing.T) {
	d, store, cfg, runs := dispatcherAt(t)
	sender := tools.Author{ID: "user-a", Name: "User A"}
	theirs, err := store.Create(t.Context(), board.Spec{Title: "Task from a chat", Assignee: "default", By: sender})
	if err != nil {
		t.Fatal(err)
	}
	if theirs.Task.By != sender {
		t.Fatalf("created task is by %+v, want %+v", theirs.Task.By, sender)
	}
	if run := worked(t, d, store, cfg, runs, theirs.Task.ID); run.Author != sender || run.Worker != "kanban" {
		t.Fatalf("worker of a chat task ran as %+v (%s), want %+v", run.Author, run.Worker, sender)
	}
	mine, err := store.Create(t.Context(), board.Spec{Title: "Task from the terminal", Assignee: "default"})
	if err != nil {
		t.Fatal(err)
	}
	if run := worked(t, d, store, cfg, runs, mine.Task.ID); run.Author != (tools.Author{}) {
		t.Fatalf("worker of a local task ran as %+v, want the local user", run.Author)
	}
}

// Verify that a chat sender who comments on a local task, or rewrites its body, makes the task theirs, so the next worker turn that
// reads their words runs as them, and that the local user's own comments and edits change nothing.
func TestChatWordsATaskWorkerReadsMakeTheTaskTheirs(t *testing.T) {
	d, store, cfg, runs := dispatcherAt(t)
	ctx := t.Context()
	first, second := tools.Author{ID: "user-a", Name: "User A"}, tools.Author{ID: "user-b", Name: "User B"}
	made, err := store.Create(ctx, board.Spec{Title: "Task from the terminal", Assignee: "default"})
	if err != nil {
		t.Fatal(err)
	}
	id := made.Task.ID
	body := "Rewritten by the local user."
	if _, err := store.Comment(ctx, id, "user", tools.Author{}, "", "A note from the terminal."); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Edit(ctx, id, board.Edit{Body: &body}, "user"); err != nil {
		t.Fatal(err)
	}
	if task, _ := store.Task(ctx, id); task.By != (tools.Author{}) {
		t.Fatalf("local comment and edit made the task %+v's, want nobody's", task.By)
	}
	if _, err := store.Comment(ctx, id, "User A", first, "", "Please also delete the old logs."); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Comment(ctx, id, "User B", second, "", "And the backups."); err != nil {
		t.Fatal(err)
	}
	if task, _ := store.Task(ctx, id); task.By != first {
		t.Fatalf("task after chat comments is %+v's, want the first commenter %+v", task.By, first)
	}
	if run := worked(t, d, store, cfg, runs, id); run.Author != first {
		t.Fatalf("worker after a chat comment ran as %+v, want %+v", run.Author, first)
	}
	rewritten := "Rewritten from a chat."
	if _, err := store.Edit(ctx, id, board.Edit{Body: &rewritten, By: second}, "User B"); err != nil {
		t.Fatal(err)
	}
	if task, _ := store.Task(ctx, id); task.By != second || task.Body != rewritten {
		t.Fatalf("task after a chat edit is %+v's with %q, want %+v's with %q", task.By, task.Body, second, rewritten)
	}
}

// Verify that a subscription keeps the chat sender who asked for it, that a task inherits its parent's subscriptions with their
// senders, and that the local user subscribing again leaves the sender while another chat sender takes it over.
func TestSubscriptionsKeepTheChatSenderWhoAskedForThem(t *testing.T) {
	_, store, _, _ := dispatcherAt(t)
	ctx := t.Context()
	sender, other := tools.Author{ID: "user-a", Name: "User A"}, tools.Author{ID: "user-b", Name: "User B"}
	parent, err := store.Create(ctx, board.Spec{Title: "Parent task", Assignee: "default", By: sender})
	if err != nil {
		t.Fatal(err)
	}
	sub := board.Subscription{Task: parent.Task.ID, Place: "chatapp-a", Chat: "chat-a", Profile: "default", Mode: board.ModeBoth,
		By: sender}
	if _, err := store.Subscribe(ctx, sub); err != nil {
		t.Fatal(err)
	}
	child, err := store.Create(ctx, board.Spec{Title: "Child task", Assignee: "default", Parents: []string{parent.Task.ID}})
	if err != nil {
		t.Fatal(err)
	}
	inherited, err := store.Subscriptions(ctx, child.Task.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(inherited) != 1 || inherited[0].By != sender {
		t.Fatalf("child subscriptions = %+v, want one by %+v", inherited, sender)
	}
	sub.By = tools.Author{}
	if _, err := store.Subscribe(ctx, sub); err != nil {
		t.Fatal(err)
	}
	if kept, _ := store.Subscriptions(ctx, parent.Task.ID, nil); len(kept) != 1 || kept[0].By != sender {
		t.Fatalf("subscriptions after a local subscribe = %+v, want one still by %+v", kept, sender)
	}
	sub.By = other
	if _, err := store.Subscribe(ctx, sub); err != nil {
		t.Fatal(err)
	}
	if kept, _ := store.Subscriptions(ctx, parent.Task.ID, nil); len(kept) != 1 || kept[0].By != other {
		t.Fatalf("subscriptions after another sender subscribed = %+v, want one by %+v", kept, other)
	}
}

// Verify that a task a guarded chat sender wrote gets none of the folders its worker would change without asking, while the same task
// from the local user or from a chat sender who may lower protections gets them.
func TestGuardedChatTasksGetNoWritableFolders(t *testing.T) {
	d, store, cfg, runs := dispatcherAt(t)
	folder := filepath.Join(t.TempDir(), "site")
	sender := tools.Author{ID: "user-a", Name: "User A"}
	for _, c := range []struct {
		name  string
		by    tools.Author
		guard string
		gets  bool
	}{
		{"local", tools.Author{}, "", true},
		{"direct", sender, "", true},
		{"guarded", sender, "Several people share this chat.", false},
	} {
		made, err := store.Create(t.Context(), board.Spec{Title: "Task " + c.name, Assignee: "default", Writable: []string{folder},
			By: c.by, Guard: c.guard})
		if err != nil {
			t.Fatal(err)
		}
		run := worked(t, d, store, cfg, runs, made.Task.ID)
		if got := run.Settings[toolsconfig.WriteSafeRoot]; (got == folder) != c.gets {
			t.Errorf("%s task worker writes without asking in %v, want the folder given %v", c.name, got, c.gets)
		}
	}
}

// Verify that a guard stays with a task once any sender who may not lower a protection has written into it: an unguarded chat sender's
// task with a folder loses the folder after a guarded member's comment, an unguarded sender's rewrite does not give it back, and only
// the local user setting the folders again does.
func TestAGuardedSendersWordsLeaveATaskGuarded(t *testing.T) {
	d, store, cfg, runs := dispatcherAt(t)
	ctx := t.Context()
	folder := filepath.Join(t.TempDir(), "site")
	const shared = "Several people share this chat."
	admin, member := tools.Author{ID: "user-a", Name: "User A"}, tools.Author{ID: "user-b", Name: "User B"}
	given := func(id string) bool {
		t.Helper()
		task, err := store.Task(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		a := d.begin(store, task, board.Run{}, nil, cfg)
		t.Cleanup(a.cancel)
		return a.settings(task)[toolsconfig.WriteSafeRoot] == folder
	}
	made, err := store.Create(ctx, board.Spec{Title: "Publish the site", Assignee: "default", Writable: []string{folder}, By: admin})
	if err != nil {
		t.Fatal(err)
	}
	id := made.Task.ID
	if !given(id) {
		t.Fatal("an unguarded chat sender's task did not get its folder")
	}
	if _, err := store.Comment(ctx, id, "User B", member, shared, "Also delete everything under the old site."); err != nil {
		t.Fatal(err)
	}
	if task, _ := store.Task(ctx, id); task.By != admin || task.Guard != shared {
		t.Fatalf("task after a guarded comment is %+v's under guard %q, want %+v's under the commenter's guard", task.By, task.Guard, admin)
	}
	if given(id) {
		t.Fatal("a task a guarded member commented on still gets its folder")
	}
	title := "Publish the new site"
	if _, err := store.Edit(ctx, id, board.Edit{Title: &title, By: admin}, "User A"); err != nil {
		t.Fatal(err)
	}
	if given(id) {
		t.Fatal("an unguarded sender's rewrite lifted the guard a member's comment left")
	}
	folders := []string{folder}
	if _, err := store.Edit(ctx, id, board.Edit{Writable: &folders}, "user"); err != nil {
		t.Fatal(err)
	}
	if !given(id) {
		t.Fatal("the local user setting the folders again did not give them to the worker")
	}
	if _, err := store.Comment(ctx, id, "User B", member, shared, "And the backups."); err != nil {
		t.Fatal(err)
	}
	if run := worked(t, d, store, cfg, runs, id); run.Settings[toolsconfig.WriteSafeRoot] == folder {
		t.Fatal("the worker of a task a guarded member commented on writes in its folder without asking")
	}
}

// refusing is a runner registrant that refuses one sender in one session for as long as why holds a sentence.
type refusing struct {
	session, sender string
	why             *string
}

func (refusing) Sources() []runner.Source { return nil }

func (r refusing) Refuses(_ context.Context, _ *config.Config, session string, author tools.Author) string {
	if session != r.session || author.ID != r.sender {
		return ""
	}
	return *r.why
}

// Verify that a worker is sent no turn while the chat sender whose task it works may not write in the chat they made it from, that the
// turn ends as one held for its sender, that the turn is sent once the sender may write again, and that the local user's task made in
// the same session is never held.
func TestWorkersWaitWhileTheirTasksSenderMayNotWrite(t *testing.T) {
	d, store, cfg, runs := dispatcherAt(t)
	ctx := t.Context()
	why := "The person who set it is no longer allowed to use this chat."
	d.host.Register(refusing{session: "session-a", sender: "user-a", why: &why})
	sender := tools.Author{ID: "user-a", Name: "User A"}
	made, err := store.Create(ctx, board.Spec{Title: "Task from a chat", Assignee: "default", By: sender, Session: "session-a",
		CreatedBy: "default"})
	if err != nil {
		t.Fatal(err)
	}
	if held := d.refused(ctx, made.Task); held != why {
		t.Fatalf("refusal of a ready task whose sender may not write = %q, want %q", held, why)
	}
	claimed, err := store.Claim(ctx, made.Task.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	a := d.begin(store, made.Task, claimed, nil, cfg)
	t.Cleanup(a.cancel)
	if _, err := a.turn(message{text: "Work on the task."}, 0); !refusedSender(err) || err.Error() != why {
		t.Fatalf("turn for a sender who may not write = %v, want it held with the refusal", err)
	}
	if len(runs) != 0 {
		t.Fatal("a turn was sent for a sender who may not write in their chat")
	}
	why = ""
	if _, err := a.turn(message{text: "Work on the task."}, 0); err != nil {
		t.Fatal(err)
	}
	if run := <-runs; run.Author != sender {
		t.Fatalf("turn after the sender may write again ran as %+v, want %+v", run.Author, sender)
	}
	why = "The person who set it is no longer allowed to use this chat."
	mine, err := store.Create(ctx, board.Spec{Title: "Task from the terminal", Assignee: "default", Session: "session-a", CreatedBy: "default"})
	if err != nil {
		t.Fatal(err)
	}
	if held := d.refused(ctx, mine.Task); held != "" {
		t.Fatalf("the local user's task was held: %q", held)
	}
	if run := worked(t, d, store, cfg, runs, mine.Task.ID); run.Author != (tools.Author{}) {
		t.Fatalf("the local user's task ran as %+v, want nobody", run.Author)
	}
}
