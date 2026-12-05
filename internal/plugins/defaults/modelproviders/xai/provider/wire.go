package provider

import "strings"

// What an xAI sign-in that has no API access is told
const entitlementHint = "xAI refused this Grok account. X Premium+ alone does not give use outside the Grok app, so only a SuperGrok plan " +
	"works here.\nThe plan may also not include this model, or its usage may be used up. See https://grok.com/?_s=usage, or switch providers " +
	"with /model."

// rejectionHint explains why an xAI sign-in was refused when xAI says it has no subscription that covers the request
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
