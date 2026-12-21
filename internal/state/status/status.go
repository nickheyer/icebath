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

func Register(host *status.Status, st *state.State) status.Registrant {
	told := report{state: st}
	host.Register(told)
	return told
}

// Sections reports the profile's configured server and any fallback to the built-in server.
func (r report) Sections(_ context.Context, ask status.Ask) []status.Section {
	row := status.Row{Label: "Server", Value: "Local to each terminal"}
	backend, err := r.state.Backend(ask.Config.Profile())
	switch {
	case err != nil:
		row.Value, row.Mark, row.Notes = "Unreadable", status.Bad, []string{strs.Full(err.Error())}
	case backend != "":
		row.Value = "Server at " + state.Address(backend)
		if u, err := url.Parse(backend); err == nil {
			if password, ok := u.User.Password(); ok {
				row.Rows = append(row.Rows, status.Row{Label: "Password", Secret: password})
			}
		}
	}
	if unreached := r.state.Unreached(); unreached != "" && ask.Config.Profile() == r.state.Profile() {
		row.Mark = status.Warn
		row.Notes = append(row.Notes, strs.Full(unreached)+" Using the built-in server until that server responds again; schedules and chat "+
			"apps remain paused here.")
	}
	if ask.Depth == status.Brief && row.Mark == status.Plain && backend == "" {
		return nil
	}
	return []status.Section{{Name: status.Server, Rows: []status.Row{row}}}
}
