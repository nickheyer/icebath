package transport

import (
	"context"
	"math"
	"time"

	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/models"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	transportconfig "github.com/nickheyer/icebath/v2/internal/transport/config"
)

// A wait with no limit
const Forever = time.Duration(math.MaxInt64)

// Limits are the inputs one request's waits are worked out from.
type Limits struct {
	// Settings of the session, and of the request's provider in its profile
	Config   *config.Config
	Settings config.View
	Model    string
	// The provider is on this machine or its network
	Local bool
	// Rough tokens of the request's context
	Tokens int
	// When the run the request is part of must end, zero for none
	Deadline time.Time
	// Floor is what the profile observed of the model's pace on the route: the least wait for the first event of a reply and between two
	// of its events. A zero part takes the kind-wide default.
	Floor models.Floor
}

// How long one request may take and stay silent
type Timeouts struct {
	// The whole request, and whether the provider's own setting gave it
	Request    time.Duration
	Configured bool
	Connect    time.Duration
	// Longest the connection of a stream may stay quiet before its read gives up
	Read time.Duration
	// Longest the reply may stay silent before it is dropped and asked again, Forever for no limit
	Stale time.Duration
	// First is the longest wait for the first event of the reply, which the model's observed pace may raise above Stale. 0 waits Stale
	First time.Duration
	// Longest one reply may keep streaming, 0 for no limit
	Lifetime time.Duration
}

// Seconds as a wait, Forever for one too long to hold
func Seconds(f float64) time.Duration {
	if math.IsNaN(f) || math.IsInf(f, 1) || f*float64(time.Second) >= math.MaxInt64 {
		return Forever
	}
	return time.Duration(f * float64(time.Second))
}

// Wait of a silence setting, Forever when it is 0 and so sets no limit
func silence(length time.Duration) time.Duration {
	if length <= 0 {
		return Forever
	}
	return length
}

// The silence and read limits worked out while the Nullable settings are unset.
const (
	streamStale = 3 * time.Minute
	streamRead  = 2 * time.Minute
)

// The provider's own limit: the model's row of its limits by model, whose fields count seconds, otherwise its own. false when neither sets
// one
func (l Limits) provider(modelKey, providerKey string) (time.Duration, bool) {
	if l.Model != "" {
		if row, ok := l.Settings.Get(providerconfig.ModelTimeouts).(map[string]any); ok {
			if model, ok := row[l.Model].(map[string]any); ok {
				if seconds := cast.ToFloat64(model[modelKey]); seconds > 0 {
					return Seconds(seconds), true
				}
			}
		}
	}
	// Only the provider's own value counts here, not a limit its setting follows
	if own, _ := config.Length(l.Settings.Raw(providerKey), time.Second); own > 0 {
		return l.Settings.GetDuration(providerKey), true
	}
	return 0, false
}

// request returns the whole request limit and whether the provider or its model set it.
func (l Limits) request() (time.Duration, bool) {
	if length, ok := l.provider(providerconfig.ModelRequestTimeout, providerconfig.RequestTimeout); ok {
		return length, true
	}
	// Without a provider record the transport limit is in force
	if !l.Settings.Exists() {
		return l.Config.GetDuration(transportconfig.APITimeout), false
	}
	return l.Settings.GetDuration(providerconfig.RequestTimeout), false
}

// Stale limit of a stream: the provider's own. A local server's own when the silence limit isn't set, raised to the silence the profile
// observed of the model. Otherwise the silence limit, raised for a large context and to that silence, and capped at half what is left of the
// run
func (l Limits) stale(ctx context.Context) time.Duration {
	return l.raised(ctx, l.Floor.Silence)
}

// first returns the longest wait for the first event of a stream: the stale limit, raised to the wait the profile observed of the model
// before its first event.
func (l Limits) first(ctx context.Context) time.Duration {
	return l.raised(ctx, l.Floor.FirstEvent)
}

// raised returns the stale limit of a stream raised to the floor given, as stale describes.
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

// Stale patience raised for a large context
func scaled(timeout time.Duration, tokens int) time.Duration {
	switch {
	case tokens > 100_000 && timeout < 300*time.Second:
		return 300 * time.Second
	case tokens > 50_000 && timeout < 240*time.Second:
		return 240 * time.Second
	}
	return timeout
}

// Implicit stale limit capped at half the time left of the run, the request's deadline or the context's, never under a minute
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

// Waits of a streamed request: its whole limit, its connect and read limits, its stale limit and how long it may stream
func (l Limits) Stream(ctx context.Context) Timeouts {
	request, configured := l.request()
	stale := l.stale(ctx)
	t := Timeouts{Request: request, Configured: configured, Stale: stale, First: l.first(ctx), Lifetime: lifetime(l.Config.GetDuration(transportconfig.StreamMaxLifetime), stale)}
	if configured {
		t.Read, t.Connect = request, min(request, time.Minute)
		return t
	}
	t.Connect = 30 * time.Second
	if l.Config.Present(transportconfig.StreamReadTimeout) {
		t.Read = l.Config.GetDuration(transportconfig.StreamReadTimeout)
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

// Longest a reply may keep streaming, 0 when off: the setting, raised to a finite stale limit
func lifetime(length, stale time.Duration) time.Duration {
	if length <= 0 || length == Forever {
		return 0
	}
	if stale != Forever && stale > length {
		return stale
	}
	return length
}

// Silence a request asking high effort or more is waited through
const highEffortFloor = 300 * time.Second

// Silence the request's effort is waited through at least: a long patience from high effort up, none below it
func EffortFloor(effort string) time.Duration {
	if effort != "" && provider.Rung(effort) >= provider.Rung("high") {
		return highEffortFloor
	}
	return 0
}

// Stale limit of a request that isn't streamed: the provider's own, transports.api_call_stale_timeout, otherwise 90 seconds (none for a
// server on this network). An implicit one raised for a large context, a high effort and the wait the profile observed of the model before
// a whole reply, scaled by the hops of a long decode, and capped at half what is left of the run
func (l Limits) Call(ctx context.Context, effort string, hops int) time.Duration {
	base, implicit := 90*time.Second, true
	// An empty Response timeout picks the limit from the model and the request, and 0 turns the limit off
	given := l.Config.Present(transportconfig.CallStaleTimeout)
	if length, ok := l.provider(providerconfig.ModelStaleTimeout, providerconfig.StaleTimeout); ok {
		base, implicit = length, false
	} else if given {
		base, implicit = silence(l.Config.GetDuration(transportconfig.CallStaleTimeout)), false
	}
	if implicit && l.Local {
		return Forever
	}
	if base == Forever {
		return Forever
	}
	timeout := base
	switch {
	case l.Tokens > 100_000:
		timeout = max(base, 240*time.Second)
	case l.Tokens > 50_000:
		timeout = max(base, 150*time.Second)
	}
	_, configured := l.provider(providerconfig.ModelStaleTimeout, providerconfig.StaleTimeout)
	if configured || given {
		return timeout
	}
	timeout = max(timeout, EffortFloor(effort), l.Floor.FirstEvent)
	timeout *= time.Duration(max(hops, 1))
	return l.budgeted(ctx, timeout)
}
