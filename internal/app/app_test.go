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

// values mocks ConfigServiceClient to return raw JSON values and record requests.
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

// TestTheAppStartsWithValuesInUse verifies that Used requests raw resolved settings and started, On, and Shown parse all supported forms.
func TestTheAppStartsWithValuesInUse(t *testing.T) {
	settings := &values{held: map[string]string{appconfig.Style: `"midnight"`, appconfig.Keys: `{"palette":["ctrl+k","ctrl+p"]}`,
		appconfig.FrameRate: "true", appconfig.FrameLog: `"true"`, appconfig.FrameLogFloor: "5",
		appconfig.FrameLogFile: `"/tmp/frames.jsonl"`}}
	used, err := Used(t.Context(), settings, appconfig.Style, "work")
	if err != nil || used != `"midnight"` {
		t.Fatalf("Used(style) = %q, %v", used, err)
	}
	if asked := settings.asked[0]; !asked.GetRaw() || asked.GetProfile() != "work" || asked.GetKey() != appconfig.Style {
		t.Fatalf("unexpected ValueRequest: %v", asked)
	}
	if used, err := Used(t.Context(), settings, "app.nothing", ""); err != nil || used != "null" {
		t.Fatalf("Used(unset) = %q, %v", used, err)
	}
	var options tui.Options
	if err := started(func(key string) (string, error) { return Used(t.Context(), settings, key, "") }, &options); err != nil {
		t.Fatal(err)
	}
	keys := map[string][]string{"palette": {"ctrl+k", "ctrl+p"}}
	if options.Style != "midnight" || !reflect.DeepEqual(options.Keys, keys) || !options.FrameRate || !options.FrameLog ||
		options.FrameLogFloor != 5*time.Millisecond || options.FrameLogFile != "/tmp/frames.jsonl" {
		t.Fatalf("unexpected startup options: %+v", options)
	}
	for _, asked := range settings.asked {
		if !asked.GetRaw() {
			t.Fatalf("expected raw request for %s", asked.GetKey())
		}
	}
	// On parses boolean literals and stringified booleans identically to server config parsing.
	for value, on := range map[string]bool{"true": true, `"true"`: true, "false": false, `"false"`: false, `"1"`: true, "null": false} {
		if On(value) != on {
			t.Errorf("On(%s) = %v, want %v", value, !on, on)
		}
	}
	// Shown detects unexpanded ${VAR} placeholders and masked secret markers that require re-fetching via Used.
	for value, shown := range map[string]bool{`"${SHELL}"`: true, `"run ${env:TOOL} now"`: true, `"` + config.Hidden + `"`: true,
		`"/bin/zsh"`: false, "5": false, `"$HOME"`: false} {
		if Shown(value) != shown {
			t.Errorf("Shown(%s) = %v, want %v", value, !shown, shown)
		}
	}
}
