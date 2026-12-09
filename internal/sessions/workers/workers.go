// Package workers is the worker contract of session persistence. An execution runs agent work for one session: a turn of the session, a
// run the scheduler or a kanban dispatch started, or a subagent its parent reserved. Each execution is a goroutine of the icebath process
// that owns the session, and the store fences it three ways: by the epoch that process began on the store, by the turn generation of the
// session, and by the one session it is assigned to. Every durable write an execution makes is one operation of its receipt stream. The
// store runs the operation and keeps its receipt in one transaction, so an exact resend answers the stored result, a changed resend is
// refused, and a late write from an earlier turn or from a process that ended is refused before it lands. This package holds the
// vocabulary that keeps the stream closed, the operation names, the typed payload and result records, the typed verbs a producer sends,
// and the store interface Executions. Stores implement Executions, and their refusals are errors from package fault.
package workers

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// AdmissionPrefix starts the id of the execution reserved for an admitted input: admission-worker: and the admission id. When the process
// that ran such an execution ends, takeover leaves the execution and its admission unknown for an explicit resolution, because nothing
// else issues that input again.
const AdmissionPrefix = "admission-worker:"

// AdmissionExecution returns the id of the execution reserved for the admission.
func AdmissionExecution(admission string) string {
	return AdmissionPrefix + admission
}

// TurnPrefix starts the id of the execution a turn registers when it has no admission: turn:, the session id, a colon and 16 random hex
// digits. The record that issued such a turn issues it again, so takeover ends the execution of a process that ended.
const TurnPrefix = "turn:"

// TurnExecution returns a new execution id for a turn of the session that has no admission.
func TurnExecution(session string) string {
	return TurnPrefix + session + ":" + strs.Random(8)
}

// ChildExecution returns a new execution id for a child of the parent execution: the parent id, ChildSeparator and 16 random hex digits.
func ChildExecution(parent string) string {
	return parent + ChildSeparator + strs.Random(8)
}

// Depth returns how many reservations deep the execution is: the number of times ChildSeparator occurs in its id, 0 for a root.
func Depth(execution string) int {
	return strings.Count(execution, ChildSeparator)
}

// Descendants returns the bounds of the ids of every descendant of the execution, at any depth: low is the first id in the range and
// high the first id past it. Every descendant id starts with the execution id and ChildSeparator, and high is that prefix with its last
// character moved up by one, so one range probe of the primary key finds them all.
func Descendants(execution string) (low, high string) {
	low = execution + ChildSeparator
	last := len(ChildSeparator) - 1
	return low, execution + ChildSeparator[:last] + string(ChildSeparator[last]+1)
}

// SecretDigest returns the digest an execution row keeps of the secret that proves it: the SHA-256 digest in 64 lowercase hex digits over
// the secret in UTF-8. A registered execution keeps the digest of its secret, and a reserved one keeps the digest of its claim. A secret
// that is not UTF-8 text with 1 to 1024 characters is an invalid_params refusal for adoption_secret.
func SecretDigest(secret string) (string, error) {
	if err := authority.Identity("adoption_secret", secret); err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:]), nil
}

// Proves reports whether secret is the one the stored digest was made from. The comparison takes the same time whatever the digests hold,
// so a caller learns nothing of the stored digest from how long a refusal takes. Refusals are the refusals from SecretDigest.
func Proves(digest, secret string) (bool, error) {
	given, err := SecretDigest(secret)
	if err != nil {
		return false, err
	}
	return subtle.ConstantTimeCompare([]byte(digest), []byte(given)) == 1, nil
}

// NewSecret returns a new execution secret: 32 random bytes in 64 hex digits. Only the goroutine that runs the execution holds it, and no
// client event stream ever carries it.
func NewSecret() string {
	return strs.Random(32)
}
