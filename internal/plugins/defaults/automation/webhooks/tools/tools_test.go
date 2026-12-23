package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	webhooksconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/webhooks/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/webhooks/server"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	internalserver "github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// sessionTargets offers the session delivery target, where a webhook the agent makes delivers.
type sessionTargets struct{}

func (sessionTargets) Sources() []runner.Source { return nil }

func (sessionTargets) Targets(*config.Config) []runner.Target {
	return []runner.Target{{Kind: "session", Title: "Session", Rest: "id",
		Deliver: func(context.Context, *config.Config, string, runner.Delivery) error { return nil }}}
}

// TestTheAgentsNewWebhookIsOnAndAnswersToItsSession verifies that a webhook the agent subscribes with nothing but its name and events is
// on, verifies one pinned signature scheme, answers to the session that made it, and records that the agent made it.
func TestTheAgentsNewWebhookIsOnAndAnswersToItsSession(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	webhooksconfig.Register(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	host := runner.New(cfg, nil, &sessions.Registry{}, nil)
	t.Cleanup(func() {
		host.Close()
		cfg.Close()
	})
	host.Register(sessionTargets{})
	hooks := server.Register(&internalserver.Registry{}, cfg, host)
	r := registrant{hooks: hooks}
	call := &tools.Call{SessionID: "session-a", Env: &tools.Env{Config: cfg}}
	said, err := r.handle(t.Context(), call, input{Action: "subscribe", Name: "deploys", Events: &[]string{"push"}})
	if err != nil {
		t.Fatal(err)
	}
	var answer map[string]any
	if err := json.Unmarshal([]byte(said), &answer); err != nil {
		t.Fatalf("the subscribe answer %q is not JSON: %v", said, err)
	}
	if answer["status"] != "created" || answer["enabled"] != true || answer["deliver"] != "session:session-a" {
		t.Errorf("the subscribe answer = %v, want a new webhook that is on and delivers to session:session-a", answer)
	}
	stored, err := hooks.Load(cfg)
	if err != nil {
		t.Fatal(err)
	}
	hook := stored["deploys"]
	if hook == nil || hook.Disabled || hook.Deliver != "session:session-a" || hook.Agent != "session-a" || hook.Scheme == "" {
		t.Fatalf("the stored webhook = %+v, want it on, delivering to the session that made it, made by that session, with a scheme", hook)
	}
}
