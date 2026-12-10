package failure

import (
	"cmp"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/provider"
)

// Reason clauses used after "because" in failure summaries, substituting {subject} and {possessive}.
var glosses = map[string]string{
	string(provider.ReasonTimeout):           "the provider did not answer in time",
	string(provider.ErrNetwork):              "the provider did not answer in time",
	string(provider.ReasonRateLimit):         "the provider is limiting how many requests you can send",
	string(provider.ReasonUpstreamRateLimit): "the provider is limiting how many requests you can send",
	string(provider.ReasonOverloaded):        "the provider is overloaded right now",
	string(provider.ReasonServerError):       "the provider had an internal error",
	string(provider.ErrServer):               "the provider had an internal error",
	string(provider.ReasonBilling):           "the account has reached its usage or credit limit",
	string(provider.ErrQuota):                "the account has reached its usage or credit limit",
	string(provider.ReasonAuth):              "the provider did not accept the account",
	string(provider.ReasonAuthPermanent):     "the provider did not accept the account",
	string(provider.ReasonUpstreamBlocked):   "a firewall in front of the provider blocked the request",
	string(provider.ReasonRegionBlocked):     "the provider does not serve requests from this region",
	string(provider.ReasonReasoningConfig):   "the provider does not allow the reasoning effort set for the model",
	string(provider.ReasonGuardrail):         "the provider's prompt injection guard refused the request",
	string(provider.ReasonModelNotFound):     "the provider does not have the model {subject} uses",
	string(provider.ReasonEntitlement):       "the account may not use the model {subject} uses",
	string(provider.ReasonContentPolicy):     "the provider's safety filter refused the request",
	string(provider.ErrContentFilter):        "the provider's safety filter refused the request",
	string(provider.ReasonPolicyBlocked):     "the provider refused the request because of a policy on the account",
	string(provider.ReasonDataPolicy):        "{possessive} content may only go to models within its data use limits, which this provider does not satisfy",
	string(provider.ReasonContextOverflow):   "{possessive} request grew too large for the model",
	string(provider.ReasonPayloadTooLarge):   "{possessive} request grew too large for the model",
}

// Gloss returns a "because <clause>" fragment for a failure reason, or "" if no template matches.
// Empty subject and possessive default to "it" and "its".
func Gloss(reason, subject, possessive string) string {
	gloss, ok := glosses[strings.ToLower(strings.TrimSpace(reason))]
	if !ok {
		return ""
	}
	return strings.NewReplacer("{subject}", cmp.Or(strings.TrimSpace(subject), "it"),
		"{possessive}", cmp.Or(strings.TrimSpace(possessive), "its")).Replace(gloss)
}
