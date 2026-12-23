package status

import (
	"context"
	"errors"

	"github.com/lotekrelay/icebath/v2/internal/remote"
	"github.com/lotekrelay/icebath/v2/internal/security"
	"github.com/lotekrelay/icebath/v2/internal/status"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type report struct {
	remote *remote.Remote
}

func Register(host *status.Status, rm *remote.Remote) {
	host.Register(report{remote: rm})
}

// Sections reports, in the server section, the server the clients of the profile use on this server's computer, with its password as a
// secret, and at Deep depth whether it answers them.
func (r report) Sections(ctx context.Context, ask status.Ask) []status.Section {
	profile := ask.Config.Profile()
	row := status.Row{Label: "Server for this profile", Value: "This server"}
	saved, err := r.remote.Saved(profile)
	switch {
	case err != nil:
		row.Value, row.Mark, row.Notes = "Unreadable", status.Bad, []string{strs.Full(err.Error())}
	case saved == "":
		if ask.Depth == status.Brief {
			return nil
		}
		row.Notes = []string{"No other server is saved, so the clients of " + profile + " on this computer connect to this server. " +
			"/server connect saves one."}
	default:
		row.Value = "Another server at " + remote.Address(saved)
		row.Notes = []string{"The clients of " + profile + " on this computer send their work there. /server disconnect brings them back " +
			"to this server."}
		if password, ok := remote.Password(saved); ok {
			row.Rows = append(row.Rows, status.Row{Label: "Password", Secret: password})
		}
		if security.Cleartext(saved) {
			row.Mark = status.Warn
			row.Notes = append(row.Notes, "It is reached over plain HTTP, so its password and all traffic cross the network unencrypted.")
		}
		if ask.Depth == status.Deep {
			err := r.remote.Reach(ctx, ask.Config, saved)
			unreached, ok := errors.AsType[*remote.Unreached](err)
			switch {
			case ok:
				row.Mark, row.Notes = status.Bad, append(row.Notes, unreached.Error()+" "+unreached.Fix())
			case err != nil:
				row.Mark, row.Notes = status.Bad, append(row.Notes, strs.Full(err.Error()))
			default:
				if row.Mark == status.Plain {
					row.Mark = status.Good
				}
				row.Notes = append(row.Notes, "It answers and accepts the password.")
			}
		}
	}
	return []status.Section{{Name: status.Server, Rows: []status.Row{row}}}
}
