package app

import (
	"context"
	"reflect"
	"testing"

	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
)

// values is a settings service that answers each profile key with the raw JSON value in use for that profile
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

// TestSwitchedScreensHearValuesInUse checks that the screens in a window switched to another profile hear each followed setting with the
// value in use for that profile
func TestSwitchedScreensHearValuesInUse(t *testing.T) {
	settings := values{held: map[string]string{"work terminal.shell": `"/bin/zsh"`, "home terminal.shell": `"/bin/bash"`,
		"work terminal.scrollback": "5000"}}
	got := followedOf(t.Context(), settings, []string{"terminal.shell", "terminal.scrollback"}, "work")
	if want := map[string]string{"terminal.shell": `"/bin/zsh"`, "terminal.scrollback": "5000"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("the screens hear %v", got)
	}
}
