package status

import (
	"context"
	"net/url"

	"github.com/nickheyer/icebath/v2/internal/state"
	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type report struct {
	state *state.State
}

func Register(host *status.Status, st *state.State) {
	host.Register(report{state: st})
}

// The server terminals on the profile use, and why this terminal uses its own when that server did not answer
func (r report) Sections(_ context.Context, ask status.Ask) []status.Section {
	row := status.Row{Label: "Server", Value: "Local to each terminal"}
	backend, err := r.state.Backend(ask.Config.Profile())
	switch {
	case err != nil:
		row.Value, row.Mark, row.Notes = "Can't be read", status.Bad, []string{strs.Full(err.Error())}
	case backend != "":
		row.Value = "The server at " + state.Address(backend)
		if u, err := url.Parse(backend); err == nil {
			if password, ok := u.User.Password(); ok {
				row.Rows = append(row.Rows, status.Row{Label: "Its password", Secret: password})
			}
		}
	}
	if unreached := r.state.Unreached(); unreached != "" && ask.Config.Profile() == r.state.Profile() {
		row.Mark = status.Warn
		row.Notes = append(row.Notes, strs.Full(unreached)+" This terminal uses its own server until that one answers again. Schedules and chat "+
			"apps stay off here.")
	}
	if ask.Depth == status.Brief && row.Mark == status.Plain && backend == "" {
		return nil
	}
	return []status.Section{{Name: status.Server, Rows: []status.Row{row}}}
}
