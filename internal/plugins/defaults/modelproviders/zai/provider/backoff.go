package provider

import (
	"math/rand/v2"
	"net/http"
	"slices"
	"strings"
	"time"

	zaiconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/zai/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// overloadShort counts the Z.AI overload retries that keep the caller's own wait, and overloadLong lists the long schedule waits after
// those retries
const overloadShort = 3

var overloadLong = []time.Duration{30 * time.Second, 60 * time.Second, 90 * time.Second, 120 * time.Second}

// overloadCode is the error code in a Z.AI refusal for an overloaded model
const overloadCode = "1305"

// Retry n of Z.AI's 429 overload (code 1305), which lifts within minutes: the caller's own wait for the first three, then 30, 60, 90 and
// 120 seconds with a fifth of each again at random, the request retried until the whole schedule ran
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
		Reason: "Z.AI is still overloaded, so each wait grows while it passes.", Policy: "zai_overload_long"}, true
}

// overloaded reports whether the refusal is a temporary overload on one of Z.AI's own endpoints, in any region or plan.
func overloaded(route provider.Route, failure *provider.APIError) bool {
	if failure == nil || failure.StatusCode != http.StatusTooManyRequests || !official(route.BaseURL) {
		return false
	}
	text := strings.ToLower(failure.Message)
	return failure.Code == overloadCode || strings.Contains(text, overloadCode) || strings.Contains(text, "temporarily overloaded")
}

// Whether the address is on the host of one of Z.AI's endpoints, rather than a proxy in front of them
func official(base string) bool {
	host := httpx.BaseHost(base)
	return host != "" && slices.ContainsFunc(zaiconfig.Endpoints, func(endpoint zaiconfig.Endpoint) bool {
		return httpx.BaseHost(endpoint.Base) == host
	})
}
