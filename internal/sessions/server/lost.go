package server

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// instance identifies this service when acquiring process epochs.
const instance = "sessions"

// discardTries caps retry attempts per turn when a concurrent BeginEpoch invalidates the current epoch.
const discardTries = 4

// Lost lists interrupted turns with unknown outcomes across the session's compression lineage.
func (s *service) Lost(ctx context.Context, request *sessionsv1.LostRequest) (*sessionsv1.LostResponse, error) {
	store, err := s.store()
	if err != nil {
		return nil, err
	}
	session, err := s.resolved(ctx, store, request.GetProfile(), request.GetSession())
	if err != nil {
		return nil, err
	}
	lost, err := LostTurns(ctx, store, session.GetId())
	if err != nil {
		return nil, failure(err)
	}
	response := &sessionsv1.LostResponse{SessionId: session.GetId()}
	for _, turn := range lost {
		admission, err := admissionOf(turn)
		if err != nil {
			return nil, failure(err)
		}
		response.Admissions = append(response.Admissions, admission)
	}
	return response, nil
}

// Discard resolves interrupted turns for a session (or all lost turns if Admissions is empty).
// On partial failure, it returns the first failure's Connect code/details with a summary of discarded and remaining IDs.
func (s *service) Discard(ctx context.Context, request *sessionsv1.DiscardRequest) (*sessionsv1.DiscardResponse, error) {
	store, err := s.store()
	if err != nil {
		return nil, err
	}
	profile, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	key := request.GetRequestId()
	return s.discarded.Once(ctx, alike(profile, request), key, func() (*sessionsv1.DiscardResponse, error) {
		return s.discard(lasting(ctx, key), store, request)
	})
}

// discard resolves the lost turns of the session request names, as Discard does.
func (s *service) discard(ctx context.Context, store sessions.Store, request *sessionsv1.DiscardRequest) (*sessionsv1.DiscardResponse, error) {
	session, err := s.resolved(ctx, store, request.GetProfile(), request.GetSession())
	if err != nil {
		return nil, err
	}
	// Discarding resolves interrupted turns without ending or deleting the session. It uses the conversation
	// write guard across the lineage rather than the stricter delete guard, so sibling windows can unblock the
	// session and running subagents do not block it.
	if err := s.guardConversation(ctx, store, session.GetId()); err != nil {
		return nil, err
	}
	discarded, err := DiscardTurns(ctx, store, session.GetId(), request.GetAdmissions())
	if stopped, ok := errors.AsType[*unfinished](err); ok {
		return nil, stopped.wire()
	}
	if err != nil {
		return nil, failure(err)
	}
	return &sessionsv1.DiscardResponse{SessionId: session.GetId(), Discarded: discarded}, nil
}

// LostTurns returns all unknown-outcome admissions across session's compression lineage in sequence order.
func LostTurns(ctx context.Context, store sessions.Store, session string) ([]authority.Admission, error) {
	chain, err := store.Lineage(ctx, session)
	if err != nil {
		return nil, err
	}
	if !slices.Contains(chain, session) {
		chain = append(chain, session)
	}
	unknown, err := store.Ledger().ListUnknown(ctx)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(unknown, func(turn authority.Admission) bool { return !slices.Contains(chain, turn.Session) }), nil
}

// DiscardTurns resolves lost turns for session (either the specified IDs or all lost turns when ids is empty).
// Each turn resolves as interrupted via ResolveUnknown without re-queuing. Refusals skip to the next turn, while
// storage errors abort immediately; partial failures wrap the first error with discarded/remaining turn details.
func DiscardTurns(ctx context.Context, store sessions.Store, session string, ids []string) ([]string, error) {
	lost, err := LostTurns(ctx, store, session)
	if err != nil {
		return nil, err
	}
	if len(ids) > 0 {
		var missing []string
		for _, id := range strs.Unique(ids) {
			if !slices.ContainsFunc(lost, func(turn authority.Admission) bool { return turn.ID == id }) {
				missing = append(missing, id)
			}
		}
		if len(missing) > 0 {
			return nil, notLost(missing)
		}
		lost = slices.DeleteFunc(lost, func(turn authority.Admission) bool { return !slices.Contains(ids, turn.ID) })
	}
	discarded := make([]string, 0, len(lost))
	var left []string
	var first error
	for i, turn := range lost {
		err := endLost(ctx, store, turn)
		if err == nil {
			discarded = append(discarded, turn.ID)
			continue
		}
		left = append(left, turn.ID)
		if first == nil {
			first = err
		}
		// A refusal applies only to this turn; any other error is a storage failure, so stop processing remaining turns.
		if _, refused := fault.Refused(err); !refused {
			for _, rest := range lost[i+1:] {
				left = append(left, rest.ID)
			}
			break
		}
	}
	switch {
	case first == nil:
		return discarded, nil
	case len(lost) == 1:
		return discarded, first
	}
	return discarded, &unfinished{discarded: discarded, left: left, err: first}
}

// endLost resolves a single lost turn at its recorded generation, retrying stale-epoch errors up to discardTries.
func endLost(ctx context.Context, store sessions.Store, turn authority.Admission) error {
	for tries := 1; ; tries++ {
		epoch, err := heldEpoch(ctx, store.Epochs())
		if err != nil {
			return err
		}
		_, err = store.Ledger().ResolveUnknown(ctx, epoch, turn.ID, turn.Generation, "", nil)
		if err == nil || tries >= discardTries || !errors.Is(err, fault.ErrStaleEpoch) {
			return err
		}
	}
}

// heldEpoch returns the current active epoch, or begins a new one if none exists.
func heldEpoch(ctx context.Context, epochs authority.Epochs) (authority.Epoch, error) {
	epoch, ok, err := epochs.CurrentEpoch(ctx)
	if err != nil || ok {
		return epoch, err
	}
	return epochs.BeginEpoch(ctx, instance)
}

// notLost returns a NotFound error naming requested IDs that are not lost turns in the session.
func notLost(ids []string) error {
	quoted := make([]string, len(ids))
	for i, id := range ids {
		quoted[i] = strconv.Quote(id)
	}
	text := strs.And(quoted) + " is not a lost message in this session."
	if len(ids) > 1 {
		text = strs.And(quoted) + " are not lost messages in this session."
	}
	return &fault.NotFound{Entity: "admission", ID: strings.Join(ids, ", "), Text: text}
}

// unfinished reports a partial discard failure, listing succeeded and remaining turn IDs.
type unfinished struct {
	discarded []string
	left      []string
	err       error
}

func (u *unfinished) Error() string {
	left := strs.And(u.left) + " was not discarded. "
	if len(u.left) > 1 {
		left = strs.And(u.left) + " were not discarded. "
	}
	if len(u.discarded) == 0 {
		return left + storeSaid(u.err)
	}
	return "Discarded " + strs.And(u.discarded) + ", but " + left + storeSaid(u.err)
}

func (u *unfinished) Unwrap() error { return u.err }

// wire builds a Connect error preserving the first failure's status code and details alongside u.Error().
func (u *unfinished) wire() *connect.Error {
	failed, _ := errors.AsType[*connect.Error](failure(u.err))
	out := connect.NewError(failed.Code(), u.Error()).WithCause(u)
	for _, detail := range failed.Details() {
		out = out.WithDetail(detail)
	}
	return out
}

// admissionOf converts a ledger Admission into its protobuf representation.
func admissionOf(turn authority.Admission) (*sessionsv1.Admission, error) {
	payload, err := authority.StoredObject(turn.Payload)
	if err != nil {
		return nil, err
	}
	return &sessionsv1.Admission{
		Id:          turn.ID,
		SessionId:   turn.Session,
		Text:        inputText(turn.Payload),
		Status:      string(turn.Status),
		Created:     stamp(turn.Created),
		Started:     stamp(turn.Started),
		Attempts:    int32(turn.Attempts),
		PrincipalId: string(turn.Principal),
		RequestId:   turn.Request,
		Intent:      string(turn.Intent),
		Outcome:     string(turn.Outcome),
		OwnerEpoch:  int64(turn.OwnerEpoch),
		Generation:  int64(turn.Generation),
		Payload:     payload,
	}, nil
}

// inputText extracts the displayable user input from payload.text or native_text_v1.event.text,
// returning "" if missing, null, or non-string.
func inputText(payload *jsonx.Object) string {
	if said, ok := payload.Get("text"); ok && said != nil {
		text, _ := said.(string)
		return text
	}
	native, _ := payload.Value("native_text_v1").(*jsonx.Object)
	event, _ := native.Value("event").(*jsonx.Object)
	text, _ := event.Value("text").(string)
	return text
}
