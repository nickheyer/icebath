package doctor

import (
	"context"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/internal/uninstall"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type checks struct {
	uninstall *uninstall.Uninstall
}

// Registers the check of what the last uninstall left behind
func Register(host *doctor.Doctor, un *uninstall.Uninstall) {
	host.Register(checks{uninstall: un})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{{Name: "uninstall.leftovers", Title: "Left by an uninstall", Area: doctor.AreaStorage, Order: 90, Run: c.leftovers}}
}

// What the last uninstall should have removed and is still on this computer: one that stopped part way, a removal that failed, or what
// waited for icebath to close and is still there. Each is removed again on repair
func (c checks) leftovers(ctx context.Context, _ *config.Config) ([]doctor.Finding, error) {
	record, left, ok := c.uninstall.Remaining(ctx)
	if !ok || len(left) == 0 {
		return nil, nil
	}
	repair := func(ctx context.Context) (string, error) { return c.uninstall.Repair(ctx) }
	when := record.At.Local().Format("2 Jan 2006 15:04")
	var out []doctor.Finding
	for _, l := range left {
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "An uninstall on " + when + " left " + strs.Lower(l.Title) + " behind",
			Detail: l.Where, Fix: strings.TrimSpace(strs.Full(l.Why) + " Remove it yourself, or let the doctor try again."), Repair: repair,
			Key: l.Title + ":" + l.Where})
	}
	return out, nil
}
