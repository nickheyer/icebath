package status

import (
	"context"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/auxiliary"
	auxiliaryconfig "github.com/lotekrelay/icebath/v2/internal/auxiliary/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/status"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type report struct {
	auxiliary *auxiliary.Auxiliary
}

func Register(host *status.Status, ax *auxiliary.Auxiliary) {
	host.Register(report{auxiliary: ax})
}

// Sections reports configured helper task routes, speeds, and process usage totals for full status output.
func (r report) Sections(_ context.Context, ask status.Ask) []status.Section {
	if ask.Depth == status.Brief {
		return nil
	}
	cfg := ask.Config
	tasks := r.auxiliary.Of(cfg)
	slices.SortStableFunc(tasks, func(a, b auxiliary.Task) int { return a.Order - b.Order })
	row := status.Row{Label: "Helper models"}
	automatic := 0
	for _, task := range tasks {
		name, model := cfg.GetString(task.Key(auxiliaryconfig.Provider)), cfg.GetString(task.Key(auxiliaryconfig.Model))
		speed := strings.ToLower(strings.TrimSpace(cfg.GetString(task.Key(auxiliaryconfig.Speed))))
		if (name == "" || name == auxiliaryconfig.Auto) && model == "" && speed == "" {
			automatic++
			continue
		}
		// Omit provider name when left to automatic selection.
		where := ""
		switch name {
		case "", auxiliaryconfig.Auto:
		case auxiliaryconfig.Main:
			where = "current session provider"
		default:
			where = r.auxiliary.ProviderTitle(cfg, name)
		}
		value := strs.Filled(model, where)
		if model != "" && where != "" {
			value = model + " on " + where
		}
		job := status.Row{Label: task.Title, Value: value}
		if task.From != "" {
			job.Notes = append(job.Notes, "Provided by "+task.From+".")
		}
		// Show non-empty speed tier overrides (models without the tier fall back to normal speed).
		if speed != "" {
			job.Rows = append(job.Rows, status.Row{Label: "Speed", Value: strs.Capital(speed)})
		}
		row.Rows = append(row.Rows, job)
	}
	switch {
	case len(row.Rows) == 0:
		row.Value = "All background tasks use automatic selection (main model first)"
	case automatic > 0:
		row.Value = strs.Count(len(row.Rows), "task") + " configured, " + strs.Agreeing(automatic, "other", "uses automatic", "use automatic")
	default:
		row.Value = strs.Count(len(row.Rows), "task") + " configured"
	}
	if cfg.GetBool(auxiliaryconfig.FreeOnly) {
		row.Notes = append(row.Notes, "Background tasks are limited to free models.")
	}
	return []status.Section{{Name: status.Models, Rows: []status.Row{row, r.spent(cfg, tasks)}}}
}

// spent summarizes per-task helper call counts, tokens, known costs, and non-default service tiers since startup.
func (r report) spent(cfg *config.Config, tasks []auxiliary.Task) status.Row {
	titles := map[string]string{}
	for _, task := range tasks {
		titles[task.Name] = task.Title
	}
	row := status.Row{Label: "Helper calls"}
	calls, usd := 0, 0.0
	for _, spent := range r.auxiliary.Spent(cfg) {
		calls, usd = calls+spent.Calls, usd+spent.USD
		value := strs.Count(spent.Calls, "call") + ", " + strs.Counted(float64(spent.Usage.Prompt()), "tokens") + " in, " +
			strs.Counted(float64(spent.Usage.Output), "tokens") + " out"
		switch {
		case spent.Unpriced == spent.Calls:
		case spent.Unpriced > 0:
			value += ", $" + strs.Number(spent.USD) + " for priced calls"
		default:
			value += ", $" + strs.Number(spent.USD)
		}
		// Append service tier when the last call ran on a non-standard tier.
		switch tier := spent.Served; tier {
		case "", "default", "standard", "auto", "on_demand":
		default:
			value += ", last at " + provider.TierWord(tier) + " tier"
		}
		label := strs.Filled(titles[spent.Task], spent.Task)
		if spent.For != "" {
			label += " for " + spent.For
		}
		row.Rows = append(row.Rows, status.Row{Label: label, Value: value})
	}
	if calls == 0 {
		row.Value = "None since startup"
		return row
	}
	row.Value = strs.Count(calls, "call") + " since startup"
	if usd > 0 {
		row.Value += ", $" + strs.Number(usd) + " (priced calls)"
	}
	return row
}
