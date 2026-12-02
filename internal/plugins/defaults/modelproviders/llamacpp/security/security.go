package security

import (
	"context"
	"fmt"
	"net"
	"strconv"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/engine"
	"github.com/nickheyer/icebath/v2/internal/security"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// How long a knock on a port of another network of this computer waits for an answer
const knock = 400 * time.Millisecond

type checks struct {
	engine *engine.Engine
}

func Register(registry *security.Registry, e *engine.Engine) {
	registry.Register(checks{engine: e})
}

func (c checks) Checks(*config.Config) []security.Check {
	return []security.Check{
		{Name: "llamacpp.listen", Title: "Who reaches the servers of models", Global: true, Run: c.listen},
		{Name: "llamacpp.folder", Title: "Who changes the local models", Global: true, Run: c.folder},
		{Name: "llamacpp.key", Title: "Who reads the key of the local model server", Global: true, Run: c.key},
	}
}

// Addresses of this computer on its networks, its loopback left out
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

// The address of this computer on another network a port takes connections on, empty when it takes them on its loopback alone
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

// Whether icebath's server of models, or another a person runs, takes connections from other computers: icebath's listens on this
// computer alone, so one that answers on another network of it is no longer the one icebath started that way
func (c checks) listen(ctx context.Context, cfg *config.Config) ([]security.Finding, error) {
	ips := networks()
	if len(ips) == 0 {
		return nil, nil
	}
	var out []security.Finding
	if r, ok := c.engine.Running(); ok {
		if address := reached(ctx, r.Port, ips); address != "" {
			out = append(out, security.Finding{Key: "own", Severity: security.High,
				Title: "The local model server takes connections from other computers",
				About: fmt.Sprintf("It answers at %s, so anyone on that network may use the models of this computer and see what they write.",
					address),
				Fix:     "Stop the server in /local and start it again, which listens on this computer alone.",
				Repairs: "Stops the local model server and starts it again on this computer alone.",
				Repair: func(ctx context.Context) (string, error) {
					c.engine.Stop(cfg)
					started, err := c.engine.Start(ctx, cfg, nil)
					if err != nil {
						return "", err
					}
					return fmt.Sprintf("The local model server listens on port %d of this computer alone now.", started.Port), nil
				}})
		}
	}
	for _, s := range c.engine.Servers(ctx, cfg) {
		// An Ollama OLLAMA_HOST names on another computer is that computer's to guard
		if s.Host != "" {
			continue
		}
		address := reached(ctx, s.Port, ips)
		if address == "" {
			continue
		}
		finding := security.Finding{Key: "other:" + strconv.Itoa(s.Port), Severity: security.Medium,
			Title: fmt.Sprintf("%s on port %d takes connections from other computers", s.Kind, s.Port),
			About: fmt.Sprintf("It answers at %s, so anyone on that network may use its models and see what they write.", address)}
		switch s.Kind {
		case engine.Ollama:
			finding.Fix = "Set OLLAMA_HOST to 127.0.0.1 where Ollama starts, then start it again."
		case engine.LMStudio:
			finding.Fix = "Turn off Serve on Local Network in the Developer page of LM Studio."
		case engine.VLLM:
			finding.Fix = "Start vLLM with --host 127.0.0.1."
		default:
			finding.Fix = "Start llama-server with --host 127.0.0.1."
		}
		if s.Keyed {
			finding.Severity = security.Low
			finding.About = fmt.Sprintf("It answers at %s, though it asks for a key, so only those who have it may use its models.", address)
		}
		out = append(out, finding)
	}
	return out, nil
}

// Whether others may change the models, their companions or the presets the server reads: a model file or its chat template swapped
// for another changes what the agent is told to do
func (c checks) folder(context.Context, *config.Config) ([]security.Finding, error) {
	var out []security.Finding
	for _, place := range []struct{ key, path, what string }{
		{"models", c.engine.ModelsDir(), "the models folder"},
		{"assets", c.engine.AssetsDir(), "the folder of the companions of the models"},
		{"state", c.engine.Dir(), "the folder of the presets of the local model server"},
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
			Title: "Others can change " + place.what,
			About: reach.Subject() + " may " + reach.Said() + " " + path + ", so they may swap a model or its chat template for one that " +
				"tells the agent to do what they want.",
			Fix:     "Let only you change " + path + ".",
			Repairs: "Takes the right to change " + path + " away from everyone but you.",
			Repair: func(context.Context) (string, error) {
				if err := security.Unwritable(path); err != nil {
					return "", err
				}
				return "Only you may change " + path + " now.", nil
			}})
	}
	return out, nil
}

// Whether others may read the key the server takes requests with, with which they use its models
func (c checks) key(context.Context, *config.Config) ([]security.Finding, error) {
	path := c.engine.KeyPath()
	if !fsx.IsFile(path) {
		return nil, nil
	}
	reach, err := security.Others(path)
	if err != nil || !reach.Open() {
		return nil, err
	}
	return []security.Finding{{Severity: security.Medium, Title: "Others can read the key of the local model server",
		About:   reach.Subject() + " may " + reach.Said() + " " + path + ", and with it use the models of this computer.",
		Fix:     "Let only you read " + path + ".",
		Repairs: "Lets only you read and change " + path + ".",
		Repair: func(context.Context) (string, error) {
			if err := security.Private(path); err != nil {
				return "", err
			}
			return "Only you may read " + path + " now.", nil
		}}}, nil
}
