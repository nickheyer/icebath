package launch

import (
	"context"
	"testing"

	worktreesconfig "github.com/nickheyer/icebath/v2/internal/worktrees/config"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
)

// Settings service that holds the toggle as it is written and answers it raw as what it comes to for use
type held struct {
	configv1connect.ConfigServiceClient
	used string
}

func (h held) Value(_ context.Context, request *configv1.ValueRequest) (*configv1.ValueResponse, error) {
	if request.GetKey() != worktreesconfig.Own {
		return &configv1.ValueResponse{}, nil
	}
	if !request.GetRaw() {
		return &configv1.ValueResponse{Found: true, Json: `"${OWN_TREE}"`}, nil
	}
	return &configv1.ValueResponse{Found: true, Json: h.used}, nil
}

// Whether a launch runs in a tree of its own reads the setting for use, a toggle written as ${NAME} the text its variable holds
func TestOwnTreeFollowsTheValueInUse(t *testing.T) {
	for used, want := range map[string]bool{`"true"`: true, "true": true, `"false"`: false, "false": false, "null": false} {
		if got := own(t.Context(), held{used: used}); got != want {
			t.Errorf("with %s for use, a launch runs in a tree of its own: %v", used, got)
		}
	}
}
