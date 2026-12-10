package provider

import (
	"net/http"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/provider"
)

// Code of the 403 xAI answers once the team behind the credential reached its spending limit
const spendingLimit = "personal-team-blocked:spending-limit"

// refusal reads xAI's spending limit 403 as spent credit, never a refused sign-in: the request is not sent again, the account is moved past
// and the session falls back. Another kind's billing code on a 403 keeps the classifier's reading
func refusal(failure *provider.APIError) {
	if failure.StatusCode != http.StatusForbidden || !strings.EqualFold(strings.TrimSpace(failure.Code), spendingLimit) {
		return
	}
	failure.Reason = provider.ReasonBilling
	failure.Kind = failure.Reason.Kind()
	failure.Hints = provider.Hints{Rotate: true, Fallback: true}
	failure.Unverified, failure.RouteRejects = false, false
}
