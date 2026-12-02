package doctor

import (
	"context"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/internal/power"
	"github.com/nickheyer/icebath/v2/pkg/proc"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// How long work may wait for the wall before it is worth a look
const longWait = 24 * time.Hour

type checks struct{}

// Registers the check of the background work waiting for the computer to be plugged in
func Register(host *doctor.Doctor) {
	host.Register(checks{})
}

func (checks) Checks(*config.Config) []doctor.Check {
	if _, has := proc.ReadBattery(); !has {
		return nil
	}
	return []doctor.Check{{Name: "power.waiting", Title: "Work waiting for power", Area: doctor.AreaSystem, Order: 40, Run: waiting}}
}

// Background work On battery has held a day or more, which goes undone while the computer stays off the wall; the work held for less
// noted, and nothing held said so
func waiting(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	var out []doctor.Finding
	for _, w := range power.Waiting(cfg) {
		key := "waiting:" + w.Kind + ":" + w.What
		if time.Since(w.Since) < longWait {
			out = append(out, doctor.Finding{Status: doctor.Note, Text: w.What + " waits for the computer to be plugged in", Detail: w.Why,
				Key: key})
			continue
		}
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: w.What + " has waited " + strs.Rounded(time.Since(w.Since)) +
			" for the computer to be plugged in", Detail: w.Why, Key: key,
			Fix: "Plug the computer in, or let " + power.Title(w.Kind) + " run on battery in Settings, On battery."})
	}
	if len(out) == 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "No background work waits for the computer to be plugged in"})
	}
	return out, nil
}
