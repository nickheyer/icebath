package status

import (
	"maps"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/monitoring"
)

// PublicPath is the unauthenticated route serving the public cut of Health.
const PublicPath = "/api/status"

// publicStates lists the platform states an unauthenticated caller may read; any other state reads as unknown.
var publicStates = []string{"connected", "connecting", "disabled", "disconnected", "fatal", "paused", "retrying", "running", "ok"}

// Code matches a bounded snake_case code. Anything else (spaces, addresses, quotes) is prose and never passes.
var Code = lazyRegexp(`^[a-z][a-z0-9_]{0,63}$`)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// Public returns the allow-listed, value-checked view of p an unauthenticated caller may read: the lifecycle state, a bounded failure
// code, the attention flag, and timestamps. Failure text is adapter output (addresses, response bodies, credential names) and is dropped.
func (p Platform) Public() Platform {
	cut := Platform{Attention: p.Attention, Retrying: p.Retrying, Updated: p.Updated}
	if p.State != "" {
		cut.State = "unknown"
		if slices.Contains(publicStates, p.State) {
			cut.State = p.State
		}
	}
	if Code().MatchString(p.Code) {
		cut.Code = p.Code
	}
	return cut
}

// PublicExitReason returns reason when it is empty or already a bounded code, otherwise the code its free text classifies as.
func PublicExitReason(reason, state string) string {
	if reason == "" || Code().MatchString(reason) {
		return reason
	}
	classified := string(monitoring.Classify(reason))
	text := strings.ToLower(reason)
	switch state = strings.ToLower(state); {
	case state == string(monitoring.StartupFailed):
		if classified == string(monitoring.Unknown) {
			return string(monitoring.StartupFailed)
		}
		return classified
	case strings.Contains(text, "signal") || strings.Contains(text, "sigterm") || strings.Contains(text, "sigint"):
		return "signal"
	case state == "stopped" && (strings.Contains(text, "shutdown") || strings.Contains(text, "stop")):
		return "planned_stop"
	}
	return classified
}

// Cut returns the part of h an unauthenticated caller may read: platform entries cut to bounded values, the exit reason as a code, the
// memory block without pressure stall readings, and no report delivery details.
func (h Health) Cut() Health {
	cut := h
	cut.ExitReason = PublicExitReason(h.ExitReason, h.State)
	cut.Platforms = make(map[string]Platform, len(h.Platforms))
	for key, platform := range h.Platforms {
		cut.Platforms[key] = platform.Public()
	}
	if h.Memory != nil {
		memory := *h.Memory
		memory.MemoryStall, memory.IOStall = nil, nil
		cut.Memory = &memory
	}
	cut.Delivery = nil
	return cut
}

// Public is the JSON body served at PublicPath.
type Public struct {
	Running    bool                      `json:"gateway_running"`
	State      *string                   `json:"gateway_state"`
	ExitReason *string                   `json:"gateway_exit_reason"`
	Platforms  map[string]PublicPlatform `json:"gateway_platforms"`
	Version    string                    `json:"version,omitempty"`
	Memory     *PublicMemory             `json:"memory,omitempty"`
	Disk       *PublicDisk               `json:"disk,omitempty"`
}

// PublicPlatform is one platform entry of Public.
type PublicPlatform struct {
	State     string `json:"state,omitempty"`
	Code      string `json:"error_code,omitempty"`
	Attention bool   `json:"needs_attention"`
	Retrying  string `json:"retrying_since,omitempty"`
	Updated   string `json:"updated_at,omitempty"`
}

// PublicMemory is the memory block of Public: coarse numbers, levels, and flags only.
type PublicMemory struct {
	Pressure     string  `json:"pressure"`
	Resident     *int64  `json:"gateway_rss_mb"`
	Total        *int64  `json:"system_total_mb"`
	Available    *int64  `json:"system_available_mb"`
	Swap         *int64  `json:"swap_used_mb"`
	Sampled      *string `json:"sampled_at"`
	Unclean      bool    `json:"last_boot_unclean"`
	SuspectedOOM bool    `json:"last_boot_suspected_oom"`
	Watchdog     bool    `json:"last_boot_watchdog_exit"`
	Starved      bool    `json:"last_boot_memory_starved"`
	OOMKill      *string `json:"last_boot_oom_kill"`
	Boot         *string `json:"boot_id"`
}

// PublicDisk is the disk block of Public.
type PublicDisk struct {
	Pressure string   `json:"pressure"`
	Total    *int64   `json:"total_mb"`
	Free     *int64   `json:"free_mb"`
	Used     *float64 `json:"used_percent"`
}

// Public returns the public cut of h as the PublicPath body.
func (h Health) Public() Public {
	cut := h.Cut()
	body := Public{Running: cut.Running, State: Nullable(cut.State), ExitReason: Nullable(cut.ExitReason), Version: cut.Version,
		Platforms: make(map[string]PublicPlatform, len(cut.Platforms))}
	for _, key := range slices.Sorted(maps.Keys(cut.Platforms)) {
		platform := cut.Platforms[key]
		body.Platforms[key] = PublicPlatform{State: platform.State, Code: platform.Code, Attention: platform.Attention,
			Retrying: Stamp(platform.Retrying), Updated: Stamp(platform.Updated)}
	}
	if m := cut.Memory; m != nil {
		body.Memory = &PublicMemory{Pressure: m.Pressure, Resident: Megabytes(m.Resident), Total: Megabytes(m.Total),
			Available: Megabytes(m.Available), Swap: Megabytes(m.Swap), Sampled: Nullable(Stamp(m.Sampled)), Unclean: m.Unclean,
			SuspectedOOM: m.SuspectedOOM, Watchdog: m.Watchdog, Starved: m.Starved, OOMKill: Nullable(m.OOMKill), Boot: Nullable(m.Boot)}
	}
	if d := cut.Disk; d != nil {
		body.Disk = &PublicDisk{Pressure: d.Pressure, Total: Megabytes(d.Total), Free: Megabytes(d.Free)}
		if used := d.Used(); used >= 0 {
			rounded := float64(int64(used*10+0.5)) / 10
			body.Disk.Used = &rounded
		}
	}
	return body
}

// Megabytes returns whole megabytes of n bytes, or nil when n is negative (unknown).
func Megabytes(n int64) *int64 {
	if n < 0 {
		return nil
	}
	mb := n >> 20
	return &mb
}

// Nullable returns nil for an empty string so it encodes as JSON null.
func Nullable(text string) *string {
	if text == "" {
		return nil
	}
	return &text
}

// Stamp formats t in UTC the way Python's datetime.isoformat writes an aware timestamp, or "" for the zero time.
func Stamp(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	t = t.UTC()
	if t.Nanosecond()/int(time.Microsecond) == 0 {
		return t.Format("2006-01-02T15:04:05+00:00")
	}
	return t.Format("2006-01-02T15:04:05.000000+00:00")
}
