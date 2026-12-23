package doctor

import (
	"context"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	"github.com/lotekrelay/icebath/v2/internal/power"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// longWait is how long a task can wait for AC power before doctor warns.
const longWait = 24 * time.Hour

type checks struct{}

// Register adds the check for background tasks waiting on AC power.
func Register(host *doctor.Doctor) {
	host.Register(checks{})
}

func (checks) Checks(*config.Config) []doctor.Check {
	if _, has := proc.ReadBattery(); !has {
		return nil
	}
	return []doctor.Check{{Name: "power.waiting", Title: "Work waiting for power", Area: doctor.AreaSystem, Order: 40, Run: waiting}}
}

// waiting reports paused background tasks, warning if any have waited at least longWait for AC power.
func waiting(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	var out []doctor.Finding
	for _, w := range power.Waiting(cfg) {
		key := "waiting:" + w.Kind + ":" + w.What
		if time.Since(w.Since) < longWait {
			out = append(out, doctor.Finding{Status: doctor.Note, Text: w.What + " is waiting for AC power", Detail: w.Why,
				Key: key})
			continue
		}
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: w.What + " has been waiting " + strs.Rounded(time.Since(w.Since)) +
			" for AC power", Detail: w.Why, Key: key,
			Fix: "Plug in AC power, or allow " + power.Title(w.Kind) + " on battery in Settings, On battery."})
	}
	if len(out) == 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "No background tasks are waiting for AC power"})
	}
	return out, nil
}
