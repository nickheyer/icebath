package doctor

import (
	"context"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/internal/secrets"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type checks struct {
	secrets *secrets.Secrets
}

// Registers the check of the secret stores the profile reads its variables from
func Register(host *doctor.Doctor, sc *secrets.Secrets) {
	host.Register(checks{secrets: sc})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{{Name: "secrets.stores", Title: "Secret stores", Area: doctor.AreaSafety, Order: 10, Limit: time.Minute, Run: c.stores}}
}

// Each store the profile turned on, asked again: what keeps it from filling anything, such as its program or a sign-in, why its last
// fetch failed, and variables two stores supply
func (c checks) stores(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	asked, states, report := c.secrets.States(ctx, cfg, true, func() secrets.Report { return c.secrets.Report(cfg) })
	failed := map[string]secrets.SourceReport{}
	for _, source := range report.Sources {
		if !source.Result.OK() {
			failed[source.Name] = source
		}
	}
	var out []doctor.Finding
	working := 0
	for i, source := range asked {
		state, spec := states[i], source.Spec()
		if !state.On {
			continue
		}
		switch reported, broke := failed[spec.Name]; {
		case state.Lacks != "" || state.Needs != "":
			out = append(out, doctor.Finding{Status: doctor.Fail, Text: spec.Label + " does not fill any variables", Detail: state.Needs,
				Fix: strs.Full(strs.Filled(state.Lacks, "Set it up in /secrets.")), Key: "needs:" + spec.Name})
		case broke:
			out = append(out, doctor.Finding{Status: doctor.Fail, Text: "The last fetch from " + spec.Label + " failed",
				Detail: strs.Line(reported.Result.Error), Fix: strs.Full(c.secrets.Remedy(cfg, spec, reported.Result.Kind)), Key: "failed:" + spec.Name})
		default:
			working++
		}
	}
	if len(report.Conflicts) > 0 {
		out = append(out, doctor.Finding{Status: doctor.Note, Text: "More than one store supplies " + strs.And(report.Conflicts),
			Detail: "the first store in order keeps each", Key: "conflicts:" + strings.Join(report.Conflicts, ","),
			Fix: "Order the stores in /secrets, or take the variable out of all but one."})
	}
	if working > 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: strs.Agreeing(working, "secret store", "works", "work")})
	}
	return out, nil
}
