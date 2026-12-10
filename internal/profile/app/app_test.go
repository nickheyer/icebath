package app

import (
	"context"
	"reflect"
	"testing"

	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
)

// values mocks ConfigServiceClient Value calls, returning raw profile values when Raw is true.
type values struct {
	configv1connect.ConfigServiceClient
	held map[string]string
}

func (v values) Value(_ context.Context, request *configv1.ValueRequest) (*configv1.ValueResponse, error) {
	if !request.GetRaw() {
		return &configv1.ValueResponse{Found: true, Json: `"${SHOWN}"`}, nil
	}
	json, ok := v.held[request.GetProfile()+" "+request.GetKey()]
	return &configv1.ValueResponse{Found: ok, Json: json}, nil
}

// Verify followedOf returns resolved setting values for the target profile when switching screens.
func TestSwitchedScreensHearValuesInUse(t *testing.T) {
	settings := values{held: map[string]string{"work terminal.shell": `"/bin/zsh"`, "home terminal.shell": `"/bin/bash"`,
		"work terminal.scrollback": "5000"}}
	got := followedOf(t.Context(), settings, []string{"terminal.shell", "terminal.scrollback"}, "work")
	if want := map[string]string{"terminal.shell": `"/bin/zsh"`, "terminal.scrollback": "5000"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("followedOf() = %v, want %v", got, want)
	}
}
