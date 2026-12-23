package transport

import (
	"net/http"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/credentials"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// byStatus classifies an error based on its HTTP status code and response text.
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

// overflowing checks whether a 5xx response masks an empty reply, memory limit, or context overflow.
func (c *classing) overflowing() (verdict, bool) {
	switch {
	case c.has(emptyResponse):
		return vServer, true
	case c.says(provider.ReasonOverloaded, memoryCeiling):
		return vOverloaded, true
	case c.says(provider.ReasonContextOverflow, contextOverflow):
		return vOverflow, true
	}
	return verdict{}, false
}

// bad classifies HTTP 400 responses, checking media, reasoning, format, auth, overflow, and quota patterns in precedence order.
func (c *classing) bad() verdict {
	msg, code := c.message, c.code
	if oversizedContent(c.body) {
		return vImageTooLarge
	}
	if v, ok := c.imageTool(); ok {
		return v
	}
	switch {
	case c.says(provider.ReasonEntitlement, nil):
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
	case (c.says(provider.ReasonAuth, nil) || c.keyInvalid()) && !c.wrapped():
		return vAuthRotate
	case c.has(validation400), validationCodes()[code]:
		return vFormat
	case c.coded(provider.ReasonContextOverflow, overflowCodes()):
		return vOverflow
	case c.has(invalidBody), code == "invalid_request_body":
		log.Warn().Str("provider", c.route.Provider).Str("error", strs.Head(msg, 200)).
			Msg("HTTP 400 rejected the message array itself, indicating invalid request format rather than context overflow " +
				"(likely an empty assistant message)")
		return vFormat
	case c.coded(provider.ReasonOverloaded, nil):
		return vOverloaded
	case accountGated(msg):
		return vEntitlement
	}
	if v, ok := c.overflowing(); ok {
		return v
	}
	switch {
	case c.says(provider.ReasonModelNotFound, modelNotFound):
		return vModelNotFound
	case c.says(provider.ReasonRateLimit, rateLimit()):
		return vRateLimit
	case c.walled(c.message, billing):
		return c.billingVerdict()
	}
	return vBare400
}

// unauthorized classifies HTTP 401 as an authentication failure unless the response indicates an upstream proxy connection failure.
func (c *classing) unauthorized() verdict {
	if c.connectRefusal() {
		c.log401()
		return vTimeout
	}
	return vAuthRotate
}

// forbidden classifies HTTP 403 responses across permissions, region blocks, billing walls,
// workspace reasoning policies, and rate/transient limits.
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
	case c.walled(c.message, wall403404()):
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
	case transient403Codes()[c.code]:
		return vOverloaded
	case explicitCode(c.body) == "server_error" && c.has(serverErrorWrapper):
		return vOverloaded
	}
	return vAuthFallback
}

// permissionRefusal reports whether a 403 error type indicates access denial without billing exhaustion.
func (c *classing) permissionRefusal() bool {
	inner := errorPayload(c.body)
	if !permissionTypes()[strings.ToLower(strings.TrimSpace(Text(inner["type"])))] {
		return false
	}
	return !c.walled(strings.ToLower(Text(inner["message"])), wall403404())
}

// region reports whether the error indicates a geographic or country restriction.
func (c *classing) region() bool {
	return c.coded(provider.ReasonRegionBlocked, nil) || c.says(provider.ReasonRegionBlocked, regionBlocked)
}

// workspaceReasoning reports whether the workspace policy rejects the requested reasoning effort.
func (c *classing) workspaceReasoning() bool {
	return WorkspaceReasoningRefusal(c.code) || WorkspaceReasoningRefusal(c.message)
}

// errorPayload extracts the nested error object, or falls back to body itself.
func errorPayload(body map[string]any) map[string]any {
	if inner, ok := body["error"].(map[string]any); ok && len(inner) > 0 {
		return inner
	}
	if body == nil {
		return map[string]any{}
	}
	return body
}

// explicitCode returns the lowercase error.code field without falling back to error.type.
func explicitCode(body map[string]any) string {
	return strings.ToLower(strings.TrimSpace(Text(errorPayload(body)["code"])))
}

// missing classifies HTTP 404 responses across billing walls, policy blocks, and unknown models.
func (c *classing) missing() verdict {
	switch {
	case c.coded(provider.ReasonBilling, billingCodes()), c.walled(c.message, wall403404()):
		return vBilling
	case c.says(provider.ReasonModelNotFound, modelNotFound), c.prefixed():
		return vModelNotFound
	}
	return vUnknown
}

// unprocessable classifies HTTP 422 validation errors for oversized images, context overflow, or format issues.
func (c *classing) unprocessable() verdict {
	if oversizedContent(c.body) {
		return vImageTooLarge
	}
	if c.says(provider.ReasonContextOverflow, nil) {
		return vOverflow
	}
	if v, ok := c.imageTool(); ok {
		return v
	}
	return vFormat
}

// limited classifies HTTP 429 responses across billing limits, server overloads, upstream rate limits, and quota exhaustion.
func (c *classing) limited() verdict {
	switch {
	case c.coded(provider.ReasonBilling, billingCodes()):
		return vBilling
	case !c.rateLimited() && c.says(provider.ReasonOverloaded, overloaded):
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
	wall := c.code == "usage_limit_reached" || strings.Contains(c.message, "usage_limit_reached") || c.has(usageLimit) ||
		c.walled(c.message, accountWall())
	if wall && !c.says(provider.ReasonRateLimit, rateLimit()) && !transient {
		return vBilling
	}
	return vRateLimit
}

// server classifies HTTP 500/502 responses for misreported validation errors, overflows, or generic server errors.
func (c *classing) server() verdict {
	if (c.has(requestValidation) || validation5xxCodes()[c.code]) && !c.injected() {
		return vFormat
	}
	if v, ok := c.overflowing(); ok {
		return v
	}
	return vServer
}
