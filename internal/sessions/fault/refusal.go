package fault

import (
	"errors"
	"strings"
	"unicode"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectproto"

	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/rpcerr"
)

// Refusal wire reason codes returned by the state authority. Application code may also supply custom codes via Refusal.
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
	// Worker contract refusal reasons.
	ReasonProducerNotStarted  = "producer_not_started"
	ReasonWorkerNotLive       = "worker_not_live"
	ReasonUnsupportedProducer = "unsupported_producer"
	// ReasonChainMoved refuses an API binding when the conversation chain moved during binding.
	ReasonChainMoved = "chain_moved"
	// ReasonSessionDeleted refuses an exclusive create for a permanently retired session ID.
	ReasonSessionDeleted = "session_deleted"
)

// fieldLimit and detailLimit cap printable characters retained in Refusal.Field and Refusal.Detail.
const (
	fieldLimit  = 80
	detailLimit = 160
)

// Shared user-facing error messages for refusal kinds and Refusal.Error.
const (
	refusedText        = "icebath refused the request, so nothing was changed. Check the request, then try again."
	staleText          = "The session state changed since the request was made, so nothing was changed. Try again."
	staleEpochText     = "This icebath process lost its lease on the session store, so nothing was written. Try again."
	staleGenText       = "The session advanced to a newer turn, so this late write was dropped."
	revisionText       = "The session changed since it was read, so nothing was changed. Reload the session, then try again."
	unknownText        = "A turn in this session stopped without a known outcome, so nothing was changed. Use /continue or /discard first."
	deniedText         = "The request is not allowed for this session, so nothing was changed."
	unsettledText      = "The session still has active work or an unknown outcome, so it was not handed off. Try again later."
	sessionDeletedText = "That session was deleted and its ID cannot be reused. Start a new session instead."
	compactedText      = "Cannot rewind to a message that was already folded into a compaction summary. Select a message after the " +
		"summary instead."
)

// CompactedPrefix starts the detail of an invalid_params refusal of a rewind to a user message a compaction summary folded away.
const CompactedPrefix = "compacted:"

var (
	// ErrRefusal is a state-authority verdict error and is never retried as a store failure.
	ErrRefusal = &Kind{parent: ErrPersistence, code: connect.CodeFailedPrecondition, text: refusedText}
	// ErrStale indicates an operation presented a fence value that the store has advanced past.
	ErrStale = &Kind{parent: ErrRefusal, code: connect.CodeAborted, text: staleText}
	// ErrStaleEpoch indicates a fence check failed on a retired process epoch.
	ErrStaleEpoch = &Kind{parent: ErrStale, text: staleEpochText}
	// ErrStaleGeneration indicates a fence check failed on an outdated turn generation.
	ErrStaleGeneration = &Kind{parent: ErrStale, text: staleGenText}
	// ErrRevisionConflict indicates a fence check failed on an outdated session revision.
	ErrRevisionConflict = &Kind{parent: ErrStale, text: revisionText}
	// ErrUnknownExecution indicates started work with an unknown outcome blocks the operation until resolved or adopted.
	ErrUnknownExecution = &Kind{parent: ErrRefusal, text: unknownText}
	// ErrProofRejected indicates a possession proof did not match stored evidence.
	ErrProofRejected = &Kind{parent: ErrRefusal, code: connect.CodePermissionDenied, text: deniedText}
	// ErrHandoffUnsettled indicates a handoff was refused while durable work still owns the session lineage.
	ErrHandoffUnsettled = &Kind{parent: ErrRefusal, text: unsettledText}
	// ErrRetired indicates an exclusive create targeted a permanently deleted session ID.
	ErrRetired = &Kind{parent: ErrRefusal, code: connect.CodeAlreadyExists, text: sessionDeletedText}
)

// Refusal represents a state-authority rejection with a wire reason, field, and detail.
// Refuse sanitizes Field and Detail to single printable lines capped at 80 and 160 characters.
type Refusal struct {
	Reason, Field, Detail string
	// Session is the session whose work caused the refusal, or empty when the refusal names none.
	Session string
	kind    *Kind
}

// Refuse constructs a Refusal with sanitized single-line Field and Detail values.
func Refuse(reason, field, detail string) *Refusal {
	return &Refusal{Reason: reason, Field: line(field, fieldLimit), Detail: line(detail, detailLimit)}
}

// RefuseSession constructs a Refusal like Refuse that names session as the one whose work caused it.
func RefuseSession(reason, field, detail, session string) *Refusal {
	refusal := Refuse(reason, field, detail)
	refusal.Session = line(session, fieldLimit)
	return refusal
}

// Error returns the user-facing message for Reason.
func (r *Refusal) Error() string {
	switch r.Reason {
	case ReasonAdmissionConflict:
		return "A different input already used this request ID, so this input was rejected. Retry with a new request ID."
	case ReasonAdmissionStarted:
		return "That queued input has already started, so it cannot be modified or withdrawn."
	case ReasonInvalidParams:
		if strings.HasPrefix(r.Detail, CompactedPrefix) {
			return compactedText
		}
		return "The request is invalid, so nothing was changed. Check the parameters and try again."
	case ReasonNotFound:
		return "The requested session or record does not exist, so nothing was changed."
	case ReasonOwnershipConflict:
		return "Another icebath process owns the session store, so nothing was changed. Try again after it stops."
	case ReasonPermissionDenied:
		return deniedText
	case ReasonQueueFull:
		return "This session's input queue is full, so this input was rejected. Try again after the queue drains."
	case ReasonRevisionConflict:
		return revisionText
	case ReasonCoordinationRequired:
		return "Only the icebath process running this session can make that change, so nothing was changed."
	case ReasonSessionBusy:
		return "The session is busy with a turn or summary, so nothing was changed. Try again once it finishes."
	case ReasonSessionIdle:
		return "The session has no active turn for that input, so nothing was changed. Send it as a new message instead."
	case ReasonSessionPinned:
		return "Cannot delete a pinned session. Unpin the session first, then try again."
	case ReasonStaleEpoch:
		return staleEpochText
	case ReasonStaleGeneration:
		return staleGenText
	case ReasonStorageUnavailable:
		return "The session store is currently unavailable, so nothing was changed. Try again shortly."
	case ReasonUnknownExecution:
		return unknownText
	case ReasonProducerNotStarted:
		return "That input has not started running yet, so its worker cannot report on it."
	case ReasonWorkerNotLive:
		return "The worker for that turn is no longer running, so nothing was changed."
	case ReasonUnsupportedProducer:
		return "This session cannot run that worker type, so nothing was started."
	case ReasonChainMoved:
		return "The conversation moved to another session while binding, so nothing was changed. Try again."
	case ReasonSessionDeleted:
		return sessionDeletedText
	}
	return r.class().text
}

// Is matches ancestor kinds or another Refusal with matching Reason and non-empty matching Field/Detail.
func (r *Refusal) Is(target error) bool {
	if other, ok := target.(*Refusal); ok {
		return other.Reason == r.Reason &&
			(other.Field == "" || line(other.Field, fieldLimit) == line(r.Field, fieldLimit)) &&
			(other.Detail == "" || line(other.Detail, detailLimit) == line(r.Detail, detailLimit))
	}
	return r.class().Is(target)
}

func (r *Refusal) Cause() Cause { return r.class().Cause() }

// Unwrap returns a Connect error with a sessionsv1.Refusal detail.
func (r *Refusal) Unwrap() error {
	return r.Said(r.Error())
}

// Said returns the Connect error of r with text as its message in place of the message of its reason, keeping its code and its
// sessionsv1.Refusal detail, so a caller can add what to do about the refusal.
func (r *Refusal) Said(text string) *connect.Error {
	refused := connect.NewError(r.answer(), text)
	detail, err := connectproto.NewErrorDetail(&sessionsv1.Refusal{
		Reason:    strings.ToValidUTF8(r.Reason, ""),
		Field:     line(r.Field, fieldLimit),
		Detail:    line(r.Detail, detailLimit),
		SessionId: line(r.Session, fieldLimit),
	})
	if err != nil {
		return refused
	}
	return refused.WithDetail(detail)
}

// class returns the explicit Kind or maps known refusal reasons to their Kind.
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

// Refused extracts a *Refusal from err, either directly from the local error chain or by decoding
// the first sessionsv1.Refusal detail attached to a Connect error.
func Refused(err error) (*Refusal, bool) {
	if refusal, ok := errors.AsType[*Refusal](err); ok {
		return refusal, true
	}
	sent, ok := rpcerr.Refusal(err)
	if !ok {
		return nil, false
	}
	return RefuseSession(sent.GetReason(), sent.GetField(), sent.GetDetail(), sent.GetSessionId()), true
}

// answer returns the Connect status code for r.Reason, falling back to the Kind's code.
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

// line normalizes text to a single trimmed printable line capped at limit runes.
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

// blank reports whether r is a Unicode space or an ASCII separator (0x1c-0x1f).
func blank(r rune) bool {
	return unicode.IsSpace(r) || (r >= 0x1c && r <= 0x1f)
}

// StaleKind identifies the fence that rejected an operation.
type StaleKind string

const (
	// StaleEpoch indicates a retired process epoch.
	StaleEpoch StaleKind = ReasonStaleEpoch
	// StaleGeneration indicates an outdated turn generation.
	StaleGeneration StaleKind = ReasonStaleGeneration
	// RevisionConflict indicates an outdated session revision.
	RevisionConflict StaleKind = ReasonRevisionConflict
)

// Stale indicates an authority operation presented an outdated fence value.
// errors.As matches *Refusal in its chain.
type Stale struct {
	Kind       StaleKind
	Entity, ID string
	// Field and Detail identify the failed check and reason.
	Field, Detail string
}

func (e *Stale) Error() string { return e.refusal().Error() }
func (e *Stale) Unwrap() error { return e.refusal() }

func (e *Stale) refusal() *Refusal {
	return Refuse(string(e.Kind), e.Field, e.Detail)
}

// UnknownExecution indicates started work with an unknown outcome blocks the operation.
// errors.As matches *Refusal in its chain.
type UnknownExecution struct {
	Entity, ID    string
	Field, Detail string
	// Session is the session whose work stopped without a known outcome, or empty when the refusal names none.
	Session string
}

func (e *UnknownExecution) Error() string { return e.refusal().Error() }
func (e *UnknownExecution) Unwrap() error { return e.refusal() }

func (e *UnknownExecution) refusal() *Refusal {
	return RefuseSession(ReasonUnknownExecution, e.Field, e.Detail, e.Session)
}

// ProofRejected indicates a possession proof did not match stored evidence.
// errors.As matches *Refusal in its chain.
type ProofRejected struct {
	Entity, ID    string
	Field, Detail string
}

func (e *ProofRejected) Error() string { return e.refusal().Error() }
func (e *ProofRejected) Unwrap() error { return e.refusal() }

func (e *ProofRejected) refusal() *Refusal {
	return Refuse(ReasonPermissionDenied, e.Field, e.Detail)
}

// HandoffUnsettled indicates a handoff was refused while durable work owns the session lineage.
// errors.As matches *Refusal in its chain.
type HandoffUnsettled struct {
	Reason string
}

func (e *HandoffUnsettled) Error() string { return e.refusal().Error() }
func (e *HandoffUnsettled) Unwrap() error { return e.refusal() }

func (e *HandoffUnsettled) refusal() *Refusal {
	return &Refusal{Reason: e.Reason, kind: ErrHandoffUnsettled}
}

// Retired indicates a create targeted a permanently deleted session ID.
// Reason defaults to ReasonSessionDeleted when empty; errors.As matches *Refusal in its chain.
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
