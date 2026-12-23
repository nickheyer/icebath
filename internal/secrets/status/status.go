package status

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/secrets"
	"github.com/lotekrelay/icebath/v2/internal/status"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type report struct {
	secrets *secrets.Secrets
}

func Register(host *status.Status, sc *secrets.Secrets) status.Registrant {
	told := report{secrets: sc}
	host.Register(told)
	return told
}

// Sections reports enabled secret stores and, in deep mode, fetch results, errors, and conflicts.
func (r report) Sections(_ context.Context, ask status.Ask) []status.Section {
	if ask.Depth == status.Brief {
		return nil
	}
	cfg := ask.Config
	row := status.Row{Label: "Secret stores", Value: "None enabled", Mark: status.Off}
	var on []secrets.Source
	for _, source := range r.secrets.Ordered(cfg) {
		if r.secrets.Enabled(cfg, source.Spec().Name) {
			on = append(on, source)
		}
	}
	if len(on) == 0 {
		return []status.Section{{Name: status.Safety, Rows: []status.Row{row}}}
	}
	row = status.Row{Label: "Secret stores", Value: strs.Count(len(on), "store") + " enabled", Mark: status.Good}
	if ask.Depth != status.Deep {
		for _, source := range on {
			store := status.Row{Label: source.Spec().Label, Value: "Enabled"}
			if configurable, ok := source.(secrets.Configurable); ok {
				if missing := configurable.Unconfigured(cfg); missing != "" {
					store.Value, store.Mark = "Missing "+missing, status.Bad
				}
			}
			row.Rows = append(row.Rows, store)
		}
		return []status.Section{{Name: status.Safety, Rows: []status.Row{row}}}
	}
	fetched := r.secrets.Report(cfg)
	for _, source := range fetched.Sources {
		store := status.Row{Label: source.Label, Value: "Supplied " + strs.Count(len(source.Applied), "variable"), Mark: status.Good}
		if !source.Result.OK() {
			store.Value, store.Mark = "Failed", status.Bad
			store.Notes = append(store.Notes, strs.Full(source.Result.Error))
			row.Mark = status.Warn
		}
		for _, warning := range source.Result.Warnings {
			store.Notes = append(store.Notes, strs.Full(warning))
		}
		if kept := len(source.Existing) + len(source.Claimed) + len(source.Protected); kept > 0 {
			store.Rows = append(store.Rows, status.Row{Label: "Not replaced", Value: strs.Count(kept, "variable") + " already set or claimed by " +
				"another store"})
		}
		if len(source.Invalid) > 0 {
			store.Rows = append(store.Rows, status.Row{Label: "Invalid names", Value: strs.Count(len(source.Invalid), "secret") + " with invalid " +
				"variable names", Mark: status.Warn})
		}
		row.Rows = append(row.Rows, store)
	}
	if names := fetched.ConflictingVariables(); len(names) > 0 {
		row.Rows = append(row.Rows, status.Row{Label: "Duplicate variables", Value: strs.And(names), Mark: status.Warn,
			Notes: []string{"The first store in order wins."}})
	}
	return []status.Section{{Name: status.Safety, Rows: []status.Row{row}}}
}
