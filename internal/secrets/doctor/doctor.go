package doctor

import (
	"context"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	"github.com/lotekrelay/icebath/v2/internal/secrets"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type checks struct {
	secrets *secrets.Secrets
}

// Register adds the secret stores health check to host.
func Register(host *doctor.Doctor, sc *secrets.Secrets) {
	host.Register(checks{secrets: sc})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{{Name: "secrets.stores", Title: "Secret stores", Area: doctor.AreaSafety, Order: 10, Limit: time.Minute, Run: c.stores}}
}

// stores checks each enabled store for missing prerequisites, fetch failures, and variable conflicts.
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
			out = append(out, doctor.Finding{Status: doctor.Fail, Text: spec.Label + " is not loading any variables", Detail: state.Needs,
				Fix: strs.Full(strs.Filled(state.Lacks, "Set it up from your icebath client.")), Key: "needs:" + spec.Name})
		case broke:
			out = append(out, doctor.Finding{Status: doctor.Fail, Text: "Last fetch from " + spec.Label + " failed",
				Detail: strs.Line(reported.Result.Error), Fix: strs.Full(c.secrets.Remedy(cfg, spec, reported.Result.Kind)), Key: "failed:" + spec.Name})
		default:
			working++
		}
	}
	if names := report.ConflictingVariables(); len(names) > 0 {
		out = append(out, doctor.Finding{Status: doctor.Note, Text: "Multiple stores supply " + strs.And(names),
			Detail: "the first store in order wins", Key: "conflicts:" + strings.Join(names, ","),
			Fix: "Put the store whose value you want first with /secrets order, or remove the variable from all but one store."})
	}
	if working > 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: strs.Agreeing(working, "secret store", "works", "work")})
	}
	return out, nil
}
