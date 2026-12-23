package provider

import (
	"strings"

	actualconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/actual/config"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

// NormalizeBaseURL returns the configured base URL or DefaultBaseURL, appending /v1 for pathless Actual or loopback URLs.
func NormalizeBaseURL(baseURL string) string {
	trimmed := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if trimmed == "" {
		return actualconfig.DefaultBaseURL
	}
	if httpx.BasePath(trimmed) == "" && (httpx.BaseHost(trimmed) == "api.actual.inc" || Loopback(trimmed)) {
		return trimmed + "/v1"
	}
	return trimmed
}

// Loopback reports whether baseURL targets a loopback or local address.
func Loopback(baseURL string) bool {
	switch httpx.BaseHost(baseURL) {
	case "localhost", "127.0.0.1", "::1", "0.0.0.0":
		return true
	}
	return false
}
