package server

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	hooksconfig "github.com/lotekrelay/icebath/v2/internal/hooks/config"
	shellconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/shellhooks/config"
	shellhooks "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/shellhooks/hooks"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	webconfig "github.com/lotekrelay/icebath/v2/internal/web/config"
	hooksv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/hooks/v1"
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
	// The web settings decide which addresses a webhook may post to.
	webconfig.Register(cfg, func(*config.Config, string) []config.Option { return nil })
	// A hook that is tested runs with the environment the terminal host builds for the profile.
	term := terminal.New(cfg, nil)
	shell := shellhooks.Register(&hooks.Registry{}, nil, term)
	t.Cleanup(func() {
		_ = shell.Close()
		_ = term.Close()
	})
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
	return &service{config: cfg, verbs: &Verbs{config: cfg, shell: shell}}, path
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
		webhooks[0].GetPausedBy() != "${HOOK_VARIABLE} is not set" || !webhooks[0].GetPaused() || webhooks[0].GetState() != "Paused" {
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

// catalogued gives s the tools a session of its profile can call in these tests.
func catalogued(s *service) {
	catalog := &tools.Registry{}
	catalog.Register(fixedTools{
		{Name: "terminal", Title: "Shell", Group: "Terminal"},
		{Name: "write_file", Title: "Write file", Group: "Files"},
		{Name: "web_search", Title: "Web search", Group: "Web"},
		{Name: "web_extract", Title: "Web extract", Group: "Web"},
	})
	s.verbs.catalog = catalog
}

// TestListingDescribesAndOrdersEvents verifies that the listing orders events and points for display, the events with no title last,
// describes each point with its title, group and flags, and gives each hook its approval state.
func TestListingDescribesAndOrdersEvents(t *testing.T) {
	s, _ := served(t)
	catalogued(s)
	listing, err := s.List(t.Context(), &hooksv1.ListRequest{})
	if err != nil {
		t.Fatal(err)
	}
	points := listing.GetPoints()
	if points[0] != hooks.PreToolCall || points[len(points)-1] != hooks.TransformAPIErrorClassification {
		t.Fatalf("points = %v, want pre_tool_call first and the event with no title last", points)
	}
	for i, point := range listing.GetDescribed() {
		if point.GetName() != points[i] {
			t.Fatalf("described[%d] = %s, want %s", i, point.GetName(), points[i])
		}
	}
	byName := map[string]*hooksv1.Point{}
	for _, point := range listing.GetDescribed() {
		byName[point.GetName()] = point
	}
	tool := byName[hooks.PreToolCall]
	if tool.GetTitle() != "Before tool call" || tool.GetGroup() != shellconfig.GroupTools || !tool.GetTool() || !tool.GetBlocking() ||
		!tool.GetShell() || tool.GetAbout() == "" {
		t.Fatalf("pre_tool_call = %v", tool)
	}
	opened := byName[hooks.SessionOpen]
	if opened.GetTitle() != "Session opened" || opened.GetGroup() != shellconfig.GroupSessions || opened.GetTool() || opened.GetBlocking() ||
		!opened.GetShell() {
		t.Fatalf("on_session_open = %v", opened)
	}
	if plugin := byName[hooks.TransformAPIErrorClassification]; plugin.GetShell() {
		t.Fatalf("transform_api_error_classification = %v, want it marked for plugins alone", plugin)
	}
	hook := listing.GetHooks()[0]
	if hook.GetApproval() != hooksv1.Approval_APPROVAL_NOT_ALLOWED || !hook.GetPending() || hook.GetRuns() || listing.GetPending() != 1 ||
		hook.GetMatcherWords() != "${HOOK_TOOLS}" {
		t.Fatalf("unapproved hook = %v, pending %d", hook, listing.GetPending())
	}
}

// TestMatchEvaluatesAPatternAgainstTheProfileTools verifies that Match names the tools a pattern names and covers, words them by
// title, and reports an invalid pattern and a pattern on an event that is not a tool call.
func TestMatchEvaluatesAPatternAgainstTheProfileTools(t *testing.T) {
	s, _ := served(t)
	catalogued(s)
	tool := func(response *hooksv1.MatchResponse, name string) *hooksv1.MatchedTool {
		for _, each := range response.GetTools() {
			if each.GetName() == name {
				return each
			}
		}
		t.Fatalf("Match lists no tool %s: %v", name, response)
		return nil
	}
	named, err := s.Match(t.Context(), &hooksv1.MatchRequest{Event: hooks.PreToolCall, Matcher: "terminal|write_file"})
	if err != nil {
		t.Fatal(err)
	}
	if !named.GetValid() || named.GetWords() != "Shell and Write file" || !tool(named, "terminal").GetNamed() ||
		!tool(named, "write_file").GetNamed() || tool(named, "web_search").GetNamed() || tool(named, "web_search").GetCovered() {
		t.Fatalf("Match(terminal|write_file) = %v", named)
	}
	covered, err := s.Match(t.Context(), &hooksv1.MatchRequest{Event: hooks.PostToolCall, Matcher: "web_.*"})
	if err != nil {
		t.Fatal(err)
	}
	if !covered.GetValid() || tool(covered, "web_search").GetNamed() || !tool(covered, "web_search").GetCovered() ||
		!tool(covered, "web_extract").GetCovered() || tool(covered, "terminal").GetCovered() {
		t.Fatalf("Match(web_.*) = %v", covered)
	}
	every, err := s.Match(t.Context(), &hooksv1.MatchRequest{Event: hooks.PreToolCall, Matcher: "*"})
	if err != nil {
		t.Fatal(err)
	}
	if !every.GetValid() || every.GetWords() != "every tool" || !tool(every, "terminal").GetCovered() {
		t.Fatalf("Match(*) = %v", every)
	}
	invalid, err := s.Match(t.Context(), &hooksv1.MatchRequest{Event: hooks.PreToolCall, Matcher: "web_(.*"})
	if err != nil {
		t.Fatal(err)
	}
	if invalid.GetValid() || !strings.Contains(invalid.GetProblem(), "not a valid tool pattern") {
		t.Fatalf("Match(web_(.*) = %v", invalid)
	}
	elsewhere, err := s.Match(t.Context(), &hooksv1.MatchRequest{Event: hooks.SessionStart, Matcher: "terminal"})
	if err != nil {
		t.Fatal(err)
	}
	if elsewhere.GetValid() || elsewhere.GetProblem() == "" || elsewhere.GetWords() != "" {
		t.Fatalf("Match on on_session_start = %v", elsewhere)
	}
	if _, err := s.Match(t.Context(), &hooksv1.MatchRequest{Event: "nothing_of_the_kind", Matcher: "terminal"}); connect.CodeOf(err) !=
		connect.CodeInvalidArgument {
		t.Fatalf("Match on an unknown event = %v, want InvalidArgument", err)
	}
}

// TestTestingAHookUsesACallItWouldReceive verifies that Test refuses an unknown event with the valid ones, refuses a tool the matcher
// excludes and a matcher that covers no tool, picks a tool the matcher covers, and skips a hook a given tool does not reach.
func TestTestingAHookUsesACallItWouldReceive(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the sample hook is a POSIX shell script")
	}
	s, _ := served(t)
	catalogued(s)
	ctx := t.Context()
	if _, err := s.Test(ctx, &hooksv1.TestRequest{Event: "pre_tool_cal"}); connect.CodeOf(err) != connect.CodeInvalidArgument ||
		!strings.Contains(err.Error(), "Valid events: pre_tool_call") {
		t.Fatalf("Test of an unknown event = %v", err)
	}
	if _, err := s.Test(ctx, &hooksv1.TestRequest{Event: hooks.PreToolCall, Payload: "[1]"}); connect.CodeOf(err) !=
		connect.CodeInvalidArgument {
		t.Fatalf("Test with a payload that is not an object = %v", err)
	}
	script := filepath.Join(t.TempDir(), "write.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\ncat >/dev/null\necho '{}'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Add(ctx, &hooksv1.AddRequest{Event: hooks.PreToolCall, Command: script, Matcher: "write_file"}); err != nil {
		t.Fatal(err)
	}
	tested, err := s.Test(ctx, &hooksv1.TestRequest{Event: hooks.PreToolCall, Command: script, Payload: `{"args": {"path": "notes.md"}}`})
	if err != nil {
		t.Fatal(err)
	}
	if tested.GetTool() != "write_file" || len(tested.GetRuns()) != 1 || tested.GetRuns()[0].GetRun() == nil ||
		tested.GetRuns()[0].GetTool() != "write_file" {
		t.Fatalf("Test of a write_file hook = %v, want a write_file call", tested)
	}
	if _, err := s.Test(ctx, &hooksv1.TestRequest{Event: hooks.PreToolCall, Command: script, Tool: "terminal"}); err == nil ||
		!strings.Contains(err.Error(), "does not run for terminal") {
		t.Fatalf("Test with a tool the matcher excludes = %v", err)
	}
	all, err := s.Test(ctx, &hooksv1.TestRequest{Event: hooks.PreToolCall, Tool: "web_search"})
	if err != nil {
		t.Fatal(err)
	}
	for _, each := range all.GetRuns() {
		if each.GetSkipped() == "" || each.GetRun() != nil {
			t.Fatalf("Test of every hook for web_search ran %v, which does not run for web_search", each)
		}
	}
	if _, err := s.Edit(ctx, &hooksv1.EditRequest{Event: hooks.PreToolCall, Command: script, Fields: []string{shellconfig.Matcher},
		Matcher: "nothing_here"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Test(ctx, &hooksv1.TestRequest{Event: hooks.PreToolCall, Command: script}); err == nil ||
		!strings.Contains(err.Error(), "Give a tool to test with") {
		t.Fatalf("Test of a hook no tool reaches = %v", err)
	}
}

// TestRevokingUnderAutomaticApprovalSaysItStillRuns verifies that a revoke while automatic approval is on reports that the hook
// still runs, and how to turn automatic approval off.
func TestRevokingUnderAutomaticApprovalSaysItStillRuns(t *testing.T) {
	s, _ := served(t)
	ctx := t.Context()
	command := "${HOOK_DIR}/check.sh --token ${HOOK_TOKEN}"
	if _, err := s.Allow(ctx, &hooksv1.AllowRequest{Event: hooks.PreToolCall, Command: command}); err != nil {
		t.Fatal(err)
	}
	if err := s.config.Set(shellconfig.AutoAccept, true); err != nil {
		t.Fatal(err)
	}
	revoked, err := s.Revoke(ctx, &hooksv1.RevokeRequest{Event: hooks.PreToolCall, Command: command})
	if err != nil {
		t.Fatal(err)
	}
	if !revoked.GetRuns() || !strings.Contains(revoked.GetSaid(), "Automatic approval is on, so it still runs.") ||
		!strings.Contains(revoked.GetSaid(), "/hooks auto-accept off") {
		t.Fatalf("Revoke under automatic approval = %v", revoked)
	}
}

// TestWatchSendsOneListingPerChange verifies that Watch sends the listing at once, one listing after a change, none while nothing
// changes, and ends when its context does.
func TestWatchSendsOneListingPerChange(t *testing.T) {
	s, _ := served(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	sent := make(chan *hooksv1.ListResponse, 16)
	ended := make(chan error, 1)
	go func() {
		ended <- s.verbs.Watch(ctx, s.config, func(listing *hooksv1.ListResponse) error {
			sent <- listing
			return nil
		})
	}()
	next := func(what string) *hooksv1.ListResponse {
		t.Helper()
		select {
		case listing := <-sent:
			return listing
		case <-time.After(10 * time.Second):
			t.Fatalf("Watch sent nothing %s", what)
			return nil
		}
	}
	quiet := func(what string) {
		t.Helper()
		select {
		case listing := <-sent:
			t.Fatalf("Watch sent a listing %s: %v", what, listing)
		case <-time.After(3 * time.Second):
		}
	}
	if first := next("on subscribe"); first.GetHooks()[0].GetAllowed() {
		t.Fatalf("first listing = %v", first)
	}
	quiet("while nothing changed")
	if _, err := s.Allow(ctx, &hooksv1.AllowRequest{Event: hooks.PreToolCall, Command: "${HOOK_DIR}/check.sh --token ${HOOK_TOKEN}"}); err != nil {
		t.Fatal(err)
	}
	if after := next("after an approval"); !after.GetHooks()[0].GetAllowed() {
		t.Fatalf("listing after an approval = %v", after)
	}
	quiet("after the one listing an approval changes")
	if err := s.config.Set(shellconfig.AutoAccept, true); err != nil {
		t.Fatal(err)
	}
	if after := next("after a setting change"); !after.GetAcceptAll() {
		t.Fatalf("listing after turning automatic approval on = %v", after)
	}
	quiet("after the one listing a setting change changes")
	cancel()
	select {
	case err := <-ended:
		if err != nil {
			t.Fatalf("Watch ended with %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Watch did not end with its context")
	}
}
