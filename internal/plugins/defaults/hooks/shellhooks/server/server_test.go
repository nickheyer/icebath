package server

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	hooksconfig "github.com/nickheyer/icebath/v2/internal/hooks/config"
	shellconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/shellhooks/config"
	shellhooks "github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/shellhooks/hooks"
	hooksv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/hooks/v1"
)

// Sample config containing env var references and an inline YAML comment.
const settings = "hooks:\n  shell:\n    events:\n      pre_tool_call:\n        # the check\n" +
	"        - command: ${HOOK_DIR}/check.sh --token ${HOOK_TOKEN}\n          matcher: ${HOOK_TOOLS}\n          timeout: 30\n" +
	"    outbound:\n      team:\n        url: https://example.test/hooks/${HOOK_KEY}\n        events:\n          - post_tool_call\n" +
	"        secret_env: ${HOOK_VARIABLE}\n"

// served initializes a test hooks service with the sample config and returns the service and config file path.
func served(t *testing.T) (*service, string) {
	t.Helper()
	for name, value := range map[string]string{"HOOK_DIR": "/opt/hooks", "HOOK_TOKEN": "tok-never-shown", "HOOK_TOOLS": "terminal",
		"HOOK_KEY": "key-never-shown", "HOOK_VARIABLE": "HOOK_SIGNING_NEVER_SHOWN", "ICEBATH_ACCEPT_HOOKS": ""} {
		t.Setenv(name, value)
	}
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	hooksconfig.Register(cfg)
	shellconfig.Register(cfg)
	shell := shellhooks.Register(&hooks.Registry{}, nil, nil)
	shell.Guard(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(cfg.ProfileDir("default"), "config.yaml")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(settings+"other:\n  kept: 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set("other.kept", 1); err != nil {
		t.Fatal(err)
	}
	return &service{config: cfg, shell: shell}, path
}

func file(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// unread fails the test if text contains any expanded env var secret value.
func unread(t *testing.T, what string, text string) {
	t.Helper()
	for _, value := range []string{"tok-never-shown", "key-never-shown", "/opt/hooks", "HOOK_SIGNING_NEVER_SHOWN"} {
		if strings.Contains(text, value) {
			t.Fatalf("%s leaked %s:\n%s", what, value, text)
		}
	}
}

func TestListingShowsWhatIsWritten(t *testing.T) {
	s, _ := served(t)
	ctx := context.Background()
	listing, err := s.List(ctx, &hooksv1.ListRequest{})
	if err != nil {
		t.Fatal(err)
	}
	unread(t, "listing", listing.String())
	if hooks := listing.GetHooks(); len(hooks) != 1 || hooks[0].GetCommand() != "${HOOK_DIR}/check.sh --token ${HOOK_TOKEN}" ||
		hooks[0].GetMatcher() != "${HOOK_TOOLS}" {
		t.Fatalf("unexpected hooks listing: %v", hooks)
	}
	webhooks := listing.GetWebhooks()
	if len(webhooks) != 1 || webhooks[0].GetUrl() != "https://example.test/hooks/${HOOK_KEY}" ||
		webhooks[0].GetLabel() != "https://example.test/hooks/${HOOK_KEY}" || webhooks[0].GetSecretEnv() != "${HOOK_VARIABLE}" ||
		webhooks[0].GetUnsigned() != "${HOOK_VARIABLE} is not set" {
		t.Fatalf("unexpected webhooks listing: %v", webhooks)
	}
}

func TestChangesNameHooksAsListed(t *testing.T) {
	s, path := served(t)
	ctx := context.Background()
	listing, err := s.List(ctx, &hooksv1.ListRequest{})
	if err != nil {
		t.Fatal(err)
	}
	command := listing.GetHooks()[0].GetCommand()
	before := file(t, path)
	changed, err := s.Edit(ctx, &hooksv1.EditRequest{Event: "pre_tool_call", Command: command, Fields: []string{shellconfig.Timeout},
		Timeout: 45})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := file(t, path), strings.Replace(before, "timeout: 30", "timeout: 45", 1); got != want {
		t.Fatalf("after edit, file:\n%s\nwant:\n%s", got, want)
	}
	unread(t, "edit response", changed.String())
	// Allow succeeds with both raw and expanded commands, and Revoke works by raw command.
	for _, typed := range []string{command, "/opt/hooks/check.sh --token tok-never-shown"} {
		allowed, err := s.Allow(ctx, &hooksv1.AllowRequest{Event: "pre_tool_call", Command: typed})
		if err != nil {
			t.Fatal(err)
		}
		unread(t, "allow response", allowed.String())
		if hook := allowed.GetHooks().GetHooks()[0]; !hook.GetAllowed() {
			t.Fatalf("after Allow(%q), hook=%v", typed, hook)
		}
	}
	revoked, err := s.Revoke(ctx, &hooksv1.RevokeRequest{Event: "pre_tool_call", Command: command})
	if err != nil {
		t.Fatal(err)
	}
	if revoked.GetRemoved() != 1 || revoked.GetHooks().GetHooks()[0].GetAllowed() {
		t.Fatalf("unexpected revoke response: %v", revoked)
	}
	// Check returns the unexpanded command in its result.
	tested, err := s.Check(ctx, &hooksv1.CheckRequest{Event: "pre_tool_call", Command: command})
	if err != nil {
		t.Fatal(err)
	}
	unread(t, "check response", tested.String())
	if checks := tested.GetChecks(); len(checks) != 1 || checks[0].GetCommand() != command {
		t.Fatalf("unexpected check response: %v", checks)
	}
}
