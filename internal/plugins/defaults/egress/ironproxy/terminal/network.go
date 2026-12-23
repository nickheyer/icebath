package terminal

import (
	"context"
	"runtime"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/secrets"
	"github.com/lotekrelay/icebath/v2/internal/terminal/sandbox"
)

// keepListenUp makes sure host, the address iron-proxy is about to listen on, exists: a Podman engine creates the bridge that holds a
// network's gateway only while a container uses it, so after a restart the anchor pod of the network whose gateway is host is started
// again (see sandbox.Anchor). Loopback and addresses this computer already has need nothing.
func (e *Egress) keepListenUp(ctx context.Context, cfg *config.Config, host string) {
	if host == "" || host == "127.0.0.1" {
		return
	}
	if local, err := sandbox.HostAddress(host); err != nil || local {
		return
	}
	docker := e.Docker(cfg)
	if docker == "" {
		return
	}
	run := engineRun(docker, e.DockerEnv(cfg))
	for _, network := range []string{sandbox.EgressNetwork, sandbox.DefaultBridge(docker)} {
		stdout, _, code, err := run(ctx, 10*time.Second, "network", "inspect", network)
		if err != nil || code != 0 {
			continue
		}
		if gateway, _, _, _ := sandbox.ParseNetwork(stdout); gateway == host {
			if err := sandbox.Anchor(ctx, run, docker, network); err != nil {
				log.Warn().Err(err).Str("network", network).Msg("Could not bring up the network iron-proxy listens on")
			}
			return
		}
	}
}

// listenHost selects the proxy listen host from the platform, the Required setting, whether sandboxes reach the proxy through the
// forwarder container (relayed), the internal egress network gateway, and the engine's default bridge gateway.
func listenHost(goos string, enforce, relayed bool, egressGW, bridge string) string {
	if goos != "linux" || relayed {
		return "127.0.0.1"
	}
	if enforce && egressGW != "" {
		return egressGW
	}
	if bridge != "" {
		return bridge
	}
	return "127.0.0.1"
}

// engineRun returns a sandbox.Run that invokes the docker or podman program with env.
func engineRun(docker string, env map[string]string) sandbox.Run {
	return func(ctx context.Context, timeout time.Duration, args ...string) (string, string, int, error) {
		argv := append([]string{docker}, args...)
		out, err := secrets.Run(ctx, argv, env, timeout, docker, strings.Join(argv, " ")+" timed out", nil)
		return out.Stdout, out.Stderr, out.Code, err
	}
}

// listenFacts asks the container engine program, through run, for what decides the proxy listen host on Linux: whether sandboxes reach
// the proxy through the forwarder container, decided by sandbox.Relayed exactly as the Docker sandbox backend decides it; the internal
// egress network gateway when Required is on, created when missing; and otherwise the engine's default bridge gateway when it is an
// address of this computer.
func listenFacts(ctx context.Context, run sandbox.Run, program string, enforce bool) (relayed bool, gateway, bridge string) {
	if sandbox.DesktopEngine(sandbox.EngineOS(ctx, run), runtime.GOOS) {
		return true, "", ""
	}
	if enforce {
		found, err := sandbox.EnsureEgress(ctx, run, program)
		if err == nil {
			relayed, err = sandbox.Relayed(runtime.GOOS, false, found)
			switch {
			case err != nil:
				log.Warn().Err(err).Str("gateway", found).Msg("Binding iron-proxy to the egress network gateway")
			case relayed:
				log.Info().Str("gateway", found).Msg("The " + sandbox.EgressNetwork + " gateway is not an address of this computer, as with a " +
					"rootless or remote engine, so iron-proxy listens on loopback and Docker sandboxes reach it through the forwarder container.")
			}
			return relayed, found, ""
		}
		log.Warn().Err(err).Msg("Could not prepare the " + sandbox.EgressNetwork + " network for iron-proxy")
	}
	found := sandbox.DefaultGateway(ctx, run, program)
	if found == "" {
		return false, "", ""
	}
	local, err := sandbox.HostAddress(found)
	if err != nil || !local {
		log.Warn().Err(err).Str("gateway", found).Msg("The default bridge gateway of the container engine is not an address of this computer, " +
			"so iron-proxy cannot listen on it.")
		return false, "", ""
	}
	return false, "", found
}
