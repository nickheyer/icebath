package status

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strconv"

	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/models"
	modelsconfig "github.com/nickheyer/icebath/v2/internal/models/config"
	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type report struct {
	models *models.Models
}

// What a model picked goes through before it takes effect
func Register(host *status.Status, m *models.Models) {
	host.Register(report{models: m})
}

// The guards of picks in the full report: what each asks before, what runs nobody watches do, the models not asked about, and what the
// guards said and were answered since icebath started
func (r report) Sections(_ context.Context, ask status.Ask) []status.Section {
	if ask.Depth == status.Brief {
		return nil
	}
	cfg := ask.Config
	row := status.Row{Label: "Model warnings"}
	expensive := status.Row{Label: "Expensive models", Value: "No warning", Mark: status.Off}
	if cfg.GetBool(modelsconfig.GuardExpensive) {
		expensive.Value = fmt.Sprintf("Warn above $%s per million input tokens or $%s per million output tokens",
			strs.Number(cast.ToFloat64(cfg.Get(modelsconfig.GuardInput))), strs.Number(cast.ToFloat64(cfg.Get(modelsconfig.GuardOutput))))
		expensive.Mark = status.Good
	}
	training := status.Row{Label: "Provider training", Value: status.Chosen(cfg, modelsconfig.GuardTraining), Mark: status.Good}
	switch cfg.GetString(modelsconfig.GuardTraining) {
	case modelsconfig.TrainingAllow:
		training.Mark = status.Warn
		training.Notes = []string{"Models whose providers may train on your data can run without approval."}
	case modelsconfig.TrainingAsk:
		if cfg.GetBool(modelsconfig.GuardTrainingUnattended) {
			training.Value += "; unattended runs allow these models without approval"
			training.Mark = status.Warn
		} else {
			training.Value += "; unattended runs stop before using these models"
		}
	}
	switched := status.Row{Label: "Model switch warnings", Value: "Disabled", Mark: status.Off}
	if threshold := cfg.GetInt(modelsconfig.GuardSwitch); threshold > 0 {
		switched.Value, switched.Mark = "Warn at "+strs.Thousands(threshold)+" context tokens", status.Good
	}
	accepted := cfg.GetStringSlice(modelsconfig.GuardAccepted)
	notAsked := status.Row{Label: "Accepted models", Value: strs.Count(len(accepted), "model")}
	if len(accepted) > 0 {
		for _, model := range accepted {
			notAsked.Rows = append(notAsked.Rows, status.Row{Label: model})
		}
	}
	row.Rows = []status.Row{expensive, training, switched, notAsked}
	warned, answered := r.models.Tallies()
	total := 0
	for _, n := range warned {
		total += n
	}
	row.Value = "Nothing warned of since icebath started"
	if total > 0 {
		row.Value = strs.Count(total, "warning") + " since icebath started"
		said := status.Row{Label: "Responses"}
		var keys [][2]string
		for key := range answered {
			keys = append(keys, key)
		}
		slices.SortFunc(keys, func(a, b [2]string) int { return cmp.Or(cmp.Compare(a[0], b[0]), cmp.Compare(a[1], b[1])) })
		for _, key := range keys {
			said.Rows = append(said.Rows, status.Row{Label: key[0] + ", " + key[1], Value: strconv.Itoa(answered[key])})
		}
		if len(said.Rows) > 0 {
			row.Rows = append(row.Rows, said)
		}
	}
	return []status.Section{{Name: status.Models, Rows: []status.Row{row}}}
}
