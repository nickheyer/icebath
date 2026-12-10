package transport

import (
	"regexp"
	"strings"
)

var trailingV1 = regexp.MustCompile(`/v1/?$`)

// normalized returns the base URL without surrounding space, a trailing slash or a trailing /v1
func normalized(base string) string {
	return trailingV1.ReplaceAllString(strings.TrimRight(strings.TrimSpace(base), "/"), "")
}
