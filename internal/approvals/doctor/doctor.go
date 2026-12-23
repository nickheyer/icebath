package doctor

import (
	"context"
	"slices"
	"strings"

	"github.com/spf13/cast"

	"github.com/lotekrelay/icebath/v2/internal/approvals"
	approvalsconfig "github.com/lotekrelay/icebath/v2/internal/approvals/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type checks struct {
	approvals *approvals.Approvals
}

// Register adds the approval channel health check.
func Register(host *doctor.Doctor, ap *approvals.Approvals) {
	host.Register(checks{approvals: ap})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{{Name: "approvals.transport", Title: "Approval channel", Area: doctor.AreaSafety, Order: 20, Run: c.transport}}
}

// Unattended execution modes and their display titles and config keys.
var unwatched = []struct{ title, key string }{{"Scheduled", approvalsconfig.CronMode}, {"Oneshot", approvalsconfig.SingleQueryMode},
	{"Unattended", approvalsconfig.UnattendedMode}}

// transport checks whether the configured approval channel is available and whether unattended modes depend on it.
func (c checks) transport(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	name := strings.ToLower(strings.TrimSpace(cfg.GetString(approvalsconfig.Transport)))
	var asking, keys []string
	for _, place := range unwatched {
		if cfg.GetString(place.key) == approvalsconfig.AskChannel {
			asking, keys = append(asking, place.title), append(keys, place.key)
		}
	}
	denied := func(why string) doctor.Finding {
		return doctor.Finding{Status: doctor.Warn, Key: "unwatched",
			Text: strs.And(asking) + " " + plural(len(asking), "uses", "use") + " the approval channel, which " + why +
				", so those approvals are denied",
			Fix: "Pick an available channel under Advanced in /approvals, or set " + strs.And(asking) + " to Deny or Approve.",
			Repair: func(context.Context) (string, error) {
				for _, key := range keys {
					if err := cfg.Set(key, approvalsconfig.Refuse); err != nil {
						return "", err
					}
				}
				return strs.And(asking) + " " + plural(len(asking), "denies", "deny") + " commands that require approval.", nil
			}}
	}
	if name == "" || name == approvalsconfig.Builtin {
		if len(asking) > 0 {
			return []doctor.Finding{denied("points to the session")}, nil
		}
		return nil, nil
	}
	if slices.ContainsFunc(c.approvals.Of(cfg), func(t approvals.Transport) bool { return t.Name == name }) {
		return []doctor.Finding{{Status: doctor.Good, Text: "Configured approval channel is available"}}, nil
	}
	written := strings.TrimSpace(cast.ToString(cfg.Written(approvalsconfig.Transport)))
	fix := "Install or enable the plugin or extension that provides the " + written + " channel, or set Channel to Session under Advanced " +
		"in /approvals."
	repair := func(context.Context) (string, error) {
		if err := cfg.Set(approvalsconfig.Transport, approvalsconfig.Builtin); err != nil {
			return "", err
		}
		return "Approvals are routed to the session again.", nil
	}
	var out []doctor.Finding
	if cfg.GetBool(approvalsconfig.TransportBeside) || cfg.GetString(approvalsconfig.TransportFallback) == approvalsconfig.Builtin {
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Approval channel " + written + " is unavailable, so prompts fall back to the session",
			Key: "missing", Fix: fix, Repair: repair})
	} else {
		out = append(out, doctor.Finding{Status: doctor.Fail, Key: "missing", Fix: fix, Repair: repair,
			Text: "Approvals sent to channel " + written + " are denied because the channel is unavailable"})
	}
	if len(asking) > 0 {
		out = append(out, denied("is unavailable"))
	}
	return out, nil
}

// plural returns the singular form when n is 1, or the plural form otherwise.
func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}
