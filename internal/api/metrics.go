package api

import (
	"math"
	"slices"
	"time"
)

// latencyLimit caps the turn latencies kept per profile for the daily 95th percentile.
const latencyLimit = 512

// Metrics summarizes one profile's API traffic for the current UTC day.
type Metrics struct {
	// Day is the UTC day the counters cover, as YYYY-MM-DD.
	Day string
	// Requests counts finished agent turns, Messages the user messages they answered, and Tokens the tokens they used.
	Requests, Messages, Tokens int64
	// P95 is the 95th percentile turn latency, or zero before the first turn of the day.
	P95 time.Duration
	// Last is when the latest turn finished, or zero when the API has not answered one since the server started.
	Last time.Time
	// Active counts turns running now, and Tracked the runs kept for status polling.
	Active, Tracked int
}

// meter holds one profile's API counters for one UTC day.
type meter struct {
	day                        string
	requests, messages, tokens int64
	// Latencies of the day's turns in milliseconds, oldest first.
	latency []float64
	last    time.Time
}

// meterOf returns profile's meter for the day of now, starting a fresh day when the UTC date changed. Caller must hold a.mu.
func (a *API) meterOf(profile string, now time.Time) *meter {
	day := now.UTC().Format(time.DateOnly)
	m := a.meters[profile]
	if m == nil {
		m = &meter{day: day}
		a.meters[profile] = m
	}
	if m.day != day {
		*m = meter{day: day, last: m.last}
	}
	return m
}

// record counts one finished API turn for profile with the tokens it used and how long it took.
func (a *API) record(profile string, tokens int64, took time.Duration) {
	now := time.Now()
	a.mu.Lock()
	defer a.mu.Unlock()
	m := a.meterOf(profile, now)
	m.requests++
	m.messages++
	m.tokens += max(tokens, 0)
	m.last = now
	m.latency = append(m.latency, max(float64(took)/float64(time.Millisecond), 0))
	if over := len(m.latency) - latencyLimit; over > 0 {
		m.latency = slices.Delete(m.latency, 0, over)
	}
}

// percentile95 returns the 95th percentile of samples in milliseconds, or zero when there are none.
func percentile95(samples []float64) float64 {
	if len(samples) == 0 {
		return 0
	}
	ordered := slices.Sorted(slices.Values(samples))
	index := max(0, min(len(ordered)-1, int(math.Ceil(float64(len(ordered))*0.95))-1))
	return math.Round(ordered[index]*100) / 100
}

// Metrics returns profile's API traffic for the current UTC day.
func (a *API) Metrics(profile string) Metrics {
	a.mu.Lock()
	defer a.mu.Unlock()
	m := a.meterOf(profile, time.Now())
	out := Metrics{Day: m.day, Requests: m.requests, Messages: m.messages, Tokens: m.tokens, Last: m.last, Active: a.answering[profile],
		P95: time.Duration(percentile95(m.latency) * float64(time.Millisecond))}
	for _, run := range a.live {
		if run.profile == profile {
			out.Tracked++
		}
	}
	return out
}

// told formats the metrics for the health and status routes, with timestamps in RFC 3339 and the latency in milliseconds.
func (m Metrics) told(now time.Time) map[string]any {
	var last, p95 any
	if !m.Last.IsZero() {
		last = m.Last.UTC().Format(time.RFC3339)
	}
	if m.Requests > 0 {
		p95 = float64(m.P95.Microseconds()) / 1000
	}
	return map[string]any{"active_runs": m.Active, "stored_runs": m.Tracked, "last_request_at": last,
		"last_heartbeat": now.UTC().Format(time.RFC3339), "metrics_today": map[string]any{"day": m.Day, "requests": m.Requests,
			"messages": m.Messages, "tokens": m.Tokens, "latency_p95_ms": p95}}
}
