package status

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strconv"

	"github.com/spf13/cast"

	"github.com/lotekrelay/icebath/v2/internal/models"
	modelsconfig "github.com/lotekrelay/icebath/v2/internal/models/config"
	"github.com/lotekrelay/icebath/v2/internal/status"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type report struct {
	models *models.Models
}

// Register registers the model guard status section.
func Register(host *status.Status, m *models.Models) {
	host.Register(report{models: m})
}

// Sections reports configured model guard limits, approved models, and runtime warning tallies.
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
	deprecated := status.Row{Label: "Deprecated models", Value: "No warning", Mark: status.Off}
	if cfg.GetBool(modelsconfig.GuardDeprecated) {
		deprecated.Value, deprecated.Mark = "Warn before using a model marked as deprecated", status.Good
	}
	training := status.Row{Label: "Data-training models", Value: "No warning", Mark: status.Off}
	if cfg.GetBool(modelsconfig.GuardTraining) {
		training.Value, training.Mark = "Warn before using a model whose vendor may train on what you send", status.Good
		if cfg.GetBool(modelsconfig.GuardTrainingUnattended) {
			training.Value += ", and let unattended runs use it"
		}
	}
	switched := status.Row{Label: "Model switch warnings", Value: "Disabled", Mark: status.Off}
	if threshold := cfg.GetInt(modelsconfig.GuardSwitch); threshold > 0 {
		switched.Value, switched.Mark = "Warn at "+strs.Thousands(threshold)+" context tokens", status.Good
	}
	accepted := cfg.GetStringSlice(modelsconfig.GuardAccepted)
	notAsked := status.Row{Label: "Approved models", Value: strs.Count(len(accepted), "model")}
	if len(accepted) > 0 {
		for _, model := range accepted {
			notAsked.Rows = append(notAsked.Rows, status.Row{Label: model})
		}
	}
	row.Rows = []status.Row{expensive, deprecated, training, switched, notAsked}
	warned, answered := r.models.Tallies()
	total := 0
	for _, n := range warned {
		total += n
	}
	row.Value = "No warnings since icebath started"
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
