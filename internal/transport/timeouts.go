package transport

import (
	"context"
	"encoding/json"
	"math"
	"time"

	"github.com/spf13/cast"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/models"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
	transportconfig "github.com/lotekrelay/icebath/v2/internal/transport/config"
)

// Forever represents an unbounded timeout duration.
const Forever = time.Duration(math.MaxInt64)

// Limits contains request, provider, model, token, and deadline inputs used to compute request timeouts.
type Limits struct {
	// Global and provider-scoped configuration views.
	Config   *config.Config
	Settings config.View
	Model    string
	// True when the provider runs locally or on the LAN.
	Local bool
	// Estimated request context token count.
	Tokens int
	// Optional hard deadline for the enclosing run.
	Deadline time.Time
	// Observed model latency floors for first-event and inter-event idle waits (zero fields use defaults).
	Floor models.Floor
}

// Timeouts specifies the resolved timeout bounds for a single model request.
type Timeouts struct {
	// Total request timeout and whether it came from an explicit provider/model setting.
	Request    time.Duration
	Configured bool
	Connect    time.Duration
	// Maximum socket read silence during streaming.
	Read time.Duration
	// Maximum idle silence between stream events before dropping and retrying, or Forever.
	Stale time.Duration
	// Maximum wait for the first stream event when observed pace exceeds Stale (0 uses Stale).
	First time.Duration
	// Maximum total stream duration (0 means unlimited).
	Lifetime time.Duration
	// Where the active stale timeout is set, in words for a person (empty uses the Connections default).
	Setting string
}

// Seconds converts float seconds to a time.Duration, returning Forever on NaN, +Inf, or overflow.
func Seconds(f float64) time.Duration {
	if math.IsNaN(f) || math.IsInf(f, 1) || f*float64(time.Second) >= math.MaxInt64 {
		return Forever
	}
	return time.Duration(f * float64(time.Second))
}

// silence converts a configured duration to Forever when <= 0.
func silence(length time.Duration) time.Duration {
	if length <= 0 {
		return Forever
	}
	return length
}

// Default stream idle and read timeouts when settings are unset.
const (
	streamStale = 3 * time.Minute
	streamRead  = 2 * time.Minute
)

// provider resolves an explicit per-model or per-provider timeout override, returning false if neither is set.
func (l Limits) provider(modelKey, providerKey string) (time.Duration, bool) {
	if length, ok := l.model(modelKey); ok {
		return length, true
	}
	// Only accept explicit provider-level settings, not inherited defaults.
	if own, _ := config.Length(l.Settings.Raw(providerKey), time.Second); own > 0 {
		return l.Settings.GetDuration(providerKey), true
	}
	return 0, false
}

// model returns the per-model timeout override for key in seconds, or false if unset.
func (l Limits) model(key string) (time.Duration, bool) {
	if l.Model == "" {
		return 0, false
	}
	if row, ok := l.Settings.Get(providerconfig.ModelTimeouts).(map[string]any); ok {
		if model, ok := row[l.Model].(map[string]any); ok {
			if seconds := cast.ToFloat64(model[key]); seconds > 0 {
				return Seconds(seconds), true
			}
		}
	}
	return 0, false
}

// staleSetting returns a user-facing description of where the active provider/model stale timeout is configured.
func (l Limits) staleSetting() string {
	if _, ok := l.model(providerconfig.ModelStaleTimeout); ok {
		return "the model's idle timeout with /providers timeouts"
	}
	if _, ok := l.provider(providerconfig.ModelStaleTimeout, providerconfig.StaleTimeout); ok {
		return l.Settings.Key(providerconfig.StaleTimeout) + " in /settings"
	}
	return ""
}

// request returns the overall request timeout and whether it was explicitly configured on the provider or model.
func (l Limits) request() (time.Duration, bool) {
	if length, ok := l.provider(providerconfig.ModelRequestTimeout, providerconfig.RequestTimeout); ok {
		return length, true
	}
	// Fall back to the global transport API timeout when no provider entry exists.
	if !l.Settings.Exists() {
		return l.Config.GetDuration(transportconfig.APITimeout), false
	}
	return l.Settings.GetDuration(providerconfig.RequestTimeout), false
}

// stale returns the stream idle timeout raised to the observed inter-event latency floor.
func (l Limits) stale(ctx context.Context) time.Duration {
	return l.raised(ctx, l.Floor.Silence)
}

// first returns the first-event timeout raised to the observed first-event latency floor.
func (l Limits) first(ctx context.Context) time.Duration {
	return l.raised(ctx, l.Floor.FirstEvent)
}

// raised computes the effective stale timeout, applying provider overrides, local defaults, token scaling, floor, and run budget.
func (l Limits) raised(ctx context.Context, floor time.Duration) time.Duration {
	if length, ok := l.provider(providerconfig.ModelStaleTimeout, providerconfig.StaleTimeout); ok {
		return length
	}
	set := l.Config.Present(transportconfig.StreamStaleTimeout)
	if !set && l.Local {
		return max(silence(l.Config.GetDuration(transportconfig.LocalStaleTimeout)), floor)
	}
	timeout := streamStale
	if set {
		timeout = silence(l.Config.GetDuration(transportconfig.StreamStaleTimeout))
	}
	if timeout == Forever {
		return Forever
	}
	timeout = max(scaled(timeout, l.Tokens), floor)
	if set {
		return timeout
	}
	return l.budgeted(ctx, timeout)
}

// scaled raises implicit stale patience for large context prompts.
func scaled(timeout time.Duration, tokens int) time.Duration {
	switch {
	case tokens > 100_000 && timeout < 300*time.Second:
		return 300 * time.Second
	case tokens > 50_000 && timeout < 240*time.Second:
		return 240 * time.Second
	}
	return timeout
}

// budgeted caps implicit stale timeouts at half the remaining run/context deadline, with a 1-minute floor.
func (l Limits) budgeted(ctx context.Context, timeout time.Duration) time.Duration {
	end := l.Deadline
	if deadline, ok := ctx.Deadline(); ok && (end.IsZero() || deadline.Before(end)) {
		end = deadline
	}
	if end.IsZero() {
		return timeout
	}
	return min(timeout, max(time.Minute, time.Until(end)/2))
}

// Stream computes all timeout bounds for a streaming request.
func (l Limits) Stream(ctx context.Context) Timeouts {
	request, configured := l.request()
	stale := l.stale(ctx)
	t := Timeouts{Request: request, Configured: configured, Stale: stale, First: l.first(ctx), Lifetime: lifetime(l.Config.GetDuration(transportconfig.StreamMaxLifetime), stale),
		Setting: l.staleSetting()}
	if t.Setting == "" && l.Local && !l.Config.Present(transportconfig.StreamStaleTimeout) {
		t.Setting = transportconfig.LocalStaleTimeout + " in /settings"
	}
	if configured {
		t.Read, t.Connect = request, min(request, time.Minute)
		return t
	}
	t.Connect = 30 * time.Second
	if l.Config.Present(transportconfig.StreamReadTimeout) {
		t.Read = silence(l.Config.GetDuration(transportconfig.StreamReadTimeout))
		return t
	}
	switch {
	case l.Local:
		t.Read = request
	case stale != Forever && stale > streamRead:
		t.Read = stale
	default:
		t.Read = streamRead
	}
	return t
}

// lifetime computes the maximum stream duration (0 when disabled), clamped to at least stale when finite.
func lifetime(length, stale time.Duration) time.Duration {
	if length <= 0 || length == Forever {
		return 0
	}
	if stale != Forever && stale > length {
		return stale
	}
	return length
}

// Minimum idle timeout for high reasoning effort requests.
const highEffortFloor = 300 * time.Second

// EffortFloor returns the minimum stale patience for high or higher reasoning effort, or 0 otherwise.
func EffortFloor(effort string) time.Duration {
	if effort != "" && provider.Rung(effort) >= provider.Rung("high") {
		return highEffortFloor
	}
	return 0
}

// Call computes the stale timeout for a non-streaming request, scaling implicit defaults by token count,
// reasoning effort, observed latency floor, and decode hops, capped by the run budget.
func (l Limits) Call(ctx context.Context, effort string, hops int) time.Duration {
	base, implicit := 90*time.Second, true
	// Unset CallStaleTimeout falls back to model/request heuristics (0 disables the limit).
	given := l.Config.Present(transportconfig.CallStaleTimeout)
	if length, ok := l.provider(providerconfig.ModelStaleTimeout, providerconfig.StaleTimeout); ok {
		base, implicit = length, false
	} else if given {
		base, implicit = silence(l.Config.GetDuration(transportconfig.CallStaleTimeout)), false
	}
	// Preserve explicit user-configured timeouts without scaling or budget clamping.
	if !implicit {
		return base
	}
	if l.Local {
		return Forever
	}
	timeout := base
	switch {
	case l.Tokens > 100_000:
		timeout = max(base, 240*time.Second)
	case l.Tokens > 50_000:
		timeout = max(base, 150*time.Second)
	}
	timeout = max(timeout, EffortFloor(effort), l.Floor.FirstEvent)
	if hops > 1 {
		if timeout > Forever/time.Duration(hops) {
			timeout = Forever
		} else {
			timeout *= time.Duration(hops)
		}
	}
	return l.budgeted(ctx, timeout)
}

// OutputHopTokens is the minimum output tokens per hop assumed when estimating multi-hop non-streaming decode waits.
const OutputHopTokens = 32_768

// OutputHops returns the ceiling on multi-hop decode iterations for max_output_tokens in extra, or 1 if unset.
func OutputHops(extra map[string]any) int {
	budget := wholeTokens(extra["max_output_tokens"])
	if budget == 0 {
		return 1
	}
	hops := budget / OutputHopTokens
	if budget%OutputHopTokens != 0 {
		hops++
	}
	return int(min(hops, math.MaxInt))
}

// wholeTokens extracts a non-negative integer token count from decoded JSON numbers, or returns 0.
func wholeTokens(v any) uint64 {
	switch n := v.(type) {
	case int:
		return uint64(max(n, 0))
	case int8:
		return uint64(max(n, 0))
	case int16:
		return uint64(max(n, 0))
	case int32:
		return uint64(max(n, 0))
	case int64:
		return uint64(max(n, 0))
	case uint:
		return uint64(n)
	case uint8:
		return uint64(n)
	case uint16:
		return uint64(n)
	case uint32:
		return uint64(n)
	case uint64:
		return n
	case float32:
		return wholeFloat(float64(n))
	case float64:
		return wholeFloat(n)
	case json.Number:
		if whole, err := n.Int64(); err == nil {
			return uint64(max(whole, 0))
		}
		if f, err := n.Float64(); err == nil {
			return wholeFloat(f)
		}
	}
	return 0
}

// wholeFloat converts a positive finite integer float64 to uint64, saturating on overflow and returning 0 otherwise.
func wholeFloat(f float64) uint64 {
	switch {
	case math.IsNaN(f) || math.IsInf(f, 0) || f <= 0 || f != math.Trunc(f):
		return 0
	case f >= math.MaxUint64:
		return math.MaxUint64
	}
	return uint64(f)
}

// Quiet returns Timeouts containing the non-streaming Call stale limit and its setting location.
func (l Limits) Quiet(ctx context.Context, effort string, hops int) Timeouts {
	return Timeouts{Stale: l.Call(ctx, effort, hops), Setting: l.staleSetting()}
}
