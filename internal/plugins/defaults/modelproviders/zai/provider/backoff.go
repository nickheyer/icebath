package provider

import (
	"math/rand/v2"
	"net/http"
	"slices"
	"strings"
	"time"

	zaiconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/zai/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

// overloadShort is the number of initial Z.AI overload retries using the caller's backoff, followed by overloadLong waits.
const overloadShort = 3

var overloadLong = []time.Duration{30 * time.Second, 60 * time.Second, 90 * time.Second, 120 * time.Second}

// overloadCode is the Z.AI error code returned when a model is overloaded.
const overloadCode = "1305"

// backoff retries Z.AI 429 overload errors (code 1305) using the caller's wait for the first overloadShort attempts, then 30s-120s
// with up to 20% jitter.
func backoff(route provider.Route, _ provider.Facts, failure *provider.APIError, attempt int, wait time.Duration) (provider.Retry, bool) {
	if !overloaded(route, failure) {
		return provider.Retry{}, false
	}
	retries := overloadShort + len(overloadLong) + 1
	if attempt <= overloadShort {
		return provider.Retry{Wait: wait, Retries: retries, Reason: "Z.AI is overloaded.", Policy: "zai_overload_short"}, true
	}
	base := overloadLong[min(attempt-overloadShort-1, len(overloadLong)-1)]
	return provider.Retry{Wait: base + time.Duration(rand.Float64()*0.2*float64(base)), Retries: retries,
		Reason: "Z.AI is still overloaded; increasing retry delay.", Policy: "zai_overload_long"}, true
}

// overloaded reports whether failure is a temporary overload on an official Z.AI endpoint.
func overloaded(route provider.Route, failure *provider.APIError) bool {
	if failure == nil || failure.StatusCode != http.StatusTooManyRequests || !official(route.BaseURL) {
		return false
	}
	text := strings.ToLower(failure.Message)
	return failure.Code == overloadCode || strings.Contains(text, overloadCode) || strings.Contains(text, "temporarily overloaded")
}

// official reports whether base matches an official Z.AI endpoint host rather than a proxy.
func official(base string) bool {
	host := httpx.BaseHost(base)
	return host != "" && slices.ContainsFunc(zaiconfig.Endpoints, func(endpoint zaiconfig.Endpoint) bool {
		return httpx.BaseHost(endpoint.Base) == host
	})
}
