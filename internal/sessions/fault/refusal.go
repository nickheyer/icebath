package fault

import (
	"errors"
	"strings"
	"unicode"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectproto"

	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// A store refusal carries a reason below: the bounded wire code that callers and clients compare as a string. Application code may also
// refuse with its own codes through the same Refusal type.
const (
	ReasonAdmissionConflict    = "admission_conflict"
	ReasonAdmissionStarted     = "admission_started"
	ReasonInvalidParams        = "invalid_params"
	ReasonNotFound             = "not_found"
	ReasonOwnershipConflict    = "ownership_conflict"
	ReasonPermissionDenied     = "permission_denied"
	ReasonQueueFull            = "queue_full"
	ReasonRevisionConflict     = "revision_conflict"
	ReasonCoordinationRequired = "runtime_coordination_required"
	ReasonSessionBusy          = "session_busy"
	ReasonSessionIdle          = "session_idle"
	ReasonSessionPinned        = "session_pinned"
	ReasonStaleEpoch           = "stale_epoch"
	ReasonStaleGeneration      = "stale_generation"
	ReasonStorageUnavailable   = "storage_unavailable"
	ReasonUnknownExecution     = "unknown_execution"
	// The worker contract refuses with the next three reasons
	ReasonProducerNotStarted  = "producer_not_started"
	ReasonWorkerNotLive       = "worker_not_live"
	ReasonUnsupportedProducer = "unsupported_producer"
	// ReasonChainMoved refuses an API binding when the conversation chain moved during the bind
	ReasonChainMoved = "chain_moved"
	// ReasonSessionDeleted refuses an exclusive create for a session id that a delete retired for good
	ReasonSessionDeleted = "session_deleted"
)

// fieldLimit and detailLimit cap the printable characters that a refusal field and detail keep, below the client frame limit
const (
	fieldLimit  = 80
	detailLimit = 160
)

// The refusal kinds below and Refusal.Error share these sentences
const (
	refusedText        = "icebath refused the request, so nothing was changed. Check the request, then try again."
	staleText          = "The session moved on since the request was made, so nothing was changed. Try again."
	staleEpochText     = "This icebath process lost its claim to the session store, so nothing was written. Try again."
	staleGenText       = "The session moved on to a newer turn, so this late write was dropped."
	revisionText       = "The session changed since it was read, so nothing was changed. Reload the session, then try again."
	unknownText        = "A turn in this session stopped without a known outcome, so nothing was changed. Use /continue or /discard first."
	deniedText         = "The request is not allowed for this session, so nothing was changed."
	unsettledText      = "The session still has work running or work with an unknown outcome, so it was not handed off. Try again later."
	sessionDeletedText = "That session was deleted, and its id can't be used again. Start a new session instead."
)

var (
	// ErrRefusal is a refusal by the state authority: a verdict on a request, not a store failure. A refusal is never retried as a
	// store failure
	ErrRefusal = &Kind{parent: ErrPersistence, code: connect.CodeFailedPrecondition, text: refusedText}
	// ErrStale is an operation that carried a fence value the store has moved past. Nothing was done. A kind of ErrRefusal
	ErrStale = &Kind{parent: ErrRefusal, code: connect.CodeAborted, text: staleText}
	// ErrStaleEpoch is a fence on a retired process epoch. A kind of ErrStale
	ErrStaleEpoch = &Kind{parent: ErrStale, text: staleEpochText}
	// ErrStaleGeneration is a fence on a turn generation the session has moved past. A kind of ErrStale
	ErrStaleGeneration = &Kind{parent: ErrStale, text: staleGenText}
	// ErrRevisionConflict is a fence on a session revision that changed since the caller read it. A kind of ErrStale
	ErrRevisionConflict = &Kind{parent: ErrStale, text: revisionText}
	// ErrUnknownExecution is started work with an unknown fate that blocks the operation. Only an explicit resolution or a verified
	// worker adoption clears it. A kind of ErrRefusal
	ErrUnknownExecution = &Kind{parent: ErrRefusal, text: unknownText}
	// ErrProofRejected is a possession proof that did not match the stored evidence. Nothing was done. A kind of ErrRefusal
	ErrProofRejected = &Kind{parent: ErrRefusal, code: connect.CodePermissionDenied, text: deniedText}
	// ErrHandoffUnsettled is a settled handoff refused while durable work still owns the session lineage. Nothing was written. A kind
	// of ErrRefusal
	ErrHandoffUnsettled = &Kind{parent: ErrRefusal, text: unsettledText}
	// ErrRetired is a create for a session id that a delete retired for good. A kind of ErrRefusal
	ErrRetired = &Kind{parent: ErrRefusal, code: connect.CodeAlreadyExists, text: sessionDeletedText}
)

// Refusal is a refusal by the state authority. Reason is the wire code callers compare, and Field and Detail identify the check that
// fired and why, so a client and a log can tell the many checks behind one reason apart. Refuse cuts Field and Detail to one printable
// line of at most 80 and 160 characters, and the service error applies the same cut to a Refusal built as a literal.
type Refusal struct {
	Reason, Field, Detail string
	kind                  *Kind
}

// Refuse returns a refusal with the reason and with field and detail cut to one printable line.
func Refuse(reason, field, detail string) *Refusal {
	return &Refusal{Reason: reason, Field: line(field, fieldLimit), Detail: line(detail, detailLimit)}
}

// Error returns the sentence for the reason. A client reads Field and Detail from the service error.
func (r *Refusal) Error() string {
	switch r.Reason {
	case ReasonAdmissionConflict:
		return "A different input already used this request id, so this input was not accepted. Send it again with a new request id."
	case ReasonAdmissionStarted:
		return "That queued input already started, so it can't be changed or withdrawn."
	case ReasonInvalidParams:
		return "The request is not valid, so nothing was changed. Check what was sent, then try again."
	case ReasonNotFound:
		return "The session or record the request asks for does not exist, so nothing was changed."
	case ReasonOwnershipConflict:
		return "Another icebath process owns the session store, so nothing was changed. Try again after it stops."
	case ReasonPermissionDenied:
		return deniedText
	case ReasonQueueFull:
		return "This session has a full input queue, so this input was not queued. Send it again after the session catches up."
	case ReasonRevisionConflict:
		return revisionText
	case ReasonCoordinationRequired:
		return "Only the icebath process that runs this session can make that change, so nothing was changed. Make the change there."
	case ReasonSessionBusy:
		return "The session is busy with a turn or a summary, so nothing was changed. Try again once it finishes."
	case ReasonSessionIdle:
		return "The session has no running turn to take that input, so nothing was changed. Send it as a new message instead."
	case ReasonSessionPinned:
		return "The delete would remove a pinned chat, so nothing was deleted. Unpin the chat, then delete it again."
	case ReasonStaleEpoch:
		return staleEpochText
	case ReasonStaleGeneration:
		return staleGenText
	case ReasonStorageUnavailable:
		return "The session store is unavailable right now, so nothing was changed. Try again in a moment."
	case ReasonUnknownExecution:
		return unknownText
	case ReasonProducerNotStarted:
		return "That input has not started running, so its worker can't report on it yet."
	case ReasonWorkerNotLive:
		return "The worker for that turn is no longer running, so nothing was changed."
	case ReasonUnsupportedProducer:
		return "This session can't run that type of worker, so nothing was started."
	case ReasonChainMoved:
		return "The conversation moved to another session while it was being bound, so nothing was changed. Try again."
	case ReasonSessionDeleted:
		return sessionDeletedText
	}
	return r.class().text
}

// Is reports whether target is a kind above the refusal, or a Refusal with the same reason and with an empty or equal field and
// detail. Reason stale_epoch, stale_generation or revision_conflict is a kind under ErrStale, unknown_execution is ErrUnknownExecution
// and permission_denied is ErrProofRejected, which is the typing the authority facade gives a plain refusal.
func (r *Refusal) Is(target error) bool {
	if other, ok := target.(*Refusal); ok {
		return other.Reason == r.Reason &&
			(other.Field == "" || line(other.Field, fieldLimit) == line(r.Field, fieldLimit)) &&
			(other.Detail == "" || line(other.Detail, detailLimit) == line(r.Detail, detailLimit))
	}
	return r.class().Is(target)
}

func (r *Refusal) Cause() Cause { return r.class().Cause() }

// Unwrap returns the service error for the refusal, which carries the reason, the field and the detail as a sessionsv1.Refusal detail.
func (r *Refusal) Unwrap() error {
	refused := connect.NewError(r.answer(), r.Error())
	detail, err := connectproto.NewErrorDetail(&sessionsv1.Refusal{
		Reason: strings.ToValidUTF8(r.Reason, ""),
		Field:  line(r.Field, fieldLimit),
		Detail: line(r.Detail, detailLimit),
	})
	if err != nil {
		return refused
	}
	return refused.WithDetail(detail)
}

// class returns the refusal kind: the kind that the typed form set, otherwise the kind for the reason
func (r *Refusal) class() *Kind {
	if r.kind != nil {
		return r.kind
	}
	switch r.Reason {
	case ReasonStaleEpoch:
		return ErrStaleEpoch
	case ReasonStaleGeneration:
		return ErrStaleGeneration
	case ReasonRevisionConflict:
		return ErrRevisionConflict
	case ReasonUnknownExecution:
		return ErrUnknownExecution
	case ReasonPermissionDenied:
		return ErrProofRejected
	}
	return ErrRefusal
}

// Refused returns the refusal that err carries, and true when it carries one. An error that this process made gives the Refusal in its
// chain. An error that came over the wire gives a Refusal rebuilt from the first sessionsv1.Refusal detail on a service error in its
// chain: the reason, field and detail that the peer sent, cut the way Refuse cuts them, and the kind for the reason. An error with
// neither gives nil and false.
func Refused(err error) (*Refusal, bool) {
	if refusal, ok := errors.AsType[*Refusal](err); ok {
		return refusal, true
	}
	var rebuilt *Refusal
	walk(err, func(at error) bool {
		refused, ok := at.(*connect.Error)
		if !ok || refused == nil {
			return false
		}
		for _, detail := range refused.Details() {
			if detail == nil {
				continue
			}
			message, decodeErr := connectproto.UnmarshalErrorDetail(detail)
			if sent, ok := message.(*sessionsv1.Refusal); decodeErr == nil && ok {
				rebuilt = Refuse(sent.GetReason(), sent.GetField(), sent.GetDetail())
				return true
			}
		}
		return false
	})
	return rebuilt, rebuilt != nil
}

// answer returns the service code for the reason, and the kind's code for a reason of application code
func (r *Refusal) answer() connect.Code {
	switch r.Reason {
	case ReasonInvalidParams:
		return connect.CodeInvalidArgument
	case ReasonNotFound:
		return connect.CodeNotFound
	case ReasonPermissionDenied:
		return connect.CodePermissionDenied
	case ReasonQueueFull:
		return connect.CodeResourceExhausted
	case ReasonStorageUnavailable:
		return connect.CodeUnavailable
	case ReasonAdmissionConflict, ReasonSessionDeleted:
		return connect.CodeAlreadyExists
	case ReasonStaleEpoch, ReasonStaleGeneration, ReasonRevisionConflict, ReasonChainMoved:
		return connect.CodeAborted
	case ReasonUnsupportedProducer:
		return connect.CodeUnimplemented
	case ReasonAdmissionStarted, ReasonOwnershipConflict, ReasonCoordinationRequired, ReasonSessionBusy, ReasonSessionIdle,
		ReasonSessionPinned, ReasonUnknownExecution, ReasonProducerNotStarted, ReasonWorkerNotLive:
		return connect.CodeFailedPrecondition
	}
	return r.class().answer()
}

// line returns text in the form that log lines and client frames use. Whitespace runs fold into one space, the ends are trimmed, other
// characters that do not print drop, and the result keeps at most limit characters.
func line(text string, limit int) string {
	folded := strings.Join(strings.FieldsFunc(text, blank), " ")
	printed := strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return -1
	}, folded)
	if runes := []rune(printed); len(runes) > limit {
		return string(runes[:limit])
	}
	return printed
}

// blank reports whether upstream's whitespace split breaks at r: a Unicode space or one of the four ASCII separators from 0x1c to 0x1f
func blank(r rune) bool {
	return unicode.IsSpace(r) || (r >= 0x1c && r <= 0x1f)
}

// StaleKind is the fence that refused an operation. Its value is the refusal reason.
type StaleKind string

const (
	// StaleEpoch is a fence on a retired process epoch
	StaleEpoch StaleKind = ReasonStaleEpoch
	// StaleGeneration is a fence on a turn generation the session has moved past
	StaleGeneration StaleKind = ReasonStaleGeneration
	// RevisionConflict is a fence on a session revision that changed since the caller read it
	RevisionConflict StaleKind = ReasonRevisionConflict
)

// Stale is an authority operation that carried a fence value the store has moved past. Nothing was done. Kind identifies the fence and
// sets the reason, and Entity and ID identify the record the fence guards: the epoch, a session, an admission or a worker execution.
// errors.As finds the Refusal in its chain.
type Stale struct {
	Kind       StaleKind
	Entity, ID string
	// Field and Detail identify the check that fired and why, cut the way a Refusal cuts them
	Field, Detail string
}

func (e *Stale) Error() string { return e.refusal().Error() }
func (e *Stale) Unwrap() error { return e.refusal() }

func (e *Stale) refusal() *Refusal {
	return &Refusal{Reason: string(e.Kind), Field: e.Field, Detail: e.Detail}
}

// UnknownExecution is started work with an unknown fate that blocks the operation, with reason unknown_execution. Only an explicit
// resolution or a verified worker adoption clears it. errors.As finds the Refusal in its chain.
type UnknownExecution struct {
	Entity, ID    string
	Field, Detail string
}

func (e *UnknownExecution) Error() string { return e.refusal().Error() }
func (e *UnknownExecution) Unwrap() error { return e.refusal() }

func (e *UnknownExecution) refusal() *Refusal {
	return &Refusal{Reason: ReasonUnknownExecution, Field: e.Field, Detail: e.Detail}
}

// ProofRejected is a possession proof, such as an adoption secret digest or a terminal receipt proof, that did not match the stored
// evidence, with reason permission_denied. Nothing was done. errors.As finds the Refusal in its chain.
type ProofRejected struct {
	Entity, ID    string
	Field, Detail string
}

func (e *ProofRejected) Error() string { return e.refusal().Error() }
func (e *ProofRejected) Unwrap() error { return e.refusal() }

func (e *ProofRejected) refusal() *Refusal {
	return &Refusal{Reason: ReasonPermissionDenied, Field: e.Field, Detail: e.Detail}
}

// HandoffUnsettled is a settled handoff refused while durable work still owns the session lineage. Nothing was written. Reason is
// unknown_execution for an admission or worker execution with an unknown outcome, and session_busy for queued or started work, a live
// worker, a live turn lease or a live summary lock. errors.As finds the Refusal in its chain.
type HandoffUnsettled struct {
	Reason string
}

func (e *HandoffUnsettled) Error() string { return e.refusal().Error() }
func (e *HandoffUnsettled) Unwrap() error { return e.refusal() }

func (e *HandoffUnsettled) refusal() *Refusal {
	return &Refusal{Reason: e.Reason, kind: ErrHandoffUnsettled}
}

// Retired is a create for a session id that a delete retired for good. Reason is the code the refusing operation answers:
// session_deleted for an exclusive create, which an empty Reason means, and not_found for a plain create. errors.As finds the Refusal
// in its chain.
type Retired struct {
	Session, Reason string
}

func (e *Retired) Error() string { return e.refusal().Error() }
func (e *Retired) Unwrap() error { return e.refusal() }

func (e *Retired) refusal() *Refusal {
	if e.Reason == "" {
		return &Refusal{Reason: ReasonSessionDeleted, kind: ErrRetired}
	}
	return &Refusal{Reason: e.Reason, kind: ErrRetired}
}
