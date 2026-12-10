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
	"strings"
	"testing"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	hooksconfig "github.com/nickheyer/icebath/v2/internal/hooks/config"
	shellconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/shellhooks/config"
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
	if err := r.Approve(cfg, hooks.PreToolCall, checkWritten); err != nil {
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
	if n, err := r.Revoke(cfg, "${HOOK_DIR}/lint.sh"); err != nil || n != 1 {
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
	key, said, err := r.AddWebhook(cfg, "${HOOK_SLACK}", []string{hooks.PostToolCall})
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
	if err := r.Approve(cfg, hooks.PostToolCall, "~/hooks/log.sh"); err != nil {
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
	ok, _, said, err := r.TestWebhook(context.Background(), cfg, "bot")
	if err != nil || ok || !strings.Contains(said, "https://${HOOK_HOST}/in/${HOOK_KEY}") || strings.Contains(said, "key-never-shown") ||
		strings.Contains(said, "bad host") {
		t.Fatalf("TestWebhook() = (ok=%v, said=%q, err=%v)", ok, said, err)
	}
}
