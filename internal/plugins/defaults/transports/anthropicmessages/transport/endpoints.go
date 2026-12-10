package transport

import (
	"regexp"
	"strings"
)

var trailingV1 = regexp.MustCompile(`/v1/?$`)

// normalized strips whitespace, trailing slashes, and any trailing /v1 from a base URL.
func normalized(base string) string {
	return trailingV1.ReplaceAllString(strings.TrimRight(strings.TrimSpace(base), "/"), "")
}
