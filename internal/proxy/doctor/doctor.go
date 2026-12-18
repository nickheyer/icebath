package doctor

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/internal/proxy"
	proxyconfig "github.com/nickheyer/icebath/v2/internal/proxy/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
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
			Detail: strs.Full(standing.Problem), Fix: "Choose another Address or Upstream under Sign-in proxy in settings, or turn the " +
				"proxy off with /" + proxyconfig.Name + " stop."}), nil
	}
	finding := doctor.Finding{Status: doctor.Good, Text: "Sign-in proxy is listening", Detail: "http://" + standing.Address + "/v1"}
	if !standing.Local {
		if standing.Key != "" {
			finding = doctor.Finding{Status: doctor.Good, Text: "Sign-in proxy is listening on the network with an access key", Key: "remote",
				Detail: "http://" + standing.Address + "/v1, key (" + proxyconfig.KeyVariable + "): " + standing.Key +
					" (send as Authorization: Bearer <key> or X-Api-Key: <key>)"}
		} else {
			finding = doctor.Finding{Status: doctor.Warn, Text: "Sign-in proxy is reachable from the network without an access key", Key: "remote",
				Detail: standing.Address, Fix: "Restart the sign-in proxy to generate " + proxyconfig.KeyVariable + ", or set Address under Sign-in proxy to " +
					proxyconfig.DefaultAddress + "."}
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
