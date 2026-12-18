package provider

import (
	"errors"
	"strings"
	"sync"
)

// Reason classifies why a request failed to guide retry, compression, account rotation, and model fallback.
type Reason string

const (
	ReasonAuth               Reason = "auth"                                // rejected credentials that a refresh or alternate account may fix
	ReasonAuthPermanent      Reason = "auth_permanent"                      // credentials still rejected after refresh
	ReasonBilling            Reason = "billing"                             // account is out of credit or quota
	ReasonRateLimit          Reason = "rate_limit"                          // provider rate limit active
	ReasonUpstreamRateLimit  Reason = "upstream_rate_limit"                 // upstream model rate-limited behind an aggregator while key remains valid
	ReasonUpstreamBlocked    Reason = "upstream_blocked"                    // firewall or proxy in front of provider blocked the request
	ReasonRegionBlocked      Reason = "region_blocked"                      // provider does not serve the user's country or region
	ReasonOverloaded         Reason = "overloaded"                          // provider is temporarily overloaded
	ReasonServerError        Reason = "server_error"                        // provider internal server error
	ReasonTimeout            Reason = "timeout"                             // connection failed or response timed out
	ReasonCertificate        Reason = "ssl_cert_verification"               // TLS certificate verification failed
	ReasonContextOverflow    Reason = "context_overflow"                    // request exceeds the model context window
	ReasonPayloadTooLarge    Reason = "payload_too_large"                   // request body exceeds provider payload size limit
	ReasonImageTooLarge      Reason = "image_too_large"                     // request image exceeds provider image size limit
	ReasonImageCorrupt       Reason = "image_corrupt"                       // provider could not decode a request image
	ReasonModelNotFound      Reason = "model_not_found"                     // requested model does not exist on provider
	ReasonPolicyBlocked      Reason = "provider_policy_blocked"             // provider account policy blocked the request
	ReasonDataPolicy         Reason = "data_policy_denied"                  // no endpoint matches the session's data-use restrictions
	ReasonContentPolicy      Reason = "content_policy_blocked"              // provider safety filter rejected the prompt
	ReasonGuardrail          Reason = "guardrail_blocked"                   // account-configured provider guardrail blocked the request
	ReasonEntitlement        Reason = "model_entitlement"                   // account missing entitlement for this model
	ReasonIncomplete         Reason = "incomplete_response"                 // model produced reasoning only without a final reply
	ReasonEmpty              Reason = "empty_response"                      // provider returned an empty response
	ReasonFormat             Reason = "format_error"                        // provider rejected the request payload format
	ReasonRoleAlternation    Reason = "role_alternation"                    // chat template rejected consecutive messages with the same role
	ReasonEncrypted          Reason = "invalid_encrypted_content"           // provider rejected a replayed encrypted reasoning item
	ReasonToolMedia          Reason = "multimodal_tool_content_unsupported" // provider rejected media parts inside a tool result
	ReasonReasoningMandatory Reason = "reasoning_mandatory"                 // route rejected disabled reasoning or unsupported reasoning config
	ReasonReasoningConfig    Reason = "reasoning_configuration"             // workspace rejected the requested reasoning effort
	ReasonThinkingSignature  Reason = "thinking_signature"                  // provider rejected a replayed thinking block signature
	ReasonLongContextTier    Reason = "long_context_tier"                   // long request requires extra tier usage
	ReasonLongContextBeta    Reason = "oauth_long_context_beta_forbidden"   // OAuth credential cannot request the long-context beta
	ReasonGrammar            Reason = "grammar_pattern"                     // server grammar rejected a tool schema pattern or format
	ReasonCancelled          Reason = "cancelled"                           // request was cancelled
	ReasonUnknown            Reason = "unknown"                             // unclassified failure
)

// MaxImageBytes is the maximum base64 data URL length allowed per image in a request body.
const MaxImageBytes = 4 << 20

// ImageTokens is the default token estimate per image before usage feedback calibrates the route.
const ImageTokens = 1500

// ImagePrice returns learned if positive, or ImageTokens otherwise.
func ImagePrice(learned int) int {
	if learned > 0 {
		return learned
	}
	return ImageTokens
}

// reasonKinds maps each Reason to its ErrorKind.
var reasonKinds = sync.OnceValue(func() map[Reason]ErrorKind {
	return map[Reason]ErrorKind{
		ReasonAuth: ErrAuth, ReasonAuthPermanent: ErrAuth, ReasonBilling: ErrQuota,
		ReasonRateLimit: ErrRateLimit, ReasonUpstreamRateLimit: ErrRateLimit, ReasonOverloaded: ErrServer, ReasonServerError: ErrServer,
		ReasonTimeout: ErrNetwork, ReasonCertificate: ErrNetwork, ReasonUpstreamBlocked: ErrNetwork, ReasonRegionBlocked: ErrNetwork,
		ReasonContextOverflow: ErrContextOverflow, ReasonPayloadTooLarge: ErrContextOverflow, ReasonLongContextTier: ErrContextOverflow,
		ReasonModelNotFound: ErrModelNotFound, ReasonEntitlement: ErrModelNotFound,
		ReasonPolicyBlocked: ErrContentFilter, ReasonDataPolicy: ErrContentFilter, ReasonContentPolicy: ErrContentFilter,
		ReasonGuardrail: ErrContentFilter, ReasonIncomplete: ErrEmptyResponse, ReasonEmpty: ErrEmptyResponse,
		ReasonImageTooLarge: ErrInvalidRequest, ReasonImageCorrupt: ErrInvalidRequest, ReasonToolMedia: ErrInvalidRequest,
		ReasonFormat: ErrInvalidRequest, ReasonRoleAlternation: ErrInvalidRequest, ReasonEncrypted: ErrInvalidRequest,
		ReasonReasoningMandatory: ErrInvalidRequest, ReasonReasoningConfig: ErrInvalidRequest, ReasonThinkingSignature: ErrInvalidRequest,
		ReasonLongContextBeta: ErrInvalidRequest, ReasonGrammar: ErrInvalidRequest,
		ReasonCancelled: ErrUnknown, ReasonUnknown: ErrUnknown,
	}
})

// Kind returns the ErrorKind for r, or ErrUnknown if unrecognized.
func (r Reason) Kind() ErrorKind {
	if kind, ok := reasonKinds()[r]; ok {
		return kind
	}
	return ErrUnknown
}

// Transient reports whether r is a temporary failure (timeout, overload, or server error).
func (r Reason) Transient() bool {
	return r == ReasonTimeout || r == ReasonOverloaded || r == ReasonServerError
}

// PolicyRefusal reports whether r is a content or data-use policy rejection.
func (r Reason) PolicyRefusal() bool {
	return r == ReasonDataPolicy || r == ReasonContentPolicy || r == ReasonGuardrail
}

// Pressure reports whether r is caused by request or context size pressure.
func (r Reason) Pressure() bool {
	return r == ReasonContextOverflow || r == ReasonPayloadTooLarge || r == ReasonLongContextTier
}

// Backs reports whether the retry loop should back off and retry r before falling back.
func (r Reason) Backs() bool {
	return r.Pressure() || r == ReasonRateLimit || r == ReasonUpstreamRateLimit || r == ReasonOverloaded || r == ReasonThinkingSignature
}

// KnownReason parses s into a known Reason (case-insensitive), or returns false if unknown.
func KnownReason(s string) (Reason, bool) {
	reason := Reason(strings.ToLower(strings.TrimSpace(s)))
	if _, ok := reasonKinds()[reason]; !ok {
		return "", false
	}
	return reason, true
}

// DataPolicy reports whether err is a ReasonDataPolicy APIError.
func DataPolicy(err error) bool {
	failure, ok := errors.AsType[*APIError](err)
	return ok && failure.Reason == ReasonDataPolicy
}

// Wording declares the error text a provider kind's servers send for one failure. The transport classifier folds the Wording of every
// registered kind into the matchers for Reason, because relays and gateways forward the same text from their own addresses.
type Wording struct {
	// Reason is the failure the text reports.
	Reason Reason
	// Phrases are lowercase substrings of the error message.
	Phrases []string
	// Codes are lowercase values of the error body's code field.
	Codes []string
	// Details are values of the reason field of the entries in the error body's details list.
	Details []string
	// Unverified reports that the phrases also arrive with failures of another kind, so a verdict resting on them is hedged.
	Unverified bool
}

// Wording returns the error wording every registered kind declares.
func (r *Registry) Wording() []Wording {
	var out []Wording
	for _, spec := range r.Specs() {
		out = append(out, spec.Wording...)
	}
	return out
}
