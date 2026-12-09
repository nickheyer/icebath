package server

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// instance names the runs of this process that a discard begins an epoch for, as the epochs of the store list them
const instance = "sessions"

// discardTries caps the writes a discard makes for one lost turn. An epoch that another begin of this process retired after the discard
// read it costs one more write
const discardTries = 4

// Lost lists the turns cut short in the conversation of a session, each with every column of its ledger row.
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

// Discard ends the lost turns of a session that the request names, or every one when it names none, so the session runs again. A
// discard of several turns where one failed answers with the code and the refusal of the first failure, in a sentence that names the
// turns that ended and those left lost.
func (s *service) Discard(ctx context.Context, request *sessionsv1.DiscardRequest) (*sessionsv1.DiscardResponse, error) {
	store, err := s.store()
	if err != nil {
		return nil, err
	}
	session, err := s.resolved(ctx, store, request.GetProfile(), request.GetSession())
	if err != nil {
		return nil, err
	}
	if err := s.sessions.Guard(ctx, session.GetId()); err != nil {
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

// LostTurns returns the turns cut short in the conversation of the session, in sequence order: the unknown admissions of the session and
// of every other session in its compression chain. A turn becomes unknown when the process that ran it stopped or failed to settle it,
// and it blocks the queue of its session until a discard ends it or /continue starts it again. A turn that began before a compression
// moved the conversation on stays on the earlier session of the chain, so every session of the chain lists it and can discard it.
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

// DiscardTurns ends lost turns in the conversation of the session for good, in sequence order: those that ids names, or every turn that
// LostTurns lists when ids is empty. Each one ends through ResolveUnknown at the generation it was cut short at, under the live epoch of
// this process, which it begins when the process holds none, with no notice and no captured result. Its outcome is interrupted, its
// input is never sent again, and the hedged failed-turn boundary closes the current transcript when that ends on the message the user
// sent or on a tool call with no result. The queue of the session can then start its next turn. An id that names no lost turn of the
// conversation refuses the whole discard as not found before any turn ends. A turn the store refuses is left lost and the discard goes
// on with the others, the way the chat app /discard of upstream does, and any other failure stops the discard at that turn. It returns
// the ids of the turns it ended. When the discard covers one turn and it failed, the error is that failure. Otherwise a failure comes
// back as an error that names the turns that ended and those left lost, and unwraps to the first failure.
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
		// A refusal is a verdict on this one turn. Any other failure is the store's, so the turns after it stay lost untried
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

// endLost ends one lost turn through ResolveUnknown at the generation it was cut short at. A write refused because another begin of this
// process retired the epoch it read is made again under the live epoch, and a turn a write already ended answers as ended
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

// heldEpoch returns the live epoch of this process on the store, and begins one when the process holds none
func heldEpoch(ctx context.Context, epochs authority.Epochs) (authority.Epoch, error) {
	epoch, ok, err := epochs.CurrentEpoch(ctx)
	if err != nil || ok {
		return epoch, err
	}
	return epochs.BeginEpoch(ctx, instance)
}

// notLost refuses a discard of ids that name no lost turn in the conversation of the session, as not found, and names each id in quotes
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

// unfinished is a discard of several turns that ended those in discarded and left those in left lost, err being the first failure. The
// ended turns stay ended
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
		return left + strs.Sentence(u.err.Error())
	}
	return "Discarded " + strs.And(u.discarded) + ", but " + left + strs.Sentence(u.err.Error())
}

func (u *unfinished) Unwrap() error { return u.err }

// wire returns the service error for u: the code and the details of its first failure, so a client still reads the refusal reason, with
// the sentence that names the turns that ended and those left lost
func (u *unfinished) wire() *connect.Error {
	failed, _ := errors.AsType[*connect.Error](failure(u.err))
	out := connect.NewError(failed.Code(), u.Error()).WithCause(u)
	for _, detail := range failed.Details() {
		out = out.WithDetail(detail)
	}
	return out
}

// admissionOf returns a ledger row as the answer carries it: every column, with the text a person reads of its input and the payload in
// its stored form. An outcome the row has not reached is empty, and an owner epoch or a generation the row has none of is 0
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

// inputText returns the text a person reads of an input: the text of the payload, or, when the payload has no text or a null one, the
// text of the chat app event at native_text_v1.event.text. A text that is not a string reads as empty, and so does a payload with
// neither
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
