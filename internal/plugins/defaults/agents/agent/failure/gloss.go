package failure

import (
	"cmp"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/provider"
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
	return "", false
}

// Gloss returns a "because <clause>" fragment for a failure reason, or "" if no template matches.
// Empty subject and possessive default to "it" and "its".
func Gloss(reason, subject, possessive string) string {
	gloss, ok := glossOf(strings.ToLower(strings.TrimSpace(reason)))
	if !ok {
		return ""
	}
	return strings.NewReplacer("{subject}", cmp.Or(strings.TrimSpace(subject), "it"),
		"{possessive}", cmp.Or(strings.TrimSpace(possessive), "its")).Replace(gloss)
}
