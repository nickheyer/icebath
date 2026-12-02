package status

import (
	"context"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/auxiliary"
	auxiliaryconfig "github.com/nickheyer/icebath/v2/internal/auxiliary/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type report struct {
	auxiliary *auxiliary.Auxiliary
}

func Register(host *status.Status, ax *auxiliary.Auxiliary) {
	host.Register(report{auxiliary: ax})
}

// The helper models in the full report: each side job with the provider and model it runs on and the speed it asks for, those left to pick
// their own counted, and what the calls of each job took since icebath started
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
		value := strs.Filled(model, "Its default model")
		switch name {
		case "", auxiliaryconfig.Auto:
			value += ", on the provider it picks"
		case auxiliaryconfig.Main:
			value += ", on the main provider"
		case auxiliaryconfig.Custom:
			value += " at " + strs.Filled(cfg.GetString(task.Key(auxiliaryconfig.BaseURL)), "an address not set")
		default:
			value += " on " + name
		}
		job := status.Row{Label: task.Title, Value: value}
		if task.From != "" {
			job.Notes = append(job.Notes, "Brought by "+task.From+".")
		}
		if key := cfg.GetString(task.Key(auxiliaryconfig.APIKey)); key != "" {
			job.Rows = append(job.Rows, status.Row{Label: "Key", Secret: key})
		}
		// The speed the job asks its provider for, where it names one: normal, slow, fast or ultrafast, a model without the tier at normal
		if speed != "" {
			job.Rows = append(job.Rows, status.Row{Label: "Speed", Value: strs.Capital(speed)})
		}
		row.Rows = append(row.Rows, job)
	}
	switch {
	case len(row.Rows) == 0:
		row.Value = "Every side job picks its own, the main model first"
	case automatic > 0:
		row.Value = strs.Count(len(row.Rows), "side job") + " set, " + strs.Agreeing(automatic, "other", "picks its own", "pick their own")
	default:
		row.Value = strs.Count(len(row.Rows), "side job") + " set"
	}
	if cfg.GetBool(auxiliaryconfig.FreeOnly) {
		row.Notes = append(row.Notes, "Side jobs use free OpenRouter models alone.")
	}
	return []status.Section{{Name: status.Models, Rows: []status.Row{row, r.spent(cfg, tasks)}}}
}

// What the calls of each side job of the profile took since icebath started: calls, tokens in and out, their cost where it is known, and
// the tier the last was served at where it was not the usual one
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
			value += ", $" + strs.Number(spent.USD) + " for those whose price is known"
		default:
			value += ", $" + strs.Number(spent.USD)
		}
		// The tier the last call was served at, where it was another than the usual one
		switch tier := spent.Served; tier {
		case "", "default", "standard", "auto", "on_demand":
		default:
			value += ", the last at the " + provider.TierWord(tier) + " tier"
		}
		label := strs.Filled(titles[spent.Task], spent.Task)
		if spent.For != "" {
			label += " for " + spent.For
		}
		row.Rows = append(row.Rows, status.Row{Label: label, Value: value})
	}
	if calls == 0 {
		row.Value = "None since icebath started"
		return row
	}
	row.Value = strs.Count(calls, "call") + " since icebath started"
	if usd > 0 {
		row.Value += ", $" + strs.Number(usd) + " where the price is known"
	}
	return row
}
