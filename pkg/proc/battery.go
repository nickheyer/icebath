package proc

import (
	"sync"
	"time"
)

// The battery of this computer as the system tells it
type Battery struct {
	// Charge in percent, -1 when not known, as for a computer with none
	Percent int
	// The computer runs on the battery, unplugged from the wall
	Draining bool
	// The computer is plugged into the wall. Neither this nor Draining when the system does not say
	Plugged bool
	// The battery is being charged now
	Charging bool
	// The system saves power, as Windows' battery saver, macOS's Low Power Mode or a low-power platform profile of Linux do
	Saver bool
	// How long the battery lasts at the rate it drains now, as the system reckons it. Zero when it does not say or the battery does not
	// drain
	Left time.Duration
	// Batteries it is made of, some laptops having two. Zero when the system does not say
	Cells int
}

// Categories of a battery, alpha's, by which the status line colours it
const (
	BatteryGood     = "good"
	BatteryWarn     = "warn"
	BatteryBad      = "bad"
	BatteryCritical = "critical"
	BatteryDim      = "dim"
)

// Charges at or below which a battery drains into each category, the lowest first
var batteryLevels = []struct {
	most     int
	category string
}{{10, BatteryCritical}, {20, BatteryBad}, {50, BatteryWarn}}

// Category of the battery, as alpha buckets it for the colour of the status line: dim when its charge is not known, good while it is
// plugged in, critical at 10 percent or less, bad at 20, warn at 50, good above
func (b Battery) Category() string {
	if b.Percent < 0 {
		return BatteryDim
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

// How long a reading of the battery is kept before the system is asked again
const batteryFresh = 8 * time.Second

var battery struct {
	mu   sync.Mutex
	at   time.Time
	read Battery
	has  bool
}

// The battery of this computer as read within the last few seconds. false for a computer with none, or whose system does not tell, its
// charge then -1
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

// A reading as every system's is given: the charge within 0 and 100, -1 without a battery, and draining and plugged in never both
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
