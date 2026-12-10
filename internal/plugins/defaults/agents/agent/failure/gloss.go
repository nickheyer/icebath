package failure

import (
	"cmp"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/provider"
)

// The clause each reason, failure kind or code is told in when a notice says why something failed, with who asked in place of {subject}
// and whose request it was in place of {possessive}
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
	string(provider.ReasonDataPolicy):        "{possessive} content may only go to models within its data use limits, and the provider has none",
	string(provider.ReasonContextOverflow):   "{possessive} request grew too large for the model",
	string(provider.ReasonPayloadTooLarge):   "{possessive} request grew too large for the model",
}

// Gloss returns the clause a failure's reason, kind or code is told in after "because", such as "the provider is overloaded right now",
// with subject for who asked, "it" when empty, and possessive for whose request it was, "its" when empty. Empty for a reason with no
// clause, where the caller tells the failure in its own words
func Gloss(reason, subject, possessive string) string {
	gloss, ok := glosses[strings.ToLower(strings.TrimSpace(reason))]
	if !ok {
		return ""
	}
	return strings.NewReplacer("{subject}", cmp.Or(strings.TrimSpace(subject), "it"),
		"{possessive}", cmp.Or(strings.TrimSpace(possessive), "its")).Replace(gloss)
}
