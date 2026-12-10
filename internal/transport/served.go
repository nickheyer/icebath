package transport

import (
	"net/http"
	"strings"
)

// ServedHeaders lists response headers where routing proxies report the serving deployment model ID.
var ServedHeaders = []string{"x-litellm-model-id", "x-litellm-model-api-base"}

// Served returns the actual serving model from extra or ServedHeaders on 2xx responses, falling back to body.
func Served(header http.Header, status int, body string, extra []string) string {
	if status < 200 || status >= 300 {
		return body
	}
	for _, names := range [][]string{extra, ServedHeaders} {
		for _, name := range names {
			if value := strings.TrimSpace(servedHeader(header, name)); value != "" {
				return value
			}
		}
	}
	return body
}

// servedHeader looks up name in header, falling back to a case-insensitive scan for non-canonical maps.
func servedHeader(header http.Header, name string) string {
	if value := header.Get(name); value != "" {
		return value
	}
	for key, values := range header {
		if strings.EqualFold(key, name) && len(values) > 0 && values[0] != "" {
			return values[0]
		}
	}
	return ""
}
