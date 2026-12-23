package server

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/board"
	kanbanconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/dispatch"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/triage"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	kanbanv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/kanban/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/kanban/v1/kanbanv1connect"
)

// sessionTargets offers the session delivery target, which subscribing a task to a session checks.
type sessionTargets struct{}

func (sessionTargets) Sources() []runner.Source { return nil }

func (sessionTargets) Targets(*config.Config) []runner.Target {
	return []runner.Target{{Kind: board.PlaceSession, Title: "Session", Rest: "session ID",
		Deliver: func(context.Context, *config.Config, string, runner.Delivery) error { return nil }}}
}

// served returns the board service over a fresh default profile in a temporary settings folder.
func served(t *testing.T) *service {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	stores := sessions.New(cfg, nil)
	kanbanconfig.Register(cfg)
	// An empty tool registry has no read guard, so a file on this computer that a call names is readable.
	host := runner.New(cfg, &tools.Registry{}, &stores.Registry, nil)
	providers := provider.New(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	host.Register(sessionTargets{})
	boards := board.New(cfg, nil, host, nil, nil)
	plans := triage.New(cfg, boards, host, &providers.Registry)
	dispatcher := dispatch.New(cfg, boards, host, plans, nil, nil, nil)
	t.Cleanup(func() {
		boards.Close()
		host.Close()
		stores.Close()
		cfg.Close()
	})
	verbs := &Verbs{config: cfg, boards: boards, host: host, dispatcher: dispatcher, plans: plans}
	return &service{config: cfg, boards: boards, dispatcher: dispatcher, verbs: verbs}
}

// made creates a task on the active board through Save, failing the test when it cannot.
func made(t *testing.T, s *service, request *kanbanv1.SaveRequest) *kanbanv1.TaskResponse {
	t.Helper()
	request.Profile = "default"
	saved, err := s.Save(t.Context(), request)
	if err != nil {
		t.Fatalf("Save(%q) = %v", request.GetTitle(), err)
	}
	return saved
}

// coded reports an error unless err is a Connect error with code.
func coded(t *testing.T, err error, code connect.Code, what string) {
	t.Helper()
	if got := connect.CodeOf(err); err == nil || got != code {
		t.Errorf("%s: error %v (code %v), want code %v", what, err, got, code)
	}
}

// connected mounts the board service on an in-process Connect server and returns a client of it, so a test sends its requests over the
// service the way any client does.
func connected(s *service) kanbanv1connect.KanbanServiceClient {
	services := connect.NewServer()
	s.Mount(services)
	return kanbanv1connect.NewKanbanServiceClient(connect.NewClient(connectinprocess.New(services)))
}

// refusalOf returns the message of the Connect error err, or "" when err is not one.
func refusalOf(err error) string {
	if failure, ok := errors.AsType[*connect.Error](err); ok {
		return failure.Message()
	}
	return ""
}

// verbsOf returns the verbs of moves in order.
func verbsOf(moves []*kanbanv1.Move) []string {
	out := make([]string, len(moves))
	for i, move := range moves {
		out[i] = move.GetVerb()
	}
	return out
}

// moveNamed returns the move with verb, failing the test when moves lack it.
func moveNamed(t *testing.T, moves []*kanbanv1.Move, verb string) *kanbanv1.Move {
	t.Helper()
	for _, move := range moves {
		if move.GetVerb() == verb {
			return move
		}
	}
	t.Fatalf("moves %v lack %s", verbsOf(moves), verb)
	return nil
}

// task reads task id through the Task call, failing the test when it cannot.
func task(t *testing.T, s *service, id string) *kanbanv1.TaskResponse {
	t.Helper()
	read, err := s.Task(t.Context(), &kanbanv1.TaskRequest{Profile: "default", Id: id})
	if err != nil {
		t.Fatalf("Task(%s) = %v", id, err)
	}
	return read
}

// TestSaveBoardRefusesToCreateOverAnActiveBoard sends, over a Connect client of the board service, a SaveBoard that creates a board whose
// slug an active board holds and asks to switch to it, and verifies that it is refused with AlreadyExists, that the board's file stays
// byte for byte as it was, that Boards still lists the board under its own name, and that the active board did not change. It sends the
// same create for the default board, and verifies that /kanban boards create, sent as Command words and as a slash command, gets the
// same refusal pointing at the verbs that change a board and leaves the file alone. It verifies that a new board is created and an
// archived one restored, each saying so in its message and its created and restored fields, and that switching to, archiving and
// deleting a board say what they did.
func TestSaveBoardRefusesToCreateOverAnActiveBoard(t *testing.T) {
	s := served(t)
	client := connected(s)
	ctx := t.Context()
	name := "Side work"
	created, err := client.SaveBoard(ctx, &kanbanv1.SaveBoardRequest{Profile: "default", Slug: "side", Create: true, Name: &name})
	if err != nil {
		t.Fatal(err)
	}
	if !created.GetCreated() || created.GetRestored() || !strings.HasPrefix(created.GetMessage(), "Created board Side work.") {
		t.Errorf("creating a new board = created %t, restored %t, message %q", created.GetCreated(), created.GetRestored(),
			created.GetMessage())
	}
	file := filepath.Join(s.boards.Folder("side"), "board.json")
	before, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	unchanged := func(what string) {
		t.Helper()
		after, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(before, after) {
			t.Errorf("%s rewrote the board:\nbefore %s\nafter  %s", what, before, after)
		}
	}
	other, description := "Someone else's board", "Written over the board by a client that took its slug."
	_, err = client.SaveBoard(ctx, &kanbanv1.SaveBoardRequest{Profile: "default", Slug: "side", Create: true, Name: &other,
		Description: &description, Use: true})
	coded(t, err, connect.CodeAlreadyExists, "creating over an active board")
	if !strings.Contains(refusalOf(err), "Board side already exists.") {
		t.Errorf("refusal = %v, want it to say the board already exists", err)
	}
	unchanged("a refused SaveBoard create")
	listed, err := client.Boards(ctx, &kanbanv1.BoardsRequest{Profile: "default"})
	if err != nil {
		t.Fatal(err)
	}
	at := slices.IndexFunc(listed.GetBoards(), func(found *kanbanv1.Board) bool { return found.GetSlug() == "side" })
	if at < 0 || listed.GetBoards()[at].GetName() != name || listed.GetBoards()[at].GetDescription() != "" ||
		listed.GetCurrent() != board.Default {
		t.Errorf("after a refused create the boards are %v with %s active, want side named %q and the default board active",
			listed.GetBoards(), listed.GetCurrent(), name)
	}
	defaults := filepath.Join(s.boards.Folder(board.Default), "board.json")
	kept, err := os.ReadFile(defaults)
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.SaveBoard(ctx, &kanbanv1.SaveBoardRequest{Profile: "default", Slug: board.Default, Create: true, Name: &other})
	coded(t, err, connect.CodeAlreadyExists, "creating over the default board")
	if now, err := os.ReadFile(defaults); err != nil || !bytes.Equal(kept, now) {
		t.Errorf("a refused create over the default board rewrote it: %v\nbefore %s\nafter  %s", err, kept, now)
	}
	said, err := client.Command(ctx, &kanbanv1.CommandRequest{Profile: "default", Words: "boards create side --name Other"})
	if err != nil {
		t.Fatal(err)
	}
	if said.GetOk() || !strings.Contains(said.GetOutput(), "/kanban boards rename side") {
		t.Errorf("Command boards create over an active board = ok %t, %q, want a refusal naming /kanban boards rename", said.GetOk(),
			said.GetOutput())
	}
	unchanged("a refused Command boards create")
	if _, err := s.verbs.Run(ctx, From{Profile: "default", Chat: true}, "", "boards create side --name Other"); err == nil ||
		!strings.Contains(err.Error(), "/kanban boards rename side") {
		t.Errorf("/kanban boards create over an active board = %v, want a refusal naming /kanban boards rename", err)
	}
	unchanged("a refused /kanban boards create")
	if _, err := client.RemoveBoard(ctx, &kanbanv1.RemoveBoardRequest{Profile: "default", Slug: "side"}); err != nil {
		t.Fatal(err)
	}
	restored, err := client.SaveBoard(ctx, &kanbanv1.SaveBoardRequest{Profile: "default", Slug: "side", Create: true})
	if err != nil {
		t.Fatal(err)
	}
	if restored.GetCreated() || !restored.GetRestored() || !strings.HasPrefix(restored.GetMessage(), "Restored board Side work.") {
		t.Errorf("restoring an archived board = created %t, restored %t, message %q", restored.GetCreated(), restored.GetRestored(),
			restored.GetMessage())
	}
	used, err := client.UseBoard(ctx, &kanbanv1.UseBoardRequest{Profile: "default", Slug: "side"})
	if err != nil {
		t.Fatal(err)
	}
	if used.GetCurrent() != "side" || used.GetMessage() != "Switched to board Side work." {
		t.Errorf("UseBoard = current %s, message %q", used.GetCurrent(), used.GetMessage())
	}
	removed, err := client.RemoveBoard(ctx, &kanbanv1.RemoveBoardRequest{Profile: "default", Slug: "side"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(removed.GetMessage(), "Archived board Side work.") {
		t.Errorf("archiving a board says %q", removed.GetMessage())
	}
	deleted, err := client.RemoveBoard(ctx, &kanbanv1.RemoveBoardRequest{Profile: "default", Slug: "side", Delete: true})
	if err != nil {
		t.Fatal(err)
	}
	if deleted.GetMessage() != "Deleted board side." {
		t.Errorf("deleting a board says %q", deleted.GetMessage())
	}
}

// TestMovesSayWhatTheyTakeAndRefuseTheRest verifies that a task and every listed row carry the moves it can take now, with promote held
// back while a parent is open, that each move names the fields it takes, that a move refuses a field it does not take, an unknown block
// kind, metadata that is not an object and a wake time in the past, and that a move and a dry run say what they did.
func TestMovesSayWhatTheyTakeAndRefuseTheRest(t *testing.T) {
	s := served(t)
	ctx := t.Context()
	parent := made(t, s, &kanbanv1.SaveRequest{Title: proto.String("Parent"), Assignee: "default"})
	id := parent.GetTask().GetId()
	child := made(t, s, &kanbanv1.SaveRequest{Title: proto.String("Child"), Assignee: "default", Parents: []string{id}})
	if got := verbsOf(child.GetMoves()); !slices.Equal(got, []string{"schedule", "archive"}) {
		t.Errorf("moves of a todo task with an open parent = %v, want schedule and archive", got)
	}
	listed, err := s.Tasks(ctx, &kanbanv1.TasksRequest{Profile: "default"})
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range listed.GetTasks() {
		want := []string{"request-review", "block", "schedule", "complete", "archive"}
		if row.GetId() == child.GetTask().GetId() {
			want = []string{"schedule", "archive"}
		}
		if got := verbsOf(row.GetMoves()); !slices.Equal(got, want) {
			t.Errorf("listed moves of %s = %v, want %v", row.GetTitle(), got, want)
		}
	}
	moves := parent.GetMoves()
	block := moveNamed(t, moves, "block")
	var values, titles []string
	for _, kind := range block.GetKinds() {
		values, titles = append(values, kind.GetValue()), append(titles, kind.GetTitle())
	}
	if !slices.Equal(values, []string{board.NeedsInput, board.Dependency, board.Capability, board.Transient}) ||
		!slices.Equal(titles, []string{"Input", "Dependency", "Capability", "Retry"}) {
		t.Errorf("block kinds = %v %v", values, titles)
	}
	if block.GetReason() != "Why" || block.GetUntil() || block.GetStops() || block.GetReasonRequired() {
		t.Errorf("block move = %v", block)
	}
	if schedule := moveNamed(t, moves, "schedule"); !schedule.GetUntil() || len(schedule.GetKinds()) > 0 || schedule.GetReason() != "Why" {
		t.Errorf("schedule move = %v", schedule)
	}
	if complete := moveNamed(t, moves, "complete"); complete.GetReason() != "Resolution" || !complete.GetResult() || !complete.GetMetadata() {
		t.Errorf("complete move = %v", complete)
	}
	if review := moveNamed(t, moves, "request-review"); review.GetReason() != "Summary" || !review.GetReviewer() {
		t.Errorf("request-review move = %v", review)
	}
	future := timestamppb.New(time.Now().Add(time.Hour))
	for _, c := range []struct {
		what    string
		request *kanbanv1.MoveRequest
	}{
		{"a wake time on block", &kanbanv1.MoveRequest{Verb: "block", Until: future}},
		{"a kind on schedule", &kanbanv1.MoveRequest{Verb: "schedule", Kind: board.Transient}},
		{"an unknown block kind", &kanbanv1.MoveRequest{Verb: "block", Kind: "weather"}},
		{"a reviewer on complete", &kanbanv1.MoveRequest{Verb: "complete", Reviewer: "default"}},
		{"a reason on archive", &kanbanv1.MoveRequest{Verb: "archive", Reason: "tidy"}},
		{"a dry run on block", &kanbanv1.MoveRequest{Verb: "block", DryRun: true}},
		{"metadata that is not an object", &kanbanv1.MoveRequest{Verb: "complete", Metadata: "[1]"}},
		{"a move a ready task cannot take", &kanbanv1.MoveRequest{Verb: "promote"}},
		{"a wake time in the past", &kanbanv1.MoveRequest{Verb: "schedule", Until: timestamppb.New(time.Now().Add(-time.Hour))}},
	} {
		c.request.Profile, c.request.Id = "default", id
		_, err := s.Move(ctx, c.request)
		coded(t, err, connect.CodeInvalidArgument, c.what)
	}
	if status := task(t, s, id).GetTask().GetStatus(); status != board.Ready {
		t.Errorf("refused moves left the task %s, want ready", status)
	}
	scheduled, err := s.Move(ctx, &kanbanv1.MoveRequest{Profile: "default", Id: id, Verb: "schedule", Until: future, Reason: "after the release"})
	if err != nil {
		t.Fatal(err)
	}
	if scheduled.GetTask().GetStatus() != board.Scheduled || !strings.HasPrefix(scheduled.GetMessage(), "Moved Parent to Scheduled, waking ") {
		t.Errorf("scheduling = status %s, message %q", scheduled.GetTask().GetStatus(), scheduled.GetMessage())
	}
	held := made(t, s, &kanbanv1.SaveRequest{Title: proto.String("Held"), Assignee: "default", Blocked: true}).GetTask().GetId()
	checked, err := s.Move(ctx, &kanbanv1.MoveRequest{Profile: "default", Id: held, Verb: "promote", DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if checked.GetTask().GetStatus() != board.Blocked || !strings.HasPrefix(checked.GetMessage(), "Would promote "+held) {
		t.Errorf("a dry run promote = status %s, message %q", checked.GetTask().GetStatus(), checked.GetMessage())
	}
	flow, err := s.Workflow(ctx, &kanbanv1.WorkflowRequest{Profile: "default"})
	if err != nil {
		t.Fatal(err)
	}
	changes := moveNamed(t, flow.GetMoves(), "request-changes")
	if !changes.GetReasonRequired() || changes.GetReason() != "Changes" || !slices.Equal(changes.GetSources(), []string{board.Running}) {
		t.Errorf("request-changes move = %v", changes)
	}
	if len(flow.GetColumns()) != len(board.Columns) || len(flow.GetMoves()) != len(board.Moves) {
		t.Errorf("workflow lists %d columns and %d moves", len(flow.GetColumns()), len(flow.GetMoves()))
	}
}

// TestSaveTakesEveryCreateOption verifies that Save creates a task with every option /kanban create takes, keeps an idempotency key,
// refuses edit fields on create and creation fields on edit, and says what it saved.
func TestSaveTakesEveryCreateOption(t *testing.T) {
	s := served(t)
	ctx := t.Context()
	folder := t.TempDir()
	saved := made(t, s, &kanbanv1.SaveRequest{Title: proto.String("Ship it"), Body: proto.String("Details"), Priority: proto.Int32(3),
		Assignee: "default", Workspace: "dir:" + folder, Tenant: "acme", Key: "ship-1", MaxRuntimeSeconds: 600, MaxRetries: 2,
		Model: "vendor/model-a", Provider: "vendor-b", Goal: true, GoalTurns: 4, CreatedBy: "planner", Skills: []string{"review"}})
	row := saved.GetTask()
	if row.GetTenant() != "acme" || row.GetKey() != "ship-1" || row.GetMaxRuntimeSeconds() != 600 || row.GetMaxRetries() != 2 ||
		row.GetModel() != "vendor/model-a" || row.GetProvider() != "vendor-b" || !row.GetGoal() || row.GetGoalTurns() != 4 ||
		row.GetCreatedBy() != "planner" || row.GetWorkspaceKind() != board.Dir || row.GetWorkspacePath() != folder ||
		row.GetPriority() != 3 || !slices.Equal(row.GetSkills(), []string{"review"}) {
		t.Errorf("created row = %v", row)
	}
	if saved.GetRetries() != 2 || saved.GetRetriesFrom() != "task" {
		t.Errorf("retries = %d from %s, want 2 from task", saved.GetRetries(), saved.GetRetriesFrom())
	}
	if !strings.HasPrefix(saved.GetMessage(), "Added Ship it.") {
		t.Errorf("creating says %q", saved.GetMessage())
	}
	again := made(t, s, &kanbanv1.SaveRequest{Title: proto.String("Ship it again"), Assignee: "default", Key: "ship-1"})
	if again.GetTask().GetId() != row.GetId() || !strings.HasPrefix(again.GetMessage(), "Kept Ship it") {
		t.Errorf("a create with a taken key = %s, %q", again.GetTask().GetId(), again.GetMessage())
	}
	for _, c := range []struct {
		what    string
		request *kanbanv1.SaveRequest
	}{
		{"a result on create", &kanbanv1.SaveRequest{Title: proto.String("X"), Result: proto.String("done")}},
		{"a negative runtime", &kanbanv1.SaveRequest{Title: proto.String("X"), MaxRuntimeSeconds: -1}},
		{"a relative workspace path", &kanbanv1.SaveRequest{Title: proto.String("X"), Workspace: "dir:notes"}},
		{"an unknown workspace kind", &kanbanv1.SaveRequest{Title: proto.String("X"), Workspace: "cloud"}},
		{"an unknown effort", &kanbanv1.SaveRequest{Title: proto.String("X"), Effort: "loud"}},
		{"an assignee on edit", &kanbanv1.SaveRequest{Id: row.GetId(), Assignee: "default"}},
		{"metadata that is not an object", &kanbanv1.SaveRequest{Id: row.GetId(), Result: proto.String("r"), Metadata: proto.String("1")}},
	} {
		c.request.Profile = "default"
		_, err := s.Save(ctx, c.request)
		coded(t, err, connect.CodeInvalidArgument, c.what)
	}
	_, err := s.Save(ctx, &kanbanv1.SaveRequest{Profile: "default", Id: row.GetId(), Result: proto.String("Shipped.")})
	coded(t, err, connect.CodeFailedPrecondition, "a result on a task that is not done")
	edited, err := s.Save(ctx, &kanbanv1.SaveRequest{Profile: "default", Id: row.GetId(), Title: proto.String("Ship it now")})
	if err != nil {
		t.Fatal(err)
	}
	if edited.GetTask().GetTitle() != "Ship it now" || edited.GetMessage() != "Saved Ship it now." {
		t.Errorf("editing = %q, %q", edited.GetTask().GetTitle(), edited.GetMessage())
	}
	_, err = s.Save(ctx, &kanbanv1.SaveRequest{Profile: "default", Id: "t_missing", Title: proto.String("Nobody")})
	coded(t, err, connect.CodeNotFound, "editing a missing task")
}

// TestTaskCallsActOnTheTask verifies the typed calls on one task: links, model and workspace overrides, trimmed comments, attachments
// sent as bytes, the worker context and log, attempts, a hand claim with its heartbeat, workers, inspection, reclaim and terminate,
// bulk changes, and removal with its outcome message.
func TestTaskCallsActOnTheTask(t *testing.T) {
	s := served(t)
	ctx := t.Context()
	first := made(t, s, &kanbanv1.SaveRequest{Title: proto.String("First"), Assignee: "default"}).GetTask().GetId()
	second := made(t, s, &kanbanv1.SaveRequest{Title: proto.String("Second"), Assignee: "default"}).GetTask().GetId()
	linked, err := s.Link(ctx, &kanbanv1.LinkRequest{Profile: "default", Parent: first, Child: second})
	if err != nil {
		t.Fatal(err)
	}
	if !linked.GetDemoted() || task(t, s, second).GetTask().GetStatus() != board.Todo {
		t.Errorf("linking a ready child to an open parent = demoted %t, status %s", linked.GetDemoted(),
			task(t, s, second).GetTask().GetStatus())
	}
	if _, err := s.Unlink(ctx, &kanbanv1.LinkRequest{Profile: "default", Parent: first, Child: second}); err != nil {
		t.Fatal(err)
	}
	_, err = s.Unlink(ctx, &kanbanv1.LinkRequest{Profile: "default", Parent: first, Child: second})
	coded(t, err, connect.CodeNotFound, "removing a dependency that is gone")

	modeled, err := s.SetModel(ctx, &kanbanv1.SetModelRequest{Profile: "default", Id: first, Model: proto.String("vendor/model-a"),
		Effort: proto.String("low")})
	if err != nil {
		t.Fatal(err)
	}
	if row := modeled.GetTask(); row.GetModel() != "vendor/model-a" || row.GetProvider() != "" || row.GetEffort() != "low" {
		t.Errorf("setting the model = %q %q %q", row.GetModel(), row.GetProvider(), row.GetEffort())
	}
	unset, err := s.SetModel(ctx, &kanbanv1.SetModelRequest{Profile: "default", Id: first})
	if err != nil {
		t.Fatal(err)
	}
	if row := unset.GetTask(); row.GetModel() != "" || row.GetEffort() != "low" {
		t.Errorf("clearing the model = %q, effort %q", row.GetModel(), row.GetEffort())
	}
	_, err = s.SetModel(ctx, &kanbanv1.SetModelRequest{Profile: "default", Id: first, Effort: proto.String("loud")})
	coded(t, err, connect.CodeInvalidArgument, "an unknown effort")

	folder := t.TempDir()
	homed, err := s.SetWorkspace(ctx, &kanbanv1.SetWorkspaceRequest{Profile: "default", Id: first, Workspace: "dir:" + folder})
	if err != nil {
		t.Fatal(err)
	}
	if row := homed.GetTask(); row.GetWorkspaceKind() != board.Dir || row.GetWorkspacePath() != folder {
		t.Errorf("setting the workspace = %s @ %s", row.GetWorkspaceKind(), row.GetWorkspacePath())
	}
	for _, workspace := range []string{"", "dir:notes", "cloud"} {
		_, err = s.SetWorkspace(ctx, &kanbanv1.SetWorkspaceRequest{Profile: "default", Id: first, Workspace: workspace})
		coded(t, err, connect.CodeInvalidArgument, "workspace "+workspace)
	}

	commented, err := s.Comment(ctx, &kanbanv1.CommentRequest{Profile: "default", Id: first, Text: strings.Repeat("word ", 40), MaxLen: 50})
	if err != nil {
		t.Fatal(err)
	}
	comments := commented.GetComments()
	if len(comments) == 0 {
		t.Fatal("the comment is missing")
	}
	if body := comments[len(comments)-1].GetBody(); utf8.RuneCountInString(body) > 50 || !strings.HasSuffix(body, "[trimmed to 50 characters]") {
		t.Errorf("a trimmed comment = %q", body)
	}

	attached, err := s.Attach(ctx, &kanbanv1.AttachRequest{Profile: "default", Id: first, Name: "notes.txt", ContentType: "text/plain",
		Content: []byte("hello")})
	if err != nil {
		t.Fatal(err)
	}
	files := attached.GetAttachments()
	if len(files) != 1 || files[0].GetName() != "notes.txt" || files[0].GetSize() != 5 || files[0].GetContentType() != "text/plain" {
		t.Fatalf("attachments after an upload = %v", files)
	}
	_, err = s.Attach(ctx, &kanbanv1.AttachRequest{Profile: "default", Id: first, Name: "empty.txt"})
	coded(t, err, connect.CodeInvalidArgument, "an attachment without bytes or a path")
	_, err = s.Attach(ctx, &kanbanv1.AttachRequest{Profile: "default", Id: "t_missing", Name: "notes.txt", Content: []byte("x")})
	coded(t, err, connect.CodeNotFound, "an attachment on a missing task")
	detached, err := s.Detach(ctx, &kanbanv1.DetachRequest{Profile: "default", Attachment: files[0].GetId()})
	if err != nil {
		t.Fatal(err)
	}
	if detached.GetTask().GetId() != first || len(detached.GetAttachments()) != 0 {
		t.Errorf("detaching left %v on %s", detached.GetAttachments(), detached.GetTask().GetId())
	}
	_, err = s.Detach(ctx, &kanbanv1.DetachRequest{Profile: "default", Attachment: files[0].GetId()})
	coded(t, err, connect.CodeNotFound, "detaching an attachment that is gone")

	worker, err := s.Context(ctx, &kanbanv1.ContextRequest{Profile: "default", Id: first})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(worker.GetText(), "First") {
		t.Errorf("the worker context lacks the title: %q", worker.GetText())
	}
	_, err = s.Context(ctx, &kanbanv1.ContextRequest{Profile: "default", Id: "t_missing"})
	coded(t, err, connect.CodeNotFound, "the context of a missing task")
	_, err = s.Log(ctx, &kanbanv1.LogRequest{Profile: "default", Id: first})
	coded(t, err, connect.CodeNotFound, "the log of a task that has not started")
	store, err := s.boards.Open("")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Append(first, "line one", "line two"); err != nil {
		t.Fatal(err)
	}
	whole, err := s.Log(ctx, &kanbanv1.LogRequest{Profile: "default", Id: first})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(whole.GetText(), "line one") || whole.GetSize() == 0 || whole.GetTruncated() {
		t.Errorf("the whole log = %q, size %d, truncated %t", whole.GetText(), whole.GetSize(), whole.GetTruncated())
	}
	tail, err := s.Log(ctx, &kanbanv1.LogRequest{Profile: "default", Id: first, Tail: 12})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(tail.GetText(), "line one") || !strings.Contains(tail.GetText(), "line two") || !tail.GetTruncated() {
		t.Errorf("the log tail = %q, truncated %t", tail.GetText(), tail.GetTruncated())
	}

	runs, err := s.Runs(ctx, &kanbanv1.RunsRequest{Profile: "default", Id: first})
	if err != nil {
		t.Fatal(err)
	}
	if len(runs.GetRuns()) != 0 {
		t.Errorf("a task that never ran has runs %v", runs.GetRuns())
	}
	_, err = s.Runs(ctx, &kanbanv1.RunsRequest{Profile: "default", Id: first, Outcome: "weird"})
	coded(t, err, connect.CodeInvalidArgument, "an unknown outcome")
	_, err = s.Run(ctx, &kanbanv1.RunRequest{Profile: "default", Run: 999})
	coded(t, err, connect.CodeNotFound, "a missing run")
	_, err = s.Inspect(ctx, &kanbanv1.RunRequest{Profile: "default", Run: 999})
	coded(t, err, connect.CodeNotFound, "inspecting a missing run")
	_, err = s.Terminate(ctx, &kanbanv1.TerminateRequest{Profile: "default", Run: 999})
	coded(t, err, connect.CodeNotFound, "terminating a missing run")

	third := made(t, s, &kanbanv1.SaveRequest{Title: proto.String("Third"), Assignee: "default"}).GetTask().GetId()
	claimed, err := s.Claim(ctx, &kanbanv1.ClaimRequest{Profile: "default", Id: third, TtlSeconds: 600, Author: "outside"})
	if err != nil {
		t.Fatal(err)
	}
	if run := claimed.GetRun(); !strings.HasPrefix(run.GetClaim(), board.HandClaim+"outside@") || run.GetLeaseSeconds() != 600 ||
		run.GetTask() != third || claimed.GetWorkspace() == "" {
		t.Errorf("a hand claim = %v, workspace %q", run, claimed.GetWorkspace())
	}
	_, err = s.Claim(ctx, &kanbanv1.ClaimRequest{Profile: "default", Id: third})
	coded(t, err, connect.CodeFailedPrecondition, "claiming a claimed task")
	_, err = s.Claim(ctx, &kanbanv1.ClaimRequest{Profile: "default", Id: first, TtlSeconds: int64((8 * 24 * time.Hour) / time.Second)})
	coded(t, err, connect.CodeInvalidArgument, "a lease past the longest")
	beat, err := s.Heartbeat(ctx, &kanbanv1.HeartbeatRequest{Profile: "default", Id: third, Note: "halfway"})
	if err != nil {
		t.Fatal(err)
	}
	if beat.GetMessage() != "Heartbeat recorded for "+third {
		t.Errorf("a heartbeat says %q", beat.GetMessage())
	}
	busy, err := s.Workers(ctx, &kanbanv1.WorkersRequest{Profile: "default"})
	if err != nil {
		t.Fatal(err)
	}
	if len(busy.GetWorkers()) != 1 || busy.GetWorkers()[0].GetRun().GetTask() != third || busy.GetWorkers()[0].GetLive() {
		t.Errorf("workers = %v", busy.GetWorkers())
	}
	inspected, err := s.Inspect(ctx, &kanbanv1.RunRequest{Profile: "default", Run: claimed.GetRun().GetId()})
	if err != nil {
		t.Fatal(err)
	}
	if inspected.GetAlive() || inspected.GetReason() == "" || inspected.GetTask() != third {
		t.Errorf("inspecting a hand claim = %v", inspected)
	}
	reclaimed, err := s.Reclaim(ctx, &kanbanv1.ReclaimRequest{Profile: "default", Id: third, Reason: "taking it back"})
	if err != nil {
		t.Fatal(err)
	}
	if reclaimed.GetTask().GetStatus() != board.Ready || reclaimed.GetMessage() != "Reclaimed "+third {
		t.Errorf("reclaiming = status %s, message %q", reclaimed.GetTask().GetStatus(), reclaimed.GetMessage())
	}
	_, err = s.Reclaim(ctx, &kanbanv1.ReclaimRequest{Profile: "default", Id: third})
	coded(t, err, connect.CodeFailedPrecondition, "reclaiming a task that is not running")
	_, err = s.Terminate(ctx, &kanbanv1.TerminateRequest{Profile: "default", Run: claimed.GetRun().GetId()})
	coded(t, err, connect.CodeFailedPrecondition, "terminating an ended run")

	bulked, err := s.Bulk(ctx, &kanbanv1.BulkRequest{Profile: "default", Ids: []string{first, "t_missing"}, Priority: proto.Int32(7)})
	if err != nil {
		t.Fatal(err)
	}
	if results := bulked.GetResults(); len(results) != 2 || !results[0].GetOk() || results[1].GetOk() || results[1].GetError() != "not found" {
		t.Errorf("bulk results = %v", results)
	}
	if priority := task(t, s, first).GetTask().GetPriority(); priority != 7 {
		t.Errorf("bulk priority left %d", priority)
	}
	_, err = s.Bulk(ctx, &kanbanv1.BulkRequest{Profile: "default", Ids: []string{first}, Status: proto.String(board.Running)})
	coded(t, err, connect.CodeInvalidArgument, "a bulk move to running")
	_, err = s.Bulk(ctx, &kanbanv1.BulkRequest{Profile: "default", Priority: proto.Int32(1)})
	coded(t, err, connect.CodeInvalidArgument, "a bulk change without tasks")
	if _, err := s.Bulk(ctx, &kanbanv1.BulkRequest{Profile: "default", Ids: []string{first}, Status: proto.String(board.Blocked)}); err != nil {
		t.Fatal(err)
	}
	if status := task(t, s, first).GetTask().GetStatus(); status != board.Blocked {
		t.Errorf("a bulk block left the task %s", status)
	}

	archived, err := s.Remove(ctx, &kanbanv1.RemoveRequest{Profile: "default", Id: first})
	if err != nil {
		t.Fatal(err)
	}
	if archived.GetMessage() != "Archived task First." || archived.GetStopped() {
		t.Errorf("archiving says %q, stopped %t", archived.GetMessage(), archived.GetStopped())
	}
	deleted, err := s.Remove(ctx, &kanbanv1.RemoveRequest{Profile: "default", Id: first, Delete: true})
	if err != nil {
		t.Fatal(err)
	}
	if deleted.GetMessage() != "Deleted task First." {
		t.Errorf("deleting says %q", deleted.GetMessage())
	}
	history, err := s.Events(ctx, &kanbanv1.EventsRequest{Profile: "default", Task: first})
	if err != nil {
		t.Fatal(err)
	}
	if events := history.GetEvents(); len(events) != 1 || events[0].GetKind() != kanbanconfig.EventDeleted || events[0].GetTitle() != "First" ||
		events[0].GetId() == 0 || events[0].GetId() > history.GetCursor() {
		t.Errorf("the events of a deleted task = %v, cursor %d, want one deleted event", events, history.GetCursor())
	}
	_, err = s.Remove(ctx, &kanbanv1.RemoveRequest{Profile: "default", Id: second, Delete: true})
	coded(t, err, connect.CodeFailedPrecondition, "deleting a task that is not archived")
}

// TestBoardCallsReportTheBoard verifies the typed calls on a whole board: initializing it, its counts, assignees, diagnostics, how it
// plans work, showing it, exporting it as bytes and importing those bytes as another board, cleaning it up, checking its database, and
// a dry dispatch pass.
func TestBoardCallsReportTheBoard(t *testing.T) {
	s := served(t)
	ctx := t.Context()
	made(t, s, &kanbanv1.SaveRequest{Title: proto.String("Counted"), Assignee: "default"})
	ready, err := s.InitBoard(ctx, &kanbanv1.InitBoardRequest{Profile: "default"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(ready.GetFile(), "kanban.db") || !slices.Contains(ready.GetProfiles(), "default") || ready.GetMessage() == "" {
		t.Errorf("InitBoard = %v", ready)
	}
	stats, err := s.Stats(ctx, &kanbanv1.StatsRequest{Profile: "default"})
	if err != nil {
		t.Fatal(err)
	}
	if stats.GetByStatus()[board.Ready] != 1 || stats.GetByAssignee()["default"].GetCounts()[board.Ready] != 1 || stats.GetAt() == nil {
		t.Errorf("Stats = %v", stats)
	}
	assignees, err := s.Assignees(ctx, &kanbanv1.AssigneesRequest{Profile: "default"})
	if err != nil {
		t.Fatal(err)
	}
	found := slices.IndexFunc(assignees.GetAssignees(), func(a *kanbanv1.Assignee) bool { return a.GetName() == "default" })
	if found < 0 || !assignees.GetAssignees()[found].GetOnDisk() || assignees.GetAssignees()[found].GetCounts()[board.Ready] != 1 {
		t.Errorf("Assignees = %v", assignees.GetAssignees())
	}
	diagnostics, err := s.Diagnostics(ctx, &kanbanv1.DiagnosticsRequest{Profile: "default"})
	if err != nil {
		t.Fatal(err)
	}
	if diagnostics.GetAllowed() != "any" {
		t.Errorf("Diagnostics allowed = %q, want any", diagnostics.GetAllowed())
	}
	_, err = s.Diagnostics(ctx, &kanbanv1.DiagnosticsRequest{Profile: "default", Severity: "mild"})
	coded(t, err, connect.CodeInvalidArgument, "an unknown severity")

	read, err := s.Orchestration(ctx, &kanbanv1.OrchestrationRequest{Profile: "default"})
	if err != nil {
		t.Fatal(err)
	}
	if read.GetActiveProfile() != "default" || read.GetResolvedPlanner() != "default" {
		t.Errorf("Orchestration = %v", read)
	}
	on := !read.GetAutoDecompose()
	changed, err := s.Orchestration(ctx, &kanbanv1.OrchestrationRequest{Profile: "default", AutoDecompose: &on})
	if err != nil {
		t.Fatal(err)
	}
	if changed.GetAutoDecompose() != on {
		t.Errorf("changing auto_decompose left %t", changed.GetAutoDecompose())
	}
	nobody := "nobody"
	_, err = s.Orchestration(ctx, &kanbanv1.OrchestrationRequest{Profile: "default", Planner: &nobody})
	coded(t, err, connect.CodeNotFound, "a planner profile that does not exist")

	shown, err := s.ShowBoard(ctx, &kanbanv1.ShowBoardRequest{Profile: "default"})
	if err != nil {
		t.Fatal(err)
	}
	if shown.GetBoard().GetSlug() != board.Default || shown.GetCounts()[board.Ready] != 1 || !strings.HasSuffix(shown.GetBoard().GetFile(),
		"kanban.db") {
		t.Errorf("ShowBoard = %v", shown)
	}
	_, err = s.ShowBoard(ctx, &kanbanv1.ShowBoardRequest{Profile: "default", Slug: "absent"})
	coded(t, err, connect.CodeNotFound, "showing a missing board")

	exported, err := s.ExportBoard(ctx, &kanbanv1.ExportBoardRequest{Profile: "default", Content: true})
	if err != nil {
		t.Fatal(err)
	}
	if int64(len(exported.GetContent())) != exported.GetSize() || exported.GetCounts()["tasks"] != 1 || exported.GetMessage() == "" {
		t.Fatalf("ExportBoard = %d bytes of %d, counts %v", len(exported.GetContent()), exported.GetSize(), exported.GetCounts())
	}
	imported, err := s.ImportBoard(ctx, &kanbanv1.ImportBoardRequest{Profile: "default", Content: exported.GetContent(), Slug: "copy"})
	if err != nil {
		t.Fatal(err)
	}
	if imported.GetBoard() != "copy" || imported.GetCounts()["tasks"] != 1 || imported.GetUsed() {
		t.Errorf("ImportBoard = %v", imported)
	}
	copied, err := s.Tasks(ctx, &kanbanv1.TasksRequest{Profile: "default", Board: "copy"})
	if err != nil {
		t.Fatal(err)
	}
	if len(copied.GetTasks()) != 1 || copied.GetTasks()[0].GetTitle() != "Counted" {
		t.Errorf("the imported board holds %v", copied.GetTasks())
	}
	_, err = s.ImportBoard(ctx, &kanbanv1.ImportBoardRequest{Profile: "default"})
	coded(t, err, connect.CodeInvalidArgument, "an import without an archive")

	swept, err := s.Gc(ctx, &kanbanv1.GcRequest{Profile: "default"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(swept.GetMessage(), "GC complete") {
		t.Errorf("Gc says %q", swept.GetMessage())
	}
	_, err = s.Gc(ctx, &kanbanv1.GcRequest{Profile: "default", EventDays: proto.Int32(-1)})
	coded(t, err, connect.CodeInvalidArgument, "negative retention days")
	repaired, err := s.Repair(ctx, &kanbanv1.RepairRequest{Profile: "default"})
	if err != nil {
		t.Fatal(err)
	}
	if repaired.GetStatus() != "ok" || !strings.Contains(repaired.GetMessage(), "integrity_check ok") {
		t.Errorf("Repair = %v", repaired)
	}

	name := "Empty"
	if _, err := s.SaveBoard(ctx, &kanbanv1.SaveBoardRequest{Profile: "default", Slug: "empty", Create: true, Name: &name}); err != nil {
		t.Fatal(err)
	}
	dispatched, err := s.Dispatch(ctx, &kanbanv1.DispatchRequest{Profile: "default", Board: "empty", DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if !dispatched.GetDryRun() || len(dispatched.GetStarted()) != 0 || !strings.Contains(dispatched.GetMessage(), "Spawned:") {
		t.Errorf("a dry dispatch of an empty board = %v", dispatched)
	}
	_, err = s.Dispatch(ctx, &kanbanv1.DispatchRequest{Profile: "default", Board: "empty", DryRun: true, Max: -1})
	coded(t, err, connect.CodeInvalidArgument, "a negative most tasks")
}

// TestSubscriptionCallsFollowATask verifies that a session subscribes to a task and leaves it again, that a call naming no chat or session
// is refused, and that home channels are listed and refused for an app without one.
func TestSubscriptionCallsFollowATask(t *testing.T) {
	s := served(t)
	ctx := t.Context()
	id := made(t, s, &kanbanv1.SaveRequest{Title: proto.String("Followed"), Assignee: "default"}).GetTask().GetId()
	_, err := s.Subscribe(ctx, &kanbanv1.SubscribeRequest{Profile: "default", Id: id})
	coded(t, err, connect.CodeInvalidArgument, "subscribing nothing")
	followed, err := s.Subscribe(ctx, &kanbanv1.SubscribeRequest{Profile: "default", Id: id, Session: "session-a", Mode: board.ModeBoth})
	if err != nil {
		t.Fatal(err)
	}
	subs := followed.GetSubscriptions()
	if len(subs) != 1 || subs[0].GetApp() != board.PlaceSession || subs[0].GetChat() != "session-a" || subs[0].GetMode() != board.ModeBoth ||
		subs[0].GetOwner() != "default" || followed.GetMessage() != "Subscribed to "+id+" in session session-a." {
		t.Errorf("Subscribe = %v, %q", subs, followed.GetMessage())
	}
	listed, err := s.Subscriptions(ctx, &kanbanv1.SubscriptionsRequest{Profile: "default"})
	if err != nil {
		t.Fatal(err)
	}
	if len(listed.GetSubscriptions()) != 1 {
		t.Errorf("Subscriptions = %v", listed.GetSubscriptions())
	}
	left, err := s.Unsubscribe(ctx, &kanbanv1.UnsubscribeRequest{Profile: "default", Id: id, Session: "session-a"})
	if err != nil {
		t.Fatal(err)
	}
	if len(left.GetSubscriptions()) != 0 || !strings.HasPrefix(left.GetMessage(), "Unsubscribed from "+id) {
		t.Errorf("Unsubscribe = %v, %q", left.GetSubscriptions(), left.GetMessage())
	}
	_, err = s.Unsubscribe(ctx, &kanbanv1.UnsubscribeRequest{Profile: "default", Id: id, Session: "session-a"})
	coded(t, err, connect.CodeNotFound, "leaving a subscription that is gone")
	homes, err := s.HomeChannels(ctx, &kanbanv1.HomeChannelsRequest{Profile: "default", Id: id})
	if err != nil {
		t.Fatal(err)
	}
	if len(homes.GetChannels()) != 0 {
		t.Errorf("home channels without chat apps = %v", homes.GetChannels())
	}
	_, err = s.HomeSubscribe(ctx, &kanbanv1.HomeSubscribeRequest{Profile: "default", Id: id, App: "telegram"})
	coded(t, err, connect.CodeNotFound, "subscribing to a home channel that is not set")
	_, err = s.HomeUnsubscribe(ctx, &kanbanv1.HomeSubscribeRequest{Profile: "default", Id: id, App: "telegram"})
	coded(t, err, connect.CodeNotFound, "leaving a home channel that is not set")
}

// TestPlanAndEstimateCallsRefuseWhatTheyCannotDo verifies that specify and decompose refuse naming one task and all of them, naming
// neither, and handing background work a task out of triage, report each outcome when the caller waits, and say when there is nothing
// to plan, that an estimate without helper models says why, and that a swarm lays out its tasks and refuses one without workers.
func TestPlanAndEstimateCallsRefuseWhatTheyCannotDo(t *testing.T) {
	s := served(t)
	ctx := t.Context()
	id := made(t, s, &kanbanv1.SaveRequest{Title: proto.String("Already ready"), Assignee: "default"}).GetTask().GetId()
	_, err := s.Specify(ctx, &kanbanv1.PlanRequest{Profile: "default", Id: id, All: true})
	coded(t, err, connect.CodeInvalidArgument, "one task and every task")
	_, err = s.Decompose(ctx, &kanbanv1.PlanRequest{Profile: "default"})
	coded(t, err, connect.CodeInvalidArgument, "no task")
	_, err = s.Specify(ctx, &kanbanv1.PlanRequest{Profile: "default", Id: id, Background: true})
	coded(t, err, connect.CodeFailedPrecondition, "a task out of triage handed to background work")
	waited, err := s.Specify(ctx, &kanbanv1.PlanRequest{Profile: "default", Id: id})
	if err != nil {
		t.Fatal(err)
	}
	if outcomes := waited.GetOutcomes(); len(outcomes) != 1 || outcomes[0].GetOk() || outcomes[0].GetTask() != id || outcomes[0].GetReason() == "" {
		t.Errorf("specifying a task out of triage = %v", outcomes)
	}
	none, err := s.Decompose(ctx, &kanbanv1.PlanRequest{Profile: "default", All: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(none.GetOutcomes()) != 0 || none.GetMessage() != "No triage tasks." {
		t.Errorf("decomposing an empty triage = %v, %q", none.GetOutcomes(), none.GetMessage())
	}

	guessed, err := s.Estimate(ctx, &kanbanv1.EstimateRequest{Profile: "default", Title: "Rewrite the parser"})
	if err != nil {
		t.Fatal(err)
	}
	if guessed.GetOk() || guessed.GetReason() != "no helper models are available" {
		t.Errorf("an estimate without helper models = %v", guessed)
	}
	untitled, err := s.Estimate(ctx, &kanbanv1.EstimateRequest{Profile: "default"})
	if err != nil {
		t.Fatal(err)
	}
	if untitled.GetOk() || untitled.GetReason() != "a title is required to estimate" {
		t.Errorf("an estimate without a title = %v", untitled)
	}
	_, err = s.Estimate(ctx, &kanbanv1.EstimateRequest{Profile: "default", Id: "t_missing"})
	coded(t, err, connect.CodeNotFound, "estimating a missing task")

	_, err = s.Swarm(ctx, &kanbanv1.SwarmRequest{Profile: "default", Goal: "Ship", Verifier: "default", Synthesizer: "default"})
	coded(t, err, connect.CodeInvalidArgument, "a swarm without workers")
	laid, err := s.Swarm(ctx, &kanbanv1.SwarmRequest{Profile: "default", Goal: "Ship the release", Verifier: "default",
		Synthesizer: "default", Workers: []*kanbanv1.SwarmWorker{{Profile: "default", Title: "Write the notes"}}})
	if err != nil {
		t.Fatal(err)
	}
	if laid.GetRoot() == "" || len(laid.GetWorkers()) != 1 || laid.GetVerifier() == "" || laid.GetSynthesizer() == "" ||
		!strings.HasPrefix(laid.GetMessage(), "Swarm root: "+laid.GetRoot()) {
		t.Errorf("Swarm = %v", laid)
	}
}

// TestTypedCallsCoverTheirVerbOptions verifies, over a Connect client, the request fields that carry the options of /kanban list, show
// and create and the bytes of an attachment: Tasks lists the caller's own tasks with mine, Task keeps the attempts with an outcome, Save
// reads the details from a file on the server's computer and refuses that file with body, on an edit, by a relative path and when it
// is missing, and Download returns an attachment with its bytes. It verifies that Move refuses with FailedPrecondition, leaving the task
// where it was, a move the task's status has but the task cannot take yet and a move the board refuses.
func TestTypedCallsCoverTheirVerbOptions(t *testing.T) {
	s := served(t)
	client := connected(s)
	ctx := t.Context()
	mine := made(t, s, &kanbanv1.SaveRequest{Title: proto.String("Mine"), Assignee: "default"}).GetTask().GetId()
	unowned := made(t, s, &kanbanv1.SaveRequest{Title: proto.String("Unassigned")}).GetTask().GetId()
	own, err := client.Tasks(ctx, &kanbanv1.TasksRequest{Profile: "default", Mine: true})
	if err != nil {
		t.Fatal(err)
	}
	var listed []string
	for _, row := range own.GetTasks() {
		listed = append(listed, row.GetId())
		if row.GetAssignee() != "default" {
			t.Errorf("Tasks with mine lists %s, assigned to %q", row.GetId(), row.GetAssignee())
		}
	}
	if !slices.Contains(listed, mine) || slices.Contains(listed, unowned) {
		t.Errorf("Tasks with mine = %v, want %s without %s", listed, mine, unowned)
	}

	if _, err := client.Claim(ctx, &kanbanv1.ClaimRequest{Profile: "default", Id: mine}); err != nil {
		t.Fatal(err)
	}
	_, err = client.Move(ctx, &kanbanv1.MoveRequest{Profile: "default", Id: mine, Verb: "request-changes", Reason: "Fix the tests."})
	coded(t, err, connect.CodeFailedPrecondition, "requesting changes outside a review attempt")
	if !strings.Contains(refusalOf(err), "not in a review attempt") {
		t.Errorf("the refusal of request-changes = %q", refusalOf(err))
	}
	if _, err := client.Reclaim(ctx, &kanbanv1.ReclaimRequest{Profile: "default", Id: mine}); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		outcome string
		runs    int
	}{{"", 1}, {board.OutcomeReclaimed, 1}, {board.OutcomeCompleted, 0}, {"running", 0}} {
		read, err := client.Task(ctx, &kanbanv1.TaskRequest{Profile: "default", Id: mine, Outcome: c.outcome})
		if err != nil {
			t.Fatal(err)
		}
		if len(read.GetRuns()) != c.runs {
			t.Errorf("Task with outcome %q lists %d runs, want %d", c.outcome, len(read.GetRuns()), c.runs)
		}
	}
	_, err = client.Task(ctx, &kanbanv1.TaskRequest{Profile: "default", Id: mine, Outcome: "weird"})
	coded(t, err, connect.CodeInvalidArgument, "an unknown outcome")

	folder := t.TempDir()
	spec := filepath.Join(folder, "spec.md")
	// The file starts with a byte order mark, which the details leave out.
	if err := os.WriteFile(spec, append([]byte{0xef, 0xbb, 0xbf}, "Details from a file.\n"...), 0o600); err != nil {
		t.Fatal(err)
	}
	filed, err := client.Save(ctx, &kanbanv1.SaveRequest{Profile: "default", Title: proto.String("Filed"), BodyPath: spec})
	if err != nil {
		t.Fatal(err)
	}
	if body := strings.TrimSpace(filed.GetTask().GetBody()); body != "Details from a file." {
		t.Errorf("a task created with body_path has the details %q", body)
	}
	for _, c := range []struct {
		what    string
		request *kanbanv1.SaveRequest
		code    connect.Code
	}{
		{"body with body_path", &kanbanv1.SaveRequest{Title: proto.String("X"), Body: proto.String("Typed"), BodyPath: spec},
			connect.CodeInvalidArgument},
		{"body_path on an edit", &kanbanv1.SaveRequest{Id: mine, BodyPath: spec}, connect.CodeInvalidArgument},
		{"a relative body_path", &kanbanv1.SaveRequest{Title: proto.String("X"), BodyPath: "spec.md"}, connect.CodeInvalidArgument},
		{"a missing body_path", &kanbanv1.SaveRequest{Title: proto.String("X"), BodyPath: filepath.Join(folder, "absent.md")},
			connect.CodeNotFound},
	} {
		c.request.Profile = "default"
		_, err := client.Save(ctx, c.request)
		coded(t, err, c.code, c.what)
	}

	attached, err := client.Attach(ctx, &kanbanv1.AttachRequest{Profile: "default", Id: mine, Name: "notes.txt", ContentType: "text/plain",
		Content: []byte("hello")})
	if err != nil {
		t.Fatal(err)
	}
	files := attached.GetAttachments()
	if len(files) != 1 || files[0].GetTask() != mine {
		t.Fatalf("attachments after an upload = %v", files)
	}
	fetched, err := client.Download(ctx, &kanbanv1.DownloadRequest{Profile: "default", Attachment: files[0].GetId()})
	if err != nil {
		t.Fatal(err)
	}
	if string(fetched.GetContent()) != "hello" || fetched.GetAttachment().GetName() != "notes.txt" ||
		fetched.GetAttachment().GetTask() != mine || fetched.GetAttachment().GetSize() != 5 {
		t.Errorf("Download = %v with %q", fetched.GetAttachment(), fetched.GetContent())
	}
	_, err = client.Download(ctx, &kanbanv1.DownloadRequest{Profile: "default", Attachment: 999})
	coded(t, err, connect.CodeNotFound, "downloading a missing attachment")

	parent := made(t, s, &kanbanv1.SaveRequest{Title: proto.String("Parent"), Assignee: "default"}).GetTask().GetId()
	child := made(t, s, &kanbanv1.SaveRequest{Title: proto.String("Child"), Assignee: "default", Parents: []string{parent}}).GetTask().GetId()
	_, err = client.Move(ctx, &kanbanv1.MoveRequest{Profile: "default", Id: child, Verb: "promote"})
	coded(t, err, connect.CodeFailedPrecondition, "promoting a task whose parent is open")
	if !strings.Contains(refusalOf(err), "waits on parent task "+parent+", which is not done") {
		t.Errorf("the refusal of a promote behind an open parent = %q", refusalOf(err))
	}
	if status := task(t, s, child).GetTask().GetStatus(); status != board.Todo {
		t.Errorf("a refused promote left the task %s, want todo", status)
	}
	// A first review needs no reviewer, as /kanban request-review takes it: the task goes to review with its assignee.
	if _, err := client.Move(ctx, &kanbanv1.MoveRequest{Profile: "default", Id: parent, Verb: "request-review"}); err != nil {
		t.Fatalf("a first review without a reviewer = %v, want it taken as the text verb takes it", err)
	}
	if read := task(t, s, parent).GetTask(); read.GetStatus() != board.Review || read.GetAssignee() != "default" {
		t.Fatalf("a first review left the task %s assigned to %q, want review assigned to default", read.GetStatus(), read.GetAssignee())
	}
	// Changes requested in a review claimed while nobody held the task leave no reviewer on record, so the next review has to name one.
	if _, err := client.Assign(ctx, &kanbanv1.AssignRequest{Profile: "default", Id: parent}); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Claim(ctx, &kanbanv1.ClaimRequest{Profile: "default", Id: parent}); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Move(ctx, &kanbanv1.MoveRequest{Profile: "default", Id: parent, Verb: "request-changes",
		Reason: "Cover the edge cases."}); err != nil {
		t.Fatal(err)
	}
	if read := task(t, s, parent).GetTask(); read.GetStatus() != board.Ready || read.GetAssignee() != "default" {
		t.Fatalf("requested changes left the task %s assigned to %q, want ready with its implementer", read.GetStatus(),
			read.GetAssignee())
	}
	_, err = client.Move(ctx, &kanbanv1.MoveRequest{Profile: "default", Id: parent, Verb: "request-review"})
	coded(t, err, connect.CodeFailedPrecondition, "a review without a reviewer on record")
	if !strings.Contains(refusalOf(err), "no prior reviewer on record") {
		t.Errorf("the refusal of a review without a reviewer = %q", refusalOf(err))
	}
	if status := task(t, s, parent).GetTask().GetStatus(); status != board.Ready {
		t.Errorf("a refused review left the task %s, want ready", status)
	}
	said, err := client.Command(ctx, &kanbanv1.CommandRequest{Profile: "default", Words: "request-review " + parent})
	if err != nil || said.GetOk() || !strings.Contains(said.GetOutput(), "no prior reviewer on record") {
		t.Errorf("/kanban request-review without a reviewer on record = %v, %v, want the same refusal", said, err)
	}
	if status := task(t, s, parent).GetTask().GetStatus(); status != board.Ready {
		t.Errorf("a review refused in words left the task %s, want ready", status)
	}
	if _, err := client.Move(ctx, &kanbanv1.MoveRequest{Profile: "default", Id: parent, Verb: "request-review",
		Reviewer: "default"}); err != nil {
		t.Fatalf("a review naming its reviewer = %v, want it taken", err)
	}
	if status := task(t, s, parent).GetTask().GetStatus(); status != board.Review {
		t.Errorf("a review naming its reviewer left the task %s, want review", status)
	}

	// A blocked task that holds no block kind takes the block move that records what it waits on, as /kanban block --kind does, and
	// stays blocked.
	for _, by := range []string{"move", "words"} {
		added := made(t, s, &kanbanv1.SaveRequest{Title: proto.String("Held by " + by), Assignee: "default", Blocked: true})
		if !slices.Contains(verbsOf(added.GetMoves()), "block") {
			t.Errorf("moves of an unclassified blocked task = %v, want block among them", verbsOf(added.GetMoves()))
		}
		held := added.GetTask()
		if by == "move" {
			_, err = client.Move(ctx, &kanbanv1.MoveRequest{Profile: "default", Id: held.GetId(), Verb: "block", Kind: board.NeedsInput})
		} else {
			var answered *kanbanv1.CommandResponse
			answered, err = client.Command(ctx, &kanbanv1.CommandRequest{Profile: "default", Words: "block " + held.GetId() + " --kind " +
				board.NeedsInput})
			if err == nil && !answered.GetOk() {
				err = errors.New(answered.GetOutput())
			}
		}
		if err != nil {
			t.Fatalf("classifying a blocked task by %s = %v", by, err)
		}
		if read := task(t, s, held.GetId()).GetTask(); read.GetStatus() != board.Blocked || read.GetBlockKind() != board.NeedsInput {
			t.Errorf("a blocked task classified by %s is %s with kind %q, want blocked with %s", by, read.GetStatus(), read.GetBlockKind(),
				board.NeedsInput)
		}
		_, err = client.Move(ctx, &kanbanv1.MoveRequest{Profile: "default", Id: held.GetId(), Verb: "block", Kind: board.Capability})
		coded(t, err, connect.CodeInvalidArgument, "blocking a blocked task that already holds a kind")
	}
}

// TestSwarmBlackboardTakesPosts verifies over a Connect client that the blackboard of a swarm holds its topology once laid out, that Post
// puts JSON and plain text on it under a key with its author and a later post replaces the value, that a key the board keeps, an empty
// value, a task that is not a swarm root and a missing task are refused, and that /kanban post and /kanban blackboard reach the same
// blackboard.
func TestSwarmBlackboardTakesPosts(t *testing.T) {
	s := served(t)
	client := connected(s)
	ctx := t.Context()
	laid, err := client.Swarm(ctx, &kanbanv1.SwarmRequest{Profile: "default", Goal: "Ship the release", Verifier: "default",
		Synthesizer: "default", Workers: []*kanbanv1.SwarmWorker{{Profile: "default", Title: "Write the notes"}}})
	if err != nil {
		t.Fatal(err)
	}
	root := laid.GetRoot()
	entry := func(read *kanbanv1.BlackboardResponse, key string) *kanbanv1.BlackboardEntry {
		t.Helper()
		for _, found := range read.GetEntries() {
			if found.GetKey() == key {
				return found
			}
		}
		t.Fatalf("the blackboard %v has no %s", read.GetEntries(), key)
		return nil
	}
	read, err := client.Blackboard(ctx, &kanbanv1.BlackboardRequest{Profile: "default", Root: root})
	if err != nil {
		t.Fatal(err)
	}
	if topology := entry(read, "topology"); len(read.GetEntries()) != 1 || !strings.Contains(topology.GetValue(), laid.GetVerifier()) {
		t.Errorf("the blackboard of a new swarm = %v", read.GetEntries())
	}
	posted, err := client.Post(ctx, &kanbanv1.PostRequest{Profile: "default", Root: root, Key: "api_shape", Value: `{"routes": 3}`,
		Author: "worker-a"})
	if err != nil {
		t.Fatal(err)
	}
	if shape := entry(posted, "api_shape"); shape.GetValue() != `{"routes":3}` || shape.GetAuthor() != "worker-a" ||
		posted.GetMessage() != "Posted api_shape on the blackboard of swarm "+root+"." {
		t.Errorf("posting JSON = %v, %q", shape, posted.GetMessage())
	}
	plain, err := client.Post(ctx, &kanbanv1.PostRequest{Profile: "default", Root: root, Key: "status", Value: "halfway there"})
	if err != nil {
		t.Fatal(err)
	}
	if status := entry(plain, "status"); status.GetValue() != `"halfway there"` || status.GetAuthor() != "default" {
		t.Errorf("posting plain text = %v", status)
	}
	again, err := client.Post(ctx, &kanbanv1.PostRequest{Profile: "default", Root: root, Key: "api_shape", Value: "4"})
	if err != nil {
		t.Fatal(err)
	}
	if shape := entry(again, "api_shape"); shape.GetValue() != "4" || len(again.GetEntries()) != 3 {
		t.Errorf("posting a key again = %v", again.GetEntries())
	}
	for _, c := range []struct {
		what    string
		request *kanbanv1.PostRequest
		code    connect.Code
	}{
		{"the topology key", &kanbanv1.PostRequest{Root: root, Key: "topology", Value: "1"}, connect.CodeInvalidArgument},
		{"an empty value", &kanbanv1.PostRequest{Root: root, Key: "status", Value: " "}, connect.CodeInvalidArgument},
		{"a task that is not a swarm root", &kanbanv1.PostRequest{Root: laid.GetWorkers()[0], Key: "status", Value: "1"},
			connect.CodeFailedPrecondition},
		{"a missing task", &kanbanv1.PostRequest{Root: "t_missing", Key: "status", Value: "1"}, connect.CodeNotFound},
	} {
		c.request.Profile = "default"
		_, err := client.Post(ctx, c.request)
		coded(t, err, c.code, "posting on "+c.what)
	}
	_, err = client.Blackboard(ctx, &kanbanv1.BlackboardRequest{Profile: "default", Root: laid.GetVerifier()})
	coded(t, err, connect.CodeFailedPrecondition, "reading the blackboard of a task that is not a swarm root")
	said, err := client.Command(ctx, &kanbanv1.CommandRequest{Profile: "default", Words: "post " + root + ` note "from a slash command"`})
	if err != nil || !said.GetOk() {
		t.Fatalf("/kanban post = %v, %v", said, err)
	}
	shown, err := client.Command(ctx, &kanbanv1.CommandRequest{Profile: "default", Words: "blackboard " + root})
	if err != nil || !shown.GetOk() || !strings.Contains(shown.GetOutput(), `note = "from a slash command"`) {
		t.Errorf("/kanban blackboard = %v, %v", shown, err)
	}
}

// TestWatchBoardsFollowsTheBoards verifies over a Connect client that WatchBoards sends the boards at once, sends them again when a board
// is made, the active board changes and a task changes the counts of a board, and sends nothing while nothing changes.
func TestWatchBoardsFollowsTheBoards(t *testing.T) {
	s := served(t)
	client := connected(s)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	stream, err := client.WatchBoards(ctx, &kanbanv1.BoardsRequest{Profile: "default"})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	first, err := stream.Receive()
	if err != nil || len(first.GetBoards()) != 1 || first.GetCurrent() != board.Default {
		t.Fatalf("the first boards = %v, %v, want the default board alone", first, err)
	}
	// until reads lists until one satisfies want, since several changes can arrive as one list or as several.
	until := func(what string, want func(*kanbanv1.BoardsResponse) bool) {
		t.Helper()
		for {
			next, err := stream.Receive()
			if err != nil {
				t.Fatalf("waiting for %s: %v", what, err)
			}
			if want(next) {
				return
			}
		}
	}
	name := "Side work"
	_, err = s.SaveBoard(ctx, &kanbanv1.SaveBoardRequest{Profile: "default", Slug: "side", Create: true, Name: &name, Use: true})
	if err != nil {
		t.Fatal(err)
	}
	until("the made board, active", func(listed *kanbanv1.BoardsResponse) bool {
		return len(listed.GetBoards()) == 2 && listed.GetCurrent() == "side"
	})
	made(t, s, &kanbanv1.SaveRequest{Title: proto.String("Counted"), Assignee: "default", Board: "side"})
	until("the side board counting its task", func(listed *kanbanv1.BoardsResponse) bool {
		return slices.ContainsFunc(listed.GetBoards(), func(found *kanbanv1.Board) bool {
			return found.GetSlug() == "side" && found.GetTotal() == 1
		})
	})
	quiet := make(chan *kanbanv1.BoardsResponse, 1)
	go func() {
		if more, err := stream.Receive(); err == nil {
			quiet <- more
		}
	}()
	select {
	case more := <-quiet:
		t.Fatalf("WatchBoards sent %v with nothing changed", more)
	case <-time.After(time.Second):
	}
}

// TestWatchEventsFollowsTheBoard verifies over a Connect client that WatchEvents refuses an unknown event kind and a board that does not
// exist before it streams, sends the most recent events first when asked, then each new event of the kinds asked for as it is written,
// and nothing while nothing is written, and that following a board ends without an error when its context ends.
func TestWatchEventsFollowsTheBoard(t *testing.T) {
	s := served(t)
	client := connected(s)
	first := made(t, s, &kanbanv1.SaveRequest{Title: proto.String("First"), Assignee: "default"}).GetTask().GetId()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	for _, c := range []struct {
		what    string
		request *kanbanv1.WatchEventsRequest
		code    connect.Code
	}{
		{"an unknown event kind", &kanbanv1.WatchEventsRequest{Profile: "default", Kinds: []string{"made_up"}}, connect.CodeInvalidArgument},
		{"a board that does not exist", &kanbanv1.WatchEventsRequest{Profile: "default", Board: "absent"}, connect.CodeNotFound},
	} {
		stream, err := client.WatchEvents(ctx, c.request)
		if err == nil {
			_, err = stream.Receive()
			stream.Close()
		}
		coded(t, err, c.code, "watching "+c.what)
	}

	stream, err := client.WatchEvents(ctx, &kanbanv1.WatchEventsRequest{Profile: "default", Kinds: []string{kanbanconfig.EventCreated},
		Recent: true})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	recent, err := stream.Receive()
	if err != nil || len(recent.GetEvents()) != 1 || recent.GetEvents()[0].GetTask() != first || recent.GetCursor() == 0 {
		t.Fatalf("the recent events = %v, %v, want the creation of %s", recent, err, first)
	}
	if _, err := s.Comment(ctx, &kanbanv1.CommentRequest{Profile: "default", Id: first, Text: "Not a creation."}); err != nil {
		t.Fatal(err)
	}
	second := made(t, s, &kanbanv1.SaveRequest{Title: proto.String("Second"), Assignee: "default"}).GetTask().GetId()
	next, err := stream.Receive()
	if err != nil || len(next.GetEvents()) != 1 || next.GetEvents()[0].GetTask() != second ||
		next.GetEvents()[0].GetKind() != kanbanconfig.EventCreated || next.GetCursor() <= recent.GetCursor() {
		t.Fatalf("the next events = %v, %v, want only the creation of %s", next, err, second)
	}
	quiet := make(chan *kanbanv1.EventsResponse, 1)
	go func() {
		if more, err := stream.Receive(); err == nil {
			quiet <- more
		}
	}()
	select {
	case more := <-quiet:
		t.Fatalf("WatchEvents sent %v with nothing written", more)
	case <-time.After(time.Second):
	}

	gone, err := client.WatchEvents(ctx, &kanbanv1.WatchEventsRequest{Profile: "default", Kinds: []string{kanbanconfig.EventDeleted},
		After: next.GetCursor()})
	if err != nil {
		t.Fatal(err)
	}
	defer gone.Close()
	for _, request := range []*kanbanv1.RemoveRequest{{Profile: "default", Id: first}, {Profile: "default", Id: first, Delete: true}} {
		if _, err := s.Remove(ctx, request); err != nil {
			t.Fatal(err)
		}
	}
	deleted, err := gone.Receive()
	if err != nil || len(deleted.GetEvents()) != 1 || deleted.GetEvents()[0].GetTask() != first ||
		deleted.GetEvents()[0].GetTitle() != "First" || deleted.GetEvents()[0].GetKind() != kanbanconfig.EventDeleted {
		t.Fatalf("the events after a deletion = %v, %v, want the deletion of %s", deleted, err, first)
	}

	following, stop := context.WithCancel(t.Context())
	ended := make(chan error, 1)
	go func() {
		ended <- s.verbs.Follow(following, "", board.EventQuery{}, false, "", func(Batch) error { return nil })
	}()
	stop()
	select {
	case err := <-ended:
		if err != nil {
			t.Errorf("Follow ended with %v when its context ended, want nil", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Follow did not end when its context ended")
	}
}

// TestWatchEventsResumesFromItsCursor verifies over a Connect client that a WatchEvents stream sends its starting cursor and history
// before any event, that a stream opened again from the last cursor with resume set sends the event written while it was gone first and
// none twice, also from the cursor 0 of a board that had no events, and that a cursor GC pruned events after, a cursor of another
// history and a cursor past the newest event are answered with missed, no events and the newest cursor, by WatchEvents and by Events,
// after which the stream goes on with the next event.
func TestWatchEventsResumesFromItsCursor(t *testing.T) {
	s := served(t)
	client := connected(s)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	open := func(request *kanbanv1.WatchEventsRequest) (kanbanv1connect.KanbanServiceWatchEventsClientStream, *kanbanv1.EventsResponse) {
		t.Helper()
		request.Profile = "default"
		stream, err := client.WatchEvents(ctx, request)
		if err != nil {
			t.Fatal(err)
		}
		first, err := stream.Receive()
		if err != nil {
			stream.Close()
			t.Fatal(err)
		}
		return stream, first
	}
	created := func(answer *kanbanv1.EventsResponse) []string {
		var tasks []string
		for _, event := range answer.GetEvents() {
			if event.GetKind() == kanbanconfig.EventCreated {
				tasks = append(tasks, event.GetTask())
			}
		}
		return tasks
	}

	following, start := open(&kanbanv1.WatchEventsRequest{})
	history := start.GetHistory()
	if len(start.GetEvents()) != 0 || history == "" || start.GetMissed() {
		t.Fatalf("the first message of a stream = %v, want no events, the starting cursor and the board's history", start)
	}
	first := made(t, s, &kanbanv1.SaveRequest{Title: proto.String("First"), Assignee: "default"}).GetTask().GetId()
	seen, err := following.Receive()
	if err != nil || !slices.Contains(created(seen), first) || seen.GetHistory() != history {
		t.Fatalf("the events after the first task was made = %v, %v", seen, err)
	}
	// The stream breaks, and a task is made while nobody follows.
	following.Close()
	second := made(t, s, &kanbanv1.SaveRequest{Title: proto.String("Second"), Assignee: "default"}).GetTask().GetId()
	resumed, again := open(&kanbanv1.WatchEventsRequest{After: seen.GetCursor(), Resume: true, History: history})
	if got := created(again); again.GetMissed() || !slices.Equal(got, []string{second}) || again.GetCursor() <= seen.GetCursor() {
		t.Errorf("the first message of the resumed stream = %v, want the creation of %s alone", again, second)
	}
	resumed.Close()
	// The starting cursor of a board that had no events resumes too, from its first event on.
	fromStart, whole := open(&kanbanv1.WatchEventsRequest{After: start.GetCursor(), Resume: true, History: history})
	if got := created(whole); whole.GetMissed() || !slices.Equal(got, []string{first, second}) {
		t.Errorf("the stream resumed from the starting cursor sent %v, want the creations of %s and %s in order", whole, first, second)
	}
	fromStart.Close()

	for _, c := range []struct {
		what    string
		request *kanbanv1.WatchEventsRequest
	}{
		{"a cursor of another history", &kanbanv1.WatchEventsRequest{After: seen.GetCursor(), Resume: true, History: "elsewhere"}},
		{"a cursor past the newest event", &kanbanv1.WatchEventsRequest{After: again.GetCursor() + 1000, Resume: true, History: history}},
	} {
		stream, said := open(c.request)
		if !said.GetMissed() || len(said.GetEvents()) != 0 || said.GetCursor() < again.GetCursor() || said.GetHistory() != history {
			t.Errorf("resuming from %s = %v, want missed, no events and the newest cursor", c.what, said)
		}
		stream.Close()
	}

	// GC prunes the events of the archived first task, which the starting cursor comes before.
	if _, err := s.Remove(ctx, &kanbanv1.RemoveRequest{Profile: "default", Id: first}); err != nil {
		t.Fatal(err)
	}
	store, err := s.store("")
	if err != nil {
		t.Fatal(err)
	}
	// Events are stamped to the second, so the pruning cutoff has to pass the second they were written in.
	time.Sleep(1100 * time.Millisecond)
	swept, err := store.GC(ctx, time.Nanosecond, 0)
	if err != nil || swept.Events == 0 {
		t.Fatalf("GC = %+v, %v, want the events of the archived task pruned", swept, err)
	}
	pruned, said := open(&kanbanv1.WatchEventsRequest{After: start.GetCursor(), Resume: true, History: history})
	defer pruned.Close()
	if !said.GetMissed() || len(said.GetEvents()) != 0 || said.GetCursor() < again.GetCursor() {
		t.Fatalf("resuming from a cursor before pruned events = %v, want missed, no events and the newest cursor", said)
	}
	paged, err := client.Events(ctx, &kanbanv1.EventsRequest{Profile: "default", After: seen.GetCursor(), History: history})
	if err != nil || !paged.GetMissed() || len(paged.GetEvents()) != 0 || paged.GetCursor() != said.GetCursor() {
		t.Errorf("Events after a cursor before pruned events = %v, %v, want missed with the newest cursor", paged, err)
	}
	// The stream that said missed goes on with the next event.
	third := made(t, s, &kanbanv1.SaveRequest{Title: proto.String("Third"), Assignee: "default"}).GetTask().GetId()
	next, err := pruned.Receive()
	if err != nil || next.GetMissed() || !slices.Equal(created(next), []string{third}) {
		t.Errorf("the events after the missed answer = %v, %v, want the creation of %s", next, err, third)
	}
	resumable, err := client.Events(ctx, &kanbanv1.EventsRequest{Profile: "default", After: said.GetCursor(), History: history})
	if err != nil || resumable.GetMissed() || !slices.Equal(created(resumable), []string{third}) {
		t.Errorf("Events after the newest cursor = %v, %v, want the creation of %s", resumable, err, third)
	}
}
