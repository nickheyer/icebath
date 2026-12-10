package app

import (
	"context"
	"testing"
	"time"

	checkpointsconfig "github.com/nickheyer/icebath/v2/internal/checkpoints/config"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
)

// held stubs ConfigServiceClient with ${VAR} placeholders and resolved raw values.
type held struct {
	configv1connect.ConfigServiceClient
	used map[string]string
}

func (h held) Value(_ context.Context, request *configv1.ValueRequest) (*configv1.ValueResponse, error) {
	if !request.GetRaw() {
		return &configv1.ValueResponse{Found: true, Json: `"${KEEP}"`}, nil
	}
	json, ok := h.used[request.GetKey()]
	return &configv1.ValueResponse{Found: ok, Json: json}, nil
}

// TestPrunesStartFromValuesInUse verifies that prune defaults use resolved setting values rather than raw ${NAME} placeholders.
func TestPrunesStartFromValuesInUse(t *testing.T) {
	s := &storage{clients: &clients{settings: held{used: map[string]string{checkpointsconfig.Retention: "14",
		checkpointsconfig.MaxTotalSize: "500"}}}}
	if days, err := s.used(t.Context(), "work", checkpointsconfig.Retention, 24*time.Hour); err != nil || days != 14 {
		t.Fatalf("retention days = %d, err = %v; want 14", days, err)
	}
	if megabytes, err := s.used(t.Context(), "work", checkpointsconfig.MaxTotalSize, 0); err != nil || megabytes != 500 {
		t.Fatalf("max total MB = %d, err = %v; want 500", megabytes, err)
	}
}
