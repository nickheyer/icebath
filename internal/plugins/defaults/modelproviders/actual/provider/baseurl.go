package provider

import (
	"strings"

	actualconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/actual/config"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// NormalizeBaseURL returns the base URL for an Actual account: the default URL when the setting is empty, and otherwise the given URL,
// with /v1 added when the URL has no path and points at the Actual API host or at this machine.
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

// Loopback reports whether the base URL points at a server on this machine
func Loopback(baseURL string) bool {
	switch httpx.BaseHost(baseURL) {
	case "localhost", "127.0.0.1", "::1", "0.0.0.0":
		return true
	}
	return false
}
