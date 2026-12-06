package provider

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/codeassist"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// Settings of a provider in a profile of its own, credits spent as asked
func settings(t *testing.T, credits bool) config.View {
	t.Helper()
	dir := t.TempDir()
	cfg := config.New(filepath.Join(dir, "icebath"))
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	view := cfg.In("default").View("providers.gemini-cli")
	if credits {
		if err := view.Set(UseCredits, true); err != nil {
			t.Fatal(err)
		}
	}
	return view
}

func TestARequestIsShapedAsGeminiCLIsAre(t *testing.T) {
	envelope := map[string]any{"model": "gemini-3.5-flash", "project": "p"}
	request := map[string]any{"contents": []any{}}
	shape(&provider.Call{SessionID: "session-1", Settings: settings(t, false)}, envelope, request)
	if envelope["model"] != "gemini-3-flash" || request["session_id"] != "session-1" || envelope["enabled_credit_types"] != nil {
		t.Errorf("the request is %v in %v", request, envelope)
	}
	if prompt, _ := envelope["user_prompt_id"].(string); !strings.HasPrefix(prompt, "session-1########") || len(prompt) <= len("session-1########") {
		t.Errorf("the prompt id is %q", prompt)
	}
	shape(&provider.Call{Settings: settings(t, true)}, envelope, request)
	if credits, _ := envelope["enabled_credit_types"].([]string); len(credits) != 1 || credits[0] != codeassist.OneCredits {
		t.Errorf("credits asked for gave %v", envelope["enabled_credit_types"])
	}
	if session, _ := request["session_id"].(string); session == "" || session == "session-1" {
		t.Errorf("a request of no session has the session %q", session)
	}
	counted := map[string]any{"model": "models/m", "contents": []any{}, "systemInstruction": map[string]any{}, "tools": []any{}}
	count(nil, counted)
	if len(counted) != 2 || counted["contents"] == nil {
		t.Errorf("a count sends %v", counted)
	}
}

func TestTheKindSpeaksCodeAssistOnThePlan(t *testing.T) {
	spec := specs{}.Specs()[0]
	if spec.Assist == nil || spec.Mode != provider.ModeGeminiNative || !spec.SignIn || !spec.Included || !spec.ModelLimits || spec.Auth != provider.AuthOAuth {
		t.Errorf("the kind is %+v", spec)
	}
	if got := headers(&provider.Call{Model: "gemini-3.5-flash"})["User-Agent"]; !strings.Contains(got, "/gemini-3-flash (") {
		t.Errorf("the user agent is %q", got)
	}
}
