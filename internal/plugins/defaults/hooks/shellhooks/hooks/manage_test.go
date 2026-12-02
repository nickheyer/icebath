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

// Hooks and webhooks with a reference in every way they may hold one, a secret literal and by reference, and comments
const settings = "hooks:\n  shell:\n    events:\n      pre_tool_call:\n        # the check\n" +
	"        - command: ${HOOK_DIR}/check.sh --token ${HOOK_TOKEN}\n          matcher: ${HOOK_TOOLS}\n          timeout: 30\n" +
	"      post_tool_call:\n        - command: ~/hooks/log.sh\n    outbound:\n      # the team\n      team:\n" +
	"        url: https://example.test/hooks/${HOOK_KEY}\n        events:\n          - post_tool_call\n        name: Team\n" +
	"        secret: a-literal-secret\n      bot:\n        url: https://bot.test/in\n        events:\n          - on_session_end\n" +
	"        secret: ${HOOK_SIGNING}\n"

// The command of the hook of pre_tool_call as it is written, and as it runs
const (
	checkWritten = "${HOOK_DIR}/check.sh --token ${HOOK_TOKEN}"
	checkRuns    = "/opt/hooks/check.sh --token tok-never-shown"
)

// Registrant of the hooks of a profile whose settings file holds the text, written once as icebath writes it so a write after it changes
// only what it writes; the registrant, the settings and the path of the file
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

// Whether every line of the text before is a line of the text after, in the same order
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

// The hook of the event the settings write with the command, with its consent, as the page and the commands list it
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
	t.Fatalf("there is no hook %s on %s among %+v", command, event, views)
	return View{}
}

func TestReadForUseShownAsWritten(t *testing.T) {
	r, cfg, _ := managed(t, settings)
	check := viewOf(t, r, cfg, hooks.PreToolCall, checkWritten)
	if check.Command != checkRuns || check.Matcher.Written != "${HOOK_TOOLS}" || check.Matcher.Text != "terminal" {
		t.Fatalf("the hook reads as %+v", check.Spec)
	}
	if ok, err := check.Matcher.Matches("terminal"); !ok || err != nil {
		t.Fatal("the hook is not for the tool its variable names")
	}
	team, bot := r.Target(cfg, "team"), r.Target(cfg, "bot")
	if team == nil || team.Address != "https://example.test/hooks/${HOOK_KEY}" ||
		team.URL != "https://example.test/hooks/key-never-shown" || team.Label() != "Team" || team.Secret != "a-literal-secret" {
		t.Fatalf("the team's webhook reads as %+v", team)
	}
	if bot == nil || bot.Label() != "https://bot.test/in" || bot.Secret != "signing-never-shown" {
		t.Fatalf("the bot's webhook reads as %+v", bot)
	}
	// A person names a hook as it is listed, as a shell hands it on with its variables put in, or as it runs
	for _, typed := range []string{checkWritten, checkRuns} {
		if got := r.Stored(cfg, hooks.PreToolCall, typed); got != checkWritten {
			t.Fatalf("%s names the hook %s", typed, got)
		}
	}
	if _, ok := r.Find(cfg, hooks.PreToolCall, checkWritten); !ok {
		t.Fatal("the hook is not found by its command as written")
	}
	if names := Ignored(cfg); len(names) != 0 {
		t.Fatalf("%v are left out", names)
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
		t.Fatalf("the webhooks are listed as %v", listed)
	}
	// Each field of a webhook is declared by the table, the secret a secret
	for path, secret := range map[string]bool{"team." + shellconfig.Secret: true, "team." + shellconfig.URL: false, "team.secret_env": false} {
		if field, ok := setting.EntryField(path); !ok || config.Secretive(field) != secret {
			t.Fatalf("%s is declared as %+v, %v", path, field, ok)
		}
	}
}

func TestHookChangesKeepWhatIsWritten(t *testing.T) {
	r, cfg, path := managed(t, settings)
	before := file(t, path)
	// A time limit changed changes that line alone, the references of the command and the comment above it as written
	if _, err := r.EditHook(cfg, hooks.PreToolCall, checkWritten, map[string]any{shellconfig.Timeout: 45}); err != nil {
		t.Fatal(err)
	}
	if got, want := file(t, path), strings.Replace(before, "timeout: 30", "timeout: 45", 1); got != want {
		t.Fatalf("the time limit changed, the file reads\n%s\nrather than\n%s", got, want)
	}
	// A hook added and taken out again leaves the file as it was
	before = file(t, path)
	said, err := r.AddHook(cfg, Hook{Event: hooks.PreToolCall, Command: "${HOOK_DIR}/second.sh"}, false)
	if err != nil {
		t.Fatal(err)
	}
	got := file(t, path)
	if !inOrder(before, got) || !strings.Contains(got, "${HOOK_DIR}/second.sh") || strings.Contains(said, "/opt/hooks") {
		t.Fatalf("added, the file reads\n%s\nand the page says %s", got, said)
	}
	if n, err := r.Remove(cfg, hooks.PreToolCall, "${HOOK_DIR}/second.sh"); err != nil || n != 1 {
		t.Fatalf("removed %d: %v", n, err)
	}
	if got := file(t, path); got != before {
		t.Fatalf("added and removed, the file reads\n%s\nrather than\n%s", got, before)
	}
	// A command given another one written with a reference changes its line alone
	said, err = r.EditHook(cfg, hooks.PreToolCall, checkWritten, map[string]any{shellconfig.Command: "${HOOK_DIR}/lint.sh"})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := file(t, path), strings.Replace(before, checkWritten, "${HOOK_DIR}/lint.sh", 1); got != want {
		t.Fatalf("the command changed, the file reads\n%s\nrather than\n%s", got, want)
	}
	if strings.Contains(said, "/opt/hooks") || !strings.Contains(said, "${HOOK_DIR}/lint.sh") {
		t.Fatalf("the change is told as %s", said)
	}
}

func TestConsentIsOfWhatRuns(t *testing.T) {
	r, cfg, _ := managed(t, settings)
	if err := r.Approve(cfg, hooks.PreToolCall, checkWritten); err != nil {
		t.Fatal(err)
	}
	// The allowlist keeps the command as written and a digest of what it runs, never what a variable holds
	allowlist := file(t, Allowlist(cfg))
	if !strings.Contains(allowlist, `"command": "`+checkWritten+`"`) || !strings.Contains(allowlist, digest(checkRuns)) ||
		strings.Contains(allowlist, "tok-never-shown") {
		t.Fatalf("the allowlist reads\n%s", allowlist)
	}
	if !viewOf(t, r, cfg, hooks.PreToolCall, checkWritten).Allowed {
		t.Fatal("the hook allowed is not allowed")
	}
	// A variable that makes the command run something else leaves it not allowed until it is allowed again
	t.Setenv("HOOK_TOKEN", "another-token")
	if viewOf(t, r, cfg, hooks.PreToolCall, checkWritten).Allowed {
		t.Fatal("the hook is allowed to run what nobody allowed")
	}
	t.Setenv("HOOK_TOKEN", "tok-never-shown")
	// A hook given another command keeps the consent it had, and is revoked by its command as it is listed
	if _, err := r.EditHook(cfg, hooks.PreToolCall, checkWritten, map[string]any{shellconfig.Command: "${HOOK_DIR}/lint.sh"}); err != nil {
		t.Fatal(err)
	}
	if !viewOf(t, r, cfg, hooks.PreToolCall, "${HOOK_DIR}/lint.sh").Allowed {
		t.Fatal("the hook lost its consent with its new command")
	}
	if strings.Contains(file(t, Allowlist(cfg)), checkWritten) {
		t.Fatal("the consent to the command the hook had stays")
	}
	if n, err := r.Revoke(cfg, "${HOOK_DIR}/lint.sh"); err != nil || n != 1 {
		t.Fatalf("revoked %d: %v", n, err)
	}
	if viewOf(t, r, cfg, hooks.PreToolCall, "${HOOK_DIR}/lint.sh").Allowed {
		t.Fatal("the hook revoked is still allowed")
	}
	// A hook added and allowed at once, then taken out, takes its consent with it
	if _, err := r.AddHook(cfg, Hook{Event: hooks.SessionEnd, Command: "${HOOK_DIR}/end.sh"}, true); err != nil {
		t.Fatal(err)
	}
	if !viewOf(t, r, cfg, hooks.SessionEnd, "${HOOK_DIR}/end.sh").Allowed {
		t.Fatal("the hook added and allowed is not allowed")
	}
	if _, err := r.Remove(cfg, hooks.SessionEnd, "${HOOK_DIR}/end.sh"); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(file(t, Allowlist(cfg)), "end.sh") {
		t.Fatal("the consent to the hook taken out stays")
	}
}

func TestHookChecksJudgeWhatItReads(t *testing.T) {
	r, cfg, _ := managed(t, settings)
	// A pattern that reads as no pattern is refused, named as written
	t.Setenv("HOOK_BAD", "(bad-never-shown")
	_, err := r.AddHook(cfg, Hook{Event: hooks.PreToolCall, Command: "~/hooks/other.sh", Matcher: "${HOOK_BAD}"}, false)
	if err == nil || !strings.Contains(err.Error(), "${HOOK_BAD}") || strings.Contains(err.Error(), "bad-never-shown") {
		t.Fatalf("a pattern that reads as none was refused with %v", err)
	}
	// Two hooks that run the same command once their variables are put in are one too many, named as written
	_, err = r.AddHook(cfg, Hook{Event: hooks.PreToolCall, Command: "/opt/hooks/check.sh --token ${HOOK_TOKEN}"}, false)
	if err == nil || strings.Contains(err.Error(), "tok-never-shown") {
		t.Fatalf("a hook that runs what another runs was refused with %v", err)
	}
	// A command that reads as nothing is refused through the settings as well
	t.Setenv("HOOK_EMPTY", "")
	empty := []any{map[string]any{shellconfig.Command: "${HOOK_EMPTY}"}}
	if err := cfg.Change(shellconfig.Events+"."+hooks.PostToolCall, empty); err == nil {
		t.Fatal("a hook whose command reads as nothing was kept")
	}
	// Hooks are kept under events alone, even none of them
	if err := cfg.Change(shellconfig.Events+".nothing_of_the_kind", []any{}); err == nil {
		t.Fatal("hooks were kept under a name that is no event")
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
		t.Fatalf("renamed, the file reads\n%s\nrather than\n%s", got, want)
	}
	if !strings.Contains(said, "https://example.test/hooks/${HOOK_KEY}") || strings.Contains(said, "key-never-shown") {
		t.Fatalf("the change is told as %s", said)
	}
	// The mask a listing shows for the secret, sent back, changes nothing
	before = file(t, path)
	if _, err := r.EditWebhook(cfg, "team", shellconfig.Secret, config.Hidden); err != nil {
		t.Fatal(err)
	}
	if got := file(t, path); got != before {
		t.Fatalf("the mask sent back changed the file to\n%s", got)
	}
	// An address written as a variable is judged by what it holds, and kept as written
	t.Setenv("HOOK_ADDRESS", "https://crew.test/in")
	if _, err := r.EditWebhook(cfg, "team", shellconfig.URL, "${HOOK_ADDRESS}"); err != nil {
		t.Fatal(err)
	}
	want := strings.Replace(before, "url: https://example.test/hooks/${HOOK_KEY}", "url: ${HOOK_ADDRESS}", 1)
	if got := file(t, path); got != want {
		t.Fatalf("the address changed, the file reads\n%s\nrather than\n%s", got, want)
	}
	t.Setenv("HOOK_NOT_WEB", "ftp://crew.test")
	if _, err := r.EditWebhook(cfg, "team", shellconfig.URL, "${HOOK_NOT_WEB}"); err == nil {
		t.Fatal("an address that reads as no web address was kept")
	}
	team := r.Target(cfg, "team")
	if team == nil || team.Address != "${HOOK_ADDRESS}" || team.URL != "https://crew.test/in" || team.Label() != "Crew" {
		t.Fatalf("the webhook reads as %+v", team)
	}
	// The whole webhook written back as it is listed, the mask of its secret among it, leaves the file and the secret as they were
	before = file(t, path)
	_, setting, _ := cfg.Setting(shellconfig.Outbound)
	listed, _ := cfg.Listed(setting).(map[string]any)
	if err := cfg.Change(shellconfig.Outbound+".team", listed["team"]); err != nil {
		t.Fatal(err)
	}
	if got := file(t, path); got != before {
		t.Fatalf("written back as listed, the file reads\n%s\nrather than\n%s", got, before)
	}
	// A webhook added to an address in a variable keeps the reference, and is told and removed by it
	t.Setenv("HOOK_SLACK", "https://hooks.slack.test/services/path-never-shown")
	key, said, err := r.AddWebhook(cfg, "${HOOK_SLACK}", []string{hooks.PostToolCall})
	if err != nil {
		t.Fatal(err)
	}
	kept := cfg.Stored(shellconfig.Outbound + "." + key + "." + shellconfig.URL)
	if kept != "${HOOK_SLACK}" || strings.Contains(said, "path-never-shown") {
		t.Fatalf("the webhook added is kept as %v and told as %s", kept, said)
	}
	said, err = r.RemoveWebhook(cfg, key)
	if err != nil || !strings.Contains(said, "${HOOK_SLACK}") || strings.Contains(said, "path-never-shown") {
		t.Fatalf("the webhook removed is told as %s: %v", said, err)
	}
}

func TestSettingsWritesGoThroughTheHooks(t *testing.T) {
	_, cfg, path := managed(t, settings)
	before := file(t, path)
	_, setting, _ := cfg.Setting(shellconfig.Events)
	listed, _ := cfg.Listed(setting).(map[string]any)
	list, _ := listed[hooks.PreToolCall].([]any)
	if len(list) != 1 {
		t.Fatalf("the hooks are listed as %v", listed)
	}
	hook, _ := list[0].(map[string]any)
	if hook[shellconfig.Command] != checkWritten || hook[shellconfig.Matcher] != "${HOOK_TOOLS}" {
		t.Fatalf("the hook is listed as %v", hook)
	}
	// One field of the list sent back changes that field alone
	changed := maps.Clone(hook)
	changed[shellconfig.Timeout] = 45
	sent := []any{changed}
	key := shellconfig.Events + "." + hooks.PreToolCall
	if err := cfg.Plan(setting, hooks.PreToolCall, key, sent, sent, sent).Keep(); err != nil {
		t.Fatal(err)
	}
	if got, want := file(t, path), strings.Replace(before, "timeout: 30", "timeout: 45", 1); got != want {
		t.Fatalf("changed through the settings, the file reads\n%s\nrather than\n%s", got, want)
	}
}

func TestRenamedWebhookKeepsItsPlace(t *testing.T) {
	_, cfg, path := managed(t, settings)
	before := file(t, path)
	if err := cfg.Rename(shellconfig.Outbound+".team", "crew"); err != nil {
		t.Fatal(err)
	}
	if got, want := file(t, path), strings.Replace(before, "team:", "crew:", 1); got != want {
		t.Fatalf("renamed, the file reads\n%s\nrather than\n%s", got, want)
	}
	// A key another webhook has, a field of a webhook and a webhook that is not there are refused
	for _, rename := range [][2]string{{"crew", "bot"}, {"crew." + shellconfig.URL, "address"}, {"none", "some"}} {
		if err := cfg.Rename(shellconfig.Outbound+"."+rename[0], rename[1]); err == nil {
			t.Fatalf("renamed %s to %s", rename[0], rename[1])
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
		t.Fatalf("renamed, the file reads\n%s\nrather than\n%s", got, want)
	}
	moved := viewOf(t, r, cfg, hooks.SessionEnd, "~/hooks/log.sh")
	if !moved.Allowed || moved.ApprovedAt != allowed.ApprovedAt {
		t.Fatalf("the consent did not go with the hook: %+v rather than %+v", moved, allowed)
	}
	// A hook that names tools on an event about none, an event icebath does not have, one that has hooks and one that has none are refused
	for _, rename := range [][2]string{{hooks.PreToolCall, hooks.SessionStart}, {hooks.PreToolCall, "nothing_of_the_kind"},
		{hooks.PreToolCall, hooks.SessionEnd}, {hooks.PostToolCall, hooks.PreToolCall}} {
		if err := cfg.Rename(shellconfig.Events+"."+rename[0], rename[1]); err == nil {
			t.Fatalf("renamed %s to %s", rename[0], rename[1])
		}
	}
	if got := file(t, path); !strings.Contains(got, hooks.PreToolCall+":\n") {
		t.Fatalf("a refused rename changed the file to\n%s", got)
	}
}

// Hooks and webhooks each of whose malformed values is written as a reference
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
			t.Fatalf("no warning names %s:\n%s", written, text)
		}
	}
	for _, value := range []string{"pattern-never-shown", "seconds-never-shown", "bad-never-shown", "key-never-shown", "event-never-shown",
		"HOOK_VARIABLE_NEVER_SHOWN"} {
		if strings.Contains(text, value) {
			t.Fatalf("a warning shows %s:\n%s", value, text)
		}
	}
	crew := r.Target(cfg, "crew")
	if crew == nil || crew.Variable != "${HOOK_VARIABLE}" || crew.SecretEnv != "HOOK_VARIABLE_NEVER_SHOWN" || !crew.Missing {
		t.Fatalf("the crew's webhook reads as %+v", crew)
	}
}

func TestFailuresNameWhatIsWritten(t *testing.T) {
	spec := Spec{Event: hooks.PreToolCall, Command: checkRuns, Written: checkWritten}
	if got := program(spec, "/opt/hooks/check.sh"); got != "${HOOK_DIR}/check.sh" {
		t.Fatalf("the program is shown as %s", got)
	}
	for _, err := range []error{&fs.PathError{Op: "fork/exec", Path: "/opt/hooks/check.sh", Err: fs.ErrNotExist},
		&fs.PathError{Op: "fork/exec", Path: "/opt/hooks/check.sh", Err: fs.ErrPermission},
		&fs.PathError{Op: "fork/exec", Path: "/opt/hooks/check.sh", Err: errors.New("argument list too long")},
		errors.New("exec: /opt/hooks/check.sh: odd")} {
		if said := startFailure("${HOOK_DIR}/check.sh", "/opt/hooks/check.sh", err); strings.Contains(said, "/opt/hooks") ||
			!strings.Contains(said, "${HOOK_DIR}/check.sh") {
			t.Fatalf("%v is told as %s", err, said)
		}
	}
	if message, _ := failedClosed(spec, "It failed.")["message"].(string); !strings.Contains(message, checkWritten) ||
		strings.Contains(message, "tok-never-shown") {
		t.Fatalf("the block is told as %s", message)
	}
	// What a post's failure says of an address read from a variable is said of the address as written
	s := &sending{url: "https://hidden.test/in/key-never-shown", address: "https://${HOOK_HOST}/in/${HOOK_KEY}"}
	if got := s.unread("Blocked request to private address during connect: hidden.test -> 10.0.0.1"); got !=
		"Blocked request to private address during connect: ${HOOK_HOST} -> 10.0.0.1" {
		t.Fatalf("the block is told as %s", got)
	}
	failure := s.failed(&url.Error{Op: "Post", URL: s.url, Err: errors.New("dial tcp: lookup hidden.test: no such host")})
	if failure.Error() != "dial tcp: lookup ${HOOK_HOST}: no such host" {
		t.Fatalf("the failure is told as %v", failure)
	}
	// A sample posted to an address that can't be read tells the address as written, and no part of it as read
	r, cfg, _ := managed(t, settings)
	t.Setenv("HOOK_HOST", "bad host.test")
	if _, err := r.EditWebhook(cfg, "bot", shellconfig.URL, "https://${HOOK_HOST}/in/${HOOK_KEY}"); err != nil {
		t.Fatal(err)
	}
	ok, _, said, err := r.TestWebhook(context.Background(), cfg, "bot")
	if err != nil || ok || !strings.Contains(said, "https://${HOOK_HOST}/in/${HOOK_KEY}") || strings.Contains(said, "key-never-shown") ||
		strings.Contains(said, "bad host") {
		t.Fatalf("the sample is told as %s: %v", said, err)
	}
}
