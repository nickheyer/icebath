package status

import (
	"context"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/approvals"
	approvalsconfig "github.com/nickheyer/icebath/v2/internal/approvals/config"
	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type report struct {
	approvals *approvals.Approvals
}

func Register(host *status.Status, ap *approvals.Approvals) {
	host.Register(report{approvals: ap})
}

// Whether the agent asks before risky commands: the mode in the brief report, what wins over it, the allowlist, the rules where nobody
// watches and the channel prompts go through in the full one
func (r report) Sections(_ context.Context, ask status.Ask) []status.Section {
	cfg := ask.Config
	mode := status.Row{Label: "Approvals", Value: approvals.ModeShown(cfg), Mark: status.Good}
	if approvals.Mode(cfg) == approvalsconfig.Off || r.approvals.Launched() {
		mode.Mark = status.Warn
	}
	if winning := r.approvals.Winning(cfg); winning != "" {
		mode.Notes = append(mode.Notes, winning)
	}
	if ask.Depth == status.Brief {
		return []status.Section{{Name: status.Safety, Rows: []status.Row{mode}}}
	}
	rows := []status.Row{mode, {Label: "Saved approvals", Value: strs.Count(r.approvals.Count(cfg), "entry")}}
	if denied := cfg.GetStringSlice(approvalsconfig.Deny); len(denied) > 0 {
		rows = append(rows, status.Row{Label: "Blocked commands", Value: strs.Count(len(denied), "command pattern")})
	}
	unwatched := status.Row{Label: "Unattended runs"}
	for _, place := range []struct{ label, key string }{{"Scheduled jobs", approvalsconfig.CronMode},
		{"One-off replies", approvalsconfig.SingleQueryMode}, {"Unattended apps", approvalsconfig.UnattendedMode}} {
		unwatched.Rows = append(unwatched.Rows, status.Row{Label: place.label, Value: status.Chosen(cfg, place.key)})
	}
	through := status.Row{Label: "Approval channel", Value: status.Chosen(cfg, approvalsconfig.Transport)}
	// A channel other than the session says how it asks: beside the session or in its place, the kinds it takes and whether its answers last
	if name := strings.ToLower(strings.TrimSpace(cfg.GetString(approvalsconfig.Transport))); name != "" && name != approvalsconfig.Builtin {
		place := "Channel only"
		if cfg.GetBool(approvalsconfig.TransportBeside) {
			place = "Channel and session, first response wins"
		}
		lasts := "Allow once or deny"
		if cfg.GetBool(approvalsconfig.TransportLasting) {
			lasts = "Session and permanent approvals allowed"
		}
		takes := "None, all requests stay in the session"
		if kinds := cfg.GetStringSlice(approvalsconfig.TransportKinds); len(kinds) > 0 {
			takes = strs.Capital(strs.And(kinds))
		}
		through.Rows = []status.Row{{Label: "Delivery", Value: place}, {Label: "Request types", Value: takes}, {Label: "Approval scope", Value: lasts}}
	}
	rows = append(rows, unwatched, through)
	return []status.Section{{Name: status.Safety, Rows: rows}}
}
