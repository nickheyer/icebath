package server

import (
	"maps"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/browser/v1/browserv1connect"
)

// TestConnectingTheAgentToYourBrowserIsGuarded verifies that connecting the agent to a browser already open, which saves
// browser.cdp_url, needs the capability a ConfigService write of that setting needs, and that disconnecting does not.
func TestConnectingTheAgentToYourBrowserIsGuarded(t *testing.T) {
	want := map[string]string{browserv1connect.BrowserServiceConnectProcedure: server.CanLower}
	if got := (&service{}).Guards(); !maps.Equal(got, want) {
		t.Fatalf("Guards() = %v, want %v", got, want)
	}
}
