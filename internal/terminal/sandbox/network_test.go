package sandbox

import (
	"context"
	"net"
	"net/netip"
	"strings"
	"testing"
	"time"
)

// TestParseNetworkAndPickSubnet verifies Docker and Podman network inspect parsing, gateway validation, and free subnet selection.
func TestParseNetworkAndPickSubnet(t *testing.T) {
	dockerJSON := `[{"Name":"icebath-egress","Internal":true,"IPAM":{"Config":[{"Subnet":"172.28.4.0/24","Gateway":"172.28.4.1"}]}}]`
	gw, internal, subnets, ok := ParseNetwork(dockerJSON)
	if !ok || !internal || gw != "172.28.4.1" || len(subnets) != 1 || subnets[0].String() != "172.28.4.0/24" {
		t.Fatalf("docker parse = (%q, %v, %v, %v)", gw, internal, subnets, ok)
	}
	podmanJSON := `[{"name":"icebath-egress","internal":true,"subnets":[{"subnet":"172.29.2.0/24","gateway":"172.29.2.1"}]}]`
	gw, internal, subnets, ok = ParseNetwork(podmanJSON)
	if !ok || !internal || gw != "172.29.2.1" || len(subnets) != 1 || subnets[0].String() != "172.29.2.0/24" {
		t.Fatalf("podman parse = (%q, %v, %v, %v)", gw, internal, subnets, ok)
	}
	if gw, _, _, ok := ParseNetwork(`[{"Name":"n","IPAM":{"Config":[{"Subnet":"10.9.8.0/24","Gateway":"8.8.8.8"}]}}]`); !ok || gw != "10.9.8.1" {
		t.Fatalf("parse with a public gateway = (%q, %v), want the subnet's first address", gw, ok)
	}
	if _, _, _, ok := ParseNetwork(`[]`); ok {
		t.Fatal("ParseNetwork found a network in an empty list")
	}
	if got := Subnets(dockerJSON[:len(dockerJSON)-1] + "," + podmanJSON[1:]); len(got) != 2 {
		t.Fatalf("Subnets over two networks = %v, want both subnets", got)
	}
	if BridgeGateway(netip.MustParseAddr("8.8.8.8")) || BridgeGateway(netip.MustParseAddr("127.0.0.1")) || BridgeGateway(netip.MustParseAddr("240.0.0.1")) {
		t.Fatal("BridgeGateway accepted a public, loopback, or reserved address")
	}
	if !BridgeGateway(netip.MustParseAddr("172.28.0.1")) || !BridgeGateway(netip.MustParseAddr("100.64.0.1")) {
		t.Fatal("BridgeGateway rejected a private or CGNAT address")
	}
	used := []netip.Prefix{netip.MustParsePrefix("172.28.0.0/24"), netip.MustParsePrefix("172.28.1.0/24")}
	subnet, picked, ok := PickSubnet(used)
	if !ok || subnet.String() != "172.28.2.0/24" || picked.String() != "172.28.2.1" {
		t.Fatalf("PickSubnet = (%v, %v, %v), want (172.28.2.0/24, 172.28.2.1, true)", subnet, picked, ok)
	}
}

// TestRelayedDecidesFromThePlatformAndTheGatewayOwner verifies that sandboxes use the forwarder on macOS, Windows, and desktop VMs and
// whenever this computer does not own the egress gateway, and that a gateway that is no address is an error rather than a guess.
func TestRelayedDecidesFromThePlatformAndTheGatewayOwner(t *testing.T) {
	if !DesktopEngine("", "darwin") || !DesktopEngine("", "windows") || !DesktopEngine("Docker Desktop", "linux") || DesktopEngine("Ubuntu 24.04", "linux") {
		t.Fatal("unexpected DesktopEngine classification")
	}
	for _, c := range []struct {
		goos    string
		desktop bool
	}{{"darwin", false}, {"windows", false}, {"linux", true}} {
		if relayed, err := Relayed(c.goos, c.desktop, "172.28.0.1"); err != nil || !relayed {
			t.Errorf("Relayed(%s, desktop=%v) = %v, %v, want relayed", c.goos, c.desktop, relayed, err)
		}
	}
	if relayed, err := Relayed("linux", false, "100.127.255.1"); err != nil || !relayed {
		t.Errorf("Relayed with a gateway this computer does not own = %v, %v, want relayed", relayed, err)
	}
	if _, err := Relayed("linux", false, "not-an-address"); err == nil {
		t.Error("Relayed accepted a gateway that is not an address")
	}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range addrs {
		ipnet, ok := a.(*net.IPNet)
		if !ok {
			continue
		}
		owned := ipnet.IP.String()
		if local, err := HostAddress(owned); err != nil || !local {
			t.Errorf("HostAddress(%s) = %v, %v for an address of this computer", owned, local, err)
		}
		if ipnet.IP.To4() != nil {
			if relayed, err := Relayed("linux", false, owned); err != nil || relayed {
				t.Errorf("Relayed with gateway %s owned by this computer = %v, %v, want direct", owned, relayed, err)
			}
		}
	}
}

// TestEnsureEgressReusesCreatesAndRefuses verifies that EnsureEgress reuses an internal network, creates a missing one on a free
// subnet, and refuses a network without isolation.
func TestEnsureEgressReusesCreatesAndRefuses(t *testing.T) {
	ctx := context.Background()
	existing := `[{"Name":"icebath-egress","Internal":true,"IPAM":{"Config":[{"Subnet":"172.28.9.0/24","Gateway":"172.28.9.1"}]}}]`
	reuse := func(_ context.Context, _ time.Duration, args ...string) (string, string, int, error) {
		if strings.Join(args, " ") == "network inspect "+EgressNetwork {
			return existing, "", 0, nil
		}
		return "", "unexpected", 1, nil
	}
	if gw, err := EnsureEgress(ctx, reuse, "docker"); err != nil || gw != "172.28.9.1" {
		t.Fatalf("EnsureEgress(existing) = %q, %v, want 172.28.9.1", gw, err)
	}
	var created []string
	create := func(_ context.Context, _ time.Duration, args ...string) (string, string, int, error) {
		switch {
		case strings.Join(args, " ") == "network ls -q":
			return "", "", 0, nil
		case len(args) > 1 && args[0] == "network" && args[1] == "create":
			created = args
			return "", "", 0, nil
		}
		return "", "Error: no such network", 1, nil
	}
	gw, err := EnsureEgress(ctx, create, "docker")
	if err != nil || gw == "" || !strings.Contains(strings.Join(created, " "), "--internal") || created[len(created)-1] != EgressNetwork {
		t.Fatalf("EnsureEgress(missing) = %q, %v after %v, want an internal network created", gw, err, created)
	}
	var ran []string
	podman := func(_ context.Context, _ time.Duration, args ...string) (string, string, int, error) {
		command := strings.Join(args, " ")
		ran = append(ran, command)
		switch {
		case command == "network inspect "+EgressNetwork:
			return existing, "", 0, nil
		case command == "pod exists icebath-anchor-"+EgressNetwork:
			return "", "", 1, nil
		case strings.HasPrefix(command, "pod create --name icebath-anchor-"+EgressNetwork+" --network "+EgressNetwork), command == "pod start icebath-anchor-"+EgressNetwork:
			return "", "", 0, nil
		}
		return "", "unexpected", 1, nil
	}
	if gw, err := EnsureEgress(ctx, podman, "/usr/bin/podman"); err != nil || gw != "172.28.9.1" || len(ran) != 4 || ran[3] != "pod start icebath-anchor-"+EgressNetwork {
		t.Fatalf("EnsureEgress on Podman = %q, %v after %v, want the egress network kept up by its anchor pod", gw, err, ran)
	}
	ran = nil
	if err := Anchor(ctx, podman, "/usr/bin/docker", EgressNetwork); err != nil || len(ran) != 0 {
		t.Fatalf("Anchor on Docker = %v after %v, want nothing run", err, ran)
	}
	open := func(_ context.Context, _ time.Duration, args ...string) (string, string, int, error) {
		return strings.Replace(existing, `"Internal":true`, `"Internal":false`, 1), "", 0, nil
	}
	if _, err := EnsureEgress(ctx, open, "docker"); err == nil {
		t.Fatal("EnsureEgress accepted a network without --internal isolation")
	}
}
