package cli

import (
	"context"
	"slices"
	"testing"
	"time"

	launchconfig "github.com/nickheyer/icebath/v2/internal/launch/config"
	terminalconfig "github.com/nickheyer/icebath/v2/internal/terminal/config"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
)

// Settings service that holds values as they are written, ${NAME} and all, and answers them raw as what they come to for use
type held struct {
	configv1connect.ConfigServiceClient
	written, used map[string]string
}

func (h held) Value(_ context.Context, request *configv1.ValueRequest) (*configv1.ValueResponse, error) {
	values := h.written
	if request.GetRaw() {
		values = h.used
	}
	json, ok := values[request.GetKey()]
	return &configv1.ValueResponse{Found: ok, Json: json}, nil
}

// A launch waits out the signal grace and hands the session the variables of this shell as the settings are read for use
func TestLaunchesReadValuesInUse(t *testing.T) {
	settings := held{
		written: map[string]string{launchconfig.SignalGrace: `"${GRACE}"`, terminalconfig.ClientEnvPassthrough: `["${PASS}"]`},
		used:    map[string]string{launchconfig.SignalGrace: "3", terminalconfig.ClientEnvPassthrough: `["AWS_PROFILE","KUBECONFIG"]`},
	}
	if grace := graceOf(t.Context(), settings, "work"); grace != 3*time.Second {
		t.Fatalf("the grace is %v", grace)
	}
	if names := passthrough(t.Context(), settings, "work"); !slices.Equal(names, []string{"AWS_PROFILE", "KUBECONFIG"}) {
		t.Fatalf("the names passed through are %v", names)
	}
	// A list written as one ${NAME} reads as the names its variable holds
	settings.used[terminalconfig.ClientEnvPassthrough] = `"AWS_PROFILE KUBECONFIG"`
	if names := passthrough(t.Context(), settings, "work"); !slices.Equal(names, []string{"AWS_PROFILE", "KUBECONFIG"}) {
		t.Fatalf("the names passed through are %v", names)
	}
	if grace := graceOf(t.Context(), held{}, "work"); grace != 0 {
		t.Fatalf("with no setting the grace is %v", grace)
	}
}
