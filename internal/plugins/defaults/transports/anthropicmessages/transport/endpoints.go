package transport

import (
	"regexp"
	"strings"
	"sync"
)

// trailingV1 matches a trailing /v1 path segment of a base address, compiled on first use.
var trailingV1 = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`/v1/?$`) })

// normalized strips whitespace, trailing slashes, and any trailing /v1 from a base URL.
func normalized(base string) string {
	return trailingV1().ReplaceAllString(strings.TrimRight(strings.TrimSpace(base), "/"), "")
}
