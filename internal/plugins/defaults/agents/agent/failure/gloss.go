package failure

import (
	"cmp"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/provider"
)

// glossOf returns the reason clause used after "because" in failure summaries, with {subject} and {possessive} left to substitute,
// and reports whether the reason has a clause.
func glossOf(reason string) (string, bool) {
	switch reason {
	case string(provider.ReasonTimeout), string(provider.ErrNetwork):
		return "the provider did not answer in time", true
	case string(provider.ReasonRateLimit), string(provider.ReasonUpstreamRateLimit):
		return "the provider is limiting how many requests you can send", true
	case string(provider.ReasonOverloaded):
		return "the provider is overloaded right now", true
	case string(provider.ReasonServerError), string(provider.ErrServer):
		return "the provider had an internal error", true
	case string(provider.ReasonBilling), string(provider.ErrQuota):
		return "the account has reached its usage or credit limit", true
	case string(provider.ReasonAuth), string(provider.ReasonAuthPermanent):
		return "the provider did not accept the account", true
	case string(provider.ReasonUpstreamBlocked):
		return "a firewall in front of the provider blocked the request", true
	case string(provider.ReasonRegionBlocked):
		return "the provider does not serve requests from this region", true
	case string(provider.ReasonReasoningConfig):
		return "the provider does not allow the reasoning effort set for the model", true
	case string(provider.ReasonGuardrail):
		return "the provider's prompt injection guard refused the request", true
	case string(provider.ReasonModelNotFound):
		return "the provider does not have the model {subject} uses", true
	case string(provider.ReasonEntitlement):
		return "the account may not use the model {subject} uses", true
	case string(provider.ReasonContentPolicy), string(provider.ErrContentFilter):
		return "the provider's safety filter refused the request", true
	case string(provider.ReasonPolicyBlocked):
		return "the provider refused the request because of a policy on the account", true
	case string(provider.ReasonDataPolicy):
		return "{possessive} content may only go to models within its data use limits, which this provider does not satisfy", true
	case string(provider.ReasonContextOverflow), string(provider.ReasonPayloadTooLarge):
		return "{possessive} request grew too large for the model", true
	}
	return refusedGloss(reason)
}

// refusedGloss returns the reason clause of a provider refusal or an agent-loop failure code that glossOf does not cover, and reports
// whether the reason has a clause.
func refusedGloss(reason string) (string, bool) {
	switch reason {
	case string(provider.ReasonCertificate):
		return "the provider's security certificate could not be verified", true
	case string(provider.ReasonImageTooLarge):
		return "{possessive} request was still over the provider's size limit after its images were shrunk", true
	case string(provider.ReasonImageCorrupt):
		return "the provider could not read an image in {possessive} request", true
	case string(provider.ReasonFormat), string(provider.ErrInvalidRequest):
		return "the provider refused the format of {possessive} request", true
	case string(provider.ReasonRoleAlternation):
		return "the provider rejected two messages in a row from the same role", true
	case string(provider.ReasonEncrypted):
		return "the provider refused the saved reasoning state", true
	case string(provider.ReasonToolMedia):
		return "the provider does not accept images in tool results", true
	case string(provider.ReasonReasoningMandatory):
		return "the model {subject} uses cannot turn its reasoning off", true
	case string(provider.ReasonThinkingSignature):
		return "the provider refused the signed reasoning of an earlier reply", true
	case string(provider.ReasonLongContextTier):
		return "the account's tier does not cover requests this long", true
	case string(provider.ReasonLongContextBeta):
		return "the sign-in does not cover requests this long", true
	case string(provider.ReasonGrammar):
		return "the provider refused a pattern in the tool schemas", true
	case string(provider.ReasonIncomplete):
		return "the model sent only reasoning without a reply", true
	case string(provider.ReasonEmpty):
		return "the model sent back an empty reply", true
	case string(provider.ReasonCancelled):
		return "the request was cancelled", true
	case string(Truncated):
		return "the model's reply was cut off at its output limit before it finished", true
	case string(Invalid):
		return "the provider sent back an empty or broken reply", true
	case string(Loop):
		return "icebath hit repeated errors and stopped the reply so it would not keep retrying", true
	case string(LocalError):
		return "icebath hit an internal error while handling the model's reply", true
	case string(Crashed):
		return "icebath hit an internal error", true
	case string(Shutdown):
		return "icebath was shutting down", true
	case string(Busy):
		return "{subject} was busy with another reply", true
	case string(Backend):
		return "the connection to icebath dropped", true
	case string(Persistence):
		return "icebath could not save {subject}", true
	case codeStreamDrop:
		return "the connection dropped while the reply was streaming", true
	case codeDiskFull:
		return "the disk that holds the sessions is full", true
	case codeInvalidProvider:
		return "{subject} uses a provider this profile does not have", true
	}
	return "", false
}

// Gloss returns the clause that follows "because" for a failure reason, or "" if no clause matches. Empty subject and possessive
// default to "it" and "its".
func Gloss(reason, subject, possessive string) string {
	gloss, ok := glossOf(strings.ToLower(strings.TrimSpace(reason)))
	if !ok {
		return ""
	}
	return strings.NewReplacer("{subject}", cmp.Or(strings.TrimSpace(subject), "it"),
		"{possessive}", cmp.Or(strings.TrimSpace(possessive), "its")).Replace(gloss)
}
