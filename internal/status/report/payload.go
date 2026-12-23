package report

import (
	"encoding/json"
	"regexp"
	"slices"
	"sync"

	"github.com/lotekrelay/icebath/v2/internal/status"
)

// Version is the status report contract version.
const Version = 1

// Report kinds.
const (
	// Beat goes out at the report interval and once more as the process begins to stop
	Beat = "beat"
	// Goodbye goes out once just before the machine suspends
	Goodbye = "goodbye"
)

// Values a report's status keeps. A value of any other shape is dropped, never passed on.
var (
	platformKey = lazyRegexp(`^[a-z0-9][a-z0-9_-]{0,63}(?::[a-z0-9][a-z0-9_-]{0,63})?$`)
	version     = lazyRegexp(`^[0-9A-Za-z][0-9A-Za-z.+_-]{0,63}$`)
	lifeID      = lazyRegexp(`^[0-9A-Za-z][0-9A-Za-z.:+_-]{0,63}$`)
	pressures   = []string{"ok", "elevated", "critical", "unknown"}
)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// body is one report on the wire.
type body struct {
	V      int    `json:"v"`
	Kind   string `json:"kind"`
	Seq    int64  `json:"seq"`
	Boot   string `json:"boot_id"`
	Status Status `json:"status"`
}

// Status is the status of a report: only these keys, each in the form an unauthenticated /api/status caller gets.
type Status struct {
	Running    bool                `json:"gateway_running"`
	State      *string             `json:"gateway_state"`
	ExitReason *string             `json:"gateway_exit_reason"`
	Platforms  map[string]Platform `json:"gateway_platforms"`
	Version    string              `json:"version,omitempty"`
	Memory     *Memory             `json:"memory,omitempty"`
	Disk       *Disk               `json:"disk,omitempty"`
}

// Platform is one chat app entry of a report: its state and, when set, its failure code.
type Platform struct {
	State string `json:"state,omitempty"`
	Code  string `json:"error_code,omitempty"`
}

// Memory is the memory block of a report, always with these five keys.
type Memory struct {
	Pressure     string  `json:"pressure"`
	Total        *int64  `json:"system_total_mb"`
	Available    *int64  `json:"system_available_mb"`
	SuspectedOOM bool    `json:"last_boot_suspected_oom"`
	Boot         *string `json:"boot_id"`
}

// Disk is the disk block of a report.
type Disk struct {
	Pressure string `json:"pressure"`
}

// Allowlisted returns the status of a report cut from health: whatever else health carries (failure text, delivery details, paths) is
// not copied, and a value of the wrong shape is dropped.
func Allowlisted(health status.Health) Status {
	state := ""
	if status.Code().MatchString(health.State) {
		state = health.State
	}
	out := Status{Running: health.Running, State: status.Nullable(state),
		ExitReason: status.Nullable(status.PublicExitReason(health.ExitReason, state)), Platforms: map[string]Platform{}}
	keyPattern := platformKey()
	for key, platform := range health.Platforms {
		if !keyPattern.MatchString(key) {
			continue
		}
		cut := platform.Public()
		out.Platforms[key] = Platform{State: cut.State, Code: cut.Code}
	}
	if version().MatchString(health.Version) {
		out.Version = health.Version
	}
	if m := health.Memory; m != nil && slices.Contains(pressures, m.Pressure) {
		out.Memory = &Memory{Pressure: m.Pressure, Total: status.Megabytes(m.Total), Available: status.Megabytes(m.Available),
			SuspectedOOM: m.SuspectedOOM}
		if lifeID().MatchString(m.Boot) {
			out.Memory.Boot = &m.Boot
		}
	}
	if d := health.Disk; d != nil && slices.Contains(pressures, d.Pressure) {
		out.Disk = &Disk{Pressure: d.Pressure}
	}
	return out
}

// Build returns the JSON body of one report. running is false only in the last report of a process that is stopping, which then says
// so whatever health read.
func Build(kind string, seq int64, boot string, health status.Health, running bool) ([]byte, error) {
	cut := Allowlisted(health)
	if !running {
		cut.Running, cut.State = false, status.Nullable(status.Draining)
	}
	return json.Marshal(body{V: Version, Kind: kind, Seq: seq, Boot: boot, Status: cut})
}
