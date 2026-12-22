package proc

import (
	"sync"
	"time"
)

// Battery describes the host battery state reported by the OS.
type Battery struct {
	// Charge percentage (0-100), or -1 if unknown.
	Percent int
	// True when running on battery power.
	Draining bool
	// True when connected to external power; both Plugged and Draining are false if unknown.
	Plugged bool
	// True while the battery is actively charging.
	Charging bool
	// True when a system power-saving mode is active.
	Saver bool
	// Estimated remaining runtime while discharging, or 0 if unavailable.
	Left time.Duration
	// Number of battery cells/units detected, or 0 if unknown.
	Cells int
}

// Battery charge levels.
const (
	BatteryGood     = "good"
	BatteryWarn     = "warn"
	BatteryBad      = "bad"
	BatteryCritical = "critical"
	BatteryUnknown  = "unknown"
)

// Charge thresholds ordered from lowest to highest.
var batteryLevels = []struct {
	most     int
	category string
}{{10, BatteryCritical}, {20, BatteryBad}, {50, BatteryWarn}}

// Category returns the battery charge level based on charge and power state, BatteryUnknown when the charge cannot be read.
func (b Battery) Category() string {
	if b.Percent < 0 {
		return BatteryUnknown
	}
	if b.Plugged {
		return BatteryGood
	}
	for _, level := range batteryLevels {
		if b.Percent <= level.most {
			return level.category
		}
	}
	return BatteryGood
}

// Cache duration for battery readings.
const batteryFresh = 8 * time.Second

var battery struct {
	mu   sync.Mutex
	at   time.Time
	read Battery
	has  bool
}

// ReadBattery returns the cached battery state, refreshing it when stale.
// It returns false with Percent set to -1 if no battery is present or readable.
func ReadBattery() (Battery, bool) {
	battery.mu.Lock()
	defer battery.mu.Unlock()
	if !battery.at.IsZero() && time.Since(battery.at) < batteryFresh {
		return battery.read, battery.has
	}
	battery.read, battery.has = settled(readBattery())
	battery.at = time.Now()
	return battery.read, battery.has
}

// settled normalizes a raw battery reading: clamps Percent to [0, 100] (or -1 if absent) and clears conflicting state.
func settled(b Battery, has bool) (Battery, bool) {
	if !has {
		return Battery{Percent: -1}, false
	}
	b.Percent = min(b.Percent, 100)
	if b.Percent < 0 {
		b.Percent = -1
	}
	if b.Plugged {
		b.Draining = false
	}
	if !b.Draining {
		b.Left = 0
	}
	return b, true
}
