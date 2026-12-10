package transport

import (
	"net/http"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// byStatus reads the refusal by its HTTP status, refined by its words. Another 4xx is a refusal of the request's shape and another 5xx an
// internal error; a refusal with no status, or one of another status, goes on to the error code
func (c *classing) byStatus() (verdict, bool) {
	switch status := c.status; {
	case status == 0:
		return verdict{}, false
	case status == http.StatusBadRequest:
		return c.bad(), true
	case status == http.StatusUnauthorized:
		return c.unauthorized(), true
	case status == http.StatusPaymentRequired:
		return c.usageVerdict(), true
	case status == http.StatusForbidden:
		return c.forbidden(), true
	case status == http.StatusNotFound:
		return c.missing(), true
	case status == http.StatusRequestTimeout:
		return vTimeout, true
	case status == http.StatusRequestEntityTooLarge:
		return vPayload, true
	case status == http.StatusUnprocessableEntity:
		return c.unprocessable(), true
	case status == http.StatusTooManyRequests:
		return c.limited(), true
	case status == http.StatusInternalServerError || status == http.StatusBadGateway:
		return c.server(), true
	case status == http.StatusServiceUnavailable || status == 529:
		if v, ok := c.overflowing(); ok {
			return v, true
		}
		return vOverloaded, true
	case status >= 400 && status < 500:
		return vFormat, true
	case status >= 500 && status < 600:
		return vServer, true
	}
	return verdict{}, false
}

// overflowing reads a server error that is something else underneath: an empty reply, a full memory, or a context overflow
func (c *classing) overflowing() (verdict, bool) {
	switch {
	case c.has(emptyResponse):
		return vServer, true
	case c.has(memoryCeiling):
		return vOverloaded, true
	case c.has(contextOverflow):
		return vOverflow, true
	}
	return verdict{}, false
}

// bad reads a 400: pictures and tool parts, then the refusals of the request's shape each in the order that keeps one from being read as
// another, then a bad key, an overflow, and the words other statuses carry. Anything else is a refusal of the request's shape
func (c *classing) bad() verdict {
	msg, code := c.message, c.code
	if oversizedContent(c.body) {
		return vImageTooLarge
	}
	if v, ok := c.imageTool(); ok {
		return v
	}
	switch {
	case strings.Contains(msg, entitlementMarker):
		return vEntitlement
	case c.encrypted():
		return vEncrypted
	case WorkspaceReasoningRefusal(code) || WorkspaceReasoningRefusal(msg):
		return vReasoningConfig
	case strings.Contains(msg, "reasoning is mandatory") || ReasoningFieldRefusal(msg) || ReasoningLevelRefusal(msg):
		return vReasoningMandatory
	case c.injected():
		return vServer
	case c.has(malformedArgs):
		return vMalformedArgs
	case c.has(roleAlternation):
		return vRoleAlternation
	case byteCapped(msg):
		return vPayload
	case (c.has(auth400) || c.keyInvalid()) && !c.wrapped():
		return vAuthRotate
	case c.has(validation400), validationCodes[code]:
		return vFormat
	case overflowCodes[code]:
		return vOverflow
	case c.has(invalidBody), code == "invalid_request_body":
		log.Warn().Str("provider", c.route.Provider).Str("error", strs.Head(msg, 200)).
			Msg("A 400 refused the message array itself, so it is read as a refusal of the request's shape and not as a context overflow. " +
				"The session likely holds an assistant message with no content")
		return vFormat
	case memoryCodes[code]:
		return vOverloaded
	case accountGated(msg):
		return vEntitlement
	}
	if v, ok := c.overflowing(); ok {
		return v
	}
	switch {
	case c.has(policyBlocked):
		return vPolicyBlocked
	case c.has(modelNotFound):
		return vModelNotFound
	case c.has(rateLimit):
		return vRateLimit
	case c.has(billing):
		return c.billingVerdict()
	}
	return vBare400
}

// unauthorized reads a 401: a refused key, unless its words are those of a proxy that could not reach its upstream, which another try
// answers and no other credential would
func (c *classing) unauthorized() verdict {
	if c.connectRefusal() {
		c.log401()
		return vTimeout
	}
	return vAuthRotate
}

// forbidden reads a 403. A body typed as a permission refusal whose own words name no money refuses access: its region or workspace when
// it names one, otherwise the provider's policy. Then a spent account, a region, a firewall in front of the provider, the workspace's
// reasoning policy, a throttle whose words name when it lifts, and an upstream that is down for a while. Anything else is a refused key that
// another credential does not cure
func (c *classing) forbidden() verdict {
	if c.permissionRefusal() {
		if c.region() {
			return vRegionBlocked
		}
		if c.workspaceReasoning() {
			return vReasoningConfig
		}
		return vPolicyBlocked
	}
	switch {
	case c.has(wall403404):
		return vBilling
	case c.region():
		return vRegionBlocked
	case c.has(upstreamBlocked):
		return vUpstreamBlocked
	case c.workspaceReasoning():
		return vReasoningConfig
	}
	if wait, ok := credentials.Delay(c.message); ok && wait > 0 {
		v := vRateLimit
		v.reset = wait
		return v
	}
	switch {
	case transient403Codes[c.code]:
		return vOverloaded
	case explicitCode(c.body) == "server_error" && c.has(serverErrorWrapper):
		return vOverloaded
	}
	return vAuthFallback
}

// permissionRefusal reports a body whose error type names a refusal of access and whose message names no spent account: a relay may put a
// billing code on its every 403, which says nothing of a balance
func (c *classing) permissionRefusal() bool {
	inner := errorPayload(c.body)
	if !permissionTypes[strings.ToLower(strings.TrimSpace(Text(inner["type"])))] {
		return false
	}
	return !containsAny(strings.ToLower(Text(inner["message"])), wall403404...)
}

// region reports a refusal of the user's country or region
func (c *classing) region() bool {
	return regionCodes[c.code] || c.has(regionBlocked)
}

// workspaceReasoning reports a refusal of the reasoning effort by the account's workspace
func (c *classing) workspaceReasoning() bool {
	return WorkspaceReasoningRefusal(c.code) || WorkspaceReasoningRefusal(c.message)
}

// errorPayload returns the error object of a body, or the body itself when it is the error object
func errorPayload(body map[string]any) map[string]any {
	if inner, ok := body["error"].(map[string]any); ok && len(inner) > 0 {
		return inner
	}
	if body == nil {
		return map[string]any{}
	}
	return body
}

// explicitCode returns the code field of a body's error object as written, in lower case, without falling back to its type
func explicitCode(body map[string]any) string {
	return strings.ToLower(strings.TrimSpace(Text(errorPayload(body)["code"])))
}

// missing reads a 404: a spent account, a policy that excludes every route to the model, a model the provider does not have, or a bare
// model id the route's catalog knows only under a vendor prefix. Anything else is a wrong address or a passing failure, read as unknown so
// the provider's own words reach the user
func (c *classing) missing() verdict {
	switch {
	case billingCodes[c.code], c.has(wall403404):
		return vBilling
	case c.has(policyBlocked):
		return vPolicyBlocked
	case c.has(modelNotFound), c.prefixed():
		return vModelNotFound
	}
	return vUnknown
}

// unprocessable reads a 422, where validating servers report what others report as 400: an oversized picture in a message's content, a
// context overflow, pictures and tool parts. Anything else is a refusal of the request's shape
func (c *classing) unprocessable() verdict {
	if oversizedContent(c.body) {
		return vImageTooLarge
	}
	if c.has(tgiOverflow) {
		return vOverflow
	}
	if v, ok := c.imageTool(); ok {
		return v
	}
	return vFormat
}

// limited reads a 429: a billing code, an overloaded server, an aggregator's upstream that limited the model while the key stays good, a
// spent daily or weekly window that names no reset, a wall of the account that is neither a rate limit phrase nor names a reset. Anything
// else is a rate limit
func (c *classing) limited() verdict {
	switch {
	case billingCodes[c.code]:
		return vBilling
	case c.has(overloaded):
		return vOverloaded
	case c.wrapped():
		v := verdictOf(provider.ReasonUpstreamRateLimit)
		v.upstream = c.upstream()
		return v
	}
	transient := c.transient()
	if !transient && c.has(longQuotaWindow) {
		return vBilling
	}
	wall := c.code == "usage_limit_reached" || strings.Contains(c.message, "usage_limit_reached") || c.has(usageLimit) || c.has(accountWall)
	if wall && !c.has(rateLimit) && !transient {
		return vBilling
	}
	return vRateLimit
}

// server reads a 500 or 502: a refusal of the request's shape that some gateways send as a server error, unless the provider's own server
// added the refused field, then what an empty reply, a full memory or an overflow look like underneath
func (c *classing) server() verdict {
	if (c.has(requestValidation) || validation5xxCodes[c.code]) && !c.injected() {
		return vFormat
	}
	if v, ok := c.overflowing(); ok {
		return v
	}
	return vServer
}
