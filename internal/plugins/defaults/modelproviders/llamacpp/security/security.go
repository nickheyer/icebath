package security

import (
	"context"
	"fmt"
	"net"
	"strconv"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/engine"
	"github.com/lotekrelay/icebath/v2/internal/security"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

// knock is the TCP dial timeout when probing non-loopback interfaces.
const knock = 400 * time.Millisecond

type checks struct {
	engine *engine.Engine
}

func Register(registry *security.Registry, e *engine.Engine) {
	registry.Register(checks{engine: e})
}

func (c checks) Checks(*config.Config) []security.Check {
	return []security.Check{
		{Name: "llamacpp.listen", Title: "Local model server network exposure", Global: true, Run: c.listen},
		{Name: "llamacpp.folder", Title: "Local model file permissions", Global: true, Run: c.folder},
		{Name: "llamacpp.key", Title: "Local model server API key permissions", Global: true, Run: c.key},
	}
}

// networks returns non-loopback, non-link-local IP addresses on this host.
func networks() []string {
	addresses, err := net.InterfaceAddrs()
	if err != nil {
		return nil
	}
	var out []string
	for _, address := range addresses {
		ip, _, err := net.ParseCIDR(address.String())
		if err != nil || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() {
			continue
		}
		out = append(out, ip.String())
	}
	return out
}

// reached probes non-loopback IPs for a listening port and returns the first reachable address.
func reached(ctx context.Context, port int, ips []string) string {
	dial := httpx.Dialing(&net.Dialer{Timeout: knock})
	for _, ip := range ips {
		address := net.JoinHostPort(ip, strconv.Itoa(port))
		if conn, err := dial(ctx, "tcp", address); err == nil {
			conn.Close()
			return address
		}
	}
	return ""
}

// listen checks whether the managed server or any discovered unmanaged llama.cpp server is reachable on non-loopback interfaces.
func (c checks) listen(ctx context.Context, cfg *config.Config) ([]security.Finding, error) {
	ips := networks()
	if len(ips) == 0 {
		return nil, nil
	}
	var out []security.Finding
	if r, ok := c.engine.Running(); ok {
		if address := reached(ctx, r.Port, ips); address != "" {
			out = append(out, security.Finding{Key: "own", Severity: security.High,
				Title:   "Local model server accepts remote connections",
				About:   fmt.Sprintf("Listening on %s, allowing anyone on that network to access local models and outputs.", address),
				Fix:     "Run /llamacpp stop, then /llamacpp start, so the server binds to localhost only.",
				Repairs: "Restarts the local model server bound to localhost only.",
				Repair: func(ctx context.Context) (string, error) {
					c.engine.Stop(cfg)
					started, err := c.engine.Start(ctx, cfg, nil)
					if err != nil {
						return "", err
					}
					return fmt.Sprintf("Local model server is now listening on localhost port %d only.", started.Port), nil
				}})
		}
	}
	for _, s := range c.engine.Servers(ctx, cfg) {
		if s.Host != "" {
			continue
		}
		address := reached(ctx, s.Port, ips)
		if address == "" {
			continue
		}
		finding := security.Finding{Key: "other:" + strconv.Itoa(s.Port), Severity: security.Medium,
			Title: fmt.Sprintf("%s on port %d accepts remote connections", s.Kind, s.Port),
			About: fmt.Sprintf("Listening on %s, allowing anyone on that network to access its models and outputs.", address),
			Fix:   "Start llama-server with --host 127.0.0.1."}
		if s.Keyed {
			finding.Severity = security.Low
			finding.About = fmt.Sprintf("Listening on %s, though an API key is required for access.", address)
		}
		out = append(out, finding)
	}
	return out, nil
}

// folder checks whether other local users can modify models, assets, or server presets.
func (c checks) folder(context.Context, *config.Config) ([]security.Finding, error) {
	var out []security.Finding
	for _, place := range []struct{ key, path, what string }{
		{"models", c.engine.ModelsDir(), "models directory"},
		{"assets", c.engine.AssetsDir(), "model assets directory"},
		{"state", c.engine.Dir(), "local model presets directory"},
	} {
		if !fsx.IsDir(place.path) {
			continue
		}
		reach, err := security.Others(place.path)
		if err != nil {
			return nil, err
		}
		if !reach.Write {
			continue
		}
		path := place.path
		out = append(out, security.Finding{Key: place.key, Severity: security.High,
			Title:   "Other users can modify " + place.what,
			About:   reach.Subject() + " can " + reach.Said() + " " + path + ", allowing model or chat template tampering.",
			Fix:     "Restrict write access on " + path + " to your user.",
			Repairs: "Removes write access on " + path + " for other users.",
			Repair: func(context.Context) (string, error) {
				if err := security.Unwritable(path); err != nil {
					return "", err
				}
				return "Restricted write access on " + path + " to your user.", nil
			}})
	}
	return out, nil
}

// key checks whether other local users can read the server API key file.
func (c checks) key(context.Context, *config.Config) ([]security.Finding, error) {
	path := c.engine.KeyPath()
	if !fsx.IsFile(path) {
		return nil, nil
	}
	reach, err := security.Others(path)
	if err != nil || !reach.Open() {
		return nil, err
	}
	return []security.Finding{{Severity: security.Medium, Title: "Other users can read the local model server key",
		About:   reach.Subject() + " can " + reach.Said() + " " + path + " and use it to query local models.",
		Fix:     "Restrict access on " + path + " to your user.",
		Repairs: "Restricts read and write access on " + path + " to your user.",
		Repair: func(context.Context) (string, error) {
			if err := security.Private(path); err != nil {
				return "", err
			}
			return "Restricted access on " + path + " to your user.", nil
		}}}, nil
}
