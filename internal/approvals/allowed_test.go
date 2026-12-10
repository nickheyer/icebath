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

	approvalsconfig "github.com/nickheyer/icebath/v2/internal/approvals/config"
	"github.com/nickheyer/icebath/v2/internal/config"
)

// Approvals of a profile whose settings file holds the text, written once as icebath writes it so a write after it changes only what it
// writes. The approvals, the settings and the path of the file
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

// The text with the first old in it replaced by with, the text holding old
func replaced(t *testing.T, text, old, with string) string {
	t.Helper()
	if !strings.Contains(text, old) {
		t.Fatalf("the file does not hold %q:\n%s", old, text)
	}
	return strings.Replace(text, old, with, 1)
}

// Messages the log takes while the test runs
func captured(t *testing.T) *bytes.Buffer {
	t.Helper()
	var out bytes.Buffer
	was := log.Logger
	log.Logger = zerolog.New(&out).Level(zerolog.InfoLevel)
	t.Cleanup(func() { log.Logger = was })
	return &out
}

// An allowlist with a pattern, a command that refers to a variable under a comment of its own, and a command. Blocked commands with one
// that refers to a variable
const allowlist = "approvals:\n  # what runs without asking\n  allowlist:\n    - npm run *\n    # the build\n    - make ${BUILD_TARGET}\n" +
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
	// Each once, the kinds first, then the patterns, then the commands, each by what it reads as and titled as written where it refers
	want := [][3]string{{"${APPROVAL_KIND}", KindAction, "${APPROVAL_KIND}"}, {"network", KindAction, "Network"},
		{"${APPROVAL_PATTERN}", KindPattern, "${APPROVAL_PATTERN}"}, {"npm run *", KindPattern, "npm run *"},
		{"${APPROVAL_UNSET}", KindCommand, "${APPROVAL_UNSET}"}, {"git status", KindCommand, "git status"},
		{"make ${BUILD_TARGET}", KindCommand, "make ${BUILD_TARGET}"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("the allowlist is listed as\n%v\nrather than\n%v", got, want)
	}
	// A kind named by a variable says nothing of the kind it reads as, and one whose variable is not set says so
	for _, entry := range listed {
		switch entry.Value {
		case "${APPROVAL_KIND}", "make ${BUILD_TARGET}":
			if entry.About != "" {
				t.Fatalf("%s says %q", entry.Value, entry.About)
			}
		case "network":
			if entry.About != "Reaching the network" {
				t.Fatalf("the kind says %q", entry.About)
			}
		case "${APPROVAL_UNSET}":
			if !strings.Contains(entry.About, "APPROVAL_UNSET is not set") {
				t.Fatalf("the entry whose variable is not set says %q", entry.About)
			}
		}
	}
	if got := a.Count(cfg); got != 7 {
		t.Fatalf("the allowlist counts %d entries", got)
	}
	// What runs without asking is read as each entry reads for use
	if !a.approved(cfg, "", "make release-never-shown") || a.approved(cfg, "", "make ${BUILD_TARGET}") {
		t.Fatal("an entry that refers to a variable is not matched as it reads")
	}
	// A pattern that refers to a variable lets through what it reads as, and the entry that does is said as it is written
	if got := allowlistEntry(cfg, "deploy staging"); got != "${APPROVAL_PATTERN}" || allowlistEntry(cfg, "deploy") != "" {
		t.Fatalf("a pattern that refers to a variable is not matched as it reads: deploy staging is let through by %q", got)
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
	// Only the new one is added, once, after the rest, which stay as they are written
	if !reflect.DeepEqual(added, []string{"go test ./..."}) || size != 4 {
		t.Fatalf("allowed %v, holding %d", added, size)
	}
	if got, want := file(t, path), replaced(t, before, "    - git status\n", "    - git status\n    - go test ./...\n"); got != want {
		t.Fatalf("allowed, the file reads\n%s\nrather than\n%s", got, want)
	}
	// What the allowlist holds already, as written or as an entry that refers to a variable reads, writes nothing
	before = file(t, path)
	added, size, err = a.Allow(cfg, []string{"make ${BUILD_TARGET}", "make release"})
	if err != nil || len(added) > 0 || size != 4 || file(t, path) != before {
		t.Fatalf("allowing what is allowed gave %v %d %v and the file reads\n%s", added, size, err, file(t, path))
	}
}

func TestDisallowKeepsTheRest(t *testing.T) {
	t.Setenv("BUILD_TARGET", "release")
	a, cfg, path := approving(t, allowlist)
	before := file(t, path)
	removed, err := a.Disallow(cfg, []string{"git status"})
	if err != nil || !removed {
		t.Fatalf("removing gave %v %v", removed, err)
	}
	if got, want := file(t, path), replaced(t, before, "    - git status\n", ""); got != want {
		t.Fatalf("removed, the file reads\n%s\nrather than\n%s", got, want)
	}
	// Nothing held is nothing written
	before = file(t, path)
	if removed, err := a.Disallow(cfg, []string{"git log"}); err != nil || removed || file(t, path) != before {
		t.Fatalf("removing what is not held gave %v %v and the file reads\n%s", removed, err, file(t, path))
	}
	// An entry that refers to a variable is taken out as it reads too, the rest kept
	if removed, err := a.Disallow(cfg, []string{"make release"}); err != nil || !removed {
		t.Fatalf("removing as it reads gave %v %v", removed, err)
	}
	if got := cfg.Stored(approvalsconfig.Allowlist); !reflect.DeepEqual(got, []any{"npm run *"}) {
		t.Fatalf("the allowlist holds %v", got)
	}
	// The last one taken out leaves the list empty where it is, its comment kept
	if removed, err := a.Disallow(cfg, []string{"npm run *"}); err != nil || !removed {
		t.Fatalf("removing the last gave %v %v", removed, err)
	}
	if got := file(t, path); !strings.Contains(got, "  # what runs without asking\n  allowlist: []\n") {
		t.Fatalf("emptied, the file reads\n%s", got)
	}
}

func TestDisallowKeepsCommentsWithTheirItems(t *testing.T) {
	a, cfg, path := approving(t, allowlist)
	before := file(t, path)
	if removed, err := a.Disallow(cfg, []string{"npm run *"}); err != nil || !removed {
		t.Fatalf("removing gave %v %v", removed, err)
	}
	if got, want := file(t, path), replaced(t, before, "    - npm run *\n", ""); got != want {
		t.Fatalf("removed, the file reads\n%s\nrather than\n%s", got, want)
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
		t.Fatalf("changed, the file reads\n%s\nrather than\n%s", got, want)
	}
	// What another entry is already, what is held no longer and nothing typed are refused, the file as it was
	before = file(t, path)
	for _, change := range [][2]string{{"make debug", "npm run *"}, {"git log", "git diff"}, {"git status", " "}} {
		if err := a.Change(cfg, change[0], change[1]); err == nil {
			t.Fatalf("changed %q into %q", change[0], change[1])
		}
	}
	if got := file(t, path); got != before {
		t.Fatalf("refused changes changed the file:\n%s", got)
	}
}

func TestChangeAnEntryAsItReads(t *testing.T) {
	t.Setenv("BUILD_TARGET", "release")
	a, cfg, path := approving(t, allowlist)
	before := file(t, path)
	// An entry that refers to a variable is found as it reads, and may be given the text it reads as
	if err := a.Change(cfg, "make release", "make release"); err != nil {
		t.Fatal(err)
	}
	if err := a.Change(cfg, " make release ", "make all"); err != nil {
		t.Fatal(err)
	}
	if got, want := file(t, path), replaced(t, before, "    - make ${BUILD_TARGET}\n", "    - make all\n"); got != want {
		t.Fatalf("changed, the file reads\n%s\nrather than\n%s", got, want)
	}
}

func TestAllowlistWrittenAsListedKeepsTheFile(t *testing.T) {
	t.Setenv("BUILD_TARGET", "release")
	_, cfg, path := approving(t, allowlist)
	before := file(t, path)
	_, setting, _ := cfg.Setting(approvalsconfig.Allowlist)
	listed := cfg.Listed(setting)
	if !reflect.DeepEqual(listed, []any{"npm run *", "make ${BUILD_TARGET}", "git status"}) {
		t.Fatalf("the allowlist is listed as %v", listed)
	}
	// Sent back as it is listed, through Settings or straight to its owner as either kind of list, nothing is written
	if plan := cfg.Plan(setting, "", setting.Key, listed, listed, listed); !plan.Empty() {
		t.Fatal("the allowlist sent as listed plans a write")
	}
	for _, sent := range []any{listed, []string{"npm run *", "make ${BUILD_TARGET}", "git status"}} {
		if err := cfg.Change(approvalsconfig.Allowlist, sent); err != nil {
			t.Fatal(err)
		}
		if got := file(t, path); got != before {
			t.Fatalf("written as listed, the file reads\n%s", got)
		}
	}
	// One entry changed through Settings changes that entry alone, the reference beside it kept as written
	sent := []any{"npm run *", "make ${BUILD_TARGET}", "git log"}
	checked, err := setting.Check(sent)
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Plan(setting, "", setting.Key, sent, checked, checked).Keep(); err != nil {
		t.Fatal(err)
	}
	if got, want := file(t, path), replaced(t, before, "    - git status\n", "    - git log\n"); got != want {
		t.Fatalf("one entry changed, the file reads\n%s\nrather than\n%s", got, want)
	}
	// Entries sent twice, empty or with spaces around them are kept once and trimmed, the ones sent as written kept so
	untidy := []any{"npm run *", " ", "make ${BUILD_TARGET}", "git log", " git log ", " ls "}
	if err := cfg.Change(approvalsconfig.Allowlist, untidy); err != nil {
		t.Fatal(err)
	}
	if got := cfg.Stored(approvalsconfig.Allowlist); !reflect.DeepEqual(got, []any{"npm run *", "make ${BUILD_TARGET}", "git log", "ls"}) {
		t.Fatalf("the allowlist holds %v", got)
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
			t.Fatalf("the check gives %s by %q", e.Verdict, e.Rule)
		}
	}
	verdict := a.Command(context.Background(), Context{Config: cfg}, command, "", true)
	if verdict.Refusal == nil || !strings.Contains(verdict.Refusal.Message, "'git push ${PROTECTED_REMOTE} *'") {
		t.Fatalf("the command is refused with %+v", verdict.Refusal)
	}
	if said := out.String(); !strings.Contains(said, "${PROTECTED_REMOTE}") || strings.Contains(said, "production-never-shown *") {
		t.Fatalf("the log says\n%s", said)
	}
	if got := userDeny(a.reader(cfg), cfg, "git push origin main"); got != "" {
		t.Fatalf("a command no rule matches is blocked by %q", got)
	}
}

func TestListWrittenAsOneTextIsOneItem(t *testing.T) {
	a, cfg, _ := approving(t, "approvals:\n  deny: rm -rf *\n")
	// A blocked command written as text rather than as a list is that one command, never each of its words, one of which is *
	if got := userDeny(a.reader(cfg), cfg, "ls"); got != "" {
		t.Fatalf("ls is blocked by %q", got)
	}
	if got := userDeny(a.reader(cfg), cfg, "rm -rf build"); got != "rm -rf *" {
		t.Fatalf("rm -rf build is blocked by %q", got)
	}
	if got := a.Count(cfg); got != 0 {
		t.Fatalf("an empty allowlist counts %d", got)
	}
}

func TestOneReferenceHoldsManyRules(t *testing.T) {
	t.Setenv("APPROVALS_TEST_DENIES", "rm -rf *\ngit push --force *")
	t.Setenv("APPROVALS_TEST_ALLOWED", "make test\nnpm run *")
	a, cfg, path := approving(t, "approvals:\n  deny: ${APPROVALS_TEST_DENIES}\n  allowlist: ${APPROVALS_TEST_ALLOWED}\n")
	before := file(t, path)
	// Every line the variable holds is a rule of its own, said as the reference that holds it
	for _, command := range []string{"rm -rf build", "git push --force origin main"} {
		if got := userDeny(a.reader(cfg), cfg, command); got != "${APPROVALS_TEST_DENIES}" {
			t.Fatalf("%s is blocked by %q", command, got)
		}
	}
	if got := userDeny(a.reader(cfg), cfg, "git push origin main"); got != "" {
		t.Fatalf("a command no line matches is blocked by %q", got)
	}
	for command, want := range map[string]string{"make test": "${APPROVALS_TEST_ALLOWED}", "npm run build": "${APPROVALS_TEST_ALLOWED}",
		"make release": ""} {
		if got := allowlistEntry(cfg, command); got != want {
			t.Fatalf("the lines of an allowed reference are not each allowed: %s is let through by %q", command, got)
		}
	}
	// Listed once, by the broadest of what it lets through
	listed := a.Listed(cfg, nil)
	if len(listed) != 1 || listed[0].Value != "${APPROVALS_TEST_ALLOWED}" || listed[0].Kind != KindPattern {
		t.Fatalf("the allowlist is listed as %+v", listed)
	}
	// Unblocking one line of the reference would unblock the other too, so nothing is unblocked
	if took, err := a.Unforbid(cfg, []string{"rm -rf *"}); took || err == nil || !strings.Contains(err.Error(), "${APPROVALS_TEST_DENIES}") ||
		strings.Contains(err.Error(), "git push --force") {
		t.Fatalf("unblocking one line of the reference took %v: %v", took, err)
	}
	// Nor is one line of an allowed reference changed in its place
	if err := a.Change(cfg, "make test", "make check"); err == nil || !strings.Contains(err.Error(), "${APPROVALS_TEST_ALLOWED}") {
		t.Fatalf("changing one line of the reference says %v", err)
	}
	if got := file(t, path); got != before {
		t.Fatalf("a refused change wrote the file:\n%s", got)
	}
	// The reference as written is unblocked whole
	if took, err := a.Unforbid(cfg, []string{"${APPROVALS_TEST_DENIES}"}); !took || err != nil {
		t.Fatalf("unblocking the reference took %v: %v", took, err)
	}
	if got := userDeny(a.reader(cfg), cfg, "rm -rf build"); got != "" {
		t.Fatalf("an unblocked reference still blocks by %q", got)
	}
}

func TestModeIsSaidAsWritten(t *testing.T) {
	t.Setenv("APPROVALS_TEST_MODE", "off")
	t.Setenv("APPROVALS_BAD_MODE", "sometimes-never-shown")
	t.Setenv("APPROVALS_UNSET_MODE", "")
	os.Unsetenv("APPROVALS_UNSET_MODE")
	a, cfg, path := approving(t, "approvals:\n  mode: smart\n")
	before := file(t, path)
	// A mode that refers to a variable is kept as written once it reads as a mode, and said as written
	if err := cfg.Change(approvalsconfig.Mode, "${APPROVALS_TEST_MODE}"); err != nil {
		t.Fatal(err)
	}
	if got, want := file(t, path), replaced(t, before, "mode: smart", "mode: ${APPROVALS_TEST_MODE}"); got != want {
		t.Fatalf("the mode written, the file reads\n%s\nrather than\n%s", got, want)
	}
	if Mode(cfg) != approvalsconfig.Off || a.Standing(cfg, "") != "Mode is ${APPROVALS_TEST_MODE}." ||
		ModeShown(cfg) != "${APPROVALS_TEST_MODE}" {
		t.Fatalf("the mode reads %s and is said as %q", Mode(cfg), a.Standing(cfg, ""))
	}
	if note, err := a.SetMode(cfg, " ${APPROVALS_TEST_MODE} "); err != nil || note != "Mode is now ${APPROVALS_TEST_MODE}." {
		t.Fatalf("setting the mode says %q %v", note, err)
	}
	// One that reads as no mode is refused without saying what it reads as, and one whose variable is not set says so
	err := cfg.Change(approvalsconfig.Mode, "${APPROVALS_BAD_MODE}")
	if err == nil || strings.Contains(err.Error(), "sometimes-never-shown") || !strings.Contains(err.Error(), "${APPROVALS_BAD_MODE}") {
		t.Fatalf("a reference that reads as no mode is refused with %v", err)
	}
	err = cfg.Change(approvalsconfig.Mode, "${APPROVALS_UNSET_MODE}")
	if err == nil || !strings.Contains(err.Error(), "APPROVALS_UNSET_MODE is not set") {
		t.Fatalf("a reference to a variable that is not set is refused with %v", err)
	}
	// A mode of its own is said by its title
	if note, err := a.SetMode(cfg, "MANUAL"); err != nil || note != "Mode is now Always." || a.Standing(cfg, "") != "Mode is Always." {
		t.Fatalf("setting the mode says %q %v, then %q", note, err, a.Standing(cfg, ""))
	}
	if err := cfg.Change(approvalsconfig.Mode, "sometimes"); err == nil {
		t.Fatal("a mode that is none was written")
	}
}

func TestUnknownModeIsLoggedAsWritten(t *testing.T) {
	t.Setenv("APPROVALS_ODD_MODE", "odd-never-shown")
	_, cfg, _ := approving(t, "approvals:\n  mode: ${APPROVALS_ODD_MODE}\n")
	out := captured(t)
	if Mode(cfg) != approvalsconfig.Manual {
		t.Fatalf("an unknown mode reads as %s", Mode(cfg))
	}
	if said := out.String(); !strings.Contains(said, "${APPROVALS_ODD_MODE}") || strings.Contains(said, "odd-never-shown") {
		t.Fatalf("the log says\n%s", said)
	}
}

func TestTransportIsLoggedAsWritten(t *testing.T) {
	t.Setenv("APPROVALS_TRANSPORT", "phone-never-shown")
	a, cfg, _ := approving(t, "approvals:\n  transport: ${APPROVALS_TRANSPORT}\n")
	out := captured(t)
	s := a.send(context.Background(), Context{Config: cfg}, Prompt{}, kindAsked(commandSpec.noun))
	if !s.chosen || s.failure != "unavailable" || s.name != "${APPROVALS_TRANSPORT}" {
		t.Fatalf("the transport was sent as %+v", s)
	}
	if said := out.String(); !strings.Contains(said, "${APPROVALS_TRANSPORT}") || strings.Contains(said, "phone-never-shown") {
		t.Fatalf("the log says\n%s", said)
	}
}
