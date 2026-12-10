package promptcache

import (
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/provider"
)

// MinCacheable is the fewest prompt tokens a provider keeps a cache entry for
const MinCacheable = 1024

const (
	warmAction = "warm"
	stopAction = "stop"
)

// Decision is one keep-alive priced in USD against the cache write it prevents
type Decision struct {
	Warm, Miss, Expected float64
	Available, Within    bool
	Action               string
}

func (d Decision) Reason() string {
	switch {
	case !d.Available:
		return "cache economics unavailable"
	case !d.Within:
		return "refreshes would cost more than the cache write they prevent"
	}
	return "a refresh would cost more than the cache write it prevents"
}

// Evaluate prices a refresh of cached tokens, with uncached tokens past the last marker billed as input, against the rewrite it prevents.
// spent is what the refreshes cost so far and observed what the last one was billed; a price that is not stated counts as zero
func Evaluate(price provider.Price, cached, uncached int64, spent, observed float64, output int64) Decision {
	rates := price
	if price.Above != nil && price.Threshold > 0 && cached+uncached > int64(price.Threshold) {
		rates = *price.Above
	}
	read, write, input, out := perToken(rates.CacheRead), perToken(rates.CacheWrite), perToken(rates.Input), perToken(rates.Output)
	tail := float64(uncached) * input
	hit := float64(cached) * read
	full := float64(cached) * input
	if write > 0 {
		full = float64(cached) * write
	}
	warm := max(hit+tail+float64(output)*out+decimal(price.Request), observed)
	miss := max(0, full-hit)
	available := cached > 0 && (hit > 0 || full > 0) && cached >= MinCacheable
	expected := miss - warm
	within := spent+warm <= miss
	action := stopAction
	if available && within && expected > 0 {
		action = warmAction
	}
	return Decision{Warm: warm, Miss: miss, Expected: expected, Available: available, Within: within, Action: action}
}

// Delay returns how long after a write a keep-alive refreshes an entry that lives ttl, false when ttl leaves no ten second margin
func Delay(ttl time.Duration) (time.Duration, bool) {
	if ttl <= 10*time.Second {
		return 0, false
	}
	return max(time.Second, min(ttl*5/6, ttl-10*time.Second)), true
}

func perToken(rate string) float64 {
	return decimal(rate) / 1_000_000
}

func decimal(text string) float64 {
	value, err := strconv.ParseFloat(strings.TrimSpace(text), 64)
	if err != nil || math.IsNaN(value) || math.IsInf(value, 0) {
		return 0
	}
	return value
}
