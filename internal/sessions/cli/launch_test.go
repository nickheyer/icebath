package cli

import (
	"context"
	"testing"

	sessionsconfig "github.com/nickheyer/icebath/v2/internal/sessions/config"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
)

// Settings service that holds one value as it is written, and answers it raw as the value it comes to for use
type held struct {
	configv1connect.ConfigServiceClient
	written, used string
}

func (h held) Value(_ context.Context, request *configv1.ValueRequest) (*configv1.ValueResponse, error) {
	if request.GetKey() != sessionsconfig.TerminalContinue {
		return &configv1.ValueResponse{}, nil
	}
	if !request.GetRaw() {
		return &configv1.ValueResponse{Found: true, Json: h.written}, nil
	}
	return &configv1.ValueResponse{Found: true, Json: h.used}, nil
}

// Whether -c follows the terminal reads the setting for use, a toggle written as ${NAME} the text its variable holds
func TestContinuingFollowsTheValueInUse(t *testing.T) {
	for _, c := range []struct {
		used string
		want bool
	}{{`"false"`, false}, {`"true"`, true}, {"false", false}, {"true", true}, {"null", true}} {
		if got := followsTerminal(t.Context(), held{written: `"${CONTINUE}"`, used: c.used}, "work"); got != c.want {
			t.Errorf("with %s for use, -c follows the terminal: %v", c.used, got)
		}
	}
}
