package approvals

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"

	approvalsconfig "github.com/lotekrelay/icebath/v2/internal/approvals/config"
	"github.com/lotekrelay/icebath/v2/internal/auxiliary"
	"github.com/lotekrelay/icebath/v2/internal/config"
)

// approving creates an Approvals instance with a profile config file containing text, returning the instance, config, and file path.
func approving(t *testing.T, text string) (*Approvals, *config.Config, string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	a := &Approvals{sessions: map[string]*session{}, denials: map[string]int{}}
	a.declare(cfg)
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
	return a, cfg, path
}

func file(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// replaced substitutes the first occurrence of old with replacement in text, failing if old is absent.
func replaced(t *testing.T, text, old, with string) string {
	t.Helper()
	if !strings.Contains(text, old) {
		t.Fatalf("file does not contain %q:\n%s", old, text)
	}
	return strings.Replace(text, old, with, 1)
}

// captured redirects the global zerolog logger to an in-memory buffer for the duration of the test.
func captured(t *testing.T) *bytes.Buffer {
	t.Helper()
	var out bytes.Buffer
	was := log.Logger
	log.Logger = zerolog.New(&out).Level(zerolog.InfoLevel)
	t.Cleanup(func() { log.Logger = was })
	return &out
}

// Sample config with a pattern, a variable-referencing command under a comment, an exact command, and a deny rule with a variable.
const allowlist = "approvals:\n  # allowed commands\n  allowlist:\n    - npm run *\n    # the build\n    - make ${BUILD_TARGET}\n" +
	"    - git status\n  deny:\n    - git push ${PROTECTED_REMOTE} *\n"

func TestAllowlistIsListedAsWritten(t *testing.T) {
	t.Setenv("BUILD_TARGET", "release-never-shown")
	t.Setenv("APPROVAL_PATTERN", "deploy *")
	t.Setenv("APPROVAL_KIND", "network")
	t.Setenv("APPROVAL_UNSET", "")
	os.Unsetenv("APPROVAL_UNSET")
	a, cfg, _ := approving(t, "approvals:\n  allowlist:\n    - npm run *\n    - make ${BUILD_TARGET}\n    - network\n    - ${APPROVAL_KIND}\n"+
		"    - ${APPROVAL_PATTERN}\n    - ${APPROVAL_UNSET}\n    - git status\n    - git status\n")
	kinds := []config.Option{{Value: "network", Title: "Network", About: "Reaching the network"}}
	listed := a.Listed(cfg, kinds)
	var got [][3]string
	for _, entry := range listed {
		got = append(got, [3]string{entry.Value, entry.Kind, entry.Title})
		if strings.Contains(entry.Value+entry.Title+entry.About, "release-never-shown") {
			t.Fatalf("an entry shows the value of a variable: %+v", entry)
		}
	}
	// Deduplicated entries sorted by kind (actions, patterns, commands) with variable references preserved unexpanded.
	want := [][3]string{{"${APPROVAL_KIND}", KindAction, "${APPROVAL_KIND}"}, {"network", KindAction, "Network"},
		{"${APPROVAL_PATTERN}", KindPattern, "${APPROVAL_PATTERN}"}, {"npm run *", KindPattern, "npm run *"},
		{"${APPROVAL_UNSET}", KindCommand, "${APPROVAL_UNSET}"}, {"git status", KindCommand, "git status"},
		{"make ${BUILD_TARGET}", KindCommand, "make ${BUILD_TARGET}"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("allowlist listed as\n%v\nwant\n%v", got, want)
	}
	// Action kinds referenced via variables omit kind About text, while an unset variable is named in Unset and never in About.
	for _, entry := range listed {
		switch entry.Value {
		case "${APPROVAL_KIND}", "make ${BUILD_TARGET}":
			if entry.About != "" || entry.Unset != "" || !entry.Referencing {
				t.Fatalf("%s has About=%q, Unset=%q, Referencing=%v", entry.Value, entry.About, entry.Unset, entry.Referencing)
			}
		case "network":
			if entry.About != "Reaching the network" || entry.Referencing {
				t.Fatalf("network kind has About=%q, Referencing=%v", entry.About, entry.Referencing)
			}
		case "${APPROVAL_UNSET}":
			if !strings.Contains(entry.Unset, "APPROVAL_UNSET is not set") || entry.About != "" || !entry.Referencing {
				t.Fatalf("unset variable entry has Unset=%q, About=%q, Referencing=%v", entry.Unset, entry.About, entry.Referencing)
			}
		}
	}
	if got := a.Count(cfg); got != 7 {
		t.Fatalf("allowlist count = %d, want 7", got)
	}
	// Command matching uses the expanded value of variable-referencing entries.
	if !a.approved(cfg, "", "make release-never-shown") || a.approved(cfg, "", "make ${BUILD_TARGET}") {
		t.Fatal("variable-referencing entry did not match its expanded value")
	}
	// A variable-referencing pattern matches its expanded glob and returns the unexpanded entry.
	if got := allowlistEntry(cfg, "deploy staging"); got != "${APPROVAL_PATTERN}" || allowlistEntry(cfg, "deploy") != "" {
		t.Fatalf("variable-referencing pattern failed: deploy staging matched %q", got)
	}
}

func TestAllowAddsAfterWhatIsWritten(t *testing.T) {
	t.Setenv("BUILD_TARGET", "release")
	a, cfg, path := approving(t, allowlist)
	before := file(t, path)
	added, size, err := a.Allow(cfg, []string{" go test ./... ", "git status", "make release", "go test ./..."})
	if err != nil {
		t.Fatal(err)
	}
	// Only the new entry is appended, and existing entries remain unchanged.
	if !reflect.DeepEqual(added, []string{"go test ./..."}) || size != 4 {
		t.Fatalf("allowed %v, count=%d", added, size)
	}
	if got, want := file(t, path), replaced(t, before, "    - git status\n", "    - git status\n    - go test ./...\n"); got != want {
		t.Fatalf("after Allow, file contents:\n%s\nwant:\n%s", got, want)
	}
	// Allowing an already-present entry (directly or via variable expansion) does not modify the file.
	before = file(t, path)
	added, size, err = a.Allow(cfg, []string{"make ${BUILD_TARGET}", "make release"})
	if err != nil || len(added) > 0 || size != 4 || file(t, path) != before {
		t.Fatalf("redundant Allow returned %v %d %v, file:\n%s", added, size, err, file(t, path))
	}
}

func TestDisallowKeepsTheRest(t *testing.T) {
	t.Setenv("BUILD_TARGET", "release")
	a, cfg, path := approving(t, allowlist)
	before := file(t, path)
	removed, err := a.Disallow(cfg, []string{"git status"})
	if err != nil || !removed {
		t.Fatalf("Disallow returned %v %v", removed, err)
	}
	if got, want := file(t, path), replaced(t, before, "    - git status\n", ""); got != want {
		t.Fatalf("after Disallow, file contents:\n%s\nwant:\n%s", got, want)
	}
	// Removing an absent entry leaves the file unchanged.
	before = file(t, path)
	if removed, err := a.Disallow(cfg, []string{"git log"}); err != nil || removed || file(t, path) != before {
		t.Fatalf("absent Disallow returned %v %v, file:\n%s", removed, err, file(t, path))
	}
	// Variable-referencing entries also match by their expanded value.
	if removed, err := a.Disallow(cfg, []string{"make release"}); err != nil || !removed {
		t.Fatalf("expanded Disallow returned %v %v", removed, err)
	}
	if got := cfg.Stored(approvalsconfig.Allowlist); !reflect.DeepEqual(got, []any{"npm run *"}) {
		t.Fatalf("allowlist = %v", got)
	}
	// Removing the last item preserves the YAML comment above the empty list.
	if removed, err := a.Disallow(cfg, []string{"npm run *"}); err != nil || !removed {
		t.Fatalf("final Disallow returned %v %v", removed, err)
	}
	if got := file(t, path); !strings.Contains(got, "  # allowed commands\n  allowlist: []\n") {
		t.Fatalf("emptied allowlist file:\n%s", got)
	}
}

func TestDisallowKeepsCommentsWithTheirItems(t *testing.T) {
	a, cfg, path := approving(t, allowlist)
	before := file(t, path)
	if removed, err := a.Disallow(cfg, []string{"npm run *"}); err != nil || !removed {
		t.Fatalf("Disallow returned %v %v", removed, err)
	}
	if got, want := file(t, path), replaced(t, before, "    - npm run *\n", ""); got != want {
		t.Fatalf("after Disallow, file contents:\n%s\nwant:\n%s", got, want)
	}
}

func TestChangeKeepsItsPlace(t *testing.T) {
	t.Setenv("BUILD_TARGET", "release")
	a, cfg, path := approving(t, allowlist)
	before := file(t, path)
	if err := a.Change(cfg, "make ${BUILD_TARGET}", "make debug"); err != nil {
		t.Fatal(err)
	}
	if got, want := file(t, path), replaced(t, before, "    - make ${BUILD_TARGET}\n", "    - make debug\n"); got != want {
		t.Fatalf("after Change, file contents:\n%s\nwant:\n%s", got, want)
	}
	// Duplicates, missing entries, and blank replacements are rejected without modifying the file.
	before = file(t, path)
	for _, change := range [][2]string{{"make debug", "npm run *"}, {"git log", "git diff"}, {"git status", " "}} {
		if err := a.Change(cfg, change[0], change[1]); err == nil {
			t.Fatalf("expected error changing %q to %q", change[0], change[1])
		}
	}
	if got := file(t, path); got != before {
		t.Fatalf("rejected changes modified the file:\n%s", got)
	}
}

func TestChangeAnEntryAsItReads(t *testing.T) {
	t.Setenv("BUILD_TARGET", "release")
	a, cfg, path := approving(t, allowlist)
	before := file(t, path)
	// Variable-referencing entries can be matched by their expanded value.
	if err := a.Change(cfg, "make release", "make release"); err != nil {
		t.Fatal(err)
	}
	if err := a.Change(cfg, " make release ", "make all"); err != nil {
		t.Fatal(err)
	}
	if got, want := file(t, path), replaced(t, before, "    - make ${BUILD_TARGET}\n", "    - make all\n"); got != want {
		t.Fatalf("after Change, file contents:\n%s\nwant:\n%s", got, want)
	}
}

func TestAllowlistWrittenAsListedKeepsTheFile(t *testing.T) {
	t.Setenv("BUILD_TARGET", "release")
	_, cfg, path := approving(t, allowlist)
	before := file(t, path)
	_, setting, _ := cfg.Setting(approvalsconfig.Allowlist)
	listed := cfg.Listed(setting)
	if !reflect.DeepEqual(listed, []any{"npm run *", "make ${BUILD_TARGET}", "git status"}) {
		t.Fatalf("listed allowlist = %v", listed)
	}
	// Writing back the unchanged listed entries is a no-op.
	if plan := cfg.Plan(setting, "", setting.Key, listed, listed, listed); !plan.Empty() {
		t.Fatal("unchanged allowlist planned a write")
	}
	for _, sent := range []any{listed, []string{"npm run *", "make ${BUILD_TARGET}", "git status"}} {
		if err := cfg.Change(approvalsconfig.Allowlist, sent); err != nil {
			t.Fatal(err)
		}
		if got := file(t, path); got != before {
			t.Fatalf("unchanged write modified file:\n%s", got)
		}
	}
	// Modifying a single entry preserves adjacent variable references as written.
	sent := []any{"npm run *", "make ${BUILD_TARGET}", "git log"}
	checked, err := setting.Check(sent)
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Plan(setting, "", setting.Key, sent, checked, checked).Keep(); err != nil {
		t.Fatal(err)
	}
	if got, want := file(t, path), replaced(t, before, "    - git status\n", "    - git log\n"); got != want {
		t.Fatalf("after single-entry update, file contents:\n%s\nwant:\n%s", got, want)
	}
	// Duplicates, blank entries, and surrounding whitespace are normalized while preserving variable references.
	untidy := []any{"npm run *", " ", "make ${BUILD_TARGET}", "git log", " git log ", " ls "}
	if err := cfg.Change(approvalsconfig.Allowlist, untidy); err != nil {
		t.Fatal(err)
	}
	if got := cfg.Stored(approvalsconfig.Allowlist); !reflect.DeepEqual(got, []any{"npm run *", "make ${BUILD_TARGET}", "git log", "ls"}) {
		t.Fatalf("stored allowlist = %v", got)
	}
}

func TestDenyRuleIsSaidAsWritten(t *testing.T) {
	t.Setenv("PROTECTED_REMOTE", "production-never-shown")
	a, cfg, _ := approving(t, allowlist)
	out := captured(t)
	command := "git push production-never-shown main"
	for _, isolated := range []bool{false, true} {
		e := a.Evaluate(cfg, "", command, "local", isolated)
		if e.Verdict != UserDeny || e.Rule != "git push ${PROTECTED_REMOTE} *" {
			t.Fatalf("Evaluate = %s by %q", e.Verdict, e.Rule)
		}
	}
	verdict := a.Command(context.Background(), Context{Config: cfg}, command, "", true)
	if verdict.Refusal == nil || !strings.Contains(verdict.Refusal.Message, "'git push ${PROTECTED_REMOTE} *'") {
		t.Fatalf("refusal = %+v", verdict.Refusal)
	}
	if said := out.String(); !strings.Contains(said, "${PROTECTED_REMOTE}") || strings.Contains(said, "production-never-shown *") {
		t.Fatalf("log output leaked expanded value:\n%s", said)
	}
	if got := userDeny(a.reader(cfg), cfg, "git push origin main"); got != "" {
		t.Fatalf("unmatched command was blocked by %q", got)
	}
}

func TestListWrittenAsOneTextIsOneItem(t *testing.T) {
	a, cfg, _ := approving(t, "approvals:\n  deny: rm -rf *\n")
	// Scalar string deny rule is treated as a single rule rather than split on whitespace.
	if got := userDeny(a.reader(cfg), cfg, "ls"); got != "" {
		t.Fatalf("ls was blocked by %q", got)
	}
	if got := userDeny(a.reader(cfg), cfg, "rm -rf build"); got != "rm -rf *" {
		t.Fatalf("rm -rf build was blocked by %q", got)
	}
	if got := a.Count(cfg); got != 0 {
		t.Fatalf("empty allowlist count = %d", got)
	}
}

func TestOneReferenceHoldsManyRules(t *testing.T) {
	t.Setenv("APPROVALS_TEST_DENIES", "rm -rf *\ngit push --force *")
	t.Setenv("APPROVALS_TEST_ALLOWED", "make test\nnpm run *")
	a, cfg, path := approving(t, "approvals:\n  deny: ${APPROVALS_TEST_DENIES}\n  allowlist: ${APPROVALS_TEST_ALLOWED}\n")
	before := file(t, path)
	// Multiline variable values expand into separate rules while still reporting the variable reference.
	for _, command := range []string{"rm -rf build", "git push --force origin main"} {
		if got := userDeny(a.reader(cfg), cfg, command); got != "${APPROVALS_TEST_DENIES}" {
			t.Fatalf("%s was blocked by %q", command, got)
		}
	}
	if got := userDeny(a.reader(cfg), cfg, "git push origin main"); got != "" {
		t.Fatalf("unmatched command was blocked by %q", got)
	}
	for command, want := range map[string]string{"make test": "${APPROVALS_TEST_ALLOWED}", "npm run build": "${APPROVALS_TEST_ALLOWED}",
		"make release": ""} {
		if got := allowlistEntry(cfg, command); got != want {
			t.Fatalf("allowlistEntry(%q) = %q, want %q", command, got, want)
		}
	}
	// Listed once under the broadest expanded kind.
	listed := a.Listed(cfg, nil)
	if len(listed) != 1 || listed[0].Value != "${APPROVALS_TEST_ALLOWED}" || listed[0].Kind != KindPattern {
		t.Fatalf("listed allowlist = %+v", listed)
	}
	// Unforbid rejects removing a single line from a multi-rule variable reference.
	if took, err := a.Unforbid(cfg, []string{"rm -rf *"}); took || err == nil || !strings.Contains(err.Error(), "${APPROVALS_TEST_DENIES}") ||
		strings.Contains(err.Error(), "git push --force") {
		t.Fatalf("partial Unforbid returned %v: %v", took, err)
	}
	// Change also rejects editing a single line of a multi-rule variable reference.
	if err := a.Change(cfg, "make test", "make check"); err == nil || !strings.Contains(err.Error(), "${APPROVALS_TEST_ALLOWED}") {
		t.Fatalf("partial Change returned %v", err)
	}
	if got := file(t, path); got != before {
		t.Fatalf("rejected changes modified the file:\n%s", got)
	}
	// Removing the variable reference itself succeeds.
	if took, err := a.Unforbid(cfg, []string{"${APPROVALS_TEST_DENIES}"}); !took || err != nil {
		t.Fatalf("full Unforbid returned %v: %v", took, err)
	}
	if got := userDeny(a.reader(cfg), cfg, "rm -rf build"); got != "" {
		t.Fatalf("unblocked reference still blocks via %q", got)
	}
}

func TestModeIsSaidAsWritten(t *testing.T) {
	t.Setenv("APPROVALS_TEST_MODE", "off")
	t.Setenv("APPROVALS_BAD_MODE", "sometimes-never-shown")
	t.Setenv("APPROVALS_UNSET_MODE", "")
	os.Unsetenv("APPROVALS_UNSET_MODE")
	a, cfg, path := approving(t, "approvals:\n  mode: smart\n")
	before := file(t, path)
	// Valid variable references are stored unexpanded and shown as written.
	if err := cfg.Change(approvalsconfig.Mode, "${APPROVALS_TEST_MODE}"); err != nil {
		t.Fatal(err)
	}
	if got, want := file(t, path), replaced(t, before, "mode: smart", "mode: ${APPROVALS_TEST_MODE}"); got != want {
		t.Fatalf("after Mode change, file contents:\n%s\nwant:\n%s", got, want)
	}
	if Mode(cfg) != approvalsconfig.Off || a.Standing(cfg, "") != "Mode is ${APPROVALS_TEST_MODE}." ||
		ModeShown(cfg) != "${APPROVALS_TEST_MODE}" {
		t.Fatalf("Mode=%s Standing=%q", Mode(cfg), a.Standing(cfg, ""))
	}
	if note, err := a.SetMode(cfg, " ${APPROVALS_TEST_MODE} "); err != nil || note != "Mode is now ${APPROVALS_TEST_MODE}." {
		t.Fatalf("SetMode returned %q %v", note, err)
	}
	// Invalid or unset variable references are rejected without exposing the expanded value.
	err := cfg.Change(approvalsconfig.Mode, "${APPROVALS_BAD_MODE}")
	if err == nil || strings.Contains(err.Error(), "sometimes-never-shown") || !strings.Contains(err.Error(), "${APPROVALS_BAD_MODE}") {
		t.Fatalf("invalid referenced mode error = %v", err)
	}
	err = cfg.Change(approvalsconfig.Mode, "${APPROVALS_UNSET_MODE}")
	if err == nil || !strings.Contains(err.Error(), "APPROVALS_UNSET_MODE is not set") {
		t.Fatalf("unset referenced mode error = %v", err)
	}
	// Literal modes display their option title.
	if note, err := a.SetMode(cfg, "MANUAL"); err != nil || note != "Mode is now Always." || a.Standing(cfg, "") != "Mode is Always." {
		t.Fatalf("SetMode(MANUAL) returned %q %v, Standing=%q", note, err, a.Standing(cfg, ""))
	}
	if err := cfg.Change(approvalsconfig.Mode, "sometimes"); err == nil {
		t.Fatal("invalid mode was accepted")
	}
}

func TestUnknownModeIsLoggedAsWritten(t *testing.T) {
	t.Setenv("APPROVALS_ODD_MODE", "odd-never-shown")
	_, cfg, _ := approving(t, "approvals:\n  mode: ${APPROVALS_ODD_MODE}\n")
	out := captured(t)
	if Mode(cfg) != approvalsconfig.Manual {
		t.Fatalf("Mode = %s, want manual", Mode(cfg))
	}
	if said := out.String(); !strings.Contains(said, "${APPROVALS_ODD_MODE}") || strings.Contains(said, "odd-never-shown") {
		t.Fatalf("log output leaked expanded value:\n%s", said)
	}
}

func TestTransportIsLoggedAsWritten(t *testing.T) {
	t.Setenv("APPROVALS_TRANSPORT", "phone-never-shown")
	a, cfg, _ := approving(t, "approvals:\n  transport: ${APPROVALS_TRANSPORT}\n")
	out := captured(t)
	s := a.send(context.Background(), Context{Config: cfg}, Prompt{}, kindAsked(commandSpec.noun))
	if !s.chosen || s.failure != "unavailable" || s.name != "${APPROVALS_TRANSPORT}" {
		t.Fatalf("send returned %+v", s)
	}
	if said := out.String(); !strings.Contains(said, "${APPROVALS_TRANSPORT}") || strings.Contains(said, "phone-never-shown") {
		t.Fatalf("log output leaked expanded value:\n%s", said)
	}
}

// managedPin builds an Approvals instance and config with optional managed YAML written to ManagedDirEnv.
func managedPin(t *testing.T, managed string) (*Approvals, *config.Config) {
	t.Helper()
	dir := t.TempDir()
	managedDir := filepath.Join(dir, "managed")
	if managed != "" {
		if err := os.MkdirAll(managedDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(managedDir, "config.yaml"), []byte(managed), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv(config.ManagedDirEnv, managedDir)
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	a := New(cfg, &auxiliary.Auxiliary{}, nil)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	return a, cfg
}

func TestAManagedPinHoldsASessionToItsMode(t *testing.T) {
	t.Setenv("ICEBATH_YOLO_MODE", "")
	a, cfg := managedPin(t, "approvals:\n  mode: manual\n")
	const suffix = ", so this session cannot ask less."
	for _, mode := range []string{approvalsconfig.Off, approvalsconfig.Smart} {
		if _, err := a.SetSessionMode(cfg, "s", mode); err == nil || !strings.HasSuffix(err.Error(), suffix) {
			t.Fatalf("SetSessionMode(s, %q) err = %v, want suffix %q", mode, err, suffix)
		}
		if got := a.EffectiveMode(cfg, "s"); got != approvalsconfig.Manual {
			t.Fatalf("EffectiveMode after refused %q = %q, want manual", mode, got)
		}
	}
	if _, err := a.Skip(cfg, "s", true); err == nil || !strings.HasSuffix(err.Error(), suffix) {
		t.Fatalf("Skip(s, true) err = %v, want suffix %q", err, suffix)
	}
	if got := a.EffectiveMode(cfg, "s"); got != approvalsconfig.Manual {
		t.Fatalf("EffectiveMode after refused Skip = %q, want manual", got)
	}
	// Pre-existing session yolo state is still overruled by the pin.
	a.SetYolo("s", true)
	if got := a.EffectiveMode(cfg, "s"); got != approvalsconfig.Manual {
		t.Fatalf("EffectiveMode after SetYolo(true) = %q, want manual", got)
	}
	if a.Skipping(cfg, "s") {
		t.Fatal("Skipping = true under manual pin, want false")
	}
	if got := a.Own(cfg, "s"); got != "" {
		t.Fatalf("Own = %q under manual pin, want empty", got)
	}
}

func TestAStricterSessionModeIsTakenUnderAPin(t *testing.T) {
	t.Setenv("ICEBATH_YOLO_MODE", "")
	a, cfg := managedPin(t, "approvals:\n  mode: smart\n")
	if _, err := a.SetSessionMode(cfg, "s", approvalsconfig.Manual); err != nil {
		t.Fatalf("SetSessionMode(manual) under smart pin failed: %v", err)
	}
	if got := a.EffectiveMode(cfg, "s"); got != approvalsconfig.Manual {
		t.Fatalf("EffectiveMode = %q, want manual", got)
	}
	if _, err := a.SetSessionMode(cfg, "s", ""); err != nil {
		t.Fatalf("SetSessionMode(\"\") under smart pin failed: %v", err)
	}
	if got := a.EffectiveMode(cfg, "s"); got != approvalsconfig.Smart {
		t.Fatalf("EffectiveMode after reset = %q, want smart", got)
	}
	if _, err := a.SetSessionMode(cfg, "s", approvalsconfig.Off); err == nil {
		t.Fatal("SetSessionMode(off) under smart pin succeeded, want refusal")
	}
}

func TestAManagedPinHoldsAgainstTheLaunchSetting(t *testing.T) {
	t.Setenv("ICEBATH_YOLO_MODE", "1")
	a, cfg := managedPin(t, "approvals:\n  mode: manual\n")
	if got := a.EffectiveMode(cfg, "s"); got != approvalsconfig.Manual {
		t.Fatalf("EffectiveMode under manual pin + launch yolo = %q, want manual", got)
	}
	if a.Launching(cfg) {
		t.Fatal("Launching = true under manual pin, want false")
	}
	if win := a.Winning(cfg); !strings.Contains(win, cfg.Pinner()) || strings.Contains(win, "ICEBATH_YOLO_MODE") {
		t.Fatalf("Winning under manual pin = %q, want pinner %q without ICEBATH_YOLO_MODE", win, cfg.Pinner())
	}

	// Without a pin, ICEBATH_YOLO_MODE governs.
	aFree, cfgFree := managedPin(t, "")
	if got := aFree.EffectiveMode(cfgFree, "s"); got != approvalsconfig.Off {
		t.Fatalf("EffectiveMode without pin = %q, want off", got)
	}
	if !aFree.Launching(cfgFree) {
		t.Fatal("Launching without pin = false, want true")
	}
	if win := aFree.Winning(cfgFree); !strings.Contains(win, "ICEBATH_YOLO_MODE") {
		t.Fatalf("Winning without pin = %q, want ICEBATH_YOLO_MODE notice", win)
	}
}

func TestRestoreReadsARecordedModeBelowThePinAsNone(t *testing.T) {
	t.Setenv("ICEBATH_YOLO_MODE", "")
	aManual, cfgManual := managedPin(t, "approvals:\n  mode: manual\n")
	if aManual.Restore(cfgManual, "s", approvalsconfig.Off) {
		t.Fatal("Restore(off) under manual pin = true, want false")
	}
	if got := aManual.SessionMode("s"); got != "" {
		t.Fatalf("SessionMode after refused Restore = %q, want empty", got)
	}

	aSmart, cfgSmart := managedPin(t, "approvals:\n  mode: smart\n")
	if !aSmart.Restore(cfgSmart, "s", approvalsconfig.Manual) {
		t.Fatal("Restore(manual) under smart pin = false, want true")
	}
	if got := aSmart.SessionMode("s"); got != approvalsconfig.Manual {
		t.Fatalf("SessionMode after Restore(manual) = %q, want manual", got)
	}
}

func TestStandingNamesNoSessionModeThePinOverrules(t *testing.T) {
	t.Setenv("ICEBATH_YOLO_MODE", "")
	a, cfg := managedPin(t, "approvals:\n  mode: manual\n")
	a.SetYolo("s", true)
	got := a.Standing(cfg, "s")
	if !strings.Contains(got, cfg.Pinner()) {
		t.Fatalf("Standing = %q, want pinner %q", got, cfg.Pinner())
	}
	if strings.Contains(got, "is On") || strings.Contains(got, "This session uses") {
		t.Fatalf("Standing = %q, should not mention overruled session mode", got)
	}
}
