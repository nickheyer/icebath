package terminal

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/terminal/sandbox"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const (
	// egressNetwork is the internal Docker network isolating proxy-only sandboxes from direct internet and LAN access.
	egressNetwork = sandbox.EgressNetwork
	// Forwarder container name prefix and labels. The spec label fingerprints the forwarder's command and settings, so a forwarder made
	// for other settings is replaced rather than reused.
	egressRelayPrefix = "icebath-egress-relay-"
	egressRelayLabel  = "icebath-egress-relay"
	egressPortLabel   = "icebath-egress-port"
	egressSpecLabel   = "icebath-egress-spec"
	// relayReady is the line the forwarder prints once it listens on both ports and has reached the key proxy.
	relayReady = "icebath relay: forwarding to "
	// relayWait bounds how long the forwarder may take to reach the key proxy and listen.
	relayWait = 20 * time.Second
)

// relayScript relays the two proxy TCP ports ($1 and $2) from the internal egress network to the key proxy on this computer. At start it
// connects to the tunnel port on each host alias after them in turn and forwards both ports to the first one that accepts, printing
// relayReady once both listeners are up; when none accepts it explains on stderr and exits with code 1. Each variant (python3, node,
// socat) keeps a connection open until both directions finish, passing a half-close from either side on, and drops the other side when
// one fails. It exits with code 127 when the image has none of them.
const relayScript = `if command -v python3 >/dev/null 2>&1; then
exec python3 -c '
import asyncio, socket, sys
ports = [int(sys.argv[1]), int(sys.argv[2])]
hosts = sys.argv[3:]
def reach():
    for host in hosts:
        try:
            socket.create_connection((host, ports[0]), timeout=3).close()
            return host
        except OSError:
            pass
    return None
upstream = reach()
if upstream is None:
    sys.stderr.write("icebath relay: cannot reach the key proxy on port %d at %s\n" % (ports[0], ", ".join(hosts)))
    sys.exit(1)
async def pipe(r, w):
    try:
        while chunk := await r.read(65536):
            w.write(chunk)
            await w.drain()
        if w.can_write_eof():
            w.write_eof()
    except Exception:
        w.close()
async def handle(cr, cw, port):
    try:
        ur, uw = await asyncio.open_connection(upstream, port)
    except Exception:
        cw.close()
        return
    try:
        await asyncio.gather(pipe(cr, uw), pipe(ur, cw))
    finally:
        cw.close()
        uw.close()
async def main():
    servers = [await asyncio.start_server(lambda r, w, p=p: handle(r, w, p), "0.0.0.0", p) for p in ports]
    print("icebath relay: forwarding to " + upstream, flush=True)
    await asyncio.gather(*(s.serve_forever() for s in servers))
asyncio.run(main())
' "$@"
elif command -v node >/dev/null 2>&1; then
exec node -e '
const net = require("net");
const ports = process.argv.slice(1, 3).map(Number);
const hosts = process.argv.slice(3);
const reach = (i, done) => {
  if (i >= hosts.length) {
    done(null);
    return;
  }
  const probe = net.connect({port: ports[0], host: hosts[i], timeout: 3000});
  probe.once("connect", () => {
    probe.destroy();
    done(hosts[i]);
  });
  probe.once("timeout", () => probe.destroy(new Error("timeout")));
  probe.once("error", () => reach(i + 1, done));
};
reach(0, (upstream) => {
  if (!upstream) {
    process.stderr.write("icebath relay: cannot reach the key proxy on port " + ports[0] + " at " + hosts.join(", ") + "\n");
    process.exit(1);
  }
  let listening = 0;
  for (const port of ports) {
    net.createServer({allowHalfOpen: true}, (c) => {
      const u = net.connect({port: port, host: upstream, allowHalfOpen: true});
      c.on("error", () => u.destroy());
      u.on("error", () => c.destroy());
      c.pipe(u);
      u.pipe(c);
    }).listen(port, "0.0.0.0", () => {
      listening += 1;
      if (listening === ports.length) {
        console.log("icebath relay: forwarding to " + upstream);
      }
    });
  }
});
' "$@"
elif command -v socat >/dev/null 2>&1; then
tunnel=$1
plain=$2
shift 2
upstream=
for host do
if socat -u /dev/null TCP:"$host":"$tunnel",connect-timeout=3 >/dev/null 2>&1; then
upstream=$host
break
fi
done
if [ -z "$upstream" ]; then
hosts=$(printf '%s, ' "$@")
echo "icebath relay: cannot reach the key proxy on port $tunnel at ${hosts%, }" >&2
exit 1
fi
socat -t 86400 TCP-LISTEN:"$plain",fork,reuseaddr TCP:"$upstream":"$plain" &
echo "icebath relay: forwarding to $upstream"
exec socat -t 86400 TCP-LISTEN:"$tunnel",fork,reuseaddr TCP:"$upstream":"$tunnel"
else
exit 127
fi`

// run runs the engine with args for the shared sandbox network helpers.
func (e engine) run(ctx context.Context, timeout time.Duration, args ...string) (string, string, int, error) {
	captured, err := e.capture(ctx, timeout, args...)
	if err != nil {
		return "", "", 0, err
	}
	return captured.Stdout, captured.Stderr, captured.Code, nil
}

// podman reports whether the engine is Podman.
func (e engine) podman() bool {
	return runtimeName(e.program) == "Podman"
}

// relayName returns the forwarder container name for proxy port.
func relayName(port int) string {
	return egressRelayPrefix + strconv.Itoa(port)
}

// relaySpec describes the forwarder container for one proxy port.
type relaySpec struct {
	// name is the container name, image its image, and bridge the default bridge network it joins to reach this computer.
	name, image, bridge string
	port                int
	// snap is set when the engine runs as a snap, which refuses --init and no-new-privileges.
	snap bool
	// podman is set for a Podman engine, which defines host.containers.internal itself and may not know host-gateway.
	podman bool
}

// newRelaySpec returns the forwarder spec for proxy port on docker.
func newRelaySpec(docker engine, image string, port int, snap bool) relaySpec {
	return relaySpec{name: relayName(port), image: image, bridge: sandbox.DefaultBridge(docker.program), port: port, snap: snap,
		podman: docker.podman()}
}

// hosts returns the host aliases the forwarder tries, in order. Docker defines host.docker.internal through --add-host and host-gateway,
// and Podman defines host.containers.internal itself; the other name follows for an engine that defines only that one.
func (s relaySpec) hosts() []string {
	if s.podman {
		return []string{"host.containers.internal", "host.docker.internal"}
	}
	return []string{"host.docker.internal", "host.containers.internal"}
}

// command returns the forwarder's create flags, image, and command, without its labels.
func (s relaySpec) command() []string {
	args := []string{"--network", egressNetwork}
	if !s.podman {
		args = append(args, "--add-host", "host.docker.internal:host-gateway")
	}
	args = append(args, "--cap-drop", "ALL", "--read-only", "--entrypoint", "/bin/sh")
	if !s.snap {
		args = append(args, "--security-opt", "no-new-privileges", "--init")
	}
	args = append(args, s.image, "-c", relayScript, "--", strconv.Itoa(s.port), strconv.Itoa(s.port+1))
	return append(args, s.hosts()...)
}

// fingerprint returns a digest of the forwarder's command, so a forwarder created with different settings or script is not reused.
func (s relaySpec) fingerprint() string {
	sum := sha256.Sum256([]byte(strings.Join(s.command(), "\x00")))
	return hex.EncodeToString(sum[:])[:24]
}

// createArgs builds the docker create arguments for the forwarder container.
func (s relaySpec) createArgs() []string {
	labels := []string{"create", "--name", s.name, "--label", egressRelayLabel + "=1", "--label", egressPortLabel + "=" + strconv.Itoa(s.port),
		"--label", egressSpecLabel + "=" + s.fingerprint()}
	return append(labels, s.command()...)
}

// inspectedRelay parses container state, labels, and attached networks from docker inspect JSON.
type inspectedRelay struct {
	State struct {
		Running  bool `json:"Running"`
		ExitCode int  `json:"ExitCode"`
	} `json:"State"`
	Config struct {
		Labels map[string]string `json:"Labels"`
	} `json:"Config"`
	NetworkSettings struct {
		Networks map[string]any `json:"Networks"`
	} `json:"NetworkSettings"`
}

// relayRunningOnBoth reports whether inspectRaw describes a running forwarder made from spec and attached to both icebath-egress and the
// default bridge.
func relayRunningOnBoth(inspectRaw string, spec relaySpec) bool {
	var list []inspectedRelay
	if err := json.Unmarshal([]byte(inspectRaw), &list); err != nil || len(list) == 0 {
		return false
	}
	c := list[0]
	if !c.State.Running || c.Config.Labels[egressPortLabel] != strconv.Itoa(spec.port) || c.Config.Labels[egressSpecLabel] != spec.fingerprint() {
		return false
	}
	_, onEgress := c.NetworkSettings.Networks[egressNetwork]
	_, onBridge := c.NetworkSettings.Networks[spec.bridge]
	return onEgress && onBridge
}

// isDesktop caches whether docker runs inside a VM that forwards to this computer's loopback (Docker Desktop on macOS, Windows, or Linux,
// or Podman machine).
func (r *registrant) isDesktop(ctx context.Context, docker engine) bool {
	if runtime.GOOS == "darwin" || runtime.GOOS == "windows" {
		return true
	}
	daemon := docker.daemon()
	r.mu.Lock()
	known := r.desktop[daemon]
	r.mu.Unlock()
	if known.known {
		return known.ok
	}
	desktop := sandbox.DesktopEngine(sandbox.EngineOS(ctx, docker.run), runtime.GOOS)
	r.mu.Lock()
	if r.desktop == nil {
		r.desktop = map[string]probe{}
	}
	r.desktop[daemon] = probe{known: true, ok: desktop}
	r.mu.Unlock()
	return desktop
}

// ensureEgressNetwork returns the gateway of the internal icebath-egress network, creating it when missing. It asks the engine every time,
// so a network removed or recreated on another subnet since the last sandbox is picked up rather than remembered.
func (r *registrant) ensureEgressNetwork(ctx context.Context, docker engine) (string, error) {
	r.egressMu.Lock()
	defer r.egressMu.Unlock()
	return sandbox.EnsureEgress(ctx, docker.run, docker.program)
}

// startRelayContainer creates, connects to the default bridge, and starts the forwarder container, then waits until it reports that it
// reached the key proxy, returning the forwarder's exit code when it stopped instead.
func startRelayContainer(ctx context.Context, docker engine, spec relaySpec) (exitCode int, err error) {
	if sandbox.Default(spec.image) {
		if err := sandbox.Ensure(ctx, docker.program, docker.env, spec.image, buildLog); err != nil {
			return 0, err
		}
	} else if !imageReady(ctx, docker, spec.image, spec.image) {
		return 0, fmt.Errorf("forwarder image %s is not available", spec.image)
	}
	_, _ = docker.capture(ctx, 10*time.Second, "rm", "-f", spec.name)
	created, err := docker.capture(ctx, 30*time.Second, spec.createArgs()...)
	if err != nil {
		return 0, err
	}
	if created.Code != 0 {
		return created.Code, errors.New(strs.Filled(strs.Line(created.Stderr), fmt.Sprintf("docker create exited with code %d", created.Code)))
	}
	cleanup := func() {
		_, _ = docker.capture(context.Background(), 10*time.Second, "rm", "-f", spec.name)
	}
	bridge := spec.bridge
	connected, err := docker.capture(ctx, 15*time.Second, "network", "connect", bridge, spec.name)
	if err != nil {
		cleanup()
		return 0, err
	}
	if connected.Code != 0 {
		cleanup()
		return connected.Code, errors.New(strs.Filled(strs.Line(connected.Stderr), fmt.Sprintf("docker network connect %s exited with code %d", bridge, connected.Code)))
	}
	started, err := docker.capture(ctx, 20*time.Second, "start", spec.name)
	if err != nil {
		cleanup()
		return 0, err
	}
	if started.Code != 0 {
		cleanup()
		return started.Code, errors.New(strs.Filled(strs.Line(started.Stderr), fmt.Sprintf("docker start exited with code %d", started.Code)))
	}
	deadline := time.Now().Add(relayWait)
	var checked *terminal.Captured
	for {
		checked, err = docker.capture(ctx, 10*time.Second, "inspect", spec.name)
		if err != nil || checked.Code != 0 {
			cleanup()
			return 0, errors.New("could not inspect forwarder container after start")
		}
		if !relayRunningOnBoth(checked.Stdout, spec) {
			break
		}
		if logs, err := docker.capture(ctx, 5*time.Second, "logs", spec.name); err == nil && strings.Contains(logs.Stdout+logs.Stderr, relayReady) {
			return 0, nil
		}
		if time.Now().After(deadline) {
			cleanup()
			return 0, fmt.Errorf("forwarder did not reach the key proxy within %s", relayWait)
		}
		select {
		case <-ctx.Done():
			cleanup()
			return 0, ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
	var list []inspectedRelay
	code := 1
	if json.Unmarshal([]byte(checked.Stdout), &list) == nil && len(list) > 0 && !list[0].State.Running {
		code = list[0].State.ExitCode
	}
	detail := ""
	if logs, err := docker.capture(ctx, 5*time.Second, "logs", "--tail", "20", spec.name); err == nil {
		detail = strs.Line(strings.TrimSpace(logs.Stderr + " " + logs.Stdout))
	}
	cleanup()
	if detail == "" {
		detail = fmt.Sprintf("forwarder exited immediately with code %d", code)
	}
	return code, errors.New(detail)
}

// ensureEgressRelay starts the forwarder container for the proxy port, attached to both icebath-egress and the default bridge, or reuses
// one already running from the same spec. It is safe to call repeatedly and concurrently.
func (r *registrant) ensureEgressRelay(ctx context.Context, docker engine, image string, port int, snap bool) (string, error) {
	r.egressMu.Lock()
	defer r.egressMu.Unlock()
	spec := newRelaySpec(docker, image, port, snap)
	if checked, err := docker.capture(ctx, 10*time.Second, "inspect", spec.name); err == nil && checked.Code == 0 && relayRunningOnBoth(checked.Stdout, spec) {
		return spec.name, nil
	}
	code, err := startRelayContainer(ctx, docker, spec)
	if err != nil && code == 127 && image != sandbox.Image {
		spec = newRelaySpec(docker, sandbox.Image, port, snap)
		_, err = startRelayContainer(ctx, docker, spec)
	}
	if err != nil {
		return "", err
	}
	log.Info().Str("relay", spec.name).Str("network", egressNetwork).Int("port", port).Msg("Started the key proxy forwarder")
	return spec.name, nil
}

// tcpReachable reports whether host:port accepts TCP connections within a short timeout.
func tcpReachable(host string, port int) bool {
	conn, err := httpx.Dialing(&net.Dialer{Timeout: 500 * time.Millisecond})(context.Background(), "tcp", net.JoinHostPort(host, strconv.Itoa(port)))
	if err != nil {
		return false
	}
	conn.Close()
	return true
}

// prepareEgress sets up the internal proxy-only network and returns where its sandboxes reach the key proxy: the network gateway, where
// the proxy listens on native Linux, or the forwarder container on macOS, Windows, desktop VMs, and engines whose gateway is not an
// address of this computer. It decides through sandbox.Relayed exactly as the key proxy decides where to listen.
func (r *registrant) prepareEgress(ctx context.Context, docker engine, o *options, proxy terminal.Proxy) (egressTarget, error) {
	gw, err := r.ensureEgressNetwork(ctx, docker)
	if err != nil {
		return egressTarget{}, err
	}
	desktop := r.isDesktop(ctx, docker)
	relayed, err := sandbox.Relayed(runtime.GOOS, desktop, gw)
	if err != nil {
		return egressTarget{}, fmt.Errorf("Key proxy cannot tell how Docker sandboxes reach it: %w", err)
	}
	if !relayed {
		if !tcpReachable(gw, proxy.Port) {
			return egressTarget{}, fmt.Errorf("The key proxy is not listening on the %s network gateway %s:%d. Run /egress setup, then /egress restart.",
				egressNetwork, gw, proxy.Port)
		}
		return egressTarget{network: egressNetwork, host: gw}, nil
	}
	relay, err := r.ensureEgressRelay(ctx, docker, o.image, proxy.Port, o.snap)
	if err == nil {
		return egressTarget{network: egressNetwork, host: relay}, nil
	}
	if desktop {
		return egressTarget{}, fmt.Errorf("Key proxy requires the proxy-only network forwarder, but it could not start: %w", err)
	}
	return egressTarget{}, fmt.Errorf("Key proxy requires the proxy-only network forwarder, but it could not start: %w. The %s gateway %s is not an "+
		"address of this computer, as with a rootless or remote engine, so sandboxes can reach the key proxy only through the engine's "+
		"host alias. Use Docker or Podman running as root, or Docker Desktop, or turn off proxy.enforce_on_docker in /settings to start "+
		"sandboxes without the proxy.", err, egressNetwork, gw)
}

// hostTarget returns how a sandbox outside the proxy-only network reaches the key proxy: host.docker.internal mapped to the host gateway on
// Docker, or host.containers.internal, which Podman defines itself. On native Linux, where the proxy listens on the engine's default bridge
// gateway, reachable is false, with a warning logged, when the proxy does not answer there, so the sandbox starts without the proxy as
// proxy.enforce_on_docker off allows. A sandbox without network access needs no check.
func (r *registrant) hostTarget(ctx context.Context, docker engine, proxy terminal.Proxy, network bool) (target egressTarget, reachable bool) {
	target = egressTarget{host: "host.docker.internal", hosts: []string{"--add-host", "host.docker.internal:host-gateway"}}
	if docker.podman() {
		target = egressTarget{host: "host.containers.internal"}
	}
	if !network || r.isDesktop(ctx, docker) {
		return target, true
	}
	gateway := sandbox.DefaultGateway(ctx, docker.run, docker.program)
	local := false
	if gateway != "" {
		local, _ = sandbox.HostAddress(gateway)
	}
	if !local || !tcpReachable(gateway, proxy.Port) {
		log.Warn().Str("gateway", gateway).Int("port", proxy.Port).Msg("The key proxy is not listening on the default bridge gateway of the " +
			"container engine, where Docker sandboxes look for it. The sandbox starts without the proxy (enforce_on_docker=false). Run " +
			"/egress setup so the proxy listens there.")
		return egressTarget{}, false
	}
	return target, true
}
