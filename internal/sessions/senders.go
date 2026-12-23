package sessions

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/lang"
	"github.com/lotekrelay/icebath/v2/pkg/rpcerr"
)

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

// Told formats err for a person, translating it with l. A refusal already carries its own words, such as the sentence for a rewind to a
// message a compaction summary folded away.
func Told(l *lang.Language, err error) string {
	return rpcerr.In(l, err)
}
