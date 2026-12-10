package transport

import (
	"net/http"
	"strings"
)

// Response headers in which a routing proxy names the deployment that served a request, when the body names only the alias asked for
var ServedHeaders = []string{"x-litellm-model-id", "x-litellm-model-api-base"}

// Served returns the model that served a request: on a 2xx answer, the first value given, trimmed, of the extra headers a provider kind
// names and then of ServedHeaders, otherwise the model the body names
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

// servedHeader returns the first value of a header, its name matched in any case where the header was not filled in its canonical form.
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
