package sandbox

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// EgressNetwork is the internal container network that isolates proxy-only sandboxes from direct internet and LAN access.
const EgressNetwork = "icebath-egress"

// Run runs the container engine with args under timeout and returns its output and exit code, or an error when it could not run.
type Run func(ctx context.Context, timeout time.Duration, args ...string) (stdout, stderr string, code int, err error)

// sharedSpace is the CGNAT block a bridge gateway may use alongside private space, and reservedSpace the "this network" and reserved
// blocks it may not. They are parsed on first use.
var (
	sharedSpace   = sync.OnceValue(func() netip.Prefix { return netip.MustParsePrefix("100.64.0.0/10") })
	reservedSpace = sync.OnceValue(func() []netip.Prefix {
		return []netip.Prefix{netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("240.0.0.0/4")}
	})
)

// BridgeGateway reports whether addr is a private or CGNAT IPv4 address a container bridge network can use as its gateway.
func BridgeGateway(addr netip.Addr) bool {
	if !addr.IsValid() || !addr.Is4() {
		return false
	}
	global := !sharedSpace().Contains(addr) && !addr.IsPrivate()
	odd := slices.ContainsFunc(reservedSpace(), func(p netip.Prefix) bool { return p.Contains(addr) })
	return !addr.IsUnspecified() && !addr.IsLoopback() && !addr.IsMulticast() && !addr.IsLinkLocalUnicast() && !odd && !global
}

// networkSubnet is an IPAM entry in Docker (IPAM.Config) or Podman (subnets) network inspect JSON.
type networkSubnet struct {
	Subnet  string `json:"Subnet"`
	Gateway string `json:"Gateway"`
}

// inspectedNetwork is one network in Docker or Podman network inspect JSON.
type inspectedNetwork struct {
	Name     string `json:"Name"`
	Internal bool   `json:"Internal"`
	IPAM     struct {
		Config []networkSubnet `json:"Config"`
	} `json:"IPAM"`
	Subnets []networkSubnet `json:"subnets"`
}

// entries returns the network's IPAM entries in both formats.
func (n inspectedNetwork) entries() []networkSubnet {
	return append(slices.Clone(n.IPAM.Config), n.Subnets...)
}

// ParseNetwork reads the first network in Docker or Podman network inspect JSON and returns its gateway (the first listed IPv4 gateway a
// bridge can use, or else the first address of an IPv4 subnet that is), whether it is internal, its IPv4 subnets, and whether a network
// was present.
func ParseNetwork(raw string) (gateway string, internal bool, subnets []netip.Prefix, ok bool) {
	var list []inspectedNetwork
	if err := json.Unmarshal([]byte(raw), &list); err != nil || len(list) == 0 {
		return "", false, nil, false
	}
	entry := list[0]
	for _, cfg := range entry.entries() {
		if p, err := netip.ParsePrefix(strings.TrimSpace(cfg.Subnet)); err == nil && p.Addr().Is4() {
			subnets = append(subnets, p.Masked())
		}
		if gateway == "" && cfg.Gateway != "" {
			if addr, err := netip.ParseAddr(strings.TrimSpace(cfg.Gateway)); err == nil && BridgeGateway(addr) {
				gateway = addr.String()
			}
		}
	}
	if gateway == "" {
		for _, p := range subnets {
			if candidate := p.Addr().Next(); p.Contains(candidate) && BridgeGateway(candidate) {
				gateway = candidate.String()
				break
			}
		}
	}
	return gateway, entry.Internal, subnets, true
}

// Subnets returns the IPv4 subnets of every network in Docker or Podman network inspect JSON.
func Subnets(raw string) []netip.Prefix {
	var list []inspectedNetwork
	if err := json.Unmarshal([]byte(raw), &list); err != nil {
		return nil
	}
	var out []netip.Prefix
	for _, entry := range list {
		for _, cfg := range entry.entries() {
			if p, err := netip.ParsePrefix(strings.TrimSpace(cfg.Subnet)); err == nil && p.Addr().Is4() {
				out = append(out, p.Masked())
			}
		}
	}
	return out
}

// PickSubnet returns the first private /24 IPv4 subnet, with its .1 gateway, that overlaps none of used.
func PickSubnet(used []netip.Prefix) (netip.Prefix, netip.Addr, bool) {
	free := func(candidate netip.Prefix) (netip.Prefix, netip.Addr, bool) {
		if slices.ContainsFunc(used, func(p netip.Prefix) bool { return p.Overlaps(candidate) }) {
			return netip.Prefix{}, netip.Addr{}, false
		}
		gw := candidate.Addr().Next()
		if !BridgeGateway(gw) {
			return netip.Prefix{}, netip.Addr{}, false
		}
		return candidate, gw, true
	}
	for second := byte(28); second <= 31; second++ {
		for third := range 256 {
			if subnet, gw, ok := free(netip.PrefixFrom(netip.AddrFrom4([4]byte{172, second, byte(third), 0}), 24)); ok {
				return subnet, gw, true
			}
		}
	}
	for second := byte(200); second <= 254; second++ {
		for third := range 256 {
			if subnet, gw, ok := free(netip.PrefixFrom(netip.AddrFrom4([4]byte{10, second, byte(third), 0}), 24)); ok {
				return subnet, gw, true
			}
		}
	}
	return netip.Prefix{}, netip.Addr{}, false
}

// HostPrefixes returns the IPv4 prefixes of this computer's network interfaces.
func HostPrefixes() []netip.Prefix {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil
	}
	var out []netip.Prefix
	for _, a := range addrs {
		ipnet, ok := a.(*net.IPNet)
		if !ok {
			continue
		}
		if addr, ok := netip.AddrFromSlice(ipnet.IP.To4()); ok {
			ones, _ := ipnet.Mask.Size()
			out = append(out, netip.PrefixFrom(addr, ones).Masked())
		}
	}
	return out
}

// HostAddress reports whether ip is an address of one of this computer's network interfaces, so a listener here can bind it. It fails
// when ip is not an IP address or the interfaces cannot be listed.
func HostAddress(ip string) (bool, error) {
	target, err := netip.ParseAddr(strings.TrimSpace(ip))
	if err != nil {
		return false, fmt.Errorf("%q is not an IP address", ip)
	}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return false, fmt.Errorf("could not list this computer's network addresses: %w", err)
	}
	target = target.Unmap().WithZone("")
	for _, a := range addrs {
		if ipnet, ok := a.(*net.IPNet); ok {
			if addr, ok := netip.AddrFromSlice(ipnet.IP); ok && addr.Unmap() == target {
				return true, nil
			}
		}
	}
	return false, nil
}

// EngineOS returns the operating system the container engine reports, or "" when it cannot be asked or does not say, as with Podman.
func EngineOS(ctx context.Context, run Run) string {
	stdout, _, code, err := run(ctx, 10*time.Second, "info", "--format", "{{.OperatingSystem}}")
	if err != nil || code != 0 {
		return ""
	}
	return strings.TrimSpace(stdout)
}

// DesktopEngine reports whether a container engine runs in a VM that forwards host.docker.internal to this computer's loopback, given
// the operating system the engine reports and goos: always on macOS and Windows, where Docker Desktop and Podman machine run, and under
// Docker Desktop on Linux.
func DesktopEngine(operatingSystem, goos string) bool {
	return goos == "darwin" || goos == "windows" || strings.Contains(strings.ToLower(operatingSystem), "docker desktop")
}

// Relayed reports whether sandboxes on the egress network reach the key proxy through the forwarder container, with the proxy listening
// on loopback, rather than at the network gateway: on macOS and Windows, under a desktop VM, and whenever the gateway is not an address
// of this computer, as with a rootless engine, whose networks live in its own network namespace, or a remote engine. The key proxy and
// the Docker sandbox backend both decide through Relayed, so the proxy listens where sandboxes look for it.
func Relayed(goos string, desktop bool, gateway string) (bool, error) {
	if goos != "linux" || desktop {
		return true, nil
	}
	local, err := HostAddress(gateway)
	if err != nil {
		return false, fmt.Errorf("could not tell whether the %s gateway %s belongs to this computer: %w", EgressNetwork, gateway, err)
	}
	return !local, nil
}

// DefaultBridge returns the name of the default bridge network of the Docker or Podman program.
func DefaultBridge(program string) string {
	if Podman(program) {
		return "podman"
	}
	return "bridge"
}

// DefaultGateway returns the gateway of the engine's default bridge network, which host-gateway and host.containers.internal name on a
// rootful engine, or "" when the engine cannot report a usable one. It keeps the bridge up first (see Anchor).
func DefaultGateway(ctx context.Context, run Run, program string) string {
	bridge := DefaultBridge(program)
	if err := Anchor(ctx, run, program, bridge); err != nil {
		log.Warn().Err(err).Str("network", bridge).Msg("Could not keep the default Podman network up")
	}
	stdout, _, code, err := run(ctx, 10*time.Second, "network", "inspect", bridge)
	if err != nil || code != 0 {
		return ""
	}
	gateway, _, _, _ := ParseNetwork(stdout)
	return gateway
}

// anchorLabel marks the Podman pods Anchor starts.
const anchorLabel = "icebath-anchor"

// Anchor keeps the bridge of network, and with it the gateway address, up on a Podman engine, which creates a network's bridge only
// while a container uses it: it starts an idle pod attached to network, whose infra container holds the bridge. Docker keeps its
// bridges up by itself, so Anchor does nothing for any other program.
func Anchor(ctx context.Context, run Run, program, network string) error {
	if !Podman(program) {
		return nil
	}
	name := anchorLabel + "-" + network
	if _, _, code, err := run(ctx, 10*time.Second, "pod", "exists", name); err != nil || code != 0 {
		_, stderr, code, err := run(ctx, 60*time.Second, "pod", "create", "--name", name, "--network", network, "--label", anchorLabel+"=1")
		if err != nil {
			return fmt.Errorf("could not create the pod that keeps the %s network up: %w", network, err)
		}
		if code != 0 && !strings.Contains(strings.ToLower(stderr), "already exists") {
			return fmt.Errorf("could not create the pod that keeps the %s network up: %s", network, strs.Filled(strs.Line(stderr), fmt.Sprintf("exit code %d", code)))
		}
	}
	_, stderr, code, err := run(ctx, 60*time.Second, "pod", "start", name)
	if err != nil {
		return fmt.Errorf("could not start the pod that keeps the %s network up: %w", network, err)
	}
	if code != 0 {
		return fmt.Errorf("could not start the pod that keeps the %s network up: %s", network, strs.Filled(strs.Line(stderr), fmt.Sprintf("exit code %d", code)))
	}
	return nil
}

// EnsureEgress returns the gateway of the internal egress network of the engine program, creating the network on a free private /24
// subnet when it is missing and keeping its bridge up (see Anchor). It refuses an existing network that is not internal or has no gateway
// a bridge can use.
func EnsureEgress(ctx context.Context, run Run, program string) (string, error) {
	gateway, err := egressGateway(ctx, run)
	if err != nil {
		return "", err
	}
	if err := Anchor(ctx, run, program, EgressNetwork); err != nil {
		log.Warn().Err(err).Str("network", EgressNetwork).Msg("Could not keep the Podman egress network up")
	}
	return gateway, nil
}

// egressGateway returns the gateway of the internal egress network, creating the network when it is missing.
func egressGateway(ctx context.Context, run Run) (string, error) {
	inspect := func() (string, bool, bool) {
		stdout, _, code, err := run(ctx, 10*time.Second, "network", "inspect", EgressNetwork)
		if err != nil || code != 0 {
			return "", false, false
		}
		gateway, internal, _, ok := ParseNetwork(stdout)
		return gateway, internal, ok
	}
	if gateway, internal, ok := inspect(); ok {
		switch {
		case !internal:
			return "", fmt.Errorf("Docker network %s already exists without --internal isolation. Remove it with `docker network rm %s` and try again.",
				EgressNetwork, EgressNetwork)
		case gateway == "":
			return "", fmt.Errorf("Docker network %s does not have a valid private IPv4 gateway. Remove it with `docker network rm %s` and try again.",
				EgressNetwork, EgressNetwork)
		}
		return gateway, nil
	}
	subnet, gateway, ok := PickSubnet(append(engineSubnets(ctx, run), HostPrefixes()...))
	if !ok {
		return "", fmt.Errorf("Could not find a free private /24 subnet for the %s network.", EgressNetwork)
	}
	_, stderr, code, err := run(ctx, 15*time.Second, "network", "create", "--internal", "--subnet", subnet.String(), "--gateway", gateway.String(),
		EgressNetwork)
	if err != nil {
		return "", fmt.Errorf("Could not create Docker network %s: %w", EgressNetwork, err)
	}
	if code != 0 {
		if strings.Contains(strings.ToLower(stderr), "already exists") {
			if existing, internal, ok := inspect(); ok && internal && existing != "" {
				return existing, nil
			}
		}
		return "", fmt.Errorf("Could not create Docker network %s: %s", EgressNetwork, strs.Filled(strs.Line(stderr), fmt.Sprintf("exit code %d", code)))
	}
	log.Info().Str("network", EgressNetwork).Str("subnet", subnet.String()).Str("gateway", gateway.String()).Msg("Created internal Docker egress network")
	return gateway.String(), nil
}

// engineSubnets returns the IPv4 subnets of every network the engine has.
func engineSubnets(ctx context.Context, run Run) []netip.Prefix {
	listed, _, code, err := run(ctx, 10*time.Second, "network", "ls", "-q")
	if err != nil || code != 0 {
		return nil
	}
	ids := strings.Fields(listed)
	if len(ids) == 0 {
		return nil
	}
	inspected, _, code, err := run(ctx, 10*time.Second, append([]string{"network", "inspect"}, ids...)...)
	if err != nil || code != 0 {
		return nil
	}
	return Subnets(inspected)
}
