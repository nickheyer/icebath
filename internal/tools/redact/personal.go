package redact

import (
	"regexp"
	"strings"
)

// Email and North American phone number patterns redacted by Personal.
var (
	email     = regexp.MustCompile(`\b[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}\b`)
	localDial = regexp.MustCompile(`(?:^|[^\w.+-])((?:\+?1[ .-])?(?:\(\d{3}\)[ .-]?|\d{3}[.-])\d{3}[.-]\d{4})(?:$|[^\w-])`)
)

// Personal masks email addresses and phone numbers in text (e.g., cross-model advice).
func Personal(text string) string {
	text = email.ReplaceAllString(text, "[email]")
	// Run twice because matching a phone number consumes the trailing boundary character needed before an immediately following number.
	for range 2 {
		text = localDial.ReplaceAllStringFunc(text, func(match string) string {
			return strings.Replace(match, localDial.FindStringSubmatch(match)[1], "[phone]", 1)
		})
	}
	return text
}
