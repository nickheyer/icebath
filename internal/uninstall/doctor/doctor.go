package doctor

import (
	"context"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	"github.com/lotekrelay/icebath/v2/internal/uninstall"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type checks struct {
	uninstall *uninstall.Uninstall
}

// Register adds the doctor check for items left behind by the last uninstall.
func Register(host *doctor.Doctor, un *uninstall.Uninstall) {
	host.Register(checks{uninstall: un})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{{Name: "uninstall.leftovers", Title: "Uninstall leftovers", Area: doctor.AreaStorage, Order: 90, Run: c.leftovers}}
}

// leftovers reports items remaining from an interrupted, failed, or uncleaned uninstall.
func (c checks) leftovers(ctx context.Context, _ *config.Config) ([]doctor.Finding, error) {
	record, left, ok := c.uninstall.Remaining(ctx)
	if !ok || len(left) == 0 {
		return nil, nil
	}
	repair := func(ctx context.Context) (string, error) { return c.uninstall.Repair(ctx) }
	when := record.At.Local().Format("2 Jan 2006 15:04")
	var out []doctor.Finding
	for _, l := range left {
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: l.Title + " remains after the uninstall on " + when, Detail: l.Where,
			Fix: strings.TrimSpace(strs.Full(l.Why) + " Run repair to remove it."), Repair: repair, Key: l.Title + ":" + l.Where})
	}
	return out, nil
}
