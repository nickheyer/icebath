package server

import (
	"maps"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/llamacpp/v1/llamacppv1connect"
)

// TestWhatChangesTheDefaultModelIsGuarded verifies that adding a running server as a provider, choosing a downloaded model, using one
// and resuming a job, which may be a use job, need the capability ProviderService.Add and SetPrimary need, and that downloading and
// starting do not.
func TestWhatChangesTheDefaultModelIsGuarded(t *testing.T) {
	want := map[string]string{
		llamacppv1connect.LocalModelsServiceAddServerProcedure: server.CanLower,
		llamacppv1connect.LocalModelsServiceChooseProcedure:    server.CanLower,
		llamacppv1connect.LocalModelsServiceUseProcedure:       server.CanLower,
		llamacppv1connect.LocalModelsServiceResumeProcedure:    server.CanLower,
	}
	if got := (&service{}).Guards(); !maps.Equal(got, want) {
		t.Fatalf("Guards() = %v, want %v", got, want)
	}
}
