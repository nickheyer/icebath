package gateway

import (
	"context"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/gateway/gatewaytest"
	a2aconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/a2a/config"
)

// Connects an agent of settings with the values, giving the agent or why it could not be served and what it told the person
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

// Where the agent is served is told as the settings write it, every ${NAME} kept, while it is served where the variables name
func TestWhereTheAgentIsServedIsToldAsWritten(t *testing.T) {
	for _, variable := range []string{"A2A_HOST", "A2A_PORT", "A2A_BEARER_TOKEN", "A2A_PEER_TOKENS"} {
		t.Setenv(variable, "")
	}
	// A host left for this computer's own, as no token is set, is told as it is written
	t.Setenv("ICEBATH_TEST_A2A_HOST", "192.0.2.1")
	a, heard, err := connected(t, map[string]any{a2aconfig.Host: "${ICEBATH_TEST_A2A_HOST}", a2aconfig.Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case told := <-heard.Told:
		if !strings.Contains(told, "${ICEBATH_TEST_A2A_HOST}") || strings.Contains(told, "192.0.2.1") {
			t.Errorf("the person is told %q", told)
		}
	case <-time.After(5 * time.Second):
		t.Error("the person was not told the agent answers this computer alone")
	}
	if !strings.HasPrefix(a.exchange.Addr(), "127.0.0.1:") {
		t.Errorf("the agent is served at %s", a.exchange.Addr())
	}
	// A path written as a reference to one A2A keeps for itself is refused as it is written
	t.Setenv("ICEBATH_TEST_A2A_PATH", "health")
	_, _, err = connected(t, map[string]any{a2aconfig.Path: "${ICEBATH_TEST_A2A_PATH}", a2aconfig.Port: 0})
	if err == nil || !strings.Contains(err.Error(), "${ICEBATH_TEST_A2A_PATH}") || strings.Contains(err.Error(), "health ") {
		t.Errorf("a reserved path says %v", err)
	}
	// A port in use is said as it is written, never as the port it comes to
	taken, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	_, port, _ := net.SplitHostPort(taken.Addr().String())
	t.Setenv("ICEBATH_TEST_A2A_PORT", port)
	_, _, err = connected(t, map[string]any{a2aconfig.Port: "${ICEBATH_TEST_A2A_PORT}"})
	if err == nil || !strings.Contains(err.Error(), "127.0.0.1:${ICEBATH_TEST_A2A_PORT}") || strings.Contains(err.Error(), port) {
		t.Errorf("a port in use says %v", err)
	}
}

// Another agent the settings name by a reference is asked at the address the variable names, and told of as the settings write it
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
		t.Fatalf("the peers are %+v", peers)
	}
	if said := peers[0].said(address + "/.well-known/agent-card.json"); said != "${ICEBATH_TEST_A2A_PEER}/.well-known/agent-card.json" {
		t.Errorf("the card is asked for at %q", said)
	}
	_, err = peers[0].Card(context.Background(), cfg, 2*time.Second)
	if err == nil || !strings.Contains(err.Error(), "${ICEBATH_TEST_A2A_PEER}") || strings.Contains(err.Error(), gone.Addr().String()) {
		t.Errorf("an agent that does not answer says %v", err)
	}
}
