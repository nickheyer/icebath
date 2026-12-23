package diagnostics

import (
	"slices"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/logs"
	"github.com/lotekrelay/icebath/v2/internal/monitoring"
	"github.com/lotekrelay/icebath/v2/internal/running"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

// Memory is the host memory readout and the memory verdict on the previous server life.
type Memory struct {
	// Pressure level from monitoring.Pressure
	Pressure string
	// Own resident memory, host total and available memory, and swap in use, in bytes (-1 when unknown)
	Resident, Total, Available, Swap int64
	// When the readout was taken
	Sampled time.Time
	// How the previous server life ended
	Prior Prior
	// When this server life started, as an ISO 8601 timestamp, for comparison only
	Boot string
	// Linux pressure stall readouts for memory and disk input and output, nil where the system does not report them
	MemoryStall, IOStall *Stall
}

// Prior is the verdict on how the previous server life on this computer ended.
type Prior struct {
	// It ended without an exit path, with critical host memory at its last sample, by a watchdog, or by a watchdog while the host was
	// critically short of memory
	Unclean, SuspectedOOM, Watchdog, Starved bool
	// "cgroup" or "host" when the kernel killed a process for memory as it died, otherwise empty
	OOMKill string
	// Bounded code for why it ended: its recorded exit reason, or its exit class when it recorded none, or empty
	Reason string
}

// Stall holds Linux pressure stall percentages for one resource over 10 and 60 seconds.
type Stall struct {
	SomeAvg10 float64 `json:"someAvg10"`
	SomeAvg60 float64 `json:"someAvg60"`
	FullAvg10 float64 `json:"fullAvg10"`
	FullAvg60 float64 `json:"fullAvg60"`
}

// Memory returns a fresh host memory readout with the verdict on the previous server life.
func (d *Diagnostics) Memory() Memory {
	memory, ok := proc.ReadMemory()
	m := Memory{Pressure: monitoring.Pressure(memory, ok), Resident: -1, Total: -1, Available: -1, Swap: -1, Sampled: time.Now(),
		Boot: isoformat(d.started)}
	if ok {
		m.Total, m.Available, m.Swap = memory.Total, memory.Available, memory.Swap
	}
	if self := proc.ReadSelf(); self.Resident > 0 {
		m.Resident = self.Resident
	}
	m.MemoryStall, m.IOStall = stall("memory"), stall("io")
	d.mu.Lock()
	m.Prior = d.prior
	d.mu.Unlock()
	return m
}

// watchdogReasons lists the exit reasons this package's watchdogs record when they end a server.
var watchdogReasons = []string{ReasonShutdown, ReasonLiveness}

// judge computes the verdict on the previous server life from its exit class and record. It runs once logs have classified it.
func (d *Diagnostics) judge() {
	class := logs.PreviousExit()
	prior := Prior{}
	switch class {
	case logs.ExitOOMGroup:
		prior.Unclean, prior.OOMKill = true, "cgroup"
	case logs.ExitOOMHost:
		prior.Unclean, prior.OOMKill = true, "host"
	case logs.ExitSuspectedOOM:
		prior.Unclean, prior.SuspectedOOM = true, true
	case logs.ExitUnclean:
		prior.Unclean = true
	case logs.ExitMemoryStarved:
		prior.Watchdog, prior.Starved = true, true
	case logs.ExitWatchdog:
		prior.Watchdog = true
	}
	if last, ok := running.LastServer(d.config.Dir()); ok && last.Started.Before(d.started) {
		critical := last.Pressure == monitoring.PressureCritical
		// A kill the kernel attributed outranks the suspicion in the class, so the suspicion is read from the last sample as well.
		prior.SuspectedOOM = prior.SuspectedOOM || prior.Unclean && critical
		if slices.Contains(watchdogReasons, last.ExitReason) {
			// The watchdogs of this package record their exit with the host pressure they saw, whatever class the logs gave it.
			prior.Watchdog, prior.Starved = true, prior.Starved || critical
		}
		switch {
		case last.ExitReason != "":
			prior.Reason = last.ExitReason
		case prior.Unclean:
			prior.Reason = class
		}
	}
	d.mu.Lock()
	d.prior = prior
	d.mu.Unlock()
}

// Disk is the readout of the volume holding the settings folder.
type Disk struct {
	// Pressure level: ok, elevated, critical, or unknown
	Pressure string
	// Total and free bytes (-1 when unknown)
	Total, Free int64
}

// Disk pressure tiers, worst first: free bytes below floor, or used share at least share with free bytes below room.
var diskTiers = []struct {
	level       string
	floor, room int64
	share       float64
}{
	{monitoring.PressureCritical, 256 << 20, 1 << 30, 0.95},
	{monitoring.PressureElevated, 512 << 20, 4 << 30, 0.85},
}

// Disk returns the readout of the volume holding the settings folder.
func (d *Diagnostics) Disk() Disk {
	free, total, ok := fsx.Disk(d.config.Dir())
	if !ok || total <= 0 || free < 0 {
		return Disk{Pressure: monitoring.PressureUnknown, Total: -1, Free: -1}
	}
	return Disk{Pressure: DiskPressure(free, total), Total: total, Free: free}
}

// DiskPressure classifies free and total bytes of a volume as critical, elevated, or ok.
func DiskPressure(free, total int64) string {
	used := float64(total-min(free, total)) / float64(total)
	for _, tier := range diskTiers {
		if free < tier.floor || used >= tier.share && free < tier.room {
			return tier.level
		}
	}
	return monitoring.PressureOK
}

// isoformat formats t in UTC the way Python's datetime.isoformat writes an aware timestamp with microseconds.
func isoformat(t time.Time) string {
	return t.UTC().Format("2006-01-02T15:04:05.000000+00:00")
}
