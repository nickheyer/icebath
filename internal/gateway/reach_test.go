package gateway

import (
	"strings"
	"testing"

	accessconfig "github.com/lotekrelay/icebath/v2/internal/gateway/access/config"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
)

// Verify host lookup methods used by plugin tools: Connection, Where, Who, and Lets.
func TestWhatToolsAskTheHost(t *testing.T) {
	g, link, _, conn, cfg := routed(t)
	got, err := g.Connection("default", "TestApp")
	if err != nil || got != Connection(conn) {
		t.Fatalf("Connection = %v, %v", got, err)
	}
	if _, err := g.Connection("default", "nowhere"); err == nil || err.Error() != "There is no chat app named nowhere." {
		t.Errorf("unknown app error = %v", err)
	}

	message := wrote(Chat{ID: "c1", Kind: Direct}, "u1", "hello")
	session := talk(t, g, link, message)
	app, chat, found := g.Where("default", session)
	if !found || app != "testapp" || chat.ID != "c1" || chat.Kind != Direct {
		t.Errorf("Where = %s %+v, %v", app, chat, found)
	}
	if who, found := g.Who("default", session); !found || who.ID != "u1" || who.Name != "Person u1" {
		t.Errorf("Who = %+v, %v", who, found)
	}
	if _, _, found := g.Where("default", "no such session"); found {
		t.Error("Where reported found for unknown session")
	}
	if _, found := g.Who("default", ""); found {
		t.Error("Who reported found for empty session")
	}

	// Only allowed users can be reached proactively by tools.
	if g.Lets("default", "testapp", Chat{ID: "u7", Kind: Direct}, Person{ID: "u7"}) {
		t.Error("Lets allowed unauthorized user")
	}
	if err := cfg.Set(accessconfig.Of(gatewayconfig.Platform("testapp"), accessconfig.AllowFrom), []string{"u7"}); err != nil {
		t.Fatal(err)
	}
	if !g.Lets("default", "testapp", Chat{ID: "u7", Kind: Direct}, Person{ID: "u7"}) || g.Lets("default", "testapp", Chat{ID: "u8", Kind: Direct}, Person{ID: "u8"}) {
		t.Error("Lets did not match allowlist")
	}
	if g.Lets("default", "nowhere", Chat{ID: "u7", Kind: Direct}, Person{ID: "u7"}) {
		t.Error("Lets allowed user on unknown app")
	}

	// Disconnected links report the platform title in the error.
	link.mu.Lock()
	link.conn = nil
	link.mu.Unlock()
	if _, err := g.Connection("default", "testapp"); err == nil || !strings.Contains(err.Error(), "Test App is currently disconnected") {
		t.Errorf("disconnected Connection error = %v", err)
	}
}
