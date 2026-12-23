package icebath

import (
	"cmp"
	"context"
	"errors"
	"io"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1/agentv1connect"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1/sessionsv1connect"
)

// ErrCut is the error of a task stream that ended before the message that ends it, one whose done is set: the server stopped before it
// finished, so the task may have done part of its work.
var ErrCut = errors.New("The server stopped before it finished. Try again.")

// Through reads a task stream to its end with receive, the Receive of a stream that ends with a message whose done is set, such as
// SessionService.Save, Restore and Maintain, and hands each every message in order. It returns the message that ended the task, whose
// failed field says whether the task failed and whose line says why, ErrCut when the stream ended before that message, or the error the
// stream ended with. The program closes the stream.
func Through[M interface{ GetDone() bool }](receive func() (M, error), each func(M)) (M, error) {
	var none M
	for {
		msg, err := receive()
		switch {
		case errors.Is(err, io.EOF):
			return none, ErrCut
		case err != nil:
			return none, err
		}
		if each != nil {
			each(msg)
		}
		if msg.GetDone() {
			return msg, nil
		}
	}
}

// RestoreSessions imports the sessions of a JSONL export that a profile misses (SessionService.Restore), hands each every progress line
// in order, and returns the message that ended the import, ErrCut when the stream ended before it, or the error it ended with.
func (c *Client) RestoreSessions(ctx context.Context, request *sessionsv1.RestoreRequest,
	each func(*sessionsv1.RestoreResponse)) (*sessionsv1.RestoreResponse, error) {
	stream, err := sessionsv1connect.NewSessionServiceClient(c.conn).Restore(ctx, orNew(request))
	if err != nil {
		return nil, err
	}
	defer stream.Close()
	return Through(stream.Receive, each)
}

// MaintainSessions runs a maintenance task of the session store (SessionService.Maintain), hands each every progress line in order, and
// returns the message that ended the task, ErrCut when the stream ended before it, or the error it ended with.
func (c *Client) MaintainSessions(ctx context.Context, request *sessionsv1.MaintainRequest,
	each func(*sessionsv1.MaintainResponse)) (*sessionsv1.MaintainResponse, error) {
	stream, err := sessionsv1connect.NewSessionServiceClient(c.conn).Maintain(ctx, orNew(request))
	if err != nil {
		return nil, err
	}
	defer stream.Close()
	return Through(stream.Receive, each)
}

// Fences returns the revision and the generation of session as the store last wrote them, which a change a client makes to the session it
// showed sends as expected_revision and expected_generation, so the store refuses the change when the session changed meanwhile. It
// returns nil and nil for no session, which sends no fence.
func Fences(session *sessionsv1.Session) (revision, generation *int64) {
	if session == nil {
		return nil, nil
	}
	return new(session.GetRuntimeRevision()), new(session.GetRuntimeGeneration())
}

// Reread returns what reads the session with ID id in profile again (SessionService.Resolve), as Resend reads it after the store refused a
// change: the session as it is now, or NotFound when no session has that ID any more, also when the ID now names another session.
func (c *Client) Reread(id, profile string) func(context.Context) (*sessionsv1.Session, error) {
	sessions := sessionsv1connect.NewSessionServiceClient(c.conn)
	return func(ctx context.Context) (*sessionsv1.Session, error) {
		resolved, err := sessions.Resolve(ctx, &sessionsv1.ResolveRequest{Ref: id, Profile: profile})
		if err != nil {
			return nil, err
		}
		if resolved.GetSession().GetId() != id {
			return nil, connect.NewError(connect.CodeNotFound, "The session "+id+" is gone, so nothing was changed.")
		}
		return resolved.GetSession(), nil
	}
}

// Resend sends a change to session with send, which sends the fences of the session it is given, and when the store refuses it because
// the session changed since it was read (revision_conflict) or a newer turn wrote it (stale_generation), reads the session again with read
// and sends the change once more with the session read. Any other outcome is send's.
func Resend[T any](ctx context.Context, session *sessionsv1.Session, read func(context.Context) (*sessionsv1.Session, error),
	send func(ctx context.Context, session *sessionsv1.Session) (T, error)) (T, error) {
	out, err := send(ctx, session)
	if refusal, refused := fault.Refused(err); !refused || refusal.Reason != fault.ReasonRevisionConflict &&
		refusal.Reason != fault.ReasonStaleGeneration {
		return out, err
	}
	again, err := read(ctx)
	if err != nil {
		var none T
		return none, err
	}
	return send(ctx, again)
}

// resent returns the request ID of a change sent again with new fences: a key of its own, since the store keeps the first request under
// the program's key and refuses another under it.
func resent(key string, again bool) string {
	if key == "" || !again {
		return key
	}
	return key + ":fenced"
}

// fencing runs Resend for a change to session, in profile when it names one and in the session's own otherwise, with send given the
// session to fence with and whether it is the second send.
func (c *Client) fencing(ctx context.Context, session *sessionsv1.Session, profile string,
	send func(ctx context.Context, session *sessionsv1.Session, again bool) error) error {
	sent := 0
	_, err := Resend(ctx, session, c.Reread(session.GetId(), cmp.Or(profile, session.GetProfile())),
		func(ctx context.Context, read *sessionsv1.Session) (struct{}, error) {
			sent++
			return struct{}{}, send(ctx, read, sent > 1)
		})
	return err
}

// RenameSession renames session as the client last read it (SessionService.Rename with request's title and request ID), fenced with the
// session's revision and generation and sent once more after the session is read again when the session changed meanwhile.
func (c *Client) RenameSession(ctx context.Context, session *sessionsv1.Session,
	request *sessionsv1.RenameRequest) (*sessionsv1.RenameResponse, error) {
	sessions := sessionsv1connect.NewSessionServiceClient(c.conn)
	request = orNew(request)
	var answer *sessionsv1.RenameResponse
	err := c.fencing(ctx, session, request.GetProfile(), func(ctx context.Context, read *sessionsv1.Session, again bool) error {
		fenced := proto.CloneOf(request)
		fenced.Id, fenced.Profile, fenced.RequestId = read.GetId(), cmp.Or(request.GetProfile(), read.GetProfile()),
			resent(request.GetRequestId(), again)
		fenced.ExpectedRevision, fenced.ExpectedGeneration = Fences(read)
		var err error
		answer, err = sessions.Rename(ctx, fenced)
		return err
	})
	return answer, err
}

// MarkSession pins, archives, hides, marks read or unread, or retitles session as the client last read it (SessionService.Mark), fenced
// and sent once more as RenameSession is.
func (c *Client) MarkSession(ctx context.Context, session *sessionsv1.Session, request *sessionsv1.MarkRequest) (*sessionsv1.MarkResponse,
	error) {
	sessions := sessionsv1connect.NewSessionServiceClient(c.conn)
	request = orNew(request)
	var answer *sessionsv1.MarkResponse
	err := c.fencing(ctx, session, request.GetProfile(), func(ctx context.Context, read *sessionsv1.Session, again bool) error {
		fenced := proto.CloneOf(request)
		fenced.Id, fenced.Profile, fenced.RequestId = read.GetId(), cmp.Or(request.GetProfile(), read.GetProfile()),
			resent(request.GetRequestId(), again)
		fenced.ExpectedRevision, fenced.ExpectedGeneration = Fences(read)
		var err error
		answer, err = sessions.Mark(ctx, fenced)
		return err
	})
	return answer, err
}

// BranchSession branches session as the client last read it into a new session (SessionService.Branch), fenced and sent once more as
// RenameSession is.
func (c *Client) BranchSession(ctx context.Context, session *sessionsv1.Session,
	request *sessionsv1.BranchRequest) (*sessionsv1.BranchResponse, error) {
	sessions := sessionsv1connect.NewSessionServiceClient(c.conn)
	request = orNew(request)
	var answer *sessionsv1.BranchResponse
	err := c.fencing(ctx, session, request.GetProfile(), func(ctx context.Context, read *sessionsv1.Session, again bool) error {
		fenced := proto.CloneOf(request)
		fenced.Id, fenced.Profile, fenced.RequestId = read.GetId(), cmp.Or(request.GetProfile(), read.GetProfile()),
			resent(request.GetRequestId(), again)
		fenced.ExpectedRevision, fenced.ExpectedGeneration = Fences(read)
		var err error
		answer, err = sessions.Branch(ctx, fenced)
		return err
	})
	return answer, err
}

// DeleteSession deletes session as the client last read it, with its continuations and subagents (SessionService.Delete), fenced and sent
// once more as RenameSession is. A delete that something blocks is refused with the slash command that clears the block in its message,
// or cleared first with DeleteRequest.clear_blockers.
func (c *Client) DeleteSession(ctx context.Context, session *sessionsv1.Session,
	request *sessionsv1.DeleteRequest) (*sessionsv1.DeleteResponse, error) {
	sessions := sessionsv1connect.NewSessionServiceClient(c.conn)
	request = orNew(request)
	var answer *sessionsv1.DeleteResponse
	err := c.fencing(ctx, session, request.GetProfile(), func(ctx context.Context, read *sessionsv1.Session, again bool) error {
		fenced := proto.CloneOf(request)
		fenced.Id, fenced.Profile, fenced.RequestId = read.GetId(), cmp.Or(request.GetProfile(), read.GetProfile()),
			resent(request.GetRequestId(), again)
		fenced.ExpectedRevision, fenced.ExpectedGeneration = Fences(read)
		var err error
		answer, err = sessions.Delete(ctx, fenced)
		return err
	})
	return answer, err
}

// SetEdits sets or clears the file edit approval policy of session as the client last read it (AgentService.SetEdits), fenced with the
// session's revision and sent once more as RenameSession is.
func (c *Client) SetEdits(ctx context.Context, session *sessionsv1.Session, request *agentv1.SetEditsRequest) (*agentv1.SetEditsResponse,
	error) {
	agents := agentv1connect.NewAgentServiceClient(c.conn)
	request = orNew(request)
	var answer *agentv1.SetEditsResponse
	err := c.fencing(ctx, session, request.GetProfile(), func(ctx context.Context, read *sessionsv1.Session, again bool) error {
		fenced := proto.CloneOf(request)
		fenced.SessionId, fenced.Profile, fenced.RequestId = read.GetId(), cmp.Or(request.GetProfile(), read.GetProfile()),
			resent(request.GetRequestId(), again)
		fenced.ExpectedRevision, _ = Fences(read)
		var err error
		answer, err = agents.SetEdits(ctx, fenced)
		return err
	})
	return answer, err
}
