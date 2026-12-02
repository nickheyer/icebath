package app

import (
	"context"
	"testing"
	"time"

	checkpointsconfig "github.com/nickheyer/icebath/v2/internal/checkpoints/config"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
)

// Settings service whose options are written as ${NAME}, answered raw as the numbers they come to for use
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

// What a prune starts from is each option as it is read for use, never the text that names its variable
func TestPrunesStartFromValuesInUse(t *testing.T) {
	s := &storage{clients: &clients{settings: held{used: map[string]string{checkpointsconfig.Retention: "14",
		checkpointsconfig.MaxTotalSize: "500"}}}}
	if days, err := s.used(t.Context(), "work", checkpointsconfig.Retention, 24*time.Hour); err != nil || days != 14 {
		t.Fatalf("a prune starts at %d days: %v", days, err)
	}
	if megabytes, err := s.used(t.Context(), "work", checkpointsconfig.MaxTotalSize, 0); err != nil || megabytes != 500 {
		t.Fatalf("a prune starts at %d MB: %v", megabytes, err)
	}
}
