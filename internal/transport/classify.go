package transport

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Most characters of a provider's own words a failure keeps as its message
const messageLimit = 500

// verdict is what a stage of the classifier read in one refusal: why it failed, what cures it, and the facts the stage found on the way
type verdict struct {
	reason provider.Reason
	hints  provider.Hints
	// Wait until the limit lifts that the stage read itself, 0 to take the one every source of the refusal states
	reset time.Duration
	// The billing words of the refusal are also what the provider sends for a refusal of its content filter
	unverified bool
	// Provider an aggregator names as the one that refused
	upstream string
	// The server dropped the connection with no status, or a 400 matched no rule: where the session's size decides the refusal
	disconnected, unexplained bool
}

// What cures each kind of refusal, the hints a verdict of each reason starts from
var (
	cureRetry        = provider.Hints{Retry: true}
	cureCompress     = provider.Hints{Retry: true, Compress: true}
	cureRotate       = provider.Hints{Rotate: true, Fallback: true}
	cureWaitOrRotate = provider.Hints{Retry: true, Rotate: true, Fallback: true}
	cureFallback     = provider.Hints{Fallback: true}
)

// The verdicts the stages give
var (
	vBilling            = verdict{reason: provider.ReasonBilling, hints: cureRotate}
	vRateLimit          = verdict{reason: provider.ReasonRateLimit, hints: cureWaitOrRotate}
	vAuthRotate         = verdict{reason: provider.ReasonAuth, hints: cureRotate}
	vAuthFallback       = verdict{reason: provider.ReasonAuth, hints: cureFallback}
	vModelNotFound      = verdict{reason: provider.ReasonModelNotFound, hints: cureFallback}
	vUpstreamBlocked    = verdict{reason: provider.ReasonUpstreamBlocked, hints: cureFallback}
	vRegionBlocked      = verdict{reason: provider.ReasonRegionBlocked, hints: cureFallback}
	vContentBlocked     = verdict{reason: provider.ReasonContentPolicy, hints: cureFallback}
	vGuardrail          = verdict{reason: provider.ReasonGuardrail, hints: cureFallback}
	vEntitlement        = verdict{reason: provider.ReasonEntitlement, hints: cureRotate}
	vFormat             = verdict{reason: provider.ReasonFormat, hints: cureFallback}
	vPolicyBlocked      = verdict{reason: provider.ReasonPolicyBlocked, hints: cureFallback}
	vCertificate        = verdict{reason: provider.ReasonCertificate, hints: cureFallback}
	vOverflow           = verdict{reason: provider.ReasonContextOverflow, hints: cureCompress}
	vPayload            = verdict{reason: provider.ReasonPayloadTooLarge, hints: cureCompress}
	vOverloaded         = verdict{reason: provider.ReasonOverloaded, hints: cureRetry}
	vServer             = verdict{reason: provider.ReasonServerError, hints: cureRetry}
	vTimeout            = verdict{reason: provider.ReasonTimeout, hints: cureRetry}
	vUnknown            = verdict{reason: provider.ReasonUnknown, hints: cureRetry}
	vImageTooLarge      = verdict{reason: provider.ReasonImageTooLarge, hints: cureRetry}
	vImageCorrupt       = verdict{reason: provider.ReasonImageCorrupt, hints: cureRetry}
	vToolMedia          = verdict{reason: provider.ReasonToolMedia, hints: cureRetry}
	vEncrypted          = verdict{reason: provider.ReasonEncrypted, hints: cureRetry}
	vReasoningMandatory = verdict{reason: provider.ReasonReasoningMandatory, hints: cureRetry}
	vReasoningConfig    = verdict{reason: provider.ReasonReasoningConfig}
	vRoleAlternation    = verdict{reason: provider.ReasonRoleAlternation, hints: cureFallback}
	// The model wrote tool call arguments the server could not read: no other provider fixes what the model wrote
	vMalformedArgs = verdict{reason: provider.ReasonFormat}
	// A rate limit named by a code alone rotates the credential and asks no fallback
	vRateLimitCode = verdict{reason: provider.ReasonRateLimit, hints: provider.Hints{Retry: true, Rotate: true}}
	// The breaker that stopped asking a provider that sent nothing back: no try of the same provider helps
	vStaleGiveup = verdict{reason: provider.ReasonTimeout, hints: cureFallback}
	vDisconnect  = verdict{reason: provider.ReasonTimeout, hints: cureRetry, disconnected: true}
	vBare400     = verdict{reason: provider.ReasonFormat, hints: cureFallback, unexplained: true}
)

// The verdict a reason takes when a source names the reason alone, such as a code a kind's API gives
var verdicts = map[provider.Reason]verdict{
	provider.ReasonAuth:               vAuthRotate,
	provider.ReasonAuthPermanent:      {reason: provider.ReasonAuthPermanent, hints: cureFallback},
	provider.ReasonBilling:            vBilling,
	provider.ReasonRateLimit:          vRateLimit,
	provider.ReasonUpstreamRateLimit:  {reason: provider.ReasonUpstreamRateLimit, hints: provider.Hints{Retry: true, Fallback: true}},
	provider.ReasonUpstreamBlocked:    vUpstreamBlocked,
	provider.ReasonRegionBlocked:      vRegionBlocked,
	provider.ReasonOverloaded:         vOverloaded,
	provider.ReasonServerError:        vServer,
	provider.ReasonTimeout:            vTimeout,
	provider.ReasonCertificate:        vCertificate,
	provider.ReasonContextOverflow:    vOverflow,
	provider.ReasonPayloadTooLarge:    vPayload,
	provider.ReasonImageTooLarge:      vImageTooLarge,
	provider.ReasonImageCorrupt:       vImageCorrupt,
	provider.ReasonModelNotFound:      vModelNotFound,
	provider.ReasonPolicyBlocked:      vPolicyBlocked,
	provider.ReasonDataPolicy:         {reason: provider.ReasonDataPolicy},
	provider.ReasonContentPolicy:      vContentBlocked,
	provider.ReasonGuardrail:          vGuardrail,
	provider.ReasonEntitlement:        vEntitlement,
	provider.ReasonIncomplete:         {reason: provider.ReasonIncomplete, hints: cureFallback},
	provider.ReasonEmpty:              {reason: provider.ReasonEmpty, hints: cureRetry},
	provider.ReasonFormat:             vFormat,
	provider.ReasonRoleAlternation:    vRoleAlternation,
	provider.ReasonEncrypted:          vEncrypted,
	provider.ReasonToolMedia:          vToolMedia,
	provider.ReasonReasoningMandatory: vReasoningMandatory,
	provider.ReasonReasoningConfig:    vReasoningConfig,
	provider.ReasonThinkingSignature:  {reason: provider.ReasonThinkingSignature, hints: cureRetry},
	provider.ReasonLongContextTier:    {reason: provider.ReasonLongContextTier, hints: cureCompress},
	provider.ReasonLongContextBeta:    {reason: provider.ReasonLongContextBeta, hints: cureRetry},
	provider.ReasonGrammar:            {reason: provider.ReasonGrammar, hints: cureRetry},
	provider.ReasonCancelled:          {reason: provider.ReasonCancelled},
	provider.ReasonUnknown:            vUnknown,
}

// verdictOf returns the verdict of a reason a source names alone, a retry for a reason icebath does not know
func verdictOf(reason provider.Reason) verdict {
	if v, ok := verdicts[reason]; ok {
		return v
	}
	return verdict{reason: reason, hints: cureRetry}
}

// classing is the data that the classifier reads from one request's refusal
type classing struct {
	// HTTP status of the refusal, the one its body names when the reply had none, and the one the reply itself had
	status int
	given  int
	body   map[string]any
	header http.Header
	err    error
	route  provider.Route
	spec   provider.Spec
	known  *Model
	model  string
	sent   map[string]any
	// The lower case text the refusal is read by, and its error code in lower case
	message string
	code    string
}

func (r Refused) classify(status int, body string, header http.Header, err error, raw string, whole bool) *provider.APIError {
	payload := object(body)
	given := status
	if status == 0 {
		status = bodyStatus(payload)
	}
	said := raw
	if whole && strings.TrimSpace(body) != "" {
		said = fmt.Sprintf("HTTP %d: %s", given, strings.TrimSpace(body))
	}
	c := &classing{status: status, given: given, body: payload, header: header, err: err, route: r.Route, spec: r.Spec, known: r.Known,
		model: r.Model, sent: r.Sent, message: messageOf(strings.ToLower(said), payload, body), code: strings.ToLower(errorCode(payload))}
	v := c.verdict()
	words := extracted(raw, payload)
	own := watched(err)
	message := words
	if !own {
		message = strs.Head(message, messageLimit)
	}
	if timeout, ok := Summary(err, r.Route.Provider); ok && status == 0 && !own {
		message, own = timeout, true
	}
	if (v.reason == provider.ReasonAuth || v.reason == provider.ReasonAuthPermanent) && !r.owns() {
		message += ". The request went to " + shownHost(r.Route)
	}
	if r.Spec.RejectionHint != nil {
		if hint := r.Spec.RejectionHint(status, r.Route.BaseURL, message); len(hint) > 0 {
			message += "\n" + strings.Join(hint, "\n")
		}
	}
	now := time.Now()
	wait := c.reset(now)
	if v.reset > 0 {
		wait = v.reset
	}
	failure := &provider.APIError{Provider: r.Route.Provider, Model: r.Model, StatusCode: status, Message: message, Kind: v.reason.Kind(), Err: err,
		Body: payload, Type: fmt.Sprintf("%T", err), Code: errorCode(payload), Own: own, RetryAfter: wait,
		WindowOpen: provider.UnifiedOf(header, now).Open, Reason: v.reason, Hints: v.hints, Unverified: v.unverified, Upstream: v.upstream,
		Spent: NamesQuota(c.code + " " + words), Window: rejectedWindow(header), Disconnected: v.disconnected, Unexplained: v.unexplained}
	c.shape(failure)
	r.classified(failure)
	return failure
}

// classified hands a failure to the kind's own reading of a refusal, then to the request's, each able to change what the wire does about
// it. A reading that changed the verdict keeps none of the facts the built-in verdict's reason gated, and one that asks a fallback and
// says nothing of a retry gets no retry unless its reason is one the retry loop waits out before any fallback
func (r Refused) classified(failure *provider.APIError) {
	reason, hints := failure.Reason, failure.Hints
	if r.Spec.Classify != nil {
		r.Spec.Classify(failure)
	}
	if r.Classify != nil {
		r.Classify(failure)
	}
	if failure.Reason != reason {
		failure.Kind = failure.Reason.Kind()
	}
	if failure.Reason != reason || failure.Hints != hints || failure.Retry != nil || failure.Compress != nil || failure.Rotate != nil ||
		failure.Fallback != nil {
		failure.QuotaWindow, failure.RouteRejects, failure.Disconnected, failure.Unexplained = false, false, false, false
	}
	if failure.Fallback != nil && *failure.Fallback && failure.Retry == nil && !failure.Reason.Backs() {
		failure.Retry = new(false)
	}
}

// shape stamps the facts of the refusal that its verdict alone does not say: how the network failed, a status-less refusal with an error
// body of its own, a spent quota window, and a route that does not serve the model
func (c *classing) shape(failure *provider.APIError) {
	reason := failure.Reason
	switch {
	case Phase(c.err) != "" || strings.Contains(c.message, "timed out"):
		failure.Transport = "timeout"
	case reason == provider.ReasonTimeout && c.status == 0, c.has(disconnects), c.has(prematureClose), c.has(connectionMessages):
		failure.Transport = "connection"
	}
	if c.given == 0 && c.body != nil {
		inner, wrapped := c.body["error"]
		if !wrapped {
			inner = c.body
		}
		switch e := inner.(type) {
		case string:
			failure.Structured = strings.TrimSpace(e) != ""
		case map[string]any:
			failure.Structured = truthy(e["type"]) || truthy(e["code"]) || truthy(e["message"])
		}
	}
	switch c.status {
	case 0, http.StatusPaymentRequired, http.StatusForbidden, http.StatusNotFound, http.StatusTooManyRequests:
		failure.QuotaWindow = reason != provider.ReasonUpstreamRateLimit && !reason.PolicyRefusal() && c.has(quotaWindow)
	}
	if c.status == 0 || c.status == http.StatusBadRequest {
		failure.RouteRejects = (reason == provider.ReasonFormat || reason == provider.ReasonUnknown) && c.has(routeModelRejection) &&
			!c.has(wallWords)
	}
}

// rejectedWindow returns the plan window that Anthropic's unified headers name as refusing a rejected answer, empty for any other answer
func rejectedWindow(header http.Header) string {
	if strings.ToLower(strings.TrimSpace(header.Get(unifiedStatus))) != "rejected" {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(header.Get(unifiedClaim)))
}

func (c *classing) has(patterns []string) bool {
	return containsAny(c.message, patterns...)
}

// containsAny reports whether the text contains any of the phrases.
func containsAny(text string, phrases ...string) bool {
	for _, phrase := range phrases {
		if strings.Contains(text, phrase) {
			return true
		}
	}
	return false
}

// truthy reports whether a JSON value counts as given: not null, false, zero, nor an empty text, list or object
func truthy(v any) bool {
	switch t := v.(type) {
	case nil:
		return false
	case bool:
		return t
	case float64:
		return t != 0
	case string:
		return t != ""
	case []any:
		return len(t) > 0
	case map[string]any:
		return len(t) > 0
	}
	return true
}

// verdict reads the refusal through the stages in order, the first that decides winning: the special cases a status would misread, the
// status, the error code, the message, and how the connection failed. A cancelled request and a refusal no stage reads end the pipeline
func (c *classing) verdict() verdict {
	if c.err != nil && errors.Is(c.err, context.Canceled) {
		return verdictOf(provider.ReasonCancelled)
	}
	for _, stage := range []func() (verdict, bool){c.special, c.byStatus, c.byCode, c.byMessage, c.byTransport} {
		if v, ok := stage(); ok {
			return v
		}
	}
	return vUnknown
}

func (c *classing) special() (verdict, bool) {
	msg, status := c.message, c.status
	switch {
	case c.code == "data_policy_denied":
		return verdictOf(provider.ReasonDataPolicy), true
	case c.has(contentPolicyBlocked), c.promptBlocked():
		return vContentBlocked, true
	case c.has(promptInjection):
		return vGuardrail, true
	case strings.Contains(msg, "bad-credentials") && (status == http.StatusForbidden || status == 0 || strings.Contains(msg, "unauthenticated")):
		return vAuthRotate, true
	case c.has(accountPolicyBlock):
		return vPolicyBlocked, true
	case status == http.StatusBadRequest && (c.code == "thinking_signature_invalid" || strings.Contains(msg, "thinking_signature_invalid")):
		return vEncrypted, true
	case status == http.StatusBadRequest && strings.Contains(msg, "thinking") && (c.has(thinkingMutation) ||
		strings.Contains(msg, "redacted_thinking") && strings.Contains(msg, "invalid")):
		return verdictOf(provider.ReasonThinkingSignature), true
	case status == http.StatusTooManyRequests && strings.Contains(msg, "extra usage") && strings.Contains(msg, "long context"):
		return verdictOf(provider.ReasonLongContextTier), true
	case status == http.StatusBadRequest && strings.Contains(msg, "long context beta") && strings.Contains(msg, "yet available"):
		return verdictOf(provider.ReasonLongContextBeta), true
	case status == http.StatusBadRequest && c.grammar() && !strings.Contains(msg, noUserQuery):
		return verdictOf(provider.ReasonGrammar), true
	case strings.Contains(msg, "do not have an active") && strings.Contains(msg, "subscription"),
		strings.Contains(msg, "out of available resources") && containsAny(msg, "subscription", "your plan"):
		return vAuthFallback, true
	}
	return verdict{}, false
}

// promptBlocked reports a prompt the provider's safety filter blocked before any reply, which a wire reports as a stream error with the
// code CodePromptBlocked
func (c *classing) promptBlocked() bool {
	stream, ok := errors.AsType[*StreamError](c.err)
	return ok && strings.EqualFold(errorCode(stream.Body), CodePromptBlocked)
}

// A server that couldn't turn the request's schema into a grammar
func (c *classing) grammar() bool {
	msg := c.message
	return strings.Contains(msg, "error parsing grammar") || strings.Contains(msg, "json-schema-to-grammar") ||
		strings.Contains(msg, "unable to generate parser") && strings.Contains(msg, "template") ||
		strings.Contains(msg, "invalid json schema") && strings.Contains(msg, "regex lookaround") && strings.Contains(msg, "not supported")
}

// imageTool reads a refusal of the pictures or parts of a request: parts in a tool result first, then a picture that would not decode,
// then a picture over the provider's limit
func (c *classing) imageTool() (verdict, bool) {
	switch {
	case c.has(multimodalTool):
		return vToolMedia, true
	case c.has(imageCorrupt):
		return vImageCorrupt, true
	case c.has(imageTooLarge):
		return vImageTooLarge, true
	}
	return verdict{}, false
}

// encrypted reports whether the refusal is about a replayed encrypted reasoning item
func (c *classing) encrypted() bool {
	msg := c.message
	return c.code == "invalid_encrypted_content" || strings.Contains(msg, "invalid_encrypted_content") ||
		strings.Contains(msg, "encrypted content for item") && strings.Contains(msg, "could not be verified") ||
		strings.Contains(msg, "could not decrypt the provided encrypted_content") ||
		strings.Contains(msg, "encrypted content could not be decrypted or parsed") ||
		strings.Contains(msg, "encrypted_content") && strings.Contains(msg, "was not issued to this caller") ||
		strings.Contains(msg, "conflicting authenticated continuation identities")
}

// injected reports whether the provider's own server added a parameter to the request and then refused it, which no change to the request
// fixes: a refused prompt_cache_retention that the sent request did not carry
func (c *classing) injected() bool {
	if !strings.Contains(c.message, "prompt_cache_retention") || !c.has(paramRejection) {
		return false
	}
	_, carried := c.sent["prompt_cache_retention"]
	return !carried
}

// wrapped reports an aggregator's wrapper around the refusal of its upstream: the aggregator's key is good, and only the upstream failed
func (c *classing) wrapped() bool {
	inner := errorObject(c.body)
	if strings.ToLower(strings.TrimSpace(Text(inner["message"]))) != "provider returned error" {
		return false
	}
	metadata, ok := inner["metadata"].(map[string]any)
	if !ok {
		return false
	}
	_, raw := metadata["raw"]
	_, named := metadata["provider_name"]
	return raw || named
}

// upstream returns the provider an aggregator's wrapper names as the one that refused, empty when it names none
func (c *classing) upstream() string {
	metadata, _ := errorObject(c.body)["metadata"].(map[string]any)
	return strings.TrimSpace(Text(metadata["provider_name"]))
}

// keyInvalid reports a Google ErrorInfo entry in the error's details that says the key is not valid, where the message may say nothing
// more than Bad Request
func (c *classing) keyInvalid() bool {
	details, _ := errorObject(c.body)["details"].([]any)
	for _, detail := range details {
		if entry, ok := detail.(map[string]any); ok && keyInvalidReasons[Text(entry["reason"])] {
			return true
		}
	}
	return false
}

// connectRefusal reports a refusal that blames the credential in the words of a connection a proxy could not open to its upstream, so the
// credential was never judged
func (c *classing) connectRefusal() bool {
	if c.has(connectRefusal) {
		return true
	}
	found, err := upstreamConnect.MatchString(c.message)
	return err == nil && found
}

// transient reports whether a usage limit says when it lifts, so it is waited out rather than paid: the words of the message, a reset field
// of the body or of its error object, or a header that asks for a wait
func (c *classing) transient() bool {
	if c.has(usageLimitTransient) {
		return true
	}
	for _, payload := range []map[string]any{c.body, errorObject(c.body)} {
		for _, field := range resetFields {
			if v, ok := payload[field]; ok && v != nil && v != "" {
				return true
			}
		}
	}
	for _, name := range []string{"Retry-After", "Retry-After-Ms", rateLimitReset} {
		if c.header.Get(name) != "" {
			return true
		}
	}
	return false
}

// prefixed reports a bare model id that the route's catalog lists only under a vendor prefix, so the provider found no model by the id sent
func (c *classing) prefixed() bool {
	if c.known == nil {
		return false
	}
	return c.known.prefixed(c.model)
}

// usageVerdict reads a usage limit: one that names a reset in its words is a rate limit waited out, any other wants payment
func (c *classing) usageVerdict() verdict {
	if c.has(usageLimit) && c.has(usageLimitTransient) {
		return vRateLimit
	}
	return vBilling
}

// billingVerdict is the billing verdict, marked unverified when its words are also what the provider sends for a refusal of its content
// filter
func (c *classing) billingVerdict() verdict {
	v := vBilling
	v.unverified = c.has(unverifiedBilling)
	return v
}

func (c *classing) byCode() (verdict, bool) {
	code := c.code
	switch {
	case code == "":
		return verdict{}, false
	case code == CodeNotJSON && strings.Contains(c.message, "request validation failed:"):
		return vFormat, true
	case rateLimitCodes[code]:
		return vRateLimitCode, true
	case billingCodes[code]:
		return vBilling, true
	case modelNotFoundCodes[code]:
		return vModelNotFound, true
	case overflowCodes[code], code == "max_tokens_exceeded":
		return vOverflow, true
	case memoryCodes[code]:
		return vOverloaded, true
	case code == "invalid_encrypted_content":
		return vEncrypted, true
	}
	if reason, ok := c.spec.Codes[code]; ok {
		return verdictOf(reason), true
	}
	for name, reason := range c.spec.Codes {
		if strings.EqualFold(name, code) {
			return verdictOf(reason), true
		}
	}
	return verdict{}, false
}

func (c *classing) byMessage() (verdict, bool) {
	switch {
	case c.has(memoryCeiling):
		return vOverloaded, true
	case c.has(payloadTooLarge):
		return vPayload, true
	case c.has(roleAlternation):
		return vRoleAlternation, true
	case c.has(renderError):
		return vFormat, true
	}
	if v, ok := c.imageTool(); ok {
		return v, true
	}
	switch {
	case c.encrypted():
		return vEncrypted, true
	case byteCapped(c.message):
		return vPayload, true
	case c.has(longQuotaWindow):
		if c.transient() {
			return vRateLimit, true
		}
		return vBilling, true
	case accountGated(c.message):
		return vEntitlement, true
	case c.has(usageLimit):
		return c.usageVerdict(), true
	case c.has(overloaded):
		return vOverloaded, true
	case c.has(accountWall):
		return c.billingVerdict(), true
	case c.has(rateLimit):
		return vRateLimit, true
	case c.has(emptyResponse):
		return vServer, true
	case c.has(contextOverflow):
		return vOverflow, true
	case c.has(auth):
		return vAuthRotate, true
	case c.has(policyBlocked):
		return vPolicyBlocked, true
	case c.has(modelNotFound):
		return vModelNotFound, true
	case c.has(timeoutMessages), c.has(connectionMessages):
		return vTimeout, true
	}
	return verdict{}, false
}

func (c *classing) byTransport() (verdict, bool) {
	switch {
	case c.has(certificateFailures), certificate(c.err):
		return vCertificate, true
	case c.has(tlsTransient):
		return vTimeout, true
	// A dropped connection of a large session may be a gateway refusing its size, which the context host reads with the session in view. Go
	// reports a server that hung up before it answered as EOF
	case c.status == 0 && (c.has(disconnects) || unreached(c.err) && errors.Is(c.err, io.EOF)):
		return vDisconnect, true
	case c.status == 0 && c.has(prematureClose):
		return vTimeout, true
	case strings.Contains(c.message, staleGiveup):
		return vStaleGiveup, true
	case unreached(c.err):
		return vTimeout, true
	}
	return verdict{}, false
}

// byteCapped reports a refusal of the request body over a byte cap: an overflow word and no count of tokens, and the body, request size
// or payload named as the subject, or a content length named beside the request or its bytes
func byteCapped(msg string) bool {
	msg = strings.ToLower(msg)
	if !containsAny(msg, "exceed", "too large", "too big") {
		return false
	}
	if counted, err := tokenCount.MatchString(msg); err != nil || counted {
		return false
	}
	if found, err := byteSubject.MatchString(msg); err == nil && found {
		return true
	}
	if !strings.Contains(msg, "content length") && !strings.Contains(msg, "content-length") {
		return false
	}
	words := strings.FieldsFunc(msg, func(r rune) bool { return (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '_' })
	return slices.ContainsFunc(words, func(word string) bool {
		return word == "request" || word == "requestsize" || word == "byte" || word == "bytes"
	})
}

// accountGated reports a refusal of the model for the account: a model named in the 160 characters before one of the first four tails
// that say the account may not use something, and no word of a spent account anywhere
func accountGated(msg string) bool {
	for _, tail := range gatingTail.FindAllStringIndex(msg, 4) {
		window := msg[:tail[0]]
		if found, err := gatedModel.FindStringMatchStartingAt(window, runesBack(window, 160)); err == nil && found != nil {
			return !containsAny(msg, wallWords...)
		}
	}
	return false
}

// runesBack returns the byte offset n characters before the end of the text, 0 when it is shorter
func runesBack(text string, n int) int {
	end := len(text)
	for ; n > 0 && end > 0; n-- {
		_, size := utf8.DecodeLastRuneInString(text[:end])
		end -= size
	}
	return end
}

// oversizedContent reports a refusal of a message's content field, as a validating server words one, whose rejected value carries an
// inline picture over the size a shrink would bring it under, the only cause such a refusal names. A tool's content field is not one
func oversizedContent(body map[string]any) bool {
	details, _ := body["detail"].([]any)
	for _, item := range details {
		detail, ok := item.(map[string]any)
		if !ok || detail["type"] != "string_type" {
			continue
		}
		loc, _ := detail["loc"].([]any)
		if len(loc) < 2 {
			continue
		}
		parts := make([]string, len(loc))
		for i, part := range loc {
			parts[i] = strings.ToLower(locPart(part))
		}
		if !slices.Equal(parts[:2], []string{"body", "messages"}) || !slices.Equal(parts[len(parts)-2:], []string{"content", "str"}) ||
			slices.ContainsFunc(parts, func(part string) bool { return strings.HasPrefix(part, "tool") }) {
			continue
		}
		if largeImage(detail["input"]) {
			return true
		}
	}
	return false
}

// locPart returns one step of a validation error's location as text: a field name, or an index written as a whole number
func locPart(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64)
	case nil:
		return "None"
	}
	return fmt.Sprint(v)
}

// largeImage reports whether rejected content parts carry an inline picture whose data URL is longer than provider.MaxImageBytes
func largeImage(content any) bool {
	parts, _ := content.([]any)
	for _, item := range parts {
		part, ok := item.(map[string]any)
		if !ok {
			continue
		}
		address := part["image_url"]
		if image, ok := address.(map[string]any); ok {
			address = image["url"]
		}
		if text, ok := address.(string); ok && strings.HasPrefix(text, "data:image/") && utf8.RuneCountInString(text) > provider.MaxImageBytes {
			return true
		}
	}
	return false
}

// unreached reports whether err is a connection failure rather than an answer from the provider
func unreached(err error) bool {
	if err == nil {
		return false
	}
	if _, ok := errors.AsType[*url.Error](err); ok {
		return true
	}
	if _, ok := errors.AsType[*TimeoutError](err); ok {
		return true
	}
	if _, ok := errors.AsType[net.Error](err); ok {
		return true
	}
	return errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded)
}

func certificate(err error) bool {
	if err == nil {
		return false
	}
	_, unknown := errors.AsType[x509.UnknownAuthorityError](err)
	_, invalid := errors.AsType[x509.CertificateInvalidError](err)
	_, host := errors.AsType[x509.HostnameError](err)
	return unknown || invalid || host
}

// Headers of Anthropic's plan windows on a refused answer: the status that says one refuses the account, the window that refuses it, and
// when that window resets
const (
	unifiedStatus = "anthropic-ratelimit-unified-status"
	unifiedClaim  = "anthropic-ratelimit-unified-representative-claim"
	unifiedReset  = "anthropic-ratelimit-unified-reset"
)

// Header OpenRouter puts the reset of its limiter in on the refusal of a limit hit
const rateLimitReset = "x-ratelimit-reset"

// Wait until the refused request may go again, from the first source that states a reset ahead: what the refusal itself states (stated),
// then the plan window refusing the account, which for an account-wide window replaces anything stated before it, then the windows the
// headers state, then the account-wide windows when they block, then a wait the message names. 0 when nothing says
func (c *classing) reset(now time.Time) time.Duration {
	wait, found := c.stated(now)
	if plan, whole, ok := planWindow(c.header, now); ok && (!found || whole) {
		wait, found = plan, true
	}
	if !found {
		wait, found = provider.Refill(c.header, now)
	}
	if unified := provider.UnifiedOf(c.header, now); !found && unified.Blocked && unified.Reset > 0 {
		wait, found = unified.Reset, true
	}
	if !found {
		wait, found = credentials.Delay(c.message)
	}
	// A reset stated as at once still lifts the limit then, so it is never read as a wait nothing stated
	if found && wait == 0 {
		return liftsNow
	}
	return wait
}

// Wait a refusal is given whose limit lifts at once: the least wait, as a wait of 0 says nothing stated when the limit lifts
const liftsNow = time.Millisecond

// Wait a refusal states, from the first source that states one, a moment already past counting as none: the body's reset moment
// (resets_at, then reset_at), its relative reset (resets_in_seconds), the X-RateLimit-Reset an aggregator copied into the body, the wait
// the headers ask for (retry-after-ms, then Retry-After), the body's retry_after, then the X-RateLimit-Reset header. Each body field is
// read from the error object first, then from the top of the body
func (c *classing) stated(now time.Time) (time.Duration, bool) {
	payloads := []map[string]any{errorObject(c.body), c.body}
	for _, payload := range payloads {
		for _, field := range []string{"resets_at", "reset_at"} {
			if at, ok := instant(payload[field]); ok && at.After(now) {
				return at.Sub(now), true
			}
		}
	}
	for _, payload := range payloads {
		if wait, ok := retryAfterValue(payload["resets_in_seconds"]); ok {
			return wait, true
		}
	}
	if wait, ok := provider.MetadataReset(c.body, now); ok && wait > 0 {
		return wait, true
	}
	asked := c.header.Clone()
	asked.Del(rateLimitReset)
	if wait, ok := provider.Wait(asked, now); ok {
		return wait, true
	}
	for _, payload := range payloads {
		if wait, ok := retryAfterValue(payload["retry_after"]); ok {
			return wait, true
		}
	}
	if wait, ok := provider.ResetIn(c.header.Get(rateLimitReset), now); ok && wait > 0 {
		return wait, true
	}
	return 0, false
}

// Wait until the plan window that refused the account resets, as Anthropic's unified headers name it, and whether that window holds the
// whole account. false when the headers name no refusing window with a reset ahead
func planWindow(header http.Header, now time.Time) (time.Duration, bool, bool) {
	if strings.ToLower(strings.TrimSpace(header.Get(unifiedStatus))) != "rejected" {
		return 0, false, false
	}
	at, ok := provider.Instant(header.Get(unifiedReset))
	if !ok || !at.After(now) {
		return 0, false, false
	}
	return at.Sub(now), slices.Contains(credentials.AccountWindows, strings.ToLower(strings.TrimSpace(header.Get(unifiedClaim)))), true
}

// Moment a body's reset field names: epoch seconds, epoch milliseconds past 1e12 or an ISO 8601 time as provider.Instant reads them, or an
// HTTP date
func instant(value any) (time.Time, bool) {
	switch v := value.(type) {
	case float64:
		return provider.Instant(strconv.FormatFloat(v, 'f', -1, 64))
	case string:
		if at, ok := provider.Instant(v); ok {
			return at, true
		}
		if at, err := http.ParseTime(strings.TrimSpace(v)); err == nil {
			return at, true
		}
	}
	return time.Time{}, false
}

// retryAfterValue returns the wait in a body's retry_after field: seconds as a number or as text, or a date
func retryAfterValue(v any) (time.Duration, bool) {
	switch n := v.(type) {
	case float64:
		if !(n >= 0) {
			return 0, false
		}
		// A wait longer than a duration holds is the longest one, never a wrapped count
		if n*float64(time.Second) >= math.MaxInt64 {
			return time.Duration(math.MaxInt64), true
		}
		return time.Duration(n * float64(time.Second)), true
	case string:
		return httpx.RetryAfter(n)
	}
	return 0, false
}

// log401 records a 401 read as a proxy that could not reach its upstream, so the credential is neither rotated nor benched
func (c *classing) log401() {
	log.Info().Str("provider", c.route.Provider).Str("address", c.route.Shown()).
		Msg("A 401 in the words of a failed connection is a proxy that could not reach its upstream, so it is read as a timeout and not a refused key")
}
