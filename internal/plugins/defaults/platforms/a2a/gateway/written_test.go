package gateway

import (
	"context"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/gateway/gatewaytest"
	a2aconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/a2a/config"
)

// connected connects an A2A test agent with values and returns the agent, harness, and any error.
func connected(t *testing.T, values map[string]any) (*agent, *gatewaytest.Heard, error) {
	t.Helper()
	cfg := gatewaytest.Config(t, a2aconfig.Register, values)
	platform := gatewaytest.Platform(t, func(registry *gateway.Registry) { registry.Register(shared) })
	link, heard := gatewaytest.Link(t, cfg, platform)
	conn, err := platform.Connect(context.Background(), link)
	if err != nil {
		return nil, heard, err
	}
	t.Cleanup(func() { conn.Close() })
	return conn.(*agent), heard, nil
}

// TestWhereTheAgentIsServedIsToldAsWritten verifies that user messages preserve unexpanded ${VAR} references instead of leaking expanded values.
func TestWhereTheAgentIsServedIsToldAsWritten(t *testing.T) {
	for _, variable := range []string{"A2A_HOST", "A2A_PORT", "A2A_BEARER_TOKEN", "A2A_PEER_TOKENS"} {
		t.Setenv(variable, "")
	}
	// Non-loopback host downgraded to loopback without a token still reports the unexpanded config value.
	t.Setenv("ICEBATH_TEST_A2A_HOST", "192.0.2.1")
	a, heard, err := connected(t, map[string]any{a2aconfig.Host: "${ICEBATH_TEST_A2A_HOST}", a2aconfig.Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case told := <-heard.Told:
		if !strings.Contains(told, "${ICEBATH_TEST_A2A_HOST}") || strings.Contains(told, "192.0.2.1") {
			t.Errorf("user notice = %q", told)
		}
	case <-time.After(5 * time.Second):
		t.Error("timed out waiting for loopback restriction notice")
	}
	if !strings.HasPrefix(a.exchange.Addr(), "127.0.0.1:") {
		t.Errorf("bound address = %s, want 127.0.0.1", a.exchange.Addr())
	}
	// Reserved paths specified via env var references must report the reference, not the expanded value.
	t.Setenv("ICEBATH_TEST_A2A_PATH", "health")
	_, _, err = connected(t, map[string]any{a2aconfig.Path: "${ICEBATH_TEST_A2A_PATH}", a2aconfig.Port: 0})
	if err == nil || !strings.Contains(err.Error(), "${ICEBATH_TEST_A2A_PATH}") || strings.Contains(err.Error(), "health ") {
		t.Errorf("reserved path error = %v", err)
	}
	// Port conflict errors must report the unexpanded port reference, not the expanded port number.
	taken, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	_, port, _ := net.SplitHostPort(taken.Addr().String())
	t.Setenv("ICEBATH_TEST_A2A_PORT", port)
	_, _, err = connected(t, map[string]any{a2aconfig.Port: "${ICEBATH_TEST_A2A_PORT}"})
	if err == nil || !strings.Contains(err.Error(), "127.0.0.1:${ICEBATH_TEST_A2A_PORT}") || strings.Contains(err.Error(), port) {
		t.Errorf("port conflict error = %v", err)
	}
}

// TestPeersAreToldAsWritten verifies that peer errors display unexpanded URL references instead of resolved addresses.
func TestPeersAreToldAsWritten(t *testing.T) {
	gone, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := "http://" + gone.Addr().String()
	gone.Close()
	t.Setenv("ICEBATH_TEST_A2A_PEER", address)
	cfg := gatewaytest.Config(t, a2aconfig.Register, map[string]any{
		a2aconfig.Agents: map[string]any{"far": map[string]any{a2aconfig.AgentURL: "${ICEBATH_TEST_A2A_PEER}/"}}})
	peers := Peers(cfg)
	if len(peers) != 1 || peers[0].URL != address+"/" || peers[0].Shown() != "${ICEBATH_TEST_A2A_PEER}/" {
		t.Fatalf("peers = %+v", peers)
	}
	if said := peers[0].said(address + "/.well-known/agent-card.json"); said != "${ICEBATH_TEST_A2A_PEER}/.well-known/agent-card.json" {
		t.Errorf("card display URL = %q", said)
	}
	_, err = peers[0].Card(context.Background(), cfg, 2*time.Second)
	if err == nil || !strings.Contains(err.Error(), "${ICEBATH_TEST_A2A_PEER}") || strings.Contains(err.Error(), gone.Addr().String()) {
		t.Errorf("unreachable peer error = %v", err)
	}
}
