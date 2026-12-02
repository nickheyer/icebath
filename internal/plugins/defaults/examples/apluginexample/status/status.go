package status

import (
	"context"

	"github.com/spf13/cast"

	apluginexampleconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/examples/apluginexample/config"
	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/pkg/lang"
)

type report struct{}

func Register(registry *status.Registry) {
	registry.Register(report{})
}

// The greeting of the example plugin in a section of its own of the full report, as the settings write it, in the language of the ask
func (report) Sections(ctx context.Context, ask status.Ask) []status.Section {
	if ask.Depth == status.Brief {
		return nil
	}
	return []status.Section{{Name: "example", Title: "Example plugin", Order: 900, Rows: []status.Row{{Label: lang.Of(ctx).T("Greeting"),
		Value: cast.ToString(ask.Config.Written(apluginexampleconfig.Greeting))}}}}
}
