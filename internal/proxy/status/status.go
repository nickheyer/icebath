package status

import (
	"context"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/proxy"
	proxyconfig "github.com/lotekrelay/icebath/v2/internal/proxy/config"
	proxyserver "github.com/lotekrelay/icebath/v2/internal/proxy/server"
	"github.com/lotekrelay/icebath/v2/internal/status"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type report struct {
	proxy *proxy.Proxy
}

func Register(host *status.Status, px *proxy.Proxy) {
	host.Register(report{proxy: px})
}

// Sections reports the profile's sign-in proxy while it is on, with each upstream it can forward to in fuller reports.
func (r report) Sections(_ context.Context, ask status.Ask) []status.Section {
	cfg := ask.Config
	standing := r.proxy.Standing(cfg)
	if !standing.On {
		return nil
	}
	offers := r.proxy.Offers(cfg)
	row := status.Row{Label: "Sign-in proxy", Value: "Listening at " + proxyserver.BaseURL(standing.Address) + " for " + standing.Upstream.Title,
		Mark: status.Good, Notes: []string{proxyconfig.Notice}}
	switch {
	case !standing.Listening:
		row.Value, row.Mark = "On, not listening", status.Bad
		row.Notes = append([]string{strs.Full(standing.Problem)}, row.Notes...)
	case standing.Problem != "":
		row.Mark = status.Warn
		row.Notes = append([]string{strs.Full(standing.Problem)}, row.Notes...)
	}
	if ask.Depth != status.Brief {
		for _, offer := range offers {
			child := status.Row{Label: offer.Title, Value: "Ready", Mark: status.Good}
			switch {
			case !offer.Ready:
				child.Value, child.Mark = "Not signed in", status.Off
				child.Notes = []string{"Sign in to " + offer.Label + " in /providers."}
			case !offer.Expires.IsZero():
				child.Value = "Ready, current token valid until " + offer.Expires.Local().Format(time.DateTime)
			}
			row.Rows = append(row.Rows, child)
		}
	}
	return []status.Section{{Name: status.Server, Rows: []status.Row{row}}}
}
