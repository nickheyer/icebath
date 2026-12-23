package failure

import (
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/credentials"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// saidLimit caps provider error quotes in fallback switch notices.
const saidLimit = 200

// switchClause returns the reason clause appended after "... can't be used: <clause>." in switch notices, and reports whether the
// reason has a clause.
func switchClause(reason provider.Reason) (string, bool) {
	switch reason {
	case provider.ReasonAuth:
		return "the provider did not accept the account", true
	case provider.ReasonAuthPermanent:
		return "the provider refused the account permanently", true
	case provider.ReasonBilling:
		return "the account is out of credit or usage", true
	case provider.ReasonRateLimit:
		return "the provider is limiting requests", true
	case provider.ReasonUpstreamRateLimit:
		return "the model's upstream provider is limiting requests", true
	case provider.ReasonOverloaded:
		return "the provider is overloaded", true
	case provider.ReasonServerError:
		return "the provider had an internal error", true
	case provider.ReasonTimeout:
		return "the provider did not answer in time", true
	case provider.ReasonCertificate:
		return "the provider's security certificate could not be verified", true
	case provider.ReasonContextOverflow:
		return "the session is too long for the model", true
	case provider.ReasonPayloadTooLarge:
		return "the request is too large for the provider", true
	case provider.ReasonImageTooLarge:
		return "an image is too large for the provider", true
	case provider.ReasonImageCorrupt:
		return "the provider could not read an image in the request", true
	case provider.ReasonModelNotFound:
		return "the provider does not have the model", true
	case provider.ReasonEntitlement:
		return "the account's plan does not include the model", true
	case provider.ReasonPolicyBlocked:
		return "a policy on the account blocked the request", true
	case provider.ReasonDataPolicy:
		return "the session contains data this model may not receive", true
	case provider.ReasonContentPolicy:
		return "the provider's safety filter refused the request", true
	case provider.ReasonGuardrail:
		return "the provider's prompt injection guard refused the request", true
	case provider.ReasonUpstreamBlocked:
		return "a firewall in front of the provider blocked the request", true
	case provider.ReasonRegionBlocked:
		return "the provider does not serve this region", true
	case provider.ReasonFormat:
		return "the provider refused the request format", true
	case provider.ReasonRoleAlternation:
		return "the provider rejected consecutive messages with the same role", true
	case provider.ReasonEncrypted:
		return "the provider refused the saved reasoning state", true
	case provider.ReasonToolMedia:
		return "the provider does not accept images in tool results", true
	case provider.ReasonReasoningMandatory:
		return "the model's reasoning cannot be turned off", true
	case provider.ReasonReasoningConfig:
		return "the provider refused the reasoning effort", true
	case provider.ReasonThinkingSignature:
		return "the provider refused the signed reasoning", true
	case provider.ReasonLongContextTier:
		return "the account's tier does not cover long requests", true
	case provider.ReasonLongContextBeta:
		return "the sign-in does not cover long requests", true
	case provider.ReasonGrammar:
		return "the provider refused a pattern in the tool schemas", true
	case provider.ReasonIncomplete:
		return "the model sent only reasoning without a reply", true
	case provider.ReasonEmpty:
		return "the model sent back an empty reply", true
	case provider.ReasonCancelled:
		return "the request was cancelled", true
	case provider.ReasonUnknown:
		return "the provider failed", true
	}
	return "", false
}

// Switched returns a concise failure clause for fallback switch notices.
func Switched(reason provider.Reason) string {
	if clause, ok := switchClause(reason); ok {
		return clause
	}
	if words := strings.TrimSpace(strings.ReplaceAll(string(reason), "_", " ")); words != "" {
		return words
	}
	clause, _ := switchClause(provider.ReasonUnknown)
	return clause
}

// Said extracts, masks, and truncates the provider error message to one line for fallback switch notices.
// Returns "" if the failure is nil, internal (Own), or empty.
func Said(failure *provider.APIError, secrets ...string) string {
	if failure == nil || failure.Own {
		return ""
	}
	text := strs.Line(credentials.Masked(bare(failure), secrets...))
	if text == "" {
		return ""
	}
	return strs.Sentence(strs.Fit(text, saidLimit, "..."))
}
