package redact

import (
	"regexp"
	"strings"
)

// Email addresses, and phone numbers written as North American ones, which personal text masks
var (
	email     = regexp.MustCompile(`\b[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}\b`)
	localDial = regexp.MustCompile(`(?:^|[^\w.+-])((?:\+?1[ .-])?(?:\(\d{3}\)[ .-]?|\d{3}[.-])\d{3}[.-]\d{4})(?:$|[^\w-])`)
)

// Text with the email addresses and phone numbers in it masked, such as advice of other models a person or a model reads
func Personal(text string) string {
	text = email.ReplaceAllString(text, "[email]")
	// A number's match takes the mark after it, which a number right after needs before it, so the second pass masks the numbers the first
	// passed over
	for range 2 {
		text = localDial.ReplaceAllStringFunc(text, func(match string) string {
			return strings.Replace(match, localDial.FindStringSubmatch(match)[1], "[phone]", 1)
		})
	}
	return text
}
