package server

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/board"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	kanbanv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/kanban/v1"
)

// chatTargets offers a chat app delivery target, which subscribing a task to the app's home channel checks.
type chatTargets struct{}

func (chatTargets) Sources() []runner.Source { return nil }

func (chatTargets) Targets(*config.Config) []runner.Target {
	return []runner.Target{{Kind: "telegram", Title: "Telegram", Rest: "chat ID",
		Deliver: func(context.Context, *config.Config, string, runner.Delivery) error { return nil }}}
}

// homePlaces is a gateway directory holding one chat app, whose home channel is a team chat.
type homePlaces struct{}

func (homePlaces) Places(context.Context, string) []gateway.Place {
	return []gateway.Place{{App: "telegram", AppTitle: "Telegram", Chat: gateway.Chat{ID: "123", Title: "Team"}, Home: true,
		Target: "telegram:123"}}
}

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
// what change left. It is for calls whose effect a test cannot count, such as one that asks a helper model.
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

// TestBoardChangesAnswerARepeatOnce verifies, for every board call that takes a request ID, that a request sent again with the same
// request ID gets the first answer and does nothing twice, also after what it changed was put back or what it acts on was archived, and
// that the same request with another request ID, and with none, acts again.
func TestBoardChangesAnswerARepeatOnce(t *testing.T) {
	s := served(t)
	ctx := t.Context()
	s.verbs.host.Register(chatTargets{})
	s.verbs.helpers.Places = homePlaces{}
	// must fails the test when a step that sets up a check was refused.
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	// added creates a task on the board slug (the active board when empty) and returns its ID.
	added := func(slug string, request *kanbanv1.SaveRequest) string {
		t.Helper()
		request.Board = slug
		return made(t, s, request).GetTask().GetId()
	}
	// boards returns the boards, archived ones included.
	boards := func() []*kanbanv1.Board {
		t.Helper()
		listed, err := s.Boards(ctx, &kanbanv1.BoardsRequest{Profile: "default", Archived: true})
		must(err)
		return listed.GetBoards()
	}
	// tasks counts the tasks of the active board, archived ones included.
	tasks := func() int {
		t.Helper()
		listed, err := s.Tasks(ctx, &kanbanv1.TasksRequest{Profile: "default", Archived: true})
		must(err)
		return len(listed.GetTasks())
	}
	// events counts the events of task id.
	events := func(id string) func() int {
		return func() int {
			t.Helper()
			read, err := s.Events(ctx, &kanbanv1.EventsRequest{Profile: "default", Task: id, Limit: 1000})
			must(err)
			return len(read.GetEvents())
		}
	}
	// in reports 1 while status is the status of task id, and 0 otherwise.
	in := func(id, status string) func() int {
		return func() int {
			if task(t, s, id).GetTask().GetStatus() == status {
				return 1
			}
			return 0
		}
	}
	// archived archives board slug.
	archived := func(slug string) func() {
		return func() {
			_, err := s.RemoveBoard(ctx, &kanbanv1.RemoveBoardRequest{Profile: "default", Slug: slug})
			must(err)
		}
	}
	nothing := func() {}

	name := "Side work"
	sentOnce(t, "SaveBoard", func(id string) (*kanbanv1.BoardsResponse, error) {
		return s.SaveBoard(ctx, &kanbanv1.SaveBoardRequest{Profile: "default", Slug: "side", Create: true, Name: &name, RequestId: id})
	}, func() int { return len(boards()) }, func() {
		_, err := s.RemoveBoard(ctx, &kanbanv1.RemoveBoardRequest{Profile: "default", Slug: "side", Delete: true})
		must(err)
	})

	_, err := s.SaveBoard(ctx, &kanbanv1.SaveBoardRequest{Profile: "default", Slug: "gone", Create: true})
	must(err)
	sentOnce(t, "RemoveBoard", func(id string) (*kanbanv1.BoardsResponse, error) {
		return s.RemoveBoard(ctx, &kanbanv1.RemoveBoardRequest{Profile: "default", Slug: "gone", RequestId: id})
	}, func() int {
		if slices.ContainsFunc(boards(), func(found *kanbanv1.Board) bool { return found.GetSlug() == "gone" && found.GetArchived() }) {
			return 1
		}
		return 0
	}, func() {
		_, err := s.SaveBoard(ctx, &kanbanv1.SaveBoardRequest{Profile: "default", Slug: "gone", Create: true})
		must(err)
	})

	added("", &kanbanv1.SaveRequest{Title: proto.String("Exported"), Assignee: "default"})
	folder := t.TempDir()
	archive := filepath.Join(folder, board.Default+".tar.gz")
	sentOnce(t, "ExportBoard", func(id string) (*kanbanv1.ExportBoardResponse, error) {
		return s.ExportBoard(ctx, &kanbanv1.ExportBoardRequest{Profile: "default", To: folder, RequestId: id})
	}, func() int {
		files, err := os.ReadDir(folder)
		must(err)
		return len(files)
	}, func() { must(os.Remove(archive)) })

	exported, err := s.ExportBoard(ctx, &kanbanv1.ExportBoardRequest{Profile: "default", Content: true})
	must(err)
	sentOnce(t, "ImportBoard", func(id string) (*kanbanv1.ImportBoardResponse, error) {
		return s.ImportBoard(ctx, &kanbanv1.ImportBoardRequest{Profile: "default", Content: exported.GetContent(), Slug: "copy",
			RequestId: id})
	}, func() int { return len(boards()) }, func() {
		_, err := s.RemoveBoard(ctx, &kanbanv1.RemoveBoardRequest{Profile: "default", Slug: "copy", Delete: true})
		must(err)
	})

	sentOnce(t, "Save", func(id string) (*kanbanv1.TaskResponse, error) {
		return s.Save(ctx, &kanbanv1.SaveRequest{Profile: "default", Title: proto.String("Once"), Assignee: "default", RequestId: id})
	}, tasks, nothing)

	ready := added("", &kanbanv1.SaveRequest{Title: proto.String("Ready"), Assignee: "default"})
	// Each request ID blocks for a kind of its own: a task blocked again for the kind it was last blocked for counts toward the block
	// loop limit, which moves it to triage instead of blocked.
	kinds := map[string]string{"request-a": board.NeedsInput, "request-b": board.Capability, "": board.Transient}
	sentOnce(t, "Move", func(id string) (*kanbanv1.TaskResponse, error) {
		return s.Move(ctx, &kanbanv1.MoveRequest{Profile: "default", Id: ready, Verb: "block", Kind: kinds[id], Reason: "waiting",
			RequestId: id})
	}, in(ready, board.Blocked), func() {
		_, err := s.Move(ctx, &kanbanv1.MoveRequest{Profile: "default", Id: ready, Verb: "unblock"})
		must(err)
	})
	sentOnce(t, "Comment", func(id string) (*kanbanv1.TaskResponse, error) {
		return s.Comment(ctx, &kanbanv1.CommentRequest{Profile: "default", Id: ready, Text: "noted", RequestId: id})
	}, func() int { return len(task(t, s, ready).GetComments()) }, nothing)
	sentOnce(t, "Assign", func(id string) (*kanbanv1.TaskResponse, error) {
		return s.Assign(ctx, &kanbanv1.AssignRequest{Profile: "default", Id: ready, Assignee: "default", RequestId: id})
	}, events(ready), nothing)
	sentOnce(t, "SetModel", func(id string) (*kanbanv1.TaskResponse, error) {
		return s.SetModel(ctx, &kanbanv1.SetModelRequest{Profile: "default", Id: ready, Model: proto.String("vendor/model-a"), RequestId: id})
	}, events(ready), nothing)
	sentOnce(t, "Bulk", func(id string) (*kanbanv1.BulkResponse, error) {
		return s.Bulk(ctx, &kanbanv1.BulkRequest{Profile: "default", Ids: []string{ready}, Priority: proto.Int32(7), RequestId: id})
	}, events(ready), nothing)
	sentOnce(t, "Attach", func(id string) (*kanbanv1.TaskResponse, error) {
		return s.Attach(ctx, &kanbanv1.AttachRequest{Profile: "default", Id: ready, Name: "notes.txt", Content: []byte("hello"),
			RequestId: id})
	}, func() int { return len(task(t, s, ready).GetAttachments()) }, nothing)

	// attached attaches a file to the ready task and returns the attachment ID. The first request detaches the first attachment, and
	// the requests that run again detach the one attached since.
	attached := func() int64 {
		t.Helper()
		read, err := s.Attach(ctx, &kanbanv1.AttachRequest{Profile: "default", Id: ready, Name: "drop.txt", Content: []byte("bye")})
		must(err)
		files := read.GetAttachments()
		return files[len(files)-1].GetId()
	}
	first := attached()
	latest := first
	sentOnce(t, "Detach", func(id string) (*kanbanv1.TaskResponse, error) {
		attachment := latest
		if id == "request-a" {
			attachment = first
		}
		return s.Detach(ctx, &kanbanv1.DetachRequest{Profile: "default", Attachment: attachment, RequestId: id})
	}, func() int { return len(task(t, s, ready).GetAttachments()) }, func() { latest = attached() })

	archivedTask := added("", &kanbanv1.SaveRequest{Title: proto.String("Archived"), Assignee: "default"})
	sentOnce(t, "Remove", func(id string) (*kanbanv1.RemoveResponse, error) {
		return s.Remove(ctx, &kanbanv1.RemoveRequest{Profile: "default", Id: archivedTask, RequestId: id})
	}, in(archivedTask, board.Archived), func() {
		_, err := s.Move(ctx, &kanbanv1.MoveRequest{Profile: "default", Id: archivedTask, Verb: "reopen"})
		must(err)
	})

	// claimed claims task id by hand and returns its open run.
	claimed := func(id string) int64 {
		t.Helper()
		read, err := s.Claim(ctx, &kanbanv1.ClaimRequest{Profile: "default", Id: id})
		must(err)
		return read.GetRun().GetId()
	}
	// reclaimed returns task id to its queue.
	reclaimed := func(id string) func() {
		return func() {
			_, err := s.Reclaim(ctx, &kanbanv1.ReclaimRequest{Profile: "default", Id: id})
			must(err)
		}
	}
	held := added("", &kanbanv1.SaveRequest{Title: proto.String("Held"), Assignee: "default"})
	sentOnce(t, "Claim", func(id string) (*kanbanv1.ClaimResponse, error) {
		return s.Claim(ctx, &kanbanv1.ClaimRequest{Profile: "default", Id: held, TtlSeconds: 600, Author: "outside", RequestId: id})
	}, in(held, board.Running), reclaimed(held))
	claimed(held)
	sentOnce(t, "Reclaim", func(id string) (*kanbanv1.TaskResponse, error) {
		return s.Reclaim(ctx, &kanbanv1.ReclaimRequest{Profile: "default", Id: held, Reason: "taking it back", RequestId: id})
	}, in(held, board.Ready), func() { claimed(held) })
	// The last request that ran was undone with a new claim, whose run is open now.
	run := task(t, s, held).GetTask().GetRun()
	open := run
	sentOnce(t, "Terminate", func(id string) (*kanbanv1.TerminateResponse, error) {
		target := open
		if id == "request-a" {
			target = run
		}
		return s.Terminate(ctx, &kanbanv1.TerminateRequest{Profile: "default", Run: target, RequestId: id})
	}, in(held, board.Ready), func() { open = claimed(held) })

	parent := added("", &kanbanv1.SaveRequest{Title: proto.String("Parent"), Assignee: "default"})
	child := added("", &kanbanv1.SaveRequest{Title: proto.String("Child"), Assignee: "default"})
	// parents counts the tasks child waits on.
	parents := func() int { return len(task(t, s, child).GetParents()) }
	link := func(id string) (*kanbanv1.LinkResponse, error) {
		return s.Link(ctx, &kanbanv1.LinkRequest{Profile: "default", Parent: parent, Child: child, RequestId: id})
	}
	unlink := func(id string) (*kanbanv1.LinkResponse, error) {
		return s.Unlink(ctx, &kanbanv1.LinkRequest{Profile: "default", Parent: parent, Child: child, RequestId: id})
	}
	sentOnce(t, "Link", link, parents, func() {
		_, err := unlink("")
		must(err)
	})
	_, err = link("")
	must(err)
	sentOnce(t, "Unlink", unlink, parents, func() {
		_, err := link("")
		must(err)
	})

	swarmed := func(id string) (*kanbanv1.SwarmResponse, error) {
		return s.Swarm(ctx, &kanbanv1.SwarmRequest{Profile: "default", Goal: "Ship the release", Verifier: "default", Synthesizer: "default",
			Workers: []*kanbanv1.SwarmWorker{{Profile: "default", Title: "Write the notes"}}, RequestId: id})
	}
	sentOnce(t, "Swarm", swarmed, tasks, nothing)
	laid, err := swarmed("")
	must(err)
	root := laid.GetRoot()
	sentOnce(t, "Post", func(id string) (*kanbanv1.BlackboardResponse, error) {
		return s.Post(ctx, &kanbanv1.PostRequest{Profile: "default", Root: root, Key: "status", Value: "halfway", RequestId: id})
	}, func() int { return len(task(t, s, root).GetComments()) }, nothing)

	// subscriptions counts the subscriptions of the ready task.
	subscriptions := func() int {
		t.Helper()
		read, err := s.Subscriptions(ctx, &kanbanv1.SubscriptionsRequest{Profile: "default", Id: ready})
		must(err)
		return len(read.GetSubscriptions())
	}
	subscribe := func() {
		_, err := s.Subscribe(ctx, &kanbanv1.SubscribeRequest{Profile: "default", Id: ready, Session: "session-a"})
		must(err)
	}
	subscribe()
	sentOnce(t, "Unsubscribe", func(id string) (*kanbanv1.SubscriptionsResponse, error) {
		return s.Unsubscribe(ctx, &kanbanv1.UnsubscribeRequest{Profile: "default", Id: ready, Session: "session-a", RequestId: id})
	}, subscriptions, subscribe)
	_, err = s.Unsubscribe(ctx, &kanbanv1.UnsubscribeRequest{Profile: "default", Id: ready, Session: "session-a"})
	must(err)
	home := func(on bool, id string) (*kanbanv1.HomeChannelsResponse, error) {
		request := &kanbanv1.HomeSubscribeRequest{Profile: "default", Id: ready, App: "telegram", RequestId: id}
		if on {
			return s.HomeSubscribe(ctx, request)
		}
		return s.HomeUnsubscribe(ctx, request)
	}
	sentOnce(t, "HomeSubscribe", func(id string) (*kanbanv1.HomeChannelsResponse, error) { return home(true, id) }, subscriptions,
		func() {
			_, err := home(false, "")
			must(err)
		})
	_, err = home(true, "")
	must(err)
	sentOnce(t, "HomeUnsubscribe", func(id string) (*kanbanv1.HomeChannelsResponse, error) { return home(false, id) }, subscriptions,
		func() {
			_, err := home(true, "")
			must(err)
		})

	sentOnce(t, "Command", func(id string) (*kanbanv1.CommandResponse, error) {
		said, err := s.Command(ctx, &kanbanv1.CommandRequest{Profile: "default", Words: "create Once more", RequestId: id})
		if err == nil && !said.GetOk() {
			t.Fatalf("/kanban create = %q", said.GetOutput())
		}
		return said, err
	}, tasks, nothing)

	// Each call below runs on a board of its own, which is archived after the first request so a request that runs again is refused.
	for _, slug := range []string{"plans", "splits", "sizes", "runs", "tidy", "mend"} {
		_, err := s.SaveBoard(ctx, &kanbanv1.SaveBoardRequest{Profile: "default", Slug: slug, Create: true})
		must(err)
	}
	rough := added("plans", &kanbanv1.SaveRequest{Title: proto.String("Rough"), Triage: true})
	answeredOnce(t, "Specify", func(id string) (*kanbanv1.PlanResponse, error) {
		return s.Specify(ctx, &kanbanv1.PlanRequest{Profile: "default", Board: "plans", Id: rough, RequestId: id})
	}, archived("plans"))
	split := added("splits", &kanbanv1.SaveRequest{Title: proto.String("Big"), Triage: true})
	answeredOnce(t, "Decompose", func(id string) (*kanbanv1.PlanResponse, error) {
		return s.Decompose(ctx, &kanbanv1.PlanRequest{Profile: "default", Board: "splits", Id: split, RequestId: id})
	}, archived("splits"))
	answeredOnce(t, "Estimate", func(id string) (*kanbanv1.EstimateResponse, error) {
		return s.Estimate(ctx, &kanbanv1.EstimateRequest{Profile: "default", Board: "sizes", Title: "Rewrite the parser", RequestId: id})
	}, archived("sizes"))
	answeredOnce(t, "Dispatch", func(id string) (*kanbanv1.DispatchResponse, error) {
		return s.Dispatch(ctx, &kanbanv1.DispatchRequest{Profile: "default", Board: "runs", DryRun: true, RequestId: id})
	}, archived("runs"))
	answeredOnce(t, "Gc", func(id string) (*kanbanv1.GcResponse, error) {
		return s.Gc(ctx, &kanbanv1.GcRequest{Profile: "default", Board: "tidy", RequestId: id})
	}, archived("tidy"))
	answeredOnce(t, "Repair", func(id string) (*kanbanv1.RepairResponse, error) {
		return s.Repair(ctx, &kanbanv1.RepairRequest{Profile: "default", Board: "mend", RequestId: id})
	}, archived("mend"))
}

// TestHeartbeatAnswersARepeatOnce verifies that a heartbeat sent again with the same request ID gets the first answer and records one
// heartbeat event, while the same heartbeat with another request ID, and with none, records another.
func TestHeartbeatAnswersARepeatOnce(t *testing.T) {
	s := served(t)
	ctx := t.Context()
	id := made(t, s, &kanbanv1.SaveRequest{Title: proto.String("Running"), Assignee: "default"}).GetTask().GetId()
	if _, err := s.Claim(ctx, &kanbanv1.ClaimRequest{Profile: "default", Id: id, TtlSeconds: 600}); err != nil {
		t.Fatalf("claiming the task: %v", err)
	}
	// events counts the events of the claimed task, each heartbeat one of them.
	events := func() int {
		t.Helper()
		read, err := s.Events(ctx, &kanbanv1.EventsRequest{Profile: "default", Task: id, Limit: 1000})
		if err != nil {
			t.Fatal(err)
		}
		return len(read.GetEvents())
	}
	sentOnce(t, "Heartbeat", func(request string) (*kanbanv1.TaskResponse, error) {
		return s.Heartbeat(ctx, &kanbanv1.HeartbeatRequest{Profile: "default", Id: id, Note: "Halfway there.", RequestId: request})
	}, events, func() {})
}
