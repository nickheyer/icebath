package server

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/approvals"
	approvalsconfig "github.com/lotekrelay/icebath/v2/internal/approvals/config"
	"github.com/lotekrelay/icebath/v2/internal/auxiliary"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	approvalsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/approvals/v1"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// sandboxes declares a command backend on this computer and an isolated sandbox.
type sandboxes struct{}

func (sandboxes) Backends() []terminal.Backend {
	return []terminal.Backend{{Name: "local", Title: "This computer"}, {Name: "box", Title: "Sealed sandbox", Container: true, Isolated: true}}
}

// verbing returns an approvals service with a terminal of two backends, a session store holding session s1 of profile default, the
// risky action kind network, managed as the administrator's policy and text in the profile's config.yaml.
func verbing(t *testing.T, managed, text string) (*service, *config.Config, string) {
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
	t.Setenv("ICEBATH_YOLO_MODE", "")
	cfg := config.New(dir)
	store := &fakeSessionStore{records: map[string]*sessionsv1.Session{"s1": {Id: "s1", Profile: "default"}}, modes: map[string][]string{}}
	sess := sessions.New(cfg, nil)
	sess.Register(fakeSessionRegistrant{store: store})
	a := approvals.New(cfg, &auxiliary.Auxiliary{}, nil)
	a.Risky(func() []config.Option {
		return []config.Option{{Value: "network", Title: "Network", About: "Reaching the network"}}
	})
	tm := terminal.New(cfg, nil)
	tm.Register(sandboxes{})
	t.Cleanup(func() {
		tm.Close()
		cfg.Close()
	})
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
	svc := &service{approvals: a, config: cfg, sessions: sess, terminal: tm, tools: &tools.Registry{}}
	a.Answering(&Verbs{s: svc})
	return svc, cfg, path
}

// Verify every word of /approvals does what its usage says over the profile's allowlist, refuses what it cannot do with a sentence, and
// that the words which loosen the rules are known as such.
func TestTheApprovalsWordsDoWhatTheirUsageSays(t *testing.T) {
	ctx := context.Background()
	svc, cfg, _ := verbing(t, "", "approvals:\n  allowlist:\n    - npm run *\n")
	words := svc.approvals.Words()
	if words == nil {
		t.Fatal("the service handed over no /approvals words")
	}
	run := func(line string) string {
		t.Helper()
		said, err := words.Run(ctx, cfg, "s1", line)
		if err != nil {
			t.Fatalf("/approvals %s: %v", line, err)
		}
		return said
	}
	for _, line := range []string{"list", "kinds", "allow make build", "remove make build", "change a b", "suggest", "test ls",
		"@default list", "help", "SUGGEST apply 1"} {
		if !words.Answers(line) {
			t.Errorf("Answers(%q) = false", line)
		}
	}
	for _, line := range []string{"", "smart", "off --session", "default", "@default smart"} {
		if words.Answers(line) {
			t.Errorf("Answers(%q) = true, want the mode words left to the command", line)
		}
	}
	for line, want := range map[string]bool{"allow make build": true, "change a b": true, "suggest apply 1,2": true, "suggest": false,
		"remove make build": false, "list": false, "test rm -rf /": false} {
		if got := words.Loosens(line); got != want {
			t.Errorf("Loosens(%q) = %v, want %v", line, got, want)
		}
	}
	if said := run("list"); !strings.Contains(said, "`npm run *`: every matching command") || !strings.Contains(said, "Mode is") {
		t.Errorf("list said %q", said)
	}
	if said := run("allow make build\nnetwork"); !strings.Contains(said, "Allowed `make build` and `network`") ||
		!strings.Contains(said, "3 entries run without asking") {
		t.Errorf("allow said %q", said)
	}
	if said := run("allow make build"); said != "`make build` already runs without asking." {
		t.Errorf("allow of an allowed entry said %q", said)
	}
	if said := run("kinds"); !strings.Contains(said, "`network` Network: Reaching the network (allowed)") {
		t.Errorf("kinds said %q", said)
	}
	if said := run(`change "make build" "make test"`); said != "Changed `make build` to `make test` in profile default." {
		t.Errorf("change said %q", said)
	}
	if said := run("remove make test"); said != "make test asks again in profile default." {
		t.Errorf("remove said %q", said)
	}
	if _, err := words.Run(ctx, cfg, "s1", "remove make test"); err == nil || err.Error() != "make test is not in the allowlist." {
		t.Errorf("remove of an entry not allowed = %v", err)
	}
	if said := run("test npm run lint"); !strings.Contains(said, "`npm run lint` on This computer: Runs without asking.") {
		t.Errorf("test said %q", said)
	}
	if said := run("test --backend box rm -rf /"); !strings.Contains(said, "on Sealed sandbox: Runs without asking.") {
		t.Errorf("test in the sandbox said %q", said)
	}
	if said := run("test systemctl --user stop icebath"); !strings.Contains(said, "Always refused") ||
		!strings.Contains(said, "service of an icebath server") {
		t.Errorf("test of a stop of the server's service said %q", said)
	}
	if said := run("suggest --days 7 --min 3"); !strings.Contains(said, "There is nothing to propose") ||
		!strings.Contains(said, "3 times in the last 7 days") {
		t.Errorf("suggest said %q", said)
	}
	if said := run("help"); !strings.Contains(said, "[manual|smart|off|default] [--session]") || !strings.Contains(said, "suggest") {
		t.Errorf("help said %q", said)
	}
	for line, want := range map[string]string{
		"frob":                   "frob is not an /approvals word",
		"allow":                  "Give the command, pattern or kind to allow.",
		"change a":               "Give the entry to replace and the one that replaces it",
		"suggest --min -2":       "--min takes a whole number of 0 or more",
		"suggest apply 4":        "There are no proposals to apply.",
		"suggest now":            "now is not a suggest word",
		"test":                   "Give the command to test.",
		"test --backend":         "--backend needs a value after it.",
		"test --backend moon ls": "There is no command backend named moon. Name local or box.",
	} {
		said, err := words.Run(ctx, cfg, "s1", line)
		if text := said + errText(err); !strings.Contains(text, want) {
			t.Errorf("/approvals %s = (%q, %v), want it to say %q", line, said, err, want)
		}
	}
	if said, err := words.Run(ctx, cfg, "s1", "@nowhere list"); err == nil {
		t.Errorf("/approvals @nowhere list answered %q for a profile that does not exist", said)
	}
	if picked, err := selection("2, 1,2", 3); err != nil || !slices.Equal(picked, []int{1, 0}) {
		t.Errorf("selection(2, 1,2) = %v, %v", picked, err)
	}
	if _, err := selection("x", 3); err == nil || err.Error() != "x is not a number. Give proposal numbers such as 1,3." {
		t.Errorf("selection(x) = %v", err)
	}
}

// errText returns the message of err, or "" when it is nil.
func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// Verify a word that loosens the rules is refused to a sender the context holds back, while a reading word still answers.
func TestTheLooseningWordsAreHeldBack(t *testing.T) {
	svc, cfg, path := verbing(t, "", "")
	words := svc.approvals.Words()
	held := tools.WithGuard(context.Background(), "Only the user can loosen approvals here.")
	before := file(t, path)
	for _, line := range []string{"allow make build", `change "npm run *" "npm *"`} {
		if _, err := words.Run(held, cfg, "s1", line); err == nil || err.Error() != "Only the user can loosen approvals here." {
			t.Errorf("/approvals %s from a held-back sender = %v", line, err)
		}
	}
	if file(t, path) != before {
		t.Fatalf("a held-back sender changed the allowlist:\n%s", file(t, path))
	}
	if _, err := words.Run(held, cfg, "s1", "list"); err != nil {
		t.Errorf("list from a held-back sender = %v", err)
	}
}

// Verify the session choices honor the managed pin, strictest first, with the titles of the approvals.mode setting, that ICEBATH_YOLO_MODE
// leaves no choice, and that the effective mode follows the pin.
func TestListGivesTheSessionChoicesThePinAllows(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		managed   string
		want      []string
		effective string
	}{
		{"approvals:\n  mode: smart\n", []string{"", approvalsconfig.Manual, approvalsconfig.Smart}, approvalsconfig.Smart},
		{"approvals:\n  mode: manual\n", []string{"", approvalsconfig.Manual}, approvalsconfig.Manual},
		{"", []string{"", approvalsconfig.Manual, approvalsconfig.Smart, approvalsconfig.Off}, approvalsconfig.Smart},
	} {
		svc, cfg, _ := verbing(t, c.managed, "")
		listed, err := svc.List(ctx, &approvalsv1.ListRequest{Session: "s1"})
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, choice := range listed.GetSessionChoices() {
			got = append(got, choice.GetValue())
			want := approvals.ModeTitle(cfg, choice.GetValue())
			if choice.GetValue() == "" {
				want = "Same as profile"
			}
			if choice.GetTitle() != want || choice.GetAbout() == "" {
				t.Errorf("choice %q has title %q and about %q, want title %q", choice.GetValue(), choice.GetTitle(), choice.GetAbout(), want)
			}
		}
		if !slices.Equal(got, c.want) {
			t.Errorf("with %q managed, session choices = %q, want %q", c.managed, got, c.want)
		}
		if listed.GetEffectiveMode() != c.effective {
			t.Errorf("with %q managed, effective mode = %q, want %q", c.managed, listed.GetEffectiveMode(), c.effective)
		}
	}
	yolo, _, _ := servingWithSessions(t, "", "1")
	listed, err := yolo.List(ctx, &approvalsv1.ListRequest{Session: "s1"})
	if err != nil {
		t.Fatal(err)
	}
	if len(listed.GetSessionChoices()) != 0 || listed.GetEffectiveMode() != approvalsconfig.Off {
		t.Errorf("under ICEBATH_YOLO_MODE, choices = %v and effective mode = %q", listed.GetSessionChoices(), listed.GetEffectiveMode())
	}
}

// Verify List says which kinds the allowlist allows, written or through a reference, and splits an entry's unset references from the
// kind's text, and that Test reads a session's own mode, the backend's title and whether it is isolated.
func TestListAndTestGiveWhatAClientShows(t *testing.T) {
	ctx := context.Background()
	t.Setenv("APPROVAL_KIND", "network")
	svc, cfg, _ := verbing(t, "", "approvals:\n  allowlist:\n    - ${APPROVAL_KIND}\n    - make ${MISSING_TARGET}\n")
	listed, err := svc.List(ctx, &approvalsv1.ListRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if kinds := listed.GetKinds(); len(kinds) != 1 || !kinds[0].GetAllowed() || kinds[0].GetTitle() != "Network" {
		t.Errorf("kinds = %v", kinds)
	}
	for _, entry := range listed.GetEntries() {
		if !entry.GetReferencing() {
			t.Errorf("%s is not marked as referencing", entry.GetValue())
		}
		if entry.GetValue() == "make ${MISSING_TARGET}" && (!strings.Contains(entry.GetUnset(), "MISSING_TARGET") || entry.GetAbout() != "") {
			t.Errorf("unset entry has unset %q and about %q", entry.GetUnset(), entry.GetAbout())
		}
	}
	if _, err := svc.approvals.SetSessionMode(cfg, "s1", approvalsconfig.Manual); err != nil {
		t.Fatal(err)
	}
	tested, err := svc.Test(ctx, &approvalsv1.TestRequest{Command: "git push --force origin main", Session: "s1", Backend: "local"})
	if err != nil {
		t.Fatal(err)
	}
	if tested.GetVerdict() != approvals.Asks || tested.GetBackendTitle() != "This computer" || tested.GetIsolated() {
		t.Errorf("Test in a manual session = %v", tested)
	}
	boxed, err := svc.Test(ctx, &approvalsv1.TestRequest{Command: "git push --force origin main", Backend: "box"})
	if err != nil {
		t.Fatal(err)
	}
	if boxed.GetVerdict() != approvals.Allowed || boxed.GetBackendTitle() != "Sealed sandbox" || !boxed.GetIsolated() {
		t.Errorf("Test in the sandbox = %v", boxed)
	}
	_, err = svc.Test(ctx, &approvalsv1.TestRequest{Command: "ls", Session: "elsewhere"})
	if failure, ok := errors.AsType[*connect.Error](err); !ok || failure.Code() != connect.CodeNotFound {
		t.Errorf("Test for a session outside the profile = %v, want NotFound", err)
	}
	suggested, err := svc.Suggest(ctx, &approvalsv1.SuggestRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if suggested.GetDays() != approvals.SuggestDays || suggested.GetMinCount() != approvals.SuggestLeast ||
		suggested.GetLimit() != approvals.SuggestLimit {
		t.Errorf("Suggest echoed days %d, min %d, limit %d", suggested.GetDays(), suggested.GetMinCount(), suggested.GetLimit())
	}
	_, err = svc.Suggest(ctx, &approvalsv1.SuggestRequest{MinCount: -1})
	if failure, ok := errors.AsType[*connect.Error](err); !ok || failure.Code() != connect.CodeInvalidArgument {
		t.Errorf("Suggest with a negative least = %v, want InvalidArgument", err)
	}
}
