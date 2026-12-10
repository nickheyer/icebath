package failure

import (
	"strings"

	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// saidLimit caps provider error quotes in fallback switch notices.
const saidLimit = 200

// Switch reason clauses appended after "... can't be used: <clause>.".
var switches = map[provider.Reason]string{
	provider.ReasonAuth:               "the provider did not accept the account",
	provider.ReasonAuthPermanent:      "the provider refused the account permanently",
	provider.ReasonBilling:            "the account is out of credit or usage",
	provider.ReasonRateLimit:          "the provider is limiting requests",
	provider.ReasonUpstreamRateLimit:  "the model's upstream provider is limiting requests",
	provider.ReasonOverloaded:         "the provider is overloaded",
	provider.ReasonServerError:        "the provider had an internal error",
	provider.ReasonTimeout:            "the provider did not answer in time",
	provider.ReasonCertificate:        "the provider's security certificate could not be verified",
	provider.ReasonContextOverflow:    "the session is too long for the model",
	provider.ReasonPayloadTooLarge:    "the request is too large for the provider",
	provider.ReasonImageTooLarge:      "an image is too large for the provider",
	provider.ReasonImageCorrupt:       "the provider could not read an image in the request",
	provider.ReasonModelNotFound:      "the provider does not have the model",
	provider.ReasonEntitlement:        "the account's plan does not include the model",
	provider.ReasonPolicyBlocked:      "a policy on the account blocked the request",
	provider.ReasonDataPolicy:         "the session contains data this model may not receive",
	provider.ReasonContentPolicy:      "the provider's safety filter refused the request",
	provider.ReasonGuardrail:          "the provider's prompt injection guard refused the request",
	provider.ReasonUpstreamBlocked:    "a firewall in front of the provider blocked the request",
	provider.ReasonRegionBlocked:      "the provider does not serve this region",
	provider.ReasonFormat:             "the provider refused the request format",
	provider.ReasonRoleAlternation:    "the provider rejected consecutive messages with the same role",
	provider.ReasonEncrypted:          "the provider refused the saved reasoning state",
	provider.ReasonToolMedia:          "the provider does not accept images in tool results",
	provider.ReasonReasoningMandatory: "the model's reasoning cannot be turned off",
	provider.ReasonReasoningConfig:    "the provider refused the reasoning effort",
	provider.ReasonThinkingSignature:  "the provider refused the signed reasoning",
	provider.ReasonLongContextTier:    "the account's tier does not cover long requests",
	provider.ReasonLongContextBeta:    "the sign-in does not cover long requests",
	provider.ReasonGrammar:            "the provider refused a pattern in the tool schemas",
	provider.ReasonIncomplete:         "the model sent only reasoning without a reply",
	provider.ReasonEmpty:              "the model sent back an empty reply",
	provider.ReasonCancelled:          "the request was cancelled",
	provider.ReasonUnknown:            "the provider failed",
}

// Switched returns a concise failure clause for fallback switch notices.
func Switched(reason provider.Reason) string {
	if clause, ok := switches[reason]; ok {
		return clause
	}
	if words := strings.TrimSpace(strings.ReplaceAll(string(reason), "_", " ")); words != "" {
		return words
	}
	return switches[provider.ReasonUnknown]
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
