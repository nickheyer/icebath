package failure

import (
	"strings"

	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Most characters of the provider's words a fallback switch line quotes
const saidLimit = 200

// The clause each reason ends the switch line with, "... can't be used: <clause>."
var switches = map[provider.Reason]string{
	provider.ReasonAuth:               "the provider did not accept the account",
	provider.ReasonAuthPermanent:      "the provider refused the account for good",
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
	provider.ReasonImageCorrupt:       "the provider could not read an image of the request",
	provider.ReasonModelNotFound:      "the provider does not have the model",
	provider.ReasonEntitlement:        "the account's plan does not include the model",
	provider.ReasonPolicyBlocked:      "a policy on the account blocked the request",
	provider.ReasonDataPolicy:         "the session holds data this model may not receive",
	provider.ReasonContentPolicy:      "the provider's safety filter refused the request",
	provider.ReasonGuardrail:          "the provider's prompt injection guard refused the request",
	provider.ReasonUpstreamBlocked:    "a firewall in front of the provider blocked the request",
	provider.ReasonRegionBlocked:      "the provider does not serve this region",
	provider.ReasonFormat:             "the provider refused the request's format",
	provider.ReasonRoleAlternation:    "the provider refused two messages of one role in a row",
	provider.ReasonEncrypted:          "the provider refused the saved reasoning state",
	provider.ReasonToolMedia:          "the provider takes no images in tool results",
	provider.ReasonReasoningMandatory: "the model's reasoning cannot be turned off",
	provider.ReasonReasoningConfig:    "the provider refused the reasoning effort",
	provider.ReasonThinkingSignature:  "the provider refused the signed reasoning",
	provider.ReasonLongContextTier:    "the account's tier does not cover long requests",
	provider.ReasonLongContextBeta:    "the sign-in does not cover long requests",
	provider.ReasonGrammar:            "the provider refused a pattern in the tool schemas",
	provider.ReasonIncomplete:         "the model kept replying with reasoning alone",
	provider.ReasonEmpty:              "the model sent back an empty reply",
	provider.ReasonCancelled:          "the request was cancelled",
	provider.ReasonUnknown:            "the provider failed",
}

// Switched returns the clause that says why a session moved to its fallback model, ending the sentence "... can't be used: <clause>.". A
// reason with no clause of its own is told by its words, and no reason as a failure of the provider
func Switched(reason provider.Reason) string {
	if clause, ok := switches[reason]; ok {
		return clause
	}
	if words := strings.TrimSpace(strings.ReplaceAll(string(reason), "_", " ")); words != "" {
		return words
	}
	return switches[provider.ReasonUnknown]
}

// Said returns what the provider said in a failure, for the switch line to quote after its clause: each secret given and every credential
// shape masked, the HTTP status it starts with left off, on one line, cut to 200 characters with three periods at the cut, and ending as a
// sentence. Empty when the provider said nothing, or when the failure's words are icebath's own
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
