package terminal

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/terminal"
)

// TestProxyOnlyNetworkArgsAndEnv verifies proxy-only network flags and gateway/forwarder proxy variables when Required is on,
// and unchanged flags when the proxy is off or Required is disabled.
func TestProxyOnlyNetworkArgsAndEnv(t *testing.T) {
	ca := filepath.Join(t.TempDir(), "ca.crt")
	if err := os.WriteFile(ca, []byte("test-ca"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := &registrant{cgroups: map[string]probe{}, storage: map[string]probe{}}
	activeProxy := terminal.Proxy{
		Enabled:    true,
		Enforce:    true,
		Configured: true,
		Running:    true,
		Port:       9090,
		CA:         ca,
		Tokens:     []terminal.ProxyToken{{Name: "OPENAI_API_KEY", Token: "tok-1"}},
	}

	t.Run("required proxy on native Linux uses icebath-egress and gateway IP", func(t *testing.T) {
		e, err := egressOf(activeProxy, egressTarget{network: egressNetwork, host: "172.28.0.1"})
		if err != nil {
			t.Fatal(err)
		}
		if e.network != egressNetwork {
			t.Fatalf("egress network = %q, want %q", e.network, egressNetwork)
		}
		if len(e.hosts) != 0 {
			t.Fatalf("proxy-only mode should not emit --add-host, got %v", e.hosts)
		}
		if got := e.overrides["HTTPS_PROXY"]; got != "http://172.28.0.1:9090" {
			t.Fatalf("HTTPS_PROXY = %q, want http://172.28.0.1:9090", got)
		}
		if got := e.overrides["HTTP_PROXY"]; got != "http://172.28.0.1:9091" {
			t.Fatalf("HTTP_PROXY = %q, want http://172.28.0.1:9091", got)
		}
		if err := e.checkExtra([]string{"--network=host"}, terminal.Said{}); err == nil {
			t.Fatal("checkExtra should refuse --network flags when proxy is required")
		}
		args, err := r.resourceArgs(context.Background(), engine{}, &options{network: true, proxyOnly: true})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(args, []string{"--network", egressNetwork}) {
			t.Fatalf("resourceArgs = %v, want [--network %s]", args, egressNetwork)
		}
		if _, err := r.resourceArgs(context.Background(), engine{}, &options{network: true, proxyOnly: true, extra: []string{"--network=bridge"}}); err == nil {
			t.Fatal("resourceArgs should refuse extra --network flags in proxy-only mode")
		}
	})

	t.Run("required proxy on Docker Desktop points variables at forwarder name", func(t *testing.T) {
		relay := relayName(9090)
		e, err := egressOf(activeProxy, egressTarget{network: egressNetwork, host: relay})
		if err != nil {
			t.Fatal(err)
		}
		if got := e.overrides["HTTPS_PROXY"]; got != "http://"+relay+":9090" {
			t.Fatalf("HTTPS_PROXY = %q, want http://%s:9090", got, relay)
		}
		if got := e.overrides["HTTP_PROXY"]; got != "http://"+relay+":9091" {
			t.Fatalf("HTTP_PROXY = %q, want http://%s:9091", got, relay)
		}
		if len(e.hosts) != 0 || e.network != egressNetwork {
			t.Fatalf("unexpected relay egress config: hosts=%v network=%q", e.hosts, e.network)
		}
	})

	t.Run("proxy off keeps default network flags", func(t *testing.T) {
		e, err := egressOf(terminal.Proxy{Enabled: false}, egressTarget{})
		if err != nil {
			t.Fatal(err)
		}
		if e.label() != "off" || len(e.overrides) != 0 || len(e.hosts) != 0 || e.network != "" {
			t.Fatalf("unexpected off egress: %+v", e)
		}
		argsOn, err := r.resourceArgs(context.Background(), engine{}, &options{network: true})
		if err != nil || len(argsOn) != 0 {
			t.Fatalf("network=true resourceArgs = (%v, %v), want empty", argsOn, err)
		}
		argsOff, err := r.resourceArgs(context.Background(), engine{}, &options{network: false})
		if err != nil || !slices.Equal(argsOff, []string{"--network=none"}) {
			t.Fatalf("network=false resourceArgs = (%v, %v), want [--network=none]", argsOff, err)
		}
	})

	t.Run("proxy on with Required off keeps host.docker.internal and default bridge", func(t *testing.T) {
		relaxed := activeProxy
		relaxed.Enforce = false
		e, err := egressOf(relaxed, egressTarget{})
		if err != nil {
			t.Fatal(err)
		}
		if e.network != "" || !slices.Equal(e.hosts, []string{"--add-host", "host.docker.internal:host-gateway"}) {
			t.Fatalf("unexpected relaxed egress: network=%q hosts=%v", e.network, e.hosts)
		}
		if got := e.overrides["HTTPS_PROXY"]; got != "http://host.docker.internal:9090" {
			t.Fatalf("HTTPS_PROXY = %q, want http://host.docker.internal:9090", got)
		}
	})
}

// TestRelaySpecFollowsTheEngine verifies the forwarder's create arguments for Docker and Podman, that a running forwarder is reused only
// when made from the same spec and attached to both networks, and that the relay programs stay inside their shell quotes.
func TestRelaySpecFollowsTheEngine(t *testing.T) {
	docker := newRelaySpec(engine{program: "/usr/bin/docker"}, "sandbox:latest", 9090, false)
	joined := strings.Join(docker.createArgs(), " ")
	for _, want := range []string{"--name " + relayName(9090), "--network icebath-egress", "--add-host host.docker.internal:host-gateway", "--cap-drop ALL",
		"--read-only", "--init", "9090 9091 host.docker.internal host.containers.internal", "--label " + egressSpecLabel + "=" + docker.fingerprint()} {
		if !strings.Contains(joined, want) {
			t.Errorf("Docker forwarder args missing %q in %q", want, joined)
		}
	}
	podman := newRelaySpec(engine{program: "/usr/bin/podman"}, "sandbox:latest", 9090, true)
	joined = strings.Join(podman.createArgs(), " ")
	if strings.Contains(joined, "host-gateway") || strings.Contains(joined, "--init") || !strings.Contains(joined, "9090 9091 host.containers.internal host.docker.internal") {
		t.Errorf("Podman snap forwarder args = %q, want no host-gateway or --init and host.containers.internal first", joined)
	}
	if podman.bridge != "podman" || docker.bridge != "bridge" || podman.fingerprint() == docker.fingerprint() {
		t.Errorf("bridges %q and %q with fingerprints %s and %s, want podman and bridge with distinct fingerprints", podman.bridge, docker.bridge,
			podman.fingerprint(), docker.fingerprint())
	}

	inspected := func(spec relaySpec, networks string) string {
		return `[{"State":{"Running":true},"Config":{"Labels":{"icebath-egress-port":"9090","icebath-egress-spec":"` + spec.fingerprint() +
			`"}},"NetworkSettings":{"Networks":{` + networks + `}}}]`
	}
	if !relayRunningOnBoth(inspected(docker, `"icebath-egress":{},"bridge":{}`), docker) {
		t.Fatal("expected relayRunningOnBoth to return true when attached to both networks")
	}
	if relayRunningOnBoth(inspected(docker, `"icebath-egress":{}`), docker) {
		t.Fatal("expected relayRunningOnBoth to return false when missing bridge attachment")
	}
	if relayRunningOnBoth(inspected(podman, `"icebath-egress":{},"bridge":{}`), docker) {
		t.Fatal("expected relayRunningOnBoth to return false for a forwarder made from another spec")
	}

	for _, program := range []string{"python3 -c '", "node -e '"} {
		start := strings.Index(relayScript, program)
		if start < 0 {
			t.Fatalf("relay script has no %s program", program)
		}
		body := relayScript[start+len(program):]
		end := strings.Index(body, "' \"$@\"")
		if end < 0 {
			t.Fatalf("%s program does not end with its closing quote before \"$@\"", program)
		}
		if strings.Contains(body[:end], "'") || !strings.Contains(body[:end], relayReady) {
			t.Errorf("%s program holds a single quote that ends its shell quoting early, or never prints %q", program, relayReady)
		}
	}
	if !strings.Contains(relayScript, `echo "`+relayReady+`$upstream"`) {
		t.Errorf("socat program never prints %q", relayReady)
	}
}

// TestHostTargetNamesTheEngineAlias verifies that a sandbox outside the proxy-only network reaches the key proxy through
// host.docker.internal mapped to the host gateway on Docker and through Podman's own host.containers.internal on Podman.
func TestHostTargetNamesTheEngineAlias(t *testing.T) {
	ca := filepath.Join(t.TempDir(), "ca.crt")
	if err := os.WriteFile(ca, []byte("test-ca"), 0o600); err != nil {
		t.Fatal(err)
	}
	proxy := terminal.Proxy{Enabled: true, Configured: true, Running: true, Port: 9090, CA: ca,
		Tokens: []terminal.ProxyToken{{Name: "OPENAI_API_KEY", Token: "tok-1"}}}
	r := &registrant{desktop: map[string]probe{}}
	for program, want := range map[string]struct {
		host  string
		hosts []string
	}{
		"/usr/bin/docker": {"host.docker.internal", []string{"--add-host", "host.docker.internal:host-gateway"}},
		"/usr/bin/podman": {"host.containers.internal", nil},
	} {
		target, reachable := r.hostTarget(context.Background(), engine{program: program}, proxy, false)
		if !reachable || target.host != want.host || !slices.Equal(target.hosts, want.hosts) || target.network != "" {
			t.Errorf("%s: hostTarget = %+v, %v, want host %s with %v", program, target, reachable, want.host, want.hosts)
		}
		e, err := egressOf(proxy, target)
		if err != nil {
			t.Fatal(err)
		}
		if got := e.overrides["HTTPS_PROXY"]; got != "http://"+want.host+":9090" || !slices.Equal(e.hosts, want.hosts) {
			t.Errorf("%s: HTTPS_PROXY = %q with hosts %v, want http://%s:9090 with %v", program, got, e.hosts, want.host, want.hosts)
		}
	}
}
