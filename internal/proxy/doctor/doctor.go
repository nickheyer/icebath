package doctor

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	"github.com/lotekrelay/icebath/v2/internal/proxy"
	proxyconfig "github.com/lotekrelay/icebath/v2/internal/proxy/config"
	proxyserver "github.com/lotekrelay/icebath/v2/internal/proxy/server"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type checks struct {
	proxy *proxy.Proxy
}

// Register adds the sign-in proxy check to the doctor.
func Register(host *doctor.Doctor, px *proxy.Proxy) {
	host.Register(checks{proxy: px})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{{Name: "signin_proxy.listen", Title: "Sign-in proxy", Area: doctor.AreaNetwork, Order: 62, Run: c.listen}}
}

// listen checks that a proxy that is on listens on a local address and has a ready sign-in for its upstream.
func (c checks) listen(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	standing := c.proxy.Standing(cfg)
	if !standing.On {
		return nil, nil
	}
	findings := []doctor.Finding{{Status: doctor.Note, Text: "Apps on this computer can use your provider sign-in through the sign-in proxy",
		Key: "terms", Detail: proxyconfig.Notice}}
	if !standing.Listening {
		return append(findings, doctor.Finding{Status: doctor.Fail, Text: "Sign-in proxy is on but not listening", Key: "down",
			Detail: strs.Full(standing.Problem), Fix: "Choose another address with /settings signin_proxy.address or another upstream " +
				"with /" + proxyconfig.Name + " upstream <upstream>, or turn the proxy off with /" + proxyconfig.Name + " stop."}), nil
	}
	finding := doctor.Finding{Status: doctor.Good, Text: "Sign-in proxy is listening", Detail: proxyserver.BaseURL(standing.Address)}
	if !standing.Local {
		if standing.Key != "" {
			finding = doctor.Finding{Status: doctor.Good, Text: "Sign-in proxy is listening on the network with an access key", Key: "remote",
				Detail: proxyserver.BaseURL(standing.Address) + ", key in " + proxyconfig.KeyVariable + " (/" + proxyconfig.Name +
					" status shows it to a client on this computer)"}
		} else {
			finding = doctor.Finding{Status: doctor.Warn, Text: "Sign-in proxy is reachable from the network without an access key", Key: "remote",
				Detail: standing.Address, Fix: "Run /" + proxyconfig.Name + " stop and /" + proxyconfig.Name + " start confirm to generate " +
					proxyconfig.KeyVariable + ", or set /settings signin_proxy.address to " + proxyconfig.DefaultAddress + "."}
		}
	}
	findings = append(findings, finding)
	for _, offer := range c.proxy.Offers(cfg) {
		if offer.Name == standing.Upstream.Name && !offer.Ready {
			findings = append(findings, doctor.Finding{Status: doctor.Fail, Text: "Sign-in proxy has no ready " + offer.Title + " sign-in",
				Key: "signin", Fix: "Sign in to " + offer.Label + " in /providers."})
		}
	}
	return findings, nil
}
