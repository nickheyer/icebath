package sessions

import (
	"context"
	"errors"
	"strings"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1/sessionsv1connect"
	"github.com/nickheyer/icebath/v2/pkg/lang"
	"github.com/nickheyer/icebath/v2/pkg/rpcerr"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// summarizedText is what a sender tells of a rewind refused because a compression summarized its target message. It offers no retry,
// because the same rewind is refused again
const summarizedText = "The message to go back to was folded into a summary when the session was compressed, so nothing was rewound. " +
	"Go back to a message after the summary instead."

// Resend sends a change of a session the way every sender of one does. send gets the session as the sender read it, whose runtime
// revision and runtime generation the change carries (Fences), or nil, which carries neither and leaves the counts to the server. A
// refusal for revision_conflict or stale_generation says the session moved on since that read: read reads it again, and send sends the
// change once more with what it read. Any other answer, and the answer to that second send, comes back as it came. A read that fails
// comes back in place of the refusal, as it says why the change was not sent again.
func Resend[T any](ctx context.Context, session *sessionsv1.Session, read func(ctx context.Context) (*sessionsv1.Session, error),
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

// Fences returns the runtime revision and runtime generation of the session as a change carries them: the counts its sender read. Both
// are nil for a nil session, which leaves the counts to the server.
func Fences(session *sessionsv1.Session) (revision, generation *int64) {
	if session == nil {
		return nil, nil
	}
	return new(session.GetRuntimeRevision()), new(session.GetRuntimeGeneration())
}

// Reread returns the read that Resend takes for a session of the session service: the session with the id in the profile, the profile
// in use when empty. A ref that names another session now, such as the start of a longer id once the session itself was deleted, reads
// as not_found.
func Reread(service sessionsv1connect.SessionServiceClient, id, profile string) func(ctx context.Context) (*sessionsv1.Session, error) {
	return func(ctx context.Context) (*sessionsv1.Session, error) {
		resolved, err := service.Resolve(ctx, &sessionsv1.ResolveRequest{Ref: id, Profile: profile})
		if err != nil {
			return nil, err
		}
		if resolved.GetSession().GetId() != id {
			return nil, fault.Refuse(fault.ReasonNotFound, "session_id", "no session has this id")
		}
		return resolved.GetSession(), nil
	}
}

// Clearing holds what a sender adds to the server's sentence when work in a session holds up a delete of it, each a whole sentence that
// names the command clearing that work where the sender runs: Busy for session_busy, the inputs waiting in the session or its running
// reply, and Lost for unknown_execution, a turn that stopped without a known outcome. An empty sentence adds nothing.
type Clearing struct {
	Busy, Lost string
}

// Told returns what a sender tells its user of err, the failure of a change of a session: the server's sentence as it came, worded in l
// only where err did not come from the server. For a delete, which the sender gives clearing for, session_busy and unknown_execution are
// followed by the sentence of clearing that names the command clearing that work. A rewind refused with invalid_params because a
// compression summarized its target message, whose detail starts with authority.CompactedPrefix, says so and offers no retry.
func Told(l *lang.Language, err error, clearing *Clearing) string {
	said := rpcerr.In(l, err)
	refusal, refused := fault.Refused(err)
	switch {
	case !refused:
	case refusal.Reason == fault.ReasonInvalidParams && strings.HasPrefix(refusal.Detail, authority.CompactedPrefix):
		return summarizedText
	case clearing == nil:
	case refusal.Reason == fault.ReasonSessionBusy && clearing.Busy != "":
		return strs.Sentence(said) + " " + clearing.Busy
	case refusal.Reason == fault.ReasonUnknownExecution && clearing.Lost != "":
		return strs.Sentence(said) + " " + clearing.Lost
	}
	return said
}

// Tell returns err as an error that says what Told says, for a sender that hands its failure on to be worded later: a service error with
// the code and the details of err, which keeps err under it for errors.Is and errors.As. A nil err gives nil.
func Tell(l *lang.Language, err error, clearing *Clearing) error {
	if err == nil {
		return nil
	}
	told := connect.NewError(connect.CodeOf(err), Told(l, err, clearing)).WithCause(err)
	if failure, ok := errors.AsType[*connect.Error](err); ok {
		for _, detail := range failure.Details() {
			told = told.WithDetail(detail)
		}
	}
	return told
}
