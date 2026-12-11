package wire

import "strings"

// DeclineCode is the code the connector stamps on a structured refusal of a destination.
const DeclineCode = "egress_declined"

// declineMarker is the fixed fragment of the connector's uniform refusal sentence. The rest of the sentence is deliberately
// uninformative and is never parsed.
const declineMarker = "egress declined:"

// Declined reports whether r is the connector refusing the destination: a definite failure (never an unconfirmed one, which may have
// been applied) that carries the decline code or the uniform decline sentence. A refusal is a security decision, so a lane that would
// otherwise fall back to another op against the same chat must surface it instead.
func (r Result) Declined() bool {
	if r.Success || r.Ambiguous {
		return false
	}
	return r.Code == DeclineCode || strings.Contains(strings.ToLower(r.Error), declineMarker)
}

// Refusal returns the connector's refusal text verbatim, or a generic one when it sent none.
func (r Result) Refusal() string {
	if r.Error != "" {
		return r.Error
	}
	return "relay egress declined"
}
