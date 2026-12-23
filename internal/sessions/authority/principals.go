package authority

import (
	"strings"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Principal identifies an input sender as "<kind>:<subject>" or "<kind>" for singleton kinds.
// Admissions are keyed by (principal, session, request_id), and the principal is immutable once stored.
type Principal string

// PrincipalKind is the prefix before the first colon in a Principal.
type PrincipalKind string

// Input sender kinds. Singleton kinds form a complete Principal without a subject; others append ":<subject>".
const (
	// PrincipalLocal identifies a client of this server by the key of the server process it reaches.
	PrincipalLocal PrincipalKind = "local"
	// PrincipalMessaging identifies a chat platform by platform name.
	PrincipalMessaging PrincipalKind = "messaging"
	// PrincipalAPI identifies an API server client by key ID.
	PrincipalAPI PrincipalKind = "api"
	// PrincipalCron identifies the scheduler singleton.
	PrincipalCron PrincipalKind = "cron-owner"
	// PrincipalKanban identifies a kanban dispatch by board.
	PrincipalKanban PrincipalKind = "kanban"
	// PrincipalWebhook identifies a webhook by route.
	PrincipalWebhook PrincipalKind = "webhook"
	// PrincipalSubagent identifies a subagent run by parent session.
	PrincipalSubagent PrincipalKind = "subagent"
	// PrincipalInternal identifies an internal process notice by notice kind.
	PrincipalInternal PrincipalKind = "internal"
)

// CronPrincipal is the Principal for scheduled runs.
const CronPrincipal = Principal(PrincipalCron)

// CronRequestPrefix prefixes scheduled-run request IDs: "cron:<job_id>:<execution_id>".
const CronRequestPrefix = "cron:"

// With returns "<kind>:<subject>", or "<kind>" when subject is empty.
func (k PrincipalKind) With(subject string) Principal {
	if subject == "" {
		return Principal(k)
	}
	return Principal(string(k) + ":" + subject)
}

// Prefix returns "<kind>:" for matching principals within kind k.
func (k PrincipalKind) Prefix() string { return string(k) + ":" }

// Kind returns the portion of p before the first colon, or all of p if no colon is present.
func (p Principal) Kind() PrincipalKind {
	kind, _, _ := strings.Cut(string(p), ":")
	return PrincipalKind(kind)
}

// Subject returns the portion of p after the first colon, or "" if no colon is present.
func (p Principal) Subject() string {
	_, subject, _ := strings.Cut(string(p), ":")
	return subject
}

// Check validates p as an identity string for principal_id.
func (p Principal) Check() error { return Identity("principal_id", string(p)) }

// IdentityMax limits character length for principal, session, request, and instance identity strings.
const IdentityMax = 1024

// Identity validates that value is non-empty valid UTF-8 within IdentityMax runes, returning invalid_params for field otherwise.
func Identity(field, value string) error {
	switch {
	case value == "":
		return fault.Refuse(fault.ReasonInvalidParams, field, "value is empty")
	case !utf8.ValidString(value):
		return fault.Refuse(fault.ReasonInvalidParams, field, "value is not valid UTF-8")
	case utf8.RuneCountInString(value) > IdentityMax:
		return fault.Refuse(fault.ReasonInvalidParams, field, "value exceeds 1024 characters")
	}
	return nil
}

// RequestID returns given if non-empty, or generates a 32-character lowercase hex ID for request deduplication.
func RequestID(given string) string {
	if given != "" {
		return given
	}
	return strs.Random(16)
}
