package authority

import (
	"strings"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Principal identifies who sent an input: a sender kind, a colon and the sender within that kind, or only the kind when the kind has one
// sender. The ledger keys each input by principal, session and request id, so the same request id from two principals is two inputs. A
// principal never changes once a row stores it.
type Principal string

// PrincipalKind is the part before the first colon in a principal.
type PrincipalKind string

// The sender kinds for icebath inputs. A kind with one sender is a whole principal without a subject, and each other kind takes the
// sender after a colon
const (
	// PrincipalLocal is a terminal app or a command client, by its running process key
	PrincipalLocal PrincipalKind = "local"
	// PrincipalMessaging is a chat app, by its platform
	PrincipalMessaging PrincipalKind = "messaging"
	// PrincipalAPI is an API server client, by its key id
	PrincipalAPI PrincipalKind = "api"
	// PrincipalCron is the scheduler, with one sender
	PrincipalCron PrincipalKind = "cron-owner"
	// PrincipalKanban is a kanban dispatch, by its board
	PrincipalKanban PrincipalKind = "kanban"
	// PrincipalWebhook is a webhook, by its route
	PrincipalWebhook PrincipalKind = "webhook"
	// PrincipalSubagent is a subagent run, by its parent session
	PrincipalSubagent PrincipalKind = "subagent"
	// PrincipalInternal is a notice the process writes for itself, by the notice kind
	PrincipalInternal PrincipalKind = "internal"
)

// CronPrincipal is the principal for every scheduled run. Its request ids start with CronRequestPrefix.
const CronPrincipal = Principal(PrincipalCron)

// CronRequestPrefix starts the request id for each scheduled run: cron:, the job id, a colon and the execution id.
const CronRequestPrefix = "cron:"

// With returns the principal for subject within kind k, and only the kind when subject is empty, which is the form CronPrincipal has.
func (k PrincipalKind) With(subject string) Principal {
	if subject == "" {
		return Principal(k)
	}
	return Principal(string(k) + ":" + subject)
}

// Prefix returns the leading text for every principal with a subject in kind k. A verb that selects inputs by sender kind, such as a
// rehome of queued chat app inputs, compares principals with it.
func (k PrincipalKind) Prefix() string { return string(k) + ":" }

// Kind returns the part before the first colon in p, and the whole principal when p has no colon.
func (p Principal) Kind() PrincipalKind {
	kind, _, _ := strings.Cut(string(p), ":")
	return PrincipalKind(kind)
}

// Subject returns the part after the first colon in p, and an empty string when p has no colon.
func (p Principal) Subject() string {
	_, subject, _ := strings.Cut(string(p), ":")
	return subject
}

// Check returns nil when p is an identity text that verbs accept, and an invalid_params refusal for principal_id otherwise.
func (p Principal) Check() error { return Identity("principal_id", string(p)) }

// IdentityMax caps the characters in each identity text a verb takes: a principal, a session id, a request id and a process instance.
const IdentityMax = 1024

// Identity returns nil when value is an identity text that verbs accept: UTF-8 text with 1 to 1024 characters. Otherwise it returns an
// invalid_params refusal for field. Every verb checks its identity texts before it opens a transaction.
func Identity(field, value string) error {
	switch {
	case value == "":
		return fault.Refuse(fault.ReasonInvalidParams, field, "the value is empty")
	case !utf8.ValidString(value):
		return fault.Refuse(fault.ReasonInvalidParams, field, "the value is not UTF-8 text")
	case utf8.RuneCountInString(value) > IdentityMax:
		return fault.Refuse(fault.ReasonInvalidParams, field, "the value is longer than 1024 characters")
	}
	return nil
}

// RequestID returns given when a client sent a request id, and a fresh random id with 32 hex digits when given is empty. The principal,
// the session and the request id together are the dedup key for an input, so a retry that carries the same id answers the same.
func RequestID(given string) string {
	if given != "" {
		return given
	}
	return strs.Random(16)
}
