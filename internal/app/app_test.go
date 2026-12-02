package app

import (
	"context"
	"reflect"
	"testing"
	"time"

	appconfig "github.com/nickheyer/icebath/v2/internal/app/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	"github.com/nickheyer/icebath/v2/pkg/tui"
)

// Settings service that answers each key with the value it holds for use, as JSON, and keeps what it was asked
type values struct {
	configv1connect.ConfigServiceClient
	held  map[string]string
	asked []*configv1.ValueRequest
}

func (v *values) Value(_ context.Context, request *configv1.ValueRequest) (*configv1.ValueResponse, error) {
	v.asked = append(v.asked, request)
	json, ok := v.held[request.GetKey()]
	return &configv1.ValueResponse{Found: ok, Json: json}, nil
}

// The app starts with each setting as it is read for use, asked for raw rather than as the settings service shows it, and reads the JSON
// of every kind of value it takes, a toggle whose text named a variable among them
func TestTheAppStartsWithValuesInUse(t *testing.T) {
	settings := &values{held: map[string]string{appconfig.Style: `"midnight"`, appconfig.Keys: `{"palette":["ctrl+k","ctrl+p"]}`,
		appconfig.FrameRate: "true", appconfig.FrameLog: `"true"`, appconfig.FrameLogFloor: "5",
		appconfig.FrameLogFile: `"/tmp/frames.jsonl"`}}
	used, err := Used(t.Context(), settings, appconfig.Style, "work")
	if err != nil || used != `"midnight"` {
		t.Fatalf("the style reads %q: %v", used, err)
	}
	if asked := settings.asked[0]; !asked.GetRaw() || asked.GetProfile() != "work" || asked.GetKey() != appconfig.Style {
		t.Fatalf("the settings service was asked %v", asked)
	}
	if used, err := Used(t.Context(), settings, "app.nothing", ""); err != nil || used != "null" {
		t.Fatalf("a key that holds nothing reads %q: %v", used, err)
	}
	var options tui.Options
	if err := started(func(key string) (string, error) { return Used(t.Context(), settings, key, "") }, &options); err != nil {
		t.Fatal(err)
	}
	keys := map[string][]string{"palette": {"ctrl+k", "ctrl+p"}}
	if options.Style != "midnight" || !reflect.DeepEqual(options.Keys, keys) || !options.FrameRate || !options.FrameLog ||
		options.FrameLogFloor != 5*time.Millisecond || options.FrameLogFile != "/tmp/frames.jsonl" {
		t.Fatalf("the app starts with %+v", options)
	}
	for _, asked := range settings.asked {
		if !asked.GetRaw() {
			t.Fatalf("%s was read as the settings service shows it", asked.GetKey())
		}
	}
	// A toggle written as ${NAME} reads for use as the text its variable holds, which is on or off as the server reads it
	for value, on := range map[string]bool{"true": true, `"true"`: true, "false": false, `"false"`: false, `"1"`: true, "null": false} {
		if On(value) != on {
			t.Errorf("%s reads as on: %v", value, !on)
		}
	}
	// What the settings service shows rather than the value in use is told apart, so a change told with it is read again for use
	for value, shown := range map[string]bool{`"${SHELL}"`: true, `"run ${env:TOOL} now"`: true, `"` + config.Hidden + `"`: true,
		`"/bin/zsh"`: false, "5": false, `"$HOME"`: false} {
		if Shown(value) != shown {
			t.Errorf("%s is told as shown: %v", value, !shown)
		}
	}
}
