package server

import (
	"maps"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/web/v1/webv1connect"
)

// TestChoosingTheWebServiceIsGuarded verifies that choosing the web search service needs the capability a ConfigService write of the
// backend settings needs, as SpeechService.Choose does, and that listing the services does not.
func TestChoosingTheWebServiceIsGuarded(t *testing.T) {
	want := map[string]string{webv1connect.WebServiceChooseProcedure: server.CanLower}
	if got := (&service{}).Guards(); !maps.Equal(got, want) {
		t.Fatalf("Guards() = %v, want %v", got, want)
	}
}
