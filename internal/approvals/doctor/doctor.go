package doctor

import (
	"context"
	"slices"
	"strings"

	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/approvals"
	approvalsconfig "github.com/nickheyer/icebath/v2/internal/approvals/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type checks struct {
	approvals *approvals.Approvals
}

// Registers the check of the channel approval prompts go through
func Register(host *doctor.Doctor, ap *approvals.Approvals) {
	host.Register(checks{approvals: ap})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{{Name: "approvals.transport", Title: "Channel of approvals", Area: doctor.AreaSafety, Order: 20, Run: c.transport}}
}

// Places nobody watches, as their settings call them
var unwatched = []struct{ title, key string }{{"Scheduled", approvalsconfig.CronMode}, {"Oneshot", approvalsconfig.SingleQueryMode},
	{"Unattended", approvalsconfig.UnattendedMode}}

// Whether the channel the profile has approval prompts go through is there: one nothing brings now, such as a plugin turned off or an
// extension that does not run, denies every prompt it takes, or leaves them to the session where Session too or the fallback says
// so; and the places nobody watches whose setting asks the channel deny every prompt while it is the session or not there. Setting the
// channel back to the session repairs the first, setting those places to Deny, as they act now, the second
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
			Text: strs.And(asking) + " " + plural(len(asking), "asks", "ask") + " the channel of approvals, which " + why +
				", so every approval there is denied",
			Fix: "Pick a channel that is there in the advanced settings of /approvals, or set " + strs.And(asking) + " to Deny or Approve.",
			Repair: func(context.Context) (string, error) {
				for _, key := range keys {
					if err := cfg.Set(key, approvalsconfig.Refuse); err != nil {
						return "", err
					}
				}
				return strs.And(asking) + " " + plural(len(asking), "denies", "deny") + " what needs approval, as before.", nil
			}}
	}
	if name == "" || name == approvalsconfig.Builtin {
		if len(asking) > 0 {
			return []doctor.Finding{denied("is the session")}, nil
		}
		return nil, nil
	}
	if slices.ContainsFunc(c.approvals.Of(cfg), func(t approvals.Transport) bool { return t.Name == name }) {
		return []doctor.Finding{{Status: doctor.Good, Text: "The channel approvals go through is there to ask you"}}, nil
	}
	written := strings.TrimSpace(cast.ToString(cfg.Written(approvalsconfig.Transport)))
	fix := "Install or turn on what brings the channel " + written + " in /plugins or /extensions, or set Channel to Session in the advanced " +
		"settings of /approvals."
	repair := func(context.Context) (string, error) {
		if err := cfg.Set(approvalsconfig.Transport, approvalsconfig.Builtin); err != nil {
			return "", err
		}
		return "Approvals are asked in the session again.", nil
	}
	var out []doctor.Finding
	if cfg.GetBool(approvalsconfig.TransportBeside) || cfg.GetString(approvalsconfig.TransportFallback) == approvalsconfig.Builtin {
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "The channel " + written + " of approvals is not there, so you are asked in the session",
			Key: "missing", Fix: fix, Repair: repair})
	} else {
		out = append(out, doctor.Finding{Status: doctor.Fail, Key: "missing", Fix: fix, Repair: repair,
			Text: "Every approval the channel " + written + " takes is denied, as the channel is not there"})
	}
	if len(asking) > 0 {
		out = append(out, denied("is not there"))
	}
	return out, nil
}

// The verb for one or for several
func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}
