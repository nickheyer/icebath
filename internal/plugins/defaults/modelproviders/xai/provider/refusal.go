package provider

import (
	"net/http"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/provider"
)

// spendingLimit is the xAI 403 error code when a team reaches its spending limit.
const spendingLimit = "personal-team-blocked:spending-limit"

// refusal classifies xAI spending-limit 403 errors as billing failures so the caller rotates accounts or falls back.
func refusal(failure *provider.APIError) {
	if failure.StatusCode != http.StatusForbidden || !strings.EqualFold(strings.TrimSpace(failure.Code), spendingLimit) {
		return
	}
	failure.Reason = provider.ReasonBilling
	failure.Kind = failure.Reason.Kind()
	failure.Hints = provider.Hints{Rotate: true, Fallback: true}
	failure.Unverified, failure.RouteRejects = false, false
}
