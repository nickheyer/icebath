package provider

import (
	"errors"
	"strings"
)

// Reason is why a request failed, the one verdict every recovery reads: the same request again, a compressed context, another
// credential or another model
type Reason string

const (
	ReasonAuth               Reason = "auth"                                // a refused sign-in that a refresh or another credential may cure
	ReasonAuthPermanent      Reason = "auth_permanent"                      // a sign-in still refused after a refresh
	ReasonBilling            Reason = "billing"                             // the account is out of credit or its quota is spent
	ReasonRateLimit          Reason = "rate_limit"                          // the provider is limiting requests for a while
	ReasonUpstreamRateLimit  Reason = "upstream_rate_limit"                 // an aggregator's upstream limited the model, the key stays good
	ReasonUpstreamBlocked    Reason = "upstream_blocked"                    // a firewall or proxy in front of the provider blocked the request
	ReasonRegionBlocked      Reason = "region_blocked"                      // the provider does not serve the user's country or region
	ReasonOverloaded         Reason = "overloaded"                          // the provider is overloaded
	ReasonServerError        Reason = "server_error"                        // the provider had an internal error
	ReasonTimeout            Reason = "timeout"                             // the connection failed or the answer took too long
	ReasonCertificate        Reason = "ssl_cert_verification"               // the provider's certificate chain did not verify
	ReasonContextOverflow    Reason = "context_overflow"                    // the request is over the model's context window
	ReasonPayloadTooLarge    Reason = "payload_too_large"                   // the request body is over what the provider takes
	ReasonImageTooLarge      Reason = "image_too_large"                     // a picture of the request is over the provider's limit for one
	ReasonImageCorrupt       Reason = "image_corrupt"                       // the provider could not decode a picture of the request
	ReasonModelNotFound      Reason = "model_not_found"                     // the provider has no such model
	ReasonPolicyBlocked      Reason = "provider_policy_blocked"             // the provider's policy for the account blocked the request
	ReasonDataPolicy         Reason = "data_policy_denied"                  // the session's content asks a data use no model there serves
	ReasonContentPolicy      Reason = "content_policy_blocked"              // the provider's safety filter refused the prompt
	ReasonGuardrail          Reason = "guardrail_blocked"                   // a guardrail the account set at the provider refused the request
	ReasonEntitlement        Reason = "model_entitlement"                   // the account may not use the model, which another account may
	ReasonIncomplete         Reason = "incomplete_response"                 // the model kept answering with reasoning alone
	ReasonEmpty              Reason = "empty_response"                      // the provider sent back no reply at all
	ReasonFormat             Reason = "format_error"                        // the provider refused the shape of the request
	ReasonRoleAlternation    Reason = "role_alternation"                    // the model's template refused two messages in a row of one role
	ReasonEncrypted          Reason = "invalid_encrypted_content"           // the provider refused a replayed encrypted reasoning item
	ReasonToolMedia          Reason = "multimodal_tool_content_unsupported" // the provider refused pictures or parts in a tool result
	ReasonReasoningMandatory Reason = "reasoning_mandatory"                 // the route refused reasoning off, or a reasoning field or level
	ReasonReasoningConfig    Reason = "reasoning_configuration"             // the account's workspace refused the reasoning effort
	ReasonThinkingSignature  Reason = "thinking_signature"                  // the provider refused the signature of a replayed thinking block
	ReasonLongContextTier    Reason = "long_context_tier"                   // a long request the account's tier covers only with extra usage
	ReasonLongContextBeta    Reason = "oauth_long_context_beta_forbidden"   // the sign-in may not ask for the long context beta
	ReasonGrammar            Reason = "grammar_pattern"                     // a server's grammar refused a pattern or format in a tool schema
	ReasonCancelled          Reason = "cancelled"                           // the request was cancelled
	ReasonUnknown            Reason = "unknown"                             // nothing known about the failure decides a cure
)

// MaxImageBytes is the largest image a request body may carry, counted in the characters of its data URL
const MaxImageBytes = 4 << 20

// ImageTokens is the tokens one image costs a model before its provider's usage taught the price on the route
const ImageTokens = 1500

// ImagePrice returns the tokens one image costs: the price learned for the route, ImageTokens while none is learned
func ImagePrice(learned int) int {
	if learned > 0 {
		return learned
	}
	return ImageTokens
}

// The failure kind of each reason icebath knows
var reasonKinds = map[Reason]ErrorKind{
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

// Kind returns the failure kind of the reason, ErrUnknown for a reason icebath does not know
func (r Reason) Kind() ErrorKind {
	if kind, ok := reasonKinds[r]; ok {
		return kind
	}
	return ErrUnknown
}

// Transient reports a reason the provider is expected back from: a timeout, an overload or an internal error
func (r Reason) Transient() bool {
	return r == ReasonTimeout || r == ReasonOverloaded || r == ReasonServerError
}

// PolicyRefusal reports a refusal of the request's content or data use, which no resend, stripped field or quota reading changes
func (r Reason) PolicyRefusal() bool {
	return r == ReasonDataPolicy || r == ReasonContentPolicy || r == ReasonGuardrail
}

// Pressure reports a reason that shrinking the request cures: a compressed context or a smaller window
func (r Reason) Pressure() bool {
	return r == ReasonContextOverflow || r == ReasonPayloadTooLarge || r == ReasonLongContextTier
}

// Backs reports a reason the retry loop keeps retrying with backoff before any fallback, even when the verdict also asks for one
func (r Reason) Backs() bool {
	return r.Pressure() || r == ReasonRateLimit || r == ReasonUpstreamRateLimit || r == ReasonOverloaded || r == ReasonThinkingSignature
}

// KnownReason returns the reason a text names, read without case or the blank space around it. false, with an empty reason, when the text
// names no reason icebath knows
func KnownReason(s string) (Reason, bool) {
	reason := Reason(strings.ToLower(strings.TrimSpace(s)))
	if _, ok := reasonKinds[reason]; !ok {
		return "", false
	}
	return reason, true
}

// DataPolicy reports whether the error is a failure the provider refused for the data use the session's content asks
func DataPolicy(err error) bool {
	failure, ok := errors.AsType[*APIError](err)
	return ok && failure.Reason == ReasonDataPolicy
}
