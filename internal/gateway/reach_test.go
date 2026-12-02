package gateway

import (
	"strings"
	"testing"

	accessconfig "github.com/nickheyer/icebath/v2/internal/gateway/access/config"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
)

// What a plugin's tools ask the host: the live connection of an app, the chat a session talks to, who wrote there, and whom the
// profile lets write
func TestWhatToolsAskTheHost(t *testing.T) {
	g, link, _, conn, cfg := routed(t)
	got, err := g.Connection("default", "TestApp")
	if err != nil || got != Connection(conn) {
		t.Fatalf("the connection of the app is %v, %v", got, err)
	}
	if _, err := g.Connection("default", "nowhere"); err == nil || err.Error() != "There is no chat app named nowhere." {
		t.Errorf("an app nobody registered gave %v", err)
	}

	message := wrote(Chat{ID: "c1", Kind: Direct}, "u1", "hello")
	session := talk(t, g, link, message)
	app, chat, found := g.Where("default", session)
	if !found || app != "testapp" || chat.ID != "c1" || chat.Kind != Direct {
		t.Errorf("the session talks to %s %+v, %v", app, chat, found)
	}
	if who, found := g.Who("default", session); !found || who.ID != "u1" || who.Name != "Person u1" {
		t.Errorf("the session was last written to by %+v, %v", who, found)
	}
	if _, _, found := g.Where("default", "no such session"); found {
		t.Error("a session no chat talks to is said to talk to one")
	}
	if _, found := g.Who("default", ""); found {
		t.Error("no session is said to have a writer")
	}

	// Only someone the profile lets in is one a tool may write to on its own
	if g.Lets("default", "testapp", Chat{ID: "u7", Kind: Direct}, Person{ID: "u7"}) {
		t.Error("a stranger is let in")
	}
	if err := cfg.Set(accessconfig.Of(gatewayconfig.Platform("testapp"), accessconfig.AllowFrom), []string{"u7"}); err != nil {
		t.Fatal(err)
	}
	if !g.Lets("default", "testapp", Chat{ID: "u7", Kind: Direct}, Person{ID: "u7"}) || g.Lets("default", "testapp", Chat{ID: "u8", Kind: Direct}, Person{ID: "u8"}) {
		t.Error("the people the profile lets in are not the ones let in")
	}
	if g.Lets("default", "nowhere", Chat{ID: "u7", Kind: Direct}, Person{ID: "u7"}) {
		t.Error("an app nobody registered lets someone in")
	}

	// A connection that fell is said to be gone, in words that name the app
	link.mu.Lock()
	link.conn = nil
	link.mu.Unlock()
	if _, err := g.Connection("default", "testapp"); err == nil || !strings.Contains(err.Error(), "Test App is not connected") {
		t.Errorf("a fallen connection gave %v", err)
	}
}
