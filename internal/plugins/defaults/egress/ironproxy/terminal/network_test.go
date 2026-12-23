package terminal

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	ironconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/egress/ironproxy/config"
	"github.com/lotekrelay/icebath/v2/internal/secrets"
	"github.com/lotekrelay/icebath/v2/internal/terminal/sandbox"
)

func TestListenHost(t *testing.T) {
	cases := []struct {
		name             string
		goos             string
		enforce, relayed bool
		egressGW, bridge string
		want             string
	}{
		{name: "linux enforced uses egress gateway", goos: "linux", enforce: true, egressGW: "172.28.0.1", bridge: "172.17.0.1", want: "172.28.0.1"},
		{name: "linux unenforced uses the default bridge", goos: "linux", enforce: false, egressGW: "172.28.0.1", bridge: "172.17.0.1", want: "172.17.0.1"},
		{name: "linux relayed uses loopback", goos: "linux", enforce: true, relayed: true, egressGW: "172.28.0.1", bridge: "172.17.0.1", want: "127.0.0.1"},
		{name: "darwin uses loopback", goos: "darwin", enforce: true, egressGW: "172.28.0.1", bridge: "172.17.0.1", want: "127.0.0.1"},
		{name: "windows uses loopback", goos: "windows", enforce: true, egressGW: "172.28.0.1", bridge: "172.17.0.1", want: "127.0.0.1"},
		{name: "linux falls back to loopback when neither exists", goos: "linux", enforce: true, want: "127.0.0.1"},
	}
	for _, c := range cases {
		if got := listenHost(c.goos, c.enforce, c.relayed, c.egressGW, c.bridge); got != c.want {
			t.Errorf("%s: listenHost = %q, want %q", c.name, got, c.want)
		}
	}
}

// fakeEngine answers the engine commands listenFacts runs with the given operating system and network inspect JSON, where an empty
// network answer means the network does not exist.
func fakeEngine(system, egress, bridge string) sandbox.Run {
	return func(_ context.Context, _ time.Duration, args ...string) (string, string, int, error) {
		answer := func(out string) (string, string, int, error) {
			if out == "" {
				return "", "Error: no such network", 1, nil
			}
			return out, "", 0, nil
		}
		switch strings.Join(args, " ") {
		case "info --format {{.OperatingSystem}}":
			return system, "", 0, nil
		case "network inspect " + sandbox.EgressNetwork:
			return answer(egress)
		case "network inspect bridge":
			return answer(bridge)
		}
		return "", "unexpected command", 1, nil
	}
}

// localGateway returns an IPv4 address of this computer that a bridge network could use as its gateway, or "" when it has none.
func localGateway() string {
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		if ipnet, ok := a.(*net.IPNet); ok {
			if addr, ok := netip.AddrFromSlice(ipnet.IP.To4()); ok && sandbox.BridgeGateway(addr) {
				return addr.String()
			}
		}
	}
	return ""
}

// TestListenFactsFollowsWhereSandboxesReachTheProxy verifies that the proxy listens on loopback under a desktop VM and when the egress
// gateway is not an address of this computer, and on the egress or default bridge gateway only when this computer owns it.
func TestListenFactsFollowsWhereSandboxesReachTheProxy(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the proxy asks the container engine where to listen only on Linux; elsewhere it always listens on loopback")
	}
	network := func(gateway string, internal bool) string {
		return fmt.Sprintf(`[{"Name":"n","Internal":%v,"IPAM":{"Config":[{"Subnet":"%s/24","Gateway":"%s"}]}}]`, internal, gateway, gateway)
	}
	const elsewhere = "100.127.255.1"
	ctx := context.Background()
	if relayed, gateway, bridge := listenFacts(ctx, fakeEngine("Docker Desktop", network(elsewhere, true), ""), "docker", true); !relayed ||
		gateway != "" || bridge != "" {
		t.Errorf("Docker Desktop: listenFacts = %v, %q, %q, want relayed", relayed, gateway, bridge)
	}
	if relayed, gateway, _ := listenFacts(ctx, fakeEngine("Ubuntu 24.04", network(elsewhere, true), ""), "docker", true); !relayed ||
		gateway != elsewhere {
		t.Errorf("egress gateway owned by another network namespace: listenFacts = %v, %q, want relayed past %s", relayed, gateway, elsewhere)
	}
	if relayed, gateway, bridge := listenFacts(ctx, fakeEngine("Ubuntu 24.04", "", network(elsewhere, false)), "docker", false); relayed ||
		gateway != "" || bridge != "" {
		t.Errorf("default bridge owned by another network namespace: listenFacts = %v, %q, %q, want no listen address", relayed, gateway, bridge)
	}
	if relayed, gateway, bridge := listenFacts(ctx, fakeEngine("Ubuntu 24.04", network(elsewhere, false), network(elsewhere, false)), "docker",
		true); relayed || gateway != "" || bridge != "" {
		t.Errorf("egress network without isolation: listenFacts = %v, %q, %q, want no listen address", relayed, gateway, bridge)
	}
	local := localGateway()
	if local == "" {
		t.Log("this computer has no private IPv4 address, so the cases where it owns the gateway are not exercised")
		return
	}
	if relayed, gateway, _ := listenFacts(ctx, fakeEngine("Ubuntu 24.04", network(local, true), ""), "docker", true); relayed || gateway != local {
		t.Errorf("egress gateway owned by this computer: listenFacts = %v, %q, want %s", relayed, gateway, local)
	}
	if relayed, _, bridge := listenFacts(ctx, fakeEngine("Ubuntu 24.04", "", network(local, false)), "docker", false); relayed || bridge != local {
		t.Errorf("default bridge owned by this computer: listenFacts = %v, %q, want %s", relayed, bridge, local)
	}
}

func TestPlanStartRespectsAutoInstallAndBitwardenValidation(t *testing.T) {
	cfg := config.New(t.TempDir())
	sources := &secrets.New(cfg).Registry
	ironconfig.Register(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })

	if _, refusal, _, _ := PlanStart(cfg, sources); refusal == "" {
		t.Fatal("expected refusal when Hide is disabled")
	}

	if err := cfg.Set(ironconfig.Enabled, true); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(ironconfig.AutoInstall, false); err != nil {
		t.Fatal(err)
	}
	start, refusal, _, notes := PlanStart(cfg, sources)
	if refusal != "" || start.Install || start.Bitwarden || len(notes) != 0 {
		t.Fatalf("env PlanStart = (%+v, %q, %v), want Install=false Bitwarden=false", start, refusal, notes)
	}

	if err := cfg.Set(ironconfig.Source, ironconfig.FromBitwarden); err != nil {
		t.Fatal(err)
	}
	if _, refusal, hint, _ := PlanStart(cfg, sources); refusal == "" || hint == "" {
		t.Fatalf("expected refusal and hint for unconfigured Bitwarden without fallback, got (%q, %q)", refusal, hint)
	}

	if err := cfg.Set(ironconfig.Fallback, true); err != nil {
		t.Fatal(err)
	}
	start, refusal, _, notes = PlanStart(cfg, sources)
	if refusal != "" || start.Bitwarden || !start.Fallback || len(notes) != 1 || !strings.Contains(notes[0], "Fallback") {
		t.Fatalf("fallback PlanStart = (%+v, %q, %v)", start, refusal, notes)
	}
}
