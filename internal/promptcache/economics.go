package promptcache

import (
	"math"
	"math/big"
	"strconv"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/provider"
)

// MinCacheable is the minimum prompt token count eligible for caching.
const MinCacheable = 1024

const (
	warmAction = "warm"
	stopAction = "stop"
)

// Decision compares a keep-alive refresh cost in USD against the cache write cost it prevents.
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

// Evaluate compares a refresh (cached tokens at read rate plus uncached tail at input rate) against the prevented write cost.
// spent is cumulative prior refresh spend, observed is the last billed refresh cost, and unstated prices default to zero.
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

// Delay returns the keep-alive interval for ttl, or false if ttl does not leave a 10s margin.
func Delay(ttl time.Duration) (time.Duration, bool) {
	if ttl <= 10*time.Second {
		return 0, false
	}
	return max(time.Second, min(ttl*5/6, ttl-10*time.Second)), true
}

func perToken(rate string) float64 {
	return decimal(rate) / 1_000_000
}

// decimal parses a decimal rate string, including fractions such as "3/1000000", returning 0 for invalid or non-finite values.
func decimal(text string) float64 {
	trimmed := strings.TrimSpace(text)
	value, err := strconv.ParseFloat(trimmed, 64)
	if err != nil {
		r, ok := new(big.Rat).SetString(trimmed)
		if !ok {
			return 0
		}
		value, _ = r.Float64()
	}
	if math.IsNaN(value) || math.IsInf(value, 0) {
		return 0
	}
	return value
}
