package hooks

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode"

	"github.com/dlclark/regexp2/v2"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/approvals"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	hooksconfig "github.com/lotekrelay/icebath/v2/internal/hooks/config"
	shellconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/shellhooks/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/shellhooks/folders"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
)

// Sample config containing env var references, literal and env-referenced secrets, and inline YAML comments.
const settings = "hooks:\n  shell:\n    events:\n      pre_tool_call:\n        # the check\n" +
	"        - command: ${HOOK_DIR}/check.sh --token ${HOOK_TOKEN}\n          matcher: ${HOOK_TOOLS}\n          timeout: 30\n" +
	"      post_tool_call:\n        - command: ~/hooks/log.sh\n    outbound:\n      # the team\n      team:\n" +
	"        url: https://example.test/hooks/${HOOK_KEY}\n        events:\n          - post_tool_call\n        name: Team\n" +
	"        secret: a-literal-secret\n      bot:\n        url: https://bot.test/in\n        events:\n          - on_session_end\n" +
	"        secret: ${HOOK_SIGNING}\n"

// Raw and expanded pre_tool_call hook commands.
const (
	checkWritten = "${HOOK_DIR}/check.sh --token ${HOOK_TOKEN}"
	checkRuns    = "/opt/hooks/check.sh --token tok-never-shown"
)

// managed sets up a registrant and profile config seeded with text and returns the registrant, config, and config file path.
func managed(t *testing.T, text string) (*Registrant, *config.Config, string) {
	t.Helper()
	for name, value := range map[string]string{"HOOK_DIR": "/opt/hooks", "HOOK_TOKEN": "tok-never-shown", "HOOK_TOOLS": "terminal",
		"HOOK_KEY": "key-never-shown", "HOOK_SIGNING": "signing-never-shown", "ICEBATH_ACCEPT_HOOKS": ""} {
		t.Setenv(name, value)
	}
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	hooksconfig.Register(cfg)
	shellconfig.Register(cfg)
	r := Register(&hooks.Registry{}, nil, nil)
	r.Guard(cfg)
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
	if err := os.WriteFile(path, []byte(text+"other:\n  kept: 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set("other.kept", 1); err != nil {
		t.Fatal(err)
	}
	return r, cfg, path
}

func file(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// inOrder reports whether every line in before appears in after in the same relative order.
func inOrder(before, after string) bool {
	lines := strings.Split(after, "\n")
	at := 0
	for line := range strings.SplitSeq(before, "\n") {
		for at < len(lines) && lines[at] != line {
			at++
		}
		if at == len(lines) {
			return false
		}
		at++
	}
	return true
}

// viewOf finds the Overview View matching event and raw command string.
func viewOf(t *testing.T, r *Registrant, cfg *config.Config, event, command string) View {
	t.Helper()
	views, _, err := r.Overview(cfg)
	if err != nil {
		t.Fatal(err)
	}
	for _, view := range views {
		if view.Event == event && view.Written == command {
			return view
		}
	}
	t.Fatalf("missing hook %s on %s among %+v", command, event, views)
	return View{}
}

func TestReadForUseShownAsWritten(t *testing.T) {
	r, cfg, _ := managed(t, settings)
	check := viewOf(t, r, cfg, hooks.PreToolCall, checkWritten)
	if check.Command != checkRuns || check.Matcher.Written != "${HOOK_TOOLS}" || check.Matcher.Text != "terminal" {
		t.Fatalf("unexpected hook spec: %+v", check.Spec)
	}
	if ok, err := check.Matcher.Matches("terminal"); !ok || err != nil {
		t.Fatal("hook matcher did not match expanded tool name")
	}
	team, bot := r.Target(cfg, "team"), r.Target(cfg, "bot")
	if team == nil || team.Address != "https://example.test/hooks/${HOOK_KEY}" ||
		team.URL != "https://example.test/hooks/key-never-shown" || team.Label() != "Team" || team.Secret != "a-literal-secret" {
		t.Fatalf("unexpected team webhook: %+v", team)
	}
	if bot == nil || bot.Label() != "https://bot.test/in" || bot.Secret != "signing-never-shown" {
		t.Fatalf("unexpected bot webhook: %+v", bot)
	}
	// Stored accepts both unexpanded and expanded forms.
	for _, typed := range []string{checkWritten, checkRuns} {
		if got := r.Stored(cfg, hooks.PreToolCall, typed); got != checkWritten {
			t.Fatalf("Stored(%q) = %q, want %q", typed, got, checkWritten)
		}
	}
	if _, ok := r.Find(cfg, hooks.PreToolCall, checkWritten); !ok {
		t.Fatal("Find did not locate hook by raw command")
	}
	if names := Ignored(cfg); len(names) != 0 {
		t.Fatalf("unexpected ignored events: %v", names)
	}
}

func TestWebhookSecretsAreMasked(t *testing.T) {
	_, cfg, _ := managed(t, settings)
	_, setting, _ := cfg.Setting(shellconfig.Outbound)
	listed, _ := cfg.Listed(setting).(map[string]any)
	team, _ := listed["team"].(map[string]any)
	bot, _ := listed["bot"].(map[string]any)
	if team[shellconfig.Secret] != config.Hidden || team[shellconfig.URL] != "https://example.test/hooks/${HOOK_KEY}" ||
		bot[shellconfig.Secret] != "${HOOK_SIGNING}" {
		t.Fatalf("unexpected webhook listing: %v", listed)
	}
	// Verify EntryField secret metadata for each webhook field.
	for path, secret := range map[string]bool{"team." + shellconfig.Secret: true, "team." + shellconfig.URL: false, "team.secret_env": false} {
		if field, ok := setting.EntryField(path); !ok || config.Secretive(field) != secret {
			t.Fatalf("%s EntryField = (%+v, %v), want secret=%v", path, field, ok, secret)
		}
	}
}

func TestHookChangesKeepWhatIsWritten(t *testing.T) {
	r, cfg, path := managed(t, settings)
	before := file(t, path)
	// Editing timeout updates only the timeout line, preserving command placeholders and comments.
	if _, err := r.EditHook(cfg, hooks.PreToolCall, checkWritten, map[string]any{shellconfig.Timeout: 45}); err != nil {
		t.Fatal(err)
	}
	if got, want := file(t, path), strings.Replace(before, "timeout: 30", "timeout: 45", 1); got != want {
		t.Fatalf("after timeout edit, file:\n%s\nwant:\n%s", got, want)
	}
	// Adding and removing a hook restores the original file contents.
	before = file(t, path)
	said, err := r.AddHook(cfg, Hook{Event: hooks.PreToolCall, Command: "${HOOK_DIR}/second.sh"}, false)
	if err != nil {
		t.Fatal(err)
	}
	got := file(t, path)
	if !inOrder(before, got) || !strings.Contains(got, "${HOOK_DIR}/second.sh") || strings.Contains(said, "/opt/hooks") {
		t.Fatalf("after add, file:\n%s\nmessage: %s", got, said)
	}
	if n, err := r.Remove(cfg, hooks.PreToolCall, "${HOOK_DIR}/second.sh"); err != nil || n != 1 {
		t.Fatalf("removed %d: %v", n, err)
	}
	if got := file(t, path); got != before {
		t.Fatalf("after add+remove, file:\n%s\nwant:\n%s", got, before)
	}
	// Updating the command replaces only the command line and preserves env references in the response.
	said, err = r.EditHook(cfg, hooks.PreToolCall, checkWritten, map[string]any{shellconfig.Command: "${HOOK_DIR}/lint.sh"})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := file(t, path), strings.Replace(before, checkWritten, "${HOOK_DIR}/lint.sh", 1); got != want {
		t.Fatalf("after command edit, file:\n%s\nwant:\n%s", got, want)
	}
	if strings.Contains(said, "/opt/hooks") || !strings.Contains(said, "${HOOK_DIR}/lint.sh") {
		t.Fatalf("unexpected edit message: %s", said)
	}
}

func TestConsentIsOfWhatRuns(t *testing.T) {
	r, cfg, _ := managed(t, settings)
	if _, err := r.Approve(cfg, hooks.PreToolCall, checkWritten); err != nil {
		t.Fatal(err)
	}
	// Allowlist stores the raw command and expanded command digest without leaking env values.
	allowlist := file(t, Allowlist(cfg))
	if !strings.Contains(allowlist, `"command": "`+checkWritten+`"`) || !strings.Contains(allowlist, digest(checkRuns)) ||
		strings.Contains(allowlist, "tok-never-shown") {
		t.Fatalf("unexpected allowlist contents:\n%s", allowlist)
	}
	if !viewOf(t, r, cfg, hooks.PreToolCall, checkWritten).Allowed {
		t.Fatal("approved hook is not marked allowed")
	}
	// Changing a referenced variable invalidates approval until re-approved.
	t.Setenv("HOOK_TOKEN", "another-token")
	if viewOf(t, r, cfg, hooks.PreToolCall, checkWritten).Allowed {
		t.Fatal("hook remained allowed after referenced env var changed")
	}
	t.Setenv("HOOK_TOKEN", "tok-never-shown")
	// Editing a hook command transfers its existing approval and can be revoked by raw command.
	if _, err := r.EditHook(cfg, hooks.PreToolCall, checkWritten, map[string]any{shellconfig.Command: "${HOOK_DIR}/lint.sh"}); err != nil {
		t.Fatal(err)
	}
	if !viewOf(t, r, cfg, hooks.PreToolCall, "${HOOK_DIR}/lint.sh").Allowed {
		t.Fatal("hook lost approval after command edit")
	}
	if strings.Contains(file(t, Allowlist(cfg)), checkWritten) {
		t.Fatal("stale approval for old command remained in allowlist")
	}
	if n, err := r.Revoke(cfg, "", "${HOOK_DIR}/lint.sh"); err != nil || n != 1 {
		t.Fatalf("revoked %d: %v", n, err)
	}
	if viewOf(t, r, cfg, hooks.PreToolCall, "${HOOK_DIR}/lint.sh").Allowed {
		t.Fatal("revoked hook remained allowed")
	}
	// Removing an approved hook also deletes its allowlist entry.
	if _, err := r.AddHook(cfg, Hook{Event: hooks.SessionEnd, Command: "${HOOK_DIR}/end.sh"}, true); err != nil {
		t.Fatal(err)
	}
	if !viewOf(t, r, cfg, hooks.SessionEnd, "${HOOK_DIR}/end.sh").Allowed {
		t.Fatal("added and approved hook is not marked allowed")
	}
	if _, err := r.Remove(cfg, hooks.SessionEnd, "${HOOK_DIR}/end.sh"); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(file(t, Allowlist(cfg)), "end.sh") {
		t.Fatal("removed hook approval remained in allowlist")
	}
}

func TestHookChecksJudgeWhatItReads(t *testing.T) {
	r, cfg, _ := managed(t, settings)
	// Invalid expanded matcher is rejected while reporting only the unexpanded placeholder.
	t.Setenv("HOOK_BAD", "(bad-never-shown")
	_, err := r.AddHook(cfg, Hook{Event: hooks.PreToolCall, Command: "~/hooks/other.sh", Matcher: "${HOOK_BAD}"}, false)
	if err == nil || !strings.Contains(err.Error(), "${HOOK_BAD}") || strings.Contains(err.Error(), "bad-never-shown") {
		t.Fatalf("unexpected invalid matcher error: %v", err)
	}
	// Duplicate expanded commands on the same event are rejected without leaking expanded values.
	_, err = r.AddHook(cfg, Hook{Event: hooks.PreToolCall, Command: "/opt/hooks/check.sh --token ${HOOK_TOKEN}"}, false)
	if err == nil || strings.Contains(err.Error(), "tok-never-shown") {
		t.Fatalf("unexpected duplicate hook error: %v", err)
	}
	// Commands that expand to empty string are rejected via config updates too.
	t.Setenv("HOOK_EMPTY", "")
	empty := []any{map[string]any{shellconfig.Command: "${HOOK_EMPTY}"}}
	if err := cfg.Change(shellconfig.Events+"."+hooks.PostToolCall, empty); err == nil {
		t.Fatal("expected error for hook expanding to empty command")
	}
	// Unknown event keys are rejected even with an empty list.
	if err := cfg.Change(shellconfig.Events+".nothing_of_the_kind", []any{}); err == nil {
		t.Fatal("expected error for unknown hook event key")
	}
}

func TestWebhookChangesKeepWhatIsWritten(t *testing.T) {
	r, cfg, path := managed(t, settings)
	before := file(t, path)
	said, err := r.EditWebhook(cfg, "team", shellconfig.Name, "Crew")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := file(t, path), strings.Replace(before, "name: Team", "name: Crew", 1); got != want {
		t.Fatalf("after rename, file:\n%s\nwant:\n%s", got, want)
	}
	if !strings.Contains(said, "https://example.test/hooks/${HOOK_KEY}") || strings.Contains(said, "key-never-shown") {
		t.Fatalf("unexpected webhook edit message: %s", said)
	}
	// Echoing the masked secret placeholder leaves the config file unchanged.
	before = file(t, path)
	if _, err := r.EditWebhook(cfg, "team", shellconfig.Secret, config.Hidden); err != nil {
		t.Fatal(err)
	}
	if got := file(t, path); got != before {
		t.Fatalf("masked secret edit modified file:\n%s", got)
	}
	// Variable URLs are validated after expansion while stored unexpanded.
	t.Setenv("HOOK_ADDRESS", "https://crew.test/in")
	if _, err := r.EditWebhook(cfg, "team", shellconfig.URL, "${HOOK_ADDRESS}"); err != nil {
		t.Fatal(err)
	}
	want := strings.Replace(before, "url: https://example.test/hooks/${HOOK_KEY}", "url: ${HOOK_ADDRESS}", 1)
	if got := file(t, path); got != want {
		t.Fatalf("after url edit, file:\n%s\nwant:\n%s", got, want)
	}
	t.Setenv("HOOK_NOT_WEB", "ftp://crew.test")
	if _, err := r.EditWebhook(cfg, "team", shellconfig.URL, "${HOOK_NOT_WEB}"); err == nil {
		t.Fatal("expected error for non-http(s) expanded webhook URL")
	}
	team := r.Target(cfg, "team")
	if team == nil || team.Address != "${HOOK_ADDRESS}" || team.URL != "https://crew.test/in" || team.Label() != "Crew" {
		t.Fatalf("unexpected target: %+v", team)
	}
	// Writing back the full listed webhook (including masked secret) leaves the file unchanged.
	before = file(t, path)
	_, setting, _ := cfg.Setting(shellconfig.Outbound)
	listed, _ := cfg.Listed(setting).(map[string]any)
	if err := cfg.Change(shellconfig.Outbound+".team", listed["team"]); err != nil {
		t.Fatal(err)
	}
	if got := file(t, path); got != before {
		t.Fatalf("round-tripping listed webhook modified file:\n%s\nwant:\n%s", got, before)
	}
	// Adding and removing a webhook with an env-referenced URL preserves the placeholder in storage and output.
	t.Setenv("HOOK_SLACK", "https://hooks.slack.test/services/path-never-shown")
	key, said, err := r.AddWebhook(cfg, Webhook{URL: "${HOOK_SLACK}", Events: []string{hooks.PostToolCall}})
	if err != nil {
		t.Fatal(err)
	}
	kept := cfg.Stored(shellconfig.Outbound + "." + key + "." + shellconfig.URL)
	if kept != "${HOOK_SLACK}" || strings.Contains(said, "path-never-shown") {
		t.Fatalf("stored=%v message=%s", kept, said)
	}
	said, err = r.RemoveWebhook(cfg, key)
	if err != nil || !strings.Contains(said, "${HOOK_SLACK}") || strings.Contains(said, "path-never-shown") {
		t.Fatalf("remove message=%s err=%v", said, err)
	}
}

func TestSettingsWritesGoThroughTheHooks(t *testing.T) {
	_, cfg, path := managed(t, settings)
	before := file(t, path)
	_, setting, _ := cfg.Setting(shellconfig.Events)
	listed, _ := cfg.Listed(setting).(map[string]any)
	list, _ := listed[hooks.PreToolCall].([]any)
	if len(list) != 1 {
		t.Fatalf("unexpected listed hooks: %v", listed)
	}
	hook, _ := list[0].(map[string]any)
	if hook[shellconfig.Command] != checkWritten || hook[shellconfig.Matcher] != "${HOOK_TOOLS}" {
		t.Fatalf("unexpected listed hook: %v", hook)
	}
	// Updating a single field in the listed entry changes only that field in the config file.
	changed := maps.Clone(hook)
	changed[shellconfig.Timeout] = 45
	sent := []any{changed}
	key := shellconfig.Events + "." + hooks.PreToolCall
	if err := cfg.Plan(setting, hooks.PreToolCall, key, sent, sent, sent).Keep(); err != nil {
		t.Fatal(err)
	}
	if got, want := file(t, path), strings.Replace(before, "timeout: 30", "timeout: 45", 1); got != want {
		t.Fatalf("after config Plan edit, file:\n%s\nwant:\n%s", got, want)
	}
}

func TestRenamedWebhookKeepsItsPlace(t *testing.T) {
	_, cfg, path := managed(t, settings)
	before := file(t, path)
	if err := cfg.Rename(shellconfig.Outbound+".team", "crew"); err != nil {
		t.Fatal(err)
	}
	if got, want := file(t, path), strings.Replace(before, "team:", "crew:", 1); got != want {
		t.Fatalf("after webhook rename, file:\n%s\nwant:\n%s", got, want)
	}
	// Conflicting target key, field key, and missing webhook renames are rejected.
	for _, rename := range [][2]string{{"crew", "bot"}, {"crew." + shellconfig.URL, "address"}, {"none", "some"}} {
		if err := cfg.Rename(shellconfig.Outbound+"."+rename[0], rename[1]); err == nil {
			t.Fatalf("expected error renaming %s to %s", rename[0], rename[1])
		}
	}
}

func TestRenamedEventTakesItsHooksAndConsent(t *testing.T) {
	r, cfg, path := managed(t, settings)
	if _, err := r.Approve(cfg, hooks.PostToolCall, "~/hooks/log.sh"); err != nil {
		t.Fatal(err)
	}
	allowed := viewOf(t, r, cfg, hooks.PostToolCall, "~/hooks/log.sh")
	before := file(t, path)
	if err := cfg.Rename(shellconfig.Events+"."+hooks.PostToolCall, hooks.SessionEnd); err != nil {
		t.Fatal(err)
	}
	if got, want := file(t, path), strings.Replace(before, hooks.PostToolCall+":\n", hooks.SessionEnd+":\n", 1); got != want {
		t.Fatalf("after event rename, file:\n%s\nwant:\n%s", got, want)
	}
	moved := viewOf(t, r, cfg, hooks.SessionEnd, "~/hooks/log.sh")
	if !moved.Allowed || moved.ApprovedAt != allowed.ApprovedAt {
		t.Fatalf("approval did not transfer: got %+v, want %+v", moved, allowed)
	}
	// Invalid target events (non-tool event for matcher hook, unknown event, occupied target, missing source) are rejected.
	for _, rename := range [][2]string{{hooks.PreToolCall, hooks.SessionStart}, {hooks.PreToolCall, "nothing_of_the_kind"},
		{hooks.PreToolCall, hooks.SessionEnd}, {hooks.PostToolCall, hooks.PreToolCall}} {
		if err := cfg.Rename(shellconfig.Events+"."+rename[0], rename[1]); err == nil {
			t.Fatalf("expected error renaming %s to %s", rename[0], rename[1])
		}
	}
	if got := file(t, path); !strings.Contains(got, hooks.PreToolCall+":\n") {
		t.Fatalf("rejected rename modified file:\n%s", got)
	}
}

// Config with env var placeholders that expand to invalid values.
const warned = "hooks:\n  shell:\n    events:\n      on_session_start:\n        - command: ~/hooks/start.sh\n" +
	"          matcher: ${HOOK_PATTERN}\n          timeout: ${HOOK_SECONDS}\n      pre_tool_call:\n        - command: ~/hooks/check.sh\n" +
	"          matcher: ${HOOK_BAD}\n    outbound:\n      team:\n        url: ftp://example.test/${HOOK_KEY}\n" +
	"        events:\n          - post_tool_call\n      crew:\n        url: https://crew.test/in\n        events:\n" +
	"          - ${HOOK_EVENT}\n          - post_tool_call\n        secret_env: ${HOOK_VARIABLE}\n"

func TestWarningsShowWhatIsWritten(t *testing.T) {
	var logged bytes.Buffer
	was := log.Logger
	log.Logger = zerolog.New(&logged).Level(zerolog.InfoLevel)
	t.Cleanup(func() { log.Logger = was })
	for name, value := range map[string]string{"HOOK_PATTERN": "pattern-never-shown", "HOOK_SECONDS": "seconds-never-shown",
		"HOOK_BAD": "(bad-never-shown", "HOOK_EVENT": "event-never-shown", "HOOK_VARIABLE": "HOOK_VARIABLE_NEVER_SHOWN"} {
		t.Setenv(name, value)
	}
	r, cfg, _ := managed(t, warned)
	r.Configured(cfg)
	r.Targets(cfg)
	text := logged.String()
	for _, written := range []string{"${HOOK_PATTERN}", "${HOOK_SECONDS}", "${HOOK_BAD}", "${HOOK_KEY}", "${HOOK_EVENT}",
		"${HOOK_VARIABLE}"} {
		if !strings.Contains(text, written) {
			t.Fatalf("missing warning for %s:\n%s", written, text)
		}
	}
	for _, value := range []string{"pattern-never-shown", "seconds-never-shown", "bad-never-shown", "key-never-shown", "event-never-shown",
		"HOOK_VARIABLE_NEVER_SHOWN"} {
		if strings.Contains(text, value) {
			t.Fatalf("warning leaked expanded value %s:\n%s", value, text)
		}
	}
	crew := r.Target(cfg, "crew")
	if crew == nil || crew.Variable != "${HOOK_VARIABLE}" || crew.SecretEnv != "HOOK_VARIABLE_NEVER_SHOWN" || !crew.Missing {
		t.Fatalf("unexpected crew target: %+v", crew)
	}
}

func TestFailuresNameWhatIsWritten(t *testing.T) {
	spec := Spec{Event: hooks.PreToolCall, Command: checkRuns, Written: checkWritten}
	if got := program(spec, "/opt/hooks/check.sh"); got != "${HOOK_DIR}/check.sh" {
		t.Fatalf("program() = %q, want ${HOOK_DIR}/check.sh", got)
	}
	for _, err := range []error{&fs.PathError{Op: "fork/exec", Path: "/opt/hooks/check.sh", Err: fs.ErrNotExist},
		&fs.PathError{Op: "fork/exec", Path: "/opt/hooks/check.sh", Err: fs.ErrPermission},
		&fs.PathError{Op: "fork/exec", Path: "/opt/hooks/check.sh", Err: errors.New("argument list too long")},
		errors.New("exec: /opt/hooks/check.sh: odd")} {
		if said := startFailure("${HOOK_DIR}/check.sh", "/opt/hooks/check.sh", err); strings.Contains(said, "/opt/hooks") ||
			!strings.Contains(said, "${HOOK_DIR}/check.sh") {
			t.Fatalf("startFailure(%v) = %q", err, said)
		}
	}
	if message, _ := failedClosed(spec, "It failed.")["message"].(string); !strings.Contains(message, checkWritten) ||
		strings.Contains(message, "tok-never-shown") {
		t.Fatalf("unexpected failedClosed message: %s", message)
	}
	// Error messages for expanded webhook URLs must substitute the unexpanded host and path.
	s := &sending{url: "https://hidden.test/in/key-never-shown", address: "https://${HOOK_HOST}/in/${HOOK_KEY}"}
	if got := s.unread("Blocked request to private address during connect: hidden.test -> 10.0.0.1"); got !=
		"Blocked request to private address during connect: ${HOOK_HOST} -> 10.0.0.1" {
		t.Fatalf("unread() = %q", got)
	}
	failure := s.failed(&url.Error{Op: "Post", URL: s.url, Err: errors.New("dial tcp: lookup hidden.test: no such host")})
	if failure.Error() != "dial tcp: lookup ${HOOK_HOST}: no such host" {
		t.Fatalf("failed() = %v", failure)
	}
	// TestWebhook error output must preserve placeholders without exposing expanded env values.
	r, cfg, _ := managed(t, settings)
	t.Setenv("HOOK_HOST", "bad host.test")
	if _, err := r.EditWebhook(cfg, "bot", shellconfig.URL, "https://${HOOK_HOST}/in/${HOOK_KEY}"); err != nil {
		t.Fatal(err)
	}
	tried, err := r.TestWebhook(context.Background(), cfg, "bot", "")
	if err != nil || tried.OK || !strings.Contains(tried.Said, "https://${HOOK_HOST}/in/${HOOK_KEY}") ||
		strings.Contains(tried.Said, "key-never-shown") || strings.Contains(tried.Said, "bad host") {
		t.Fatalf("TestWebhook() = (%+v, err=%v)", tried, err)
	}
}

// TestFlushKeepsInMemoryConsentWhenAllowlistUnwritable verifies profile Stop (Flush) preserves approvals held in memory and guards,
// while Forget drops them on profile deletion.
func TestFlushKeepsInMemoryConsentWhenAllowlistUnwritable(t *testing.T) {
	r, cfg, _ := managed(t, settings)
	t.Cleanup(func() {
		_ = r.Close()
		cfg.Close()
	})

	// Make the allowlist unwritable by placing a directory at its path so Accept keeps approval in memory.
	if err := os.MkdirAll(Allowlist(cfg), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := r.Accept(t.Context(), cfg); err != nil {
		t.Fatalf("Accept() error = %v", err)
	}
	hasCheck := func() bool {
		return slices.ContainsFunc(r.Hooks(cfg), func(h hooks.Hook) bool {
			return h.Point == hooks.PreToolCall && strings.Contains(h.Name, checkWritten)
		})
	}
	if !hasCheck() {
		t.Fatal("accepted hook not returned by Hooks() before Flush")
	}

	r.Flush(cfg, cfg.Profile())
	if !hasCheck() {
		t.Fatal("Flush dropped in-memory consent for hook with unwritable allowlist")
	}

	r.Forget(cfg, cfg.Profile())
	if hasCheck() {
		t.Fatal("Forget kept in-memory consent after profile deletion")
	}
}

// TestRenameKeepsProfileFolderApproval verifies renaming a profile re-roots its hook folder approvals so they remain allowed.
func TestRenameKeepsProfileFolderApproval(t *testing.T) {
	r, cfg, _ := managed(t, "")
	t.Cleanup(func() {
		_ = r.Close()
		cfg.Close()
	})

	dirA := cfg.ProfileDir("a")
	hookDir := filepath.Join(dirA, folders.Root, "notify")
	if err := os.MkdirAll(hookDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hookDir, folders.Manifest), []byte("name: Notifier\nevents: [agent:start]\ncommand: ./notify.sh\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hookDir, "notify.sh"), []byte("#!/bin/sh\ncat >/dev/null\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	if _, err := r.AllowFolder(cfg.In("a"), "notify"); err != nil {
		t.Fatalf("AllowFolder(a) error = %v", err)
	}
	before := r.Folders(cfg.In("a"))
	if len(before) != 1 || !before[0].Allowed {
		t.Fatalf("Folders(a) = %+v, want 1 allowed folder", before)
	}

	if err := os.Rename(dirA, cfg.ProfileDir("b")); err != nil {
		t.Fatal(err)
	}
	lines, err := r.Rename(cfg, "a", "b")
	if err != nil {
		t.Fatalf("Rename(a, b) error = %v", err)
	}
	if want := []string{"Kept approvals for 1 hook folder."}; !slices.Equal(lines, want) {
		t.Fatalf("Rename(a, b) lines = %v, want %v", lines, want)
	}

	after := r.Folders(cfg.In("b"))
	if len(after) != 1 || !after[0].Allowed || after[0].Changed {
		t.Fatalf("Folders(b) = %+v, want 1 allowed unchanged folder", after)
	}
}

// TestHookOutputIsBoundedAndFailClosedOnTruncation verifies stdout and stderr capture stops at outputLimit and fail_closed hooks block
// truncated output.
func TestHookOutputIsBoundedAndFailClosedOnTruncation(t *testing.T) {
	// Truncated stdout fails closed even when the prefix parses as JSON.
	zero := 0
	spec := Spec{Event: hooks.PreToolCall, Command: "check", Written: "check", Timeout: 10, FailClosed: true}
	if dir := evaluate(spec, &Run{Code: &zero, Stdout: `{"action":"approve"}`, Truncated: true}); dir == nil || dir["action"] != hooks.Block {
		t.Fatalf("evaluate(truncated fail_closed) = %v, want block directive", dir)
	}

	if runtime.GOOS == "windows" {
		return
	}

	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	hooksconfig.Register(cfg)
	shellconfig.Register(cfg)
	term := terminal.New(cfg, nil)
	r := Register(&hooks.Registry{}, nil, term)
	t.Cleanup(func() {
		_ = r.Close()
		_ = term.Close()
		cfg.Close()
	})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}

	noisy := Spec{Event: hooks.PreToolCall, Command: "head -c 3000000 /dev/zero", Written: "head -c 3000000 /dev/zero", Timeout: 10, FailClosed: true}
	ran, err := r.once(t.Context(), cfg, noisy, map[string]any{})
	if err != nil {
		t.Fatalf("once() error = %v", err)
	}
	if ran.Error != "" || ran.TimedOut {
		t.Fatalf("unexpected run error/timeout: %+v", ran)
	}
	if len(ran.Stdout) != outputLimit || !ran.Truncated {
		t.Fatalf("Stdout len = %d, Truncated = %v; want %d and true", len(ran.Stdout), ran.Truncated, outputLimit)
	}
	if ran.Directive == nil || ran.Directive["action"] != hooks.Block {
		t.Fatalf("Directive = %v, want block for fail_closed truncated output", ran.Directive)
	}
}

// TestOutboundQueueCloseStopsWorkerAndSkipsCachingDeletedProfile verifies queue shutdown stops the worker and deleted profiles never
// repopulate the client cache.
func TestOutboundQueueCloseStopsWorkerAndSkipsCachingDeletedProfile(t *testing.T) {
	r, cfg, _ := managed(t, settings)
	t.Cleanup(func() {
		_ = r.Close()
		cfg.Close()
	})

	q := r.outbound
	// Non-existent profile uses an uncached one-off client.
	gone := cfg.In("deleted-profile")
	oneOff, cached := q.client(gone)
	oneOff.CloseIdleConnections()
	if cached {
		t.Fatal("client(deleted-profile) cached client for missing profile")
	}
	q.mu.Lock()
	_, exists := q.clients["deleted-profile"]
	q.mu.Unlock()
	if exists {
		t.Fatal("deleted-profile was stored in client cache")
	}

	// Enqueue an item targeting a loopback address (rejected immediately by web policy), then Close and verify the worker exits.
	q.put(&sending{cfg: cfg, url: "http://127.0.0.1:1/hook", address: "http://127.0.0.1:1/hook", label: "local", event: hooks.PostToolCall,
		body: []byte(`{}`), timeout: 1})
	q.close(5 * time.Second)
	select {
	case <-q.done:
	case <-time.After(5 * time.Second):
		t.Fatal("outbound webhook worker did not exit after close")
	}

	// Events put after close are dropped without panicking.
	q.put(&sending{cfg: cfg, url: "http://127.0.0.1:1/hook", address: "http://127.0.0.1:1/hook", label: "local", event: hooks.PostToolCall,
		body: []byte(`{}`), timeout: 1})
	q.mu.Lock()
	pending := q.pending
	q.mu.Unlock()
	if pending != 0 {
		t.Fatalf("pending after post-close put = %d, want 0", pending)
	}
}

// Verifies that a tool pattern from shellconfig.Pattern matches every sampled tool name exactly when regexp2 matches it with the
// pattern as written, through the quirks in the lowering table, in the walk over the ranges and in the reshaping of sets, and that
// Pattern rewrites a class exactly when regexp2 would walk it rune by rune.
func TestToolPatternsMatchAsWritten(t *testing.T) {
	var samples []rune
	add := func(r rune) {
		if r >= 0 && r <= unicode.MaxRune && (r < 0xD800 || r > 0xDFFF) {
			samples = append(samples, r)
		}
	}
	for r := rune(0); r < 0x600; r++ {
		add(r)
	}
	for r := rune(0); r <= unicode.MaxRune; r++ {
		if unicode.SimpleFold(r) != r {
			add(r - 1)
			add(r)
			add(r + 1)
		}
	}
	for r := rune(0); r <= unicode.MaxRune; r += 0x3F1 {
		add(r)
	}
	for _, r := range []rune{0x1C5, 0x3000, 0x33FF, 0x3400, 0x4000, 0x4DBF, 0x4DC0, 0x4E00, 0x9FFF, 0xA000, 0xD7FF, 0xE000, 0xFFFD,
		0xFFFE, 0xFFFF, 0x10000, 0x24EA, 0x10FFFE, 0x10FFFF} {
		add(r)
	}
	slices.Sort(samples)
	samples = slices.Compact(samples)
	names := []string{"", "ab", "aB", "\u4e00\u4e01", "KK", "\u017f", "\x1b\u4e00", "x", "X"}
	for _, r := range samples {
		names = append(names, string(r))
	}

	for _, tc := range []struct {
		text      string
		rewritten bool
	}{
		{`(?i)[a-z\x{4E00}-\x{9FFF}]+`, true},
		{`(?i)[^\x{4E00}-\x{9FFF}]`, true},
		{`(?i)[\x{100}\x{102}-\x{FFFF}]`, true},
		{`(?i:[\x{80}-\x{12F}\x{131}-\x{FFFF}])`, true},
		{`(?i)[\w\x{4E00}-\x{9FFF}]+`, true},
		{`(?i)[\P{Lu}\x{3400}-\x{4DBF}]`, true},
		{`(?i)[\x{1000}-\x{FFFF}-[\x{4E00}-\x{4EFF}a-f]]`, true},
		{`(?i)[^\x{1000}-\x{FFFF}-[\x{2000}-\x{20FF}]]`, true},
		{`(?i)[\x{3400}-\x{9FFF}a-[b]]`, true},
		// A category set left without one rune drops its categories and turns into that rune negated, while scanning or folding.
		{`(?i)[\p{N}\x{0}-\x{2FFF}\x{3001}-\x{10FFFF}]`, false},
		{`(?i)[\p{N}\x{0}-\x{40}\x{5B}-\x{10FFFF}]`, true},
		// A set without categories left with one gap turns negated, while scanning or folding.
		{`(?i)[\x{0}-\x{3FFF}\x{4001}-\x{10FFFF}\p{L}]`, false},
		{`(?i)[\x{0}-\x{40}\x{5B}-\x{60}\x{7B}-\x{10FFFF}]`, true},
		{`(?i)[\x{0}-\x{40}\x{5B}-\x{6A}\x{6C}-\x{10FFFF}]`, true},
		// A rune joining two ranges makes the walk skip the range after them.
		{`(?i)[\x{1C0}-\x{1C4}\x{1C6}-\x{1DD}\x{4E00}-\x{9FFF}]`, true},
		{`(?i)[\x{100}\x{102}\x{4E00}-\x{9FFF}]`, false},
		// The lowering table maps runes outside their case orbits.
		{`(?i)[\x{24B6}-\x{24D1}\x{4E00}-\x{9FFF}]`, true},
		{`(?i)[\x{D0}-\x{D8}\x{4E00}-\x{9FFF}]`, true},
		{`(?i)[\x{3A1}-\x{3A2}\x{4E00}-\x{9FFF}]`, true},
		{`(?i)[\x{10A0}-\x{10A1}\x{4E00}-\x{9FFF}]`, true},
		{`(?i)[\x{1E9B}-\x{1E9C}\x{4E00}-\x{9FFF}]`, true},
		{`(?i)[\x{100}-\x{FFFF}]`, true},
		{`(?I)[\x{0}-\x{FFFF}]`, true},
		{`(?i)[\x{0}-\x{10FFFF}]`, false},
		{`(?i)[^\x{0}-\x{10FFFF}]`, true},
		{`(?i)[[:alpha:]\x{4E00}-\x{9FFF}]`, true},
		{`(?i)[^\d\x{3400}-\x{9FFF}]`, true},
		{`(?i)[\p{Lu}\x{4E00}-\x{9FFF}]`, true},
		{`(?i)[a-\-\x{4E00}-\x{9FFF}]`, true},
		{`(?i)[a-\-]`, false},
		{`(?i)\c[?[\x{4E00}-\x{9FFF}]`, true},
		{`.(?<=(?i)[\x{4E00}-\x{9FFF}a])`, true},
		{`(?i)(?(?=x)[\x{4E00}-\x{9FFF}x]|[a-c])`, true},
		{`(?i:[\x{4E00}-\x{9FFF}])|[\x{4E00}-\x{9FFF}]`, true},
		{"(?x) [ \\x{4E00}-\\x{9FFF} ] # [a-z\n", true},
		{`(?x)[#\x{4E00}-\x{9FFF}]`, true},
		// Without case folding regexp2 walks a wide set only when it is positive and has nothing but ranges.
		{`(?i)(?-i)[\x{80}-\x{FFFF}]`, true},
		{`[\x{80}-\x{FFFF}]+a`, true},
		{`[^\x{80}-\x{FFFF}]`, false},
		{`[\w\x{80}-\x{FFFF}]`, false},
		{`[\x{80}-\x{FFF}]`, false},
		{`Bash|Edit`, false},
	} {
		expr := `\A(?:` + tc.text + `)\z`
		written, err := regexp2.Compile(expr, regexp2.None)
		if err != nil {
			t.Fatalf("regexp2.Compile(%q) = %v", expr, err)
		}
		narrow, err := shellconfig.Pattern(tc.text)
		if err != nil {
			t.Fatalf("Pattern(%q) = %v", tc.text, err)
		}
		if got := narrow.String() != expr; got != tc.rewritten {
			t.Errorf("Pattern(%q) compiled %q, rewritten = %v, want %v", tc.text, narrow.String(), got, tc.rewritten)
		}
		for _, name := range names {
			want, _ := written.MatchString(name)
			if got, _ := narrow.MatchString(name); got != want {
				t.Errorf("Pattern(%q) matches %q = %v, regexp2 matches it %v", tc.text, name, got, want)
			}
		}
	}

	for _, text := range []string{`[a`, `(?i)[\x{FFFF}-\x{0}]`, `(?i)[\p{Bogus}\x{4E00}-\x{9FFF}]`, `(?i)[\x{4E00}-\x{9FFF}`} {
		_, want := regexp2.Compile(`\A(?:`+text+`)\z`, regexp2.None)
		if _, err := shellconfig.Pattern(text); err == nil || want == nil || err.Error() != want.Error() {
			t.Errorf("Pattern(%q) = %v, want the error regexp2 reports: %v", text, err, want)
		}
	}
}

// renameProfileDir renames profile a's directory to b, as Profiles.Rename does before it notifies registrants of the rename.
func renameProfileDir(t *testing.T, cfg *config.Config) {
	t.Helper()
	if err := os.Rename(cfg.ProfileDir("a"), cfg.ProfileDir("b")); err != nil {
		t.Fatal(err)
	}
}

// TestRenameMigratesSavedRunsWithNothingBuffered verifies a registrant holding no run page for a renamed profile still rewrites the
// saved folder run keys to the new profile root, and keeps counting from the migrated record.
func TestRenameMigratesSavedRunsWithNothingBuffered(t *testing.T) {
	r, cfg, _ := managed(t, "")
	cold := Register(&hooks.Registry{}, nil, nil)
	t.Cleanup(func() {
		_ = r.Close()
		_ = cold.Close()
		cfg.Close()
	})
	oldDir := filepath.Join(cfg.ProfileDir("a"), folders.Root, "welcome")
	newDir := filepath.Join(cfg.ProfileDir("b"), folders.Root, "welcome")
	if err := os.MkdirAll(cfg.ProfileDir("a"), 0o700); err != nil {
		t.Fatal(err)
	}
	zero := 0
	r.ran(cfg.In("a"), FolderKey(oldDir), &Run{Code: &zero, Took: 5 * time.Millisecond}, 10, false)
	r.Flush(cfg, "a")
	renameProfileDir(t, cfg)

	if _, err := cold.Rename(cfg, "a", "b"); err != nil {
		t.Fatalf("Rename(a, b) error = %v", err)
	}
	onDisk := readRuns(runsFile(cfg.In("b")))
	if _, stale := onDisk[FolderKey(oldDir)]; stale {
		t.Errorf("runs file kept the old profile folder key: %v", onDisk)
	}
	if got, ok := onDisk[FolderKey(newDir)]; !ok || got.Runs != 1 || got.Outcome != RanWell {
		t.Errorf("runs file lacks the migrated folder record: %v", onDisk)
	}
	cold.ran(cfg.In("b"), FolderKey(newDir), &Run{Code: &zero}, 10, false)
	if got := cold.Runs(cfg.In("b"))[FolderKey(newDir)]; got.Runs != 2 {
		t.Errorf("run after rename counted %d runs, want 2 continuing the migrated record", got.Runs)
	}
}

// TestRenameKeepsUnsavedRunsAndRetriesTheMigration verifies renaming a profile re-roots its buffered run records, keeps a migration that
// cannot be saved pending on the page for the new runs file while Runs already reports the new keys, and saves it on the next flush.
func TestRenameKeepsUnsavedRunsAndRetriesTheMigration(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a directory at the lock path fails the lock at once only on Unix")
	}
	r, cfg, _ := managed(t, "")
	t.Cleanup(func() {
		_ = r.Close()
		cfg.Close()
	})
	oldDir := filepath.Join(cfg.ProfileDir("a"), folders.Root, "welcome")
	newDir := filepath.Join(cfg.ProfileDir("b"), folders.Root, "welcome")
	if err := os.MkdirAll(cfg.ProfileDir("a"), 0o700); err != nil {
		t.Fatal(err)
	}
	zero, one := 0, 1
	r.ran(cfg.In("a"), FolderKey(oldDir), &Run{Code: &zero}, 10, false)
	r.Flush(cfg, "a")
	r.ran(cfg.In("a"), FolderKey(oldDir), &Run{Code: &one}, 10, false)
	renameProfileDir(t, cfg)
	// The lock file the first save left moved with the folder, and a folder in its place makes taking the lock fail at once.
	lock := runsFile(cfg.In("b")) + ".lock"
	if err := os.Remove(lock); err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	if err := os.Mkdir(lock, 0o700); err != nil {
		t.Fatal(err)
	}

	if _, err := r.Rename(cfg, "a", "b"); err != nil {
		t.Fatalf("Rename(a, b) error = %v", err)
	}
	if onDisk := readRuns(runsFile(cfg.In("b"))); onDisk[FolderKey(oldDir)].Runs != 1 {
		t.Fatalf("runs file changed while its lock could not be taken: %v", onDisk)
	}
	runs := r.Runs(cfg.In("b"))
	if _, stale := runs[FolderKey(oldDir)]; stale {
		t.Errorf("Runs(b) reports the old profile folder key: %v", runs)
	}
	if got := runs[FolderKey(newDir)]; got.Runs != 2 || got.Outcome != RanFailed {
		t.Errorf("Runs(b) = %v, want the buffered failed run counted twice under the new folder key", runs)
	}

	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}
	r.Flush(cfg, "b")
	onDisk := readRuns(runsFile(cfg.In("b")))
	if _, stale := onDisk[FolderKey(oldDir)]; stale {
		t.Errorf("runs file kept the old profile folder key after the retry: %v", onDisk)
	}
	if got := onDisk[FolderKey(newDir)]; got.Runs != 2 || got.Outcome != RanFailed {
		t.Errorf("runs file after the retry = %v, want the failed run counted twice under the new folder key", onDisk)
	}
}

// unwritable puts a folder where the allowlist of cfg goes, so every write of the allowlist fails as a read-only one does.
func unwritable(t *testing.T, cfg *config.Config) {
	t.Helper()
	if err := os.MkdirAll(Allowlist(cfg), 0o700); err != nil {
		t.Fatal(err)
	}
}

// TestEveryToolIsNoMatcher verifies that * names every tool as no matcher does: Add, Edit and a webhook accept it, store it as no
// matcher, and the hook it leaves runs for any tool.
func TestEveryToolIsNoMatcher(t *testing.T) {
	r, cfg, path := managed(t, settings)
	if _, err := r.AddHook(cfg, Hook{Event: hooks.PreToolCall, Command: "~/hooks/all.sh", Matcher: " * "}, false); err != nil {
		t.Fatalf("AddHook with * = %v", err)
	}
	if strings.Contains(file(t, path), "matcher: '*'") || strings.Contains(file(t, path), "matcher: \"*\"") {
		t.Fatalf("AddHook stored * instead of no matcher:\n%s", file(t, path))
	}
	all := viewOf(t, r, cfg, hooks.PreToolCall, "~/hooks/all.sh")
	if ok, err := all.Matcher.Matches("write_file"); !ok || err != nil {
		t.Fatalf("a hook added with * does not run for write_file: %v %v", ok, err)
	}
	if _, err := r.EditHook(cfg, hooks.PreToolCall, checkWritten, map[string]any{shellconfig.Matcher: shellconfig.All}); err != nil {
		t.Fatalf("EditHook to * = %v", err)
	}
	if edited := viewOf(t, r, cfg, hooks.PreToolCall, checkWritten); edited.Matcher.Text != "" {
		t.Fatalf("EditHook to * kept the matcher %q", edited.Matcher.Text)
	}
	if strings.Contains(file(t, path), "${HOOK_TOOLS}") {
		t.Fatalf("EditHook to * left the matcher in the file:\n%s", file(t, path))
	}
	key, _, err := r.AddWebhook(cfg, Webhook{URL: "https://all.test/in", Events: []string{hooks.PostToolCall}, Matcher: "*"})
	if err != nil {
		t.Fatalf("AddWebhook with * = %v", err)
	}
	if target := r.Target(cfg, key); target == nil || target.Matcher.Text != "" {
		t.Fatalf("AddWebhook with * = %+v, want no matcher", target)
	}
	if _, err := r.EditWebhook(cfg, "team", shellconfig.Matcher, "*"); err != nil {
		t.Fatalf("EditWebhook to * = %v", err)
	}
	if err := cfg.Change(shellconfig.Events+"."+hooks.PostToolCall, []any{map[string]any{shellconfig.Command: "~/hooks/log.sh",
		shellconfig.Matcher: "*"}}); err != nil {
		t.Fatalf("writing * through the settings = %v", err)
	}
	if err := CheckMatcher(cfg, hooks.SessionStart, "*"); err != nil {
		t.Fatalf("* on an event that is not a tool call = %v, want it taken as no matcher", err)
	}
	if err := CheckMatcher(cfg, hooks.SessionStart, "terminal"); err == nil {
		t.Fatal("a matcher on an event that is not a tool call was accepted")
	}
}

// TestRevokeTakesBackWhatItNames verifies that Revoke takes back the approval of one event or of every event, the approvals held in
// memory with those in the allowlist.
func TestRevokeTakesBackWhatItNames(t *testing.T) {
	r, cfg, _ := managed(t, settings)
	for _, event := range []string{hooks.PreToolCall, hooks.SessionEnd} {
		if _, err := r.AddHook(cfg, Hook{Event: event, Command: "~/hooks/both.sh"}, true); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := r.Revoke(cfg, hooks.SessionEnd, "~/hooks/both.sh"); err != nil || n != 1 {
		t.Fatalf("Revoke on one event = %d, %v, want 1", n, err)
	}
	if !viewOf(t, r, cfg, hooks.PreToolCall, "~/hooks/both.sh").Allowed {
		t.Fatal("revoking one event revoked the same command on another event")
	}
	if viewOf(t, r, cfg, hooks.SessionEnd, "~/hooks/both.sh").Allowed {
		t.Fatal("the revoked event stayed approved")
	}
	if n, err := r.Revoke(cfg, "", "~/hooks/both.sh"); err != nil || n != 1 {
		t.Fatalf("Revoke on every event = %d, %v, want 1", n, err)
	}
	if viewOf(t, r, cfg, hooks.PreToolCall, "~/hooks/both.sh").Allowed {
		t.Fatal("revoking every event left the command approved")
	}

	// An approval Accept could only hold in memory is revoked like any other.
	held, heldCfg, _ := managed(t, settings)
	t.Cleanup(func() {
		_ = held.Close()
		heldCfg.Close()
	})
	unwritable(t, heldCfg)
	count, unsaved, err := held.Accepted(t.Context(), heldCfg)
	if err != nil || count != 2 || !unsaved {
		t.Fatalf("Accepted on an unwritable allowlist = %d, %v, %v, want 2 held in memory", count, unsaved, err)
	}
	if n, err := held.Revoke(heldCfg, hooks.PreToolCall, checkWritten); err != nil || n != 1 {
		t.Fatalf("Revoke of an approval held in memory = %d, %v, want 1", n, err)
	}
	if viewOf(t, held, heldCfg, hooks.PreToolCall, checkWritten).Allowed {
		t.Fatal("a revoked approval held in memory still lets the hook run")
	}
}

// TestApprovalsHoldInMemoryWhenTheAllowlistCannotBeWritten verifies that Approve reports an approval the allowlist could not keep and
// holds it in memory, so the hook runs.
func TestApprovalsHoldInMemoryWhenTheAllowlistCannotBeWritten(t *testing.T) {
	r, cfg, _ := managed(t, settings)
	t.Cleanup(func() {
		_ = r.Close()
		cfg.Close()
	})
	unwritable(t, cfg)
	saved, err := r.Approve(cfg, hooks.PreToolCall, checkWritten)
	if err != nil || saved {
		t.Fatalf("Approve on an unwritable allowlist = %v, %v, want held in memory", saved, err)
	}
	if !viewOf(t, r, cfg, hooks.PreToolCall, checkWritten).Allowed {
		t.Fatal("an approval held in memory does not let the hook run")
	}
	if !slices.ContainsFunc(r.Hooks(cfg), func(h hooks.Hook) bool { return strings.Contains(h.Name, checkWritten) }) {
		t.Fatal("an approval held in memory registers no callback")
	}
}

// TestMoveHookCarriesItsApproval verifies that MoveHook moves a hook after the hooks of another event in one write, with its approval,
// and refuses a target that cannot take it.
func TestMoveHookCarriesItsApproval(t *testing.T) {
	r, cfg, _ := managed(t, settings)
	if _, err := r.Approve(cfg, hooks.PostToolCall, "~/hooks/log.sh"); err != nil {
		t.Fatal(err)
	}
	said, err := r.MoveHook(cfg, hooks.PostToolCall, "~/hooks/log.sh", hooks.SessionEnd)
	if err != nil || !strings.Contains(said, "Moved") {
		t.Fatalf("MoveHook = %q, %v", said, err)
	}
	if _, ok := r.Find(cfg, hooks.PostToolCall, "~/hooks/log.sh"); ok {
		t.Fatal("the moved hook stayed on its old event")
	}
	if !viewOf(t, r, cfg, hooks.SessionEnd, "~/hooks/log.sh").Allowed {
		t.Fatal("the moved hook lost its approval")
	}
	if strings.Contains(file(t, Allowlist(cfg)), hooks.PostToolCall) {
		t.Fatalf("the approval of the old event stayed in the allowlist:\n%s", file(t, Allowlist(cfg)))
	}
	for _, refused := range []string{"nothing_of_the_kind", hooks.TransformAPIErrorClassification} {
		if _, err := r.MoveHook(cfg, hooks.SessionEnd, "~/hooks/log.sh", refused); err == nil {
			t.Fatalf("MoveHook to %s was accepted", refused)
		}
	}
	// A hook naming tools cannot move to an event that is not a tool call.
	if _, err := r.MoveHook(cfg, hooks.PreToolCall, checkWritten, hooks.SessionStart); err == nil {
		t.Fatal("a hook with a tool matcher moved to an event that is not a tool call")
	}
}

// TestWebhooksAreNamedByKeyNameOrAddress verifies that a webhook is found by its key, its name or its address as written, that a name
// two webhooks share is refused with their keys, and that a webhook added with every field keeps them.
func TestWebhooksAreNamedByKeyNameOrAddress(t *testing.T) {
	r, cfg, _ := managed(t, settings)
	for ref, want := range map[string]string{"team": "team", "Team": "team", "https://example.test/hooks/${HOOK_KEY}": "team",
		"https://bot.test/in": "bot"} {
		if key, err := r.WebhookKey(cfg, ref); err != nil || key != want {
			t.Errorf("WebhookKey(%q) = %q, %v, want %q", ref, key, err, want)
		}
	}
	if _, err := r.WebhookKey(cfg, "nobody"); err == nil {
		t.Error("WebhookKey found a webhook nothing names")
	}
	key, _, err := r.AddWebhook(cfg, Webhook{URL: "https://crew.test/in", Events: []string{hooks.PostToolCall, hooks.SessionEnd}, Name: "Team",
		Matcher: "terminal", Timeout: 20, SecretEnv: "HOOK_CREW_SECRET"})
	if err != nil {
		t.Fatal(err)
	}
	target := r.Target(cfg, key)
	if target == nil || target.Name != "Team" || target.Matcher.Text != "terminal" || target.Timeout != 20 || target.Variable != "HOOK_CREW_SECRET" ||
		!target.Missing || target.State() != "Paused" {
		t.Fatalf("added webhook = %+v", target)
	}
	if _, err := r.WebhookKey(cfg, "Team"); err == nil || !strings.Contains(err.Error(), "team") || !strings.Contains(err.Error(), key) {
		t.Fatalf("WebhookKey of a shared name = %v, want it refused with both keys", err)
	}
	tried, err := r.TestWebhook(t.Context(), cfg, key, "")
	if err != nil || !tried.Paused || tried.OK || !strings.Contains(tried.Said, "HOOK_CREW_SECRET") {
		t.Fatalf("TestWebhook of a paused webhook = %+v, %v, want nothing sent", tried, err)
	}
	if _, err := r.TestWebhook(t.Context(), cfg, key, hooks.PreToolCall); err == nil {
		t.Fatal("TestWebhook sent an event the webhook is not subscribed to")
	}
	said, err := r.EditWebhookFields(cfg, key, map[string]any{shellconfig.Name: "Crew", shellconfig.Timeout: 0,
		shellconfig.SecretEnv: nil})
	if err != nil || !strings.Contains(said, "Name") {
		t.Fatalf("EditWebhookFields = %q, %v", said, err)
	}
	if target := r.Target(cfg, key); target == nil || target.Name != "Crew" || target.Timeout != shellconfig.PostTimeout || target.Missing {
		t.Fatalf("edited webhook = %+v", target)
	}
}

// TestEventsAreInDisplayOrder verifies that events, points and configured hooks follow the display order of shellconfig.Points, the
// events it does not list last.
func TestEventsAreInDisplayOrder(t *testing.T) {
	points := Points()
	for i := 1; i < len(points); i++ {
		if shellconfig.Place(points[i-1]) > shellconfig.Place(points[i]) {
			t.Fatalf("Points() puts %s before %s", points[i-1], points[i])
		}
	}
	if points[len(points)-1] != hooks.TransformAPIErrorClassification {
		t.Fatalf("Points() ends with %s, want the event with no title last", points[len(points)-1])
	}
	if events := Events(); events[0] != hooks.PreToolCall || slices.Contains(events, hooks.TransformAPIErrorClassification) {
		t.Fatalf("Events() = %v", events)
	}
	r, cfg, _ := managed(t, "hooks:\n  shell:\n    events:\n      on_session_start:\n        - command: ~/a.sh\n      pre_tool_call:\n"+
		"        - command: ~/b.sh\n        - command: ~/c.sh\n")
	var order []string
	for _, spec := range r.Configured(cfg) {
		order = append(order, spec.Written)
	}
	if !slices.Equal(order, []string{"~/b.sh", "~/c.sh", "~/a.sh"}) {
		t.Fatalf("Configured() = %v, want pre_tool_call hooks as written, then on_session_start", order)
	}
}

// TestASessionOpeningAsksAboutWhatWaits verifies that a session opening has a consent callback while a hook waits for approval and none
// was asked about, none once it was, none under automatic approval, and that an answer approves for the server alone or in the
// allowlist.
func TestASessionOpeningAsksAboutWhatWaits(t *testing.T) {
	r, cfg, _ := managed(t, settings)
	asks := func() bool {
		return slices.ContainsFunc(r.Hooks(cfg), func(h hooks.Hook) bool { return h.Point == hooks.SessionOpen && h.Name == "shell_hook_consent" })
	}
	if asks() {
		t.Fatal("a registrant with no approvals host asks")
	}
	r.Asking(&approvals.Approvals{})
	if !asks() {
		t.Fatal("hooks wait for approval and a session opening does not ask")
	}
	waiting := r.unasked(cfg, true)
	if len(waiting) != 2 {
		t.Fatalf("unasked = %+v, want the two configured hooks", waiting)
	}
	if asks() {
		t.Fatal("a session opening asks again about what it already asked")
	}
	listed := func() string {
		data, _ := os.ReadFile(Allowlist(cfg))
		return string(data)
	}
	r.grant(cfg, waiting[0], false)
	if !viewOf(t, r, cfg, waiting[0].spec.Event, waiting[0].spec.Written).Allowed || strings.Contains(listed(), waiting[0].spec.Written) {
		t.Fatal("approving until the server restarts did not hold the approval in memory alone")
	}
	r.grant(cfg, waiting[1], true)
	if !strings.Contains(listed(), waiting[1].spec.Written) {
		t.Fatal("approving did not record the approval in the allowlist")
	}
	r.unmark(cfg, waiting)
	if asks() {
		t.Fatal("a session opening asks about hooks already approved")
	}
	if _, err := r.AddHook(cfg, Hook{Event: hooks.SessionEnd, Command: "~/hooks/new.sh"}, false); err != nil {
		t.Fatal(err)
	}
	if !asks() {
		t.Fatal("a hook added after the last question is not asked about")
	}
	if err := cfg.Set(shellconfig.AutoAccept, true); err != nil {
		t.Fatal(err)
	}
	if asks() {
		t.Fatal("a session opening asks while automatic approval is on")
	}
}
