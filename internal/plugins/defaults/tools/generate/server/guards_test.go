package server

import (
	"maps"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/generate/v1/generatev1connect"
)

// TestChoosingTheGenerationServiceAndVideosAreGuarded verifies that choosing the image or video service or its model and turning video
// generation on or off need the capability a ConfigService write of those settings needs, and that listing and generating do not.
func TestChoosingTheGenerationServiceAndVideosAreGuarded(t *testing.T) {
	want := map[string]string{
		generatev1connect.GenerateServiceChooseProcedure: server.CanLower,
		generatev1connect.GenerateServiceModelProcedure:  server.CanLower,
		generatev1connect.GenerateServiceVideosProcedure: server.CanLower,
	}
	if got := (&service{}).Guards(); !maps.Equal(got, want) {
		t.Fatalf("Guards() = %v, want %v", got, want)
	}
}
