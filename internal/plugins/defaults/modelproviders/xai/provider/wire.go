package provider

import "strings"

// entitlementHint explains why an xAI OAuth account without API access was rejected.
const entitlementHint = "xAI rejected this Grok account. X Premium+ does not include API access; a SuperGrok plan is required.\n" +
	"Your plan may also exclude this model or have exhausted its quota. Check https://grok.com/?_s=usage, or switch providers with /model."

// rejectionHint returns entitlementHint when xAI rejects an OAuth request due to missing subscription access.
func rejectionHint(status int, _, message string) []string {
	lower := strings.ToLower(message)
	if status != 0 && status != 401 && status != 403 || strings.Contains(lower, "x premium+ does not include") ||
		strings.Contains(lower, "[wke=unauthenticated:") || strings.Contains(lower, "oauth2 access token could not be validated") {
		return nil
	}
	if strings.Contains(lower, "do not have an active grok subscription") ||
		strings.Contains(lower, "out of available resources") && strings.Contains(lower, "grok") ||
		strings.Contains(lower, "does not have permission") && strings.Contains(lower, "grok") {
		return []string{entitlementHint}
	}
	return nil
}
