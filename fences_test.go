package icebath

import (
	"errors"
	"io"
	"testing"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1/sessionsv1connect"
)

// changeToAnOldReadFenced verifies that a change sent with the fences of a session read before another change is refused as a revision
// conflict, that RenameSession reads the session again and sends it once more, that Reread refuses an ID that names no session, and that
// a stream that ends before its done message is cut.
func changeToAnOldReadFenced(t *testing.T, j *journey) {
	ctx := timed(t)
	c := clientOf(t, j.srv)
	sessions := sessionsv1connect.NewSessionServiceClient(c.Conn())
	id, _ := opened(t, ctx, c, "")
	read, err := c.Reread(id, "")(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if revision, generation := Fences(read); revision == nil || generation == nil || *revision != read.GetRuntimeRevision() {
		t.Errorf("Fences(%v) = %v, %v, want the session's revision and generation", read.GetId(), revision, generation)
	}
	if _, err := sessions.Rename(ctx, &sessionsv1.RenameRequest{Id: id, Title: "Theirs"}); err != nil {
		t.Fatal(err)
	}
	revision, generation := Fences(read)
	_, err = sessions.Rename(ctx, &sessionsv1.RenameRequest{Id: id, Title: "Stale", ExpectedRevision: revision,
		ExpectedGeneration: generation})
	if refusal, refused := fault.Refused(err); !refused || refusal.Reason != fault.ReasonRevisionConflict {
		t.Fatalf("a rename fenced with an old read = %v, want a revision conflict", err)
	}
	renamed, err := c.RenameSession(ctx, read, &sessionsv1.RenameRequest{Title: "Mine", RequestId: "rename-1"})
	if err != nil || renamed.GetTitle() != "Mine" {
		t.Fatalf("RenameSession() of an old read = %v, %v, want it renamed after reading it again", renamed, err)
	}
	if now, err := c.Reread(id, "")(ctx); err != nil || now.GetTitle() != "Mine" {
		t.Errorf("after RenameSession the session reads %q, %v, want Mine", now.GetTitle(), err)
	}
	if _, err := c.Reread("no-such-session", "")(ctx); connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("Reread() of no session = %v, want NotFound", err)
	}
	lines := 0
	done, err := c.MaintainSessions(ctx, &sessionsv1.MaintainRequest{Task: sessionsv1.Task_TASK_DELETE_EMPTY, DryRun: true},
		func(*sessionsv1.MaintainResponse) { lines++ })
	if err != nil || !done.GetDone() || lines == 0 {
		t.Errorf("a dry run of a maintenance task = %v, %v after %d messages, want its last message", done, err, lines)
	}
	given := []*sessionsv1.MaintainResponse{{Line: "Checking."}, {Line: "Still checking."}}
	took := 0
	if _, err := Through(func() (*sessionsv1.MaintainResponse, error) {
		if len(given) == 0 {
			return nil, io.EOF
		}
		next := given[0]
		given = given[1:]
		return next, nil
	}, func(*sessionsv1.MaintainResponse) { took++ }); !errors.Is(err, ErrCut) || took != 2 {
		t.Errorf("a task stream that ended before its done message = %v after %d messages, want ErrCut after 2", err, took)
	}
	ended := []*sessionsv1.MaintainResponse{{Line: "Checking."}, {Line: "Done.", Done: true}}
	last, err := Through(func() (*sessionsv1.MaintainResponse, error) {
		next := ended[0]
		ended = ended[1:]
		return next, nil
	}, nil)
	if err != nil || last.GetLine() != "Done." {
		t.Errorf("a task stream that ended with its done message = %v, %v, want that message", last, err)
	}
}
