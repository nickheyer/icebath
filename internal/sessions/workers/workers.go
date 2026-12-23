// Package workers defines the worker execution contract for session persistence.
// Executions run agent work (session turns, scheduler/kanban runs, or subagents)
// fenced by owning epoch, session turn generation, and assigned session, persisting
// durable writes through an ordered receipt stream via Executions.
package workers

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// AdmissionPrefix prefixes execution IDs reserved for admitted inputs.
// When the owning process exits, takeover marks these executions and admissions unknown.
const AdmissionPrefix = "admission-worker:"

// AdmissionExecution returns the execution ID for admission.
func AdmissionExecution(admission string) string {
	return AdmissionPrefix + admission
}

// TurnPrefix prefixes execution IDs for un-admitted session turns.
const TurnPrefix = "turn:"

// TurnExecution returns a new execution ID for an un-admitted turn on session.
func TurnExecution(session string) string {
	return TurnPrefix + session + ":" + strs.Random(8)
}

// ChildExecution returns a new child execution ID under parent.
func ChildExecution(parent string) string {
	return parent + ChildSeparator + strs.Random(8)
}

// Depth returns the child nesting depth of execution based on ChildSeparator occurrences.
func Depth(execution string) int {
	return strings.Count(execution, ChildSeparator)
}

// Descendants returns the inclusive-start, exclusive-end ID bounds for all descendants of execution.
func Descendants(execution string) (low, high string) {
	low = execution + ChildSeparator
	last := len(ChildSeparator) - 1
	return low, execution + ChildSeparator[:last] + string(ChildSeparator[last]+1)
}

// SecretDigest returns the SHA-256 hex digest for secret, or invalid_params if secret fails identity validation.
func SecretDigest(secret string) (string, error) {
	if err := authority.Identity("adoption_secret", secret); err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:]), nil
}

// Proves reports in constant time whether secret hashes to digest.
func Proves(digest, secret string) (bool, error) {
	given, err := SecretDigest(secret)
	if err != nil {
		return false, err
	}
	return subtle.ConstantTimeCompare([]byte(digest), []byte(given)) == 1, nil
}

// NewSecret generates a random 64-character hex execution secret.
func NewSecret() string {
	return strs.Random(32)
}
