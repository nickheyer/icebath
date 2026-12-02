package status

import (
	"context"
	"time"

	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/contexts"
	contextsconfig "github.com/nickheyer/icebath/v2/internal/contexts/config"
	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type report struct {
	contexts *contexts.Contexts
}

func Register(host *status.Status, cx *contexts.Contexts) {
	host.Register(report{contexts: cx})
}

// What keeps long conversations within the model's limit, in the full report: the engine of new sessions and when compression starts
func (r report) Sections(_ context.Context, ask status.Ask) []status.Section {
	if ask.Depth == status.Brief {
		return nil
	}
	cfg := ask.Config
	row := status.Row{Label: "Long conversations", Value: "No engine keeps them within the limit", Mark: status.Bad}
	if kind, named := r.contexts.Selected(cfg); kind.Name != "" {
		row = status.Row{Label: "Long conversations", Value: "Kept within the limit by " + kind.Title, Mark: status.Good}
		if !named {
			row.Notes = []string{"The settings name an engine this icebath does not have, so " + kind.Title + " does it."}
			row.Mark = status.Warn
		}
	}
	compression := status.Row{Label: "Compression", Value: "Off", Mark: status.Off}
	if cfg.GetBool(contextsconfig.Enabled) {
		compression = status.Row{Label: "Compression", Value: "On"}
		if tokens := cfg.GetInt(contextsconfig.ThresholdTokens); tokens > 0 {
			compression.Value += ", at " + strs.Count(tokens, "token")
		} else if share := cast.ToFloat64(cfg.Get(contextsconfig.Threshold)); share > 0 {
			compression.Value += ", at " + strs.Number(share*100) + "% of the window"
		}
	}
	row.Rows = append(row.Rows, compression)
	return []status.Section{{Name: status.Models, Rows: []status.Row{row}}, {Name: status.Computer, Rows: []status.Row{r.trims(cfg)}}}
}

// How the memory this process no longer uses goes back to the system: whether it does, how often it went and how much, and when last
func (r report) trims(cfg *config.Config) status.Row {
	if !cfg.GetBool(contextsconfig.TrimEnabled) {
		return status.Row{Label: "Memory given back", Value: "Off", Mark: status.Off,
			Notes: []string{"The memory sessions let go of goes back to the system only as Go gives it back on its own."}}
	}
	done := r.contexts.Trims()
	row := status.Row{Label: "Memory given back", Value: "Not yet in this process", Mark: status.Good}
	if done.Count > 0 {
		row.Value = strs.Count(done.Count, "time") + ", " + strs.Size(float64(done.Released)) + " in all, last " +
			strs.Rounded(time.Since(done.Last)) + " ago as " + done.Reason
	}
	return row
}
