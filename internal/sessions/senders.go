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

// summarizedText explains a rewind refusal when the target message was folded into a compaction summary.
const summarizedText = "Cannot rewind to a message that was already folded into a compaction summary. Select a message after the summary instead."

// Resend executes a session mutation with optimistic concurrency retry. On revision_conflict or stale_generation, it refreshes the
// session via read and retries send once.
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

// Fences extracts the runtime revision and generation pointers from session, or returns (nil, nil) if session is nil.
func Fences(session *sessionsv1.Session) (revision, generation *int64) {
	if session == nil {
		return nil, nil
	}
	return new(session.GetRuntimeRevision()), new(session.GetRuntimeGeneration())
}

// Reread returns a Resend refresh callback that resolves exact session ID id in profile, returning not_found if resolved to another ID.
func Reread(service sessionsv1connect.SessionServiceClient, id, profile string) func(ctx context.Context) (*sessionsv1.Session, error) {
	return func(ctx context.Context) (*sessionsv1.Session, error) {
		resolved, err := service.Resolve(ctx, &sessionsv1.ResolveRequest{Ref: id, Profile: profile})
		if err != nil {
			return nil, err
		}
		if resolved.GetSession().GetId() != id {
			return nil, fault.Refuse(fault.ReasonNotFound, "session_id", "Session not found.")
		}
		return resolved.GetSession(), nil
	}
}

// Clearing provides client-specific recovery guidance appended to session_busy and unknown_execution delete errors.
type Clearing struct {
	Busy, Lost string
}

// Told formats err for user display, translating client-side errors via l and appending Clearing hints or summarized-rewind guidance.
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

// Tell wraps err in a Connect error with Told's formatted message while preserving its Connect code, details, and underlying error chain.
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
