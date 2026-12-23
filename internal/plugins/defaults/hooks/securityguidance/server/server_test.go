package server

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/client"
	"github.com/lotekrelay/icebath/v2/internal/config"
	securityguidanceconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/securityguidance/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/securityguidance/guidance"
	"github.com/lotekrelay/icebath/v2/internal/server"
	securityguidancev1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/securityguidance/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/securityguidance/v1/securityguidancev1connect"
)

// composed is a server over its own settings folder with the profiles default and other, SecurityGuidanceService registered on it.
type composed struct {
	cfg      *config.Config
	srv      *server.Server
	guidance *guidance.Guidance
}

func compose(t *testing.T) composed {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", filepath.Join(dir, "home"))
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	for _, name := range []string{"SECURITY_GUIDANCE_BLOCK", "SECURITY_GUIDANCE_DISABLE"} {
		t.Setenv(name, "")
		os.Unsetenv(name)
	}
	cfg := config.New(filepath.Join(dir, "icebath"))
	securityguidanceconfig.Register(cfg, func() []config.Option { return nil })
	srv := server.New(cfg)
	g := guidance.New()
	Register(&srv.Registry, cfg, g)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	for _, profile := range []string{"default", "other"} {
		if err := os.MkdirAll(cfg.ProfileDir(profile), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	return composed{cfg: cfg, srv: srv, guidance: g}
}

// client returns a SecurityGuidanceService client of c inside this process, for a window on profile default.
func (c composed) client() securityguidancev1connect.SecurityGuidanceServiceClient {
	return securityguidancev1connect.NewSecurityGuidanceServiceClient(client.InProcess(c.srv.Services, client.NewIdentity("default")))
}

// ruleOf returns the pattern named name in status, failing the test when it is missing.
func ruleOf(t *testing.T, status *securityguidancev1.StatusResponse, name string) *securityguidancev1.Rule {
	t.Helper()
	for _, rule := range status.GetRules() {
		if rule.GetName() == name {
			return rule
		}
	}
	t.Fatalf("status has no pattern %s", name)
	return nil
}

// TestWatchSendsTheStatusAgainWhenItChangesAndOnlyThen verifies that Watch sends the status at once, again after a pattern is switched
// over the RPC, after a match is counted for the profile and after a setting changes, and stays quiet about a match counted in another
// profile.
func TestWatchSendsTheStatusAgainWhenItChangesAndOnlyThen(t *testing.T) {
	c := compose(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	stream, err := c.client().Watch(ctx, &securityguidancev1.StatusRequest{})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	first, err := stream.Receive()
	if err != nil {
		t.Fatal(err)
	}
	all := len(guidance.Rules) - len(c.guidance.Broken())
	if !first.GetEnabled() || first.GetMode() != guidance.Warn || int(first.GetActive()) != all || len(first.GetRules()) != len(guidance.Rules) ||
		!strings.HasPrefix(first.GetSaid(), "Security guidance is on: it warns the agent") {
		t.Fatalf("first Watch() answer = enabled %v, mode %q, active %d of %d, said %q, want on, warn, every pattern", first.GetEnabled(),
			first.GetMode(), first.GetActive(), len(first.GetRules()), first.GetSaid())
	}
	if exec := ruleOf(t, first, "child_process_exec"); !exec.GetOn() || !exec.GetActive() || exec.GetState() != "No matches" ||
		exec.GetTally() != "" {
		t.Fatalf("child_process_exec before any change = %+v, want on, active, no matches", exec)
	}

	switched, err := c.client().Rule(ctx, &securityguidancev1.RuleRequest{Name: "CHILD_PROCESS_EXEC", On: false})
	if err != nil {
		t.Fatal(err)
	}
	if got := switched.GetRule(); got.GetName() != "child_process_exec" || got.GetOn() || got.GetActive() ||
		switched.GetSaid() != "Node exec is off for this profile." {
		t.Fatalf("Rule(CHILD_PROCESS_EXEC, off) = %+v, %q, want the pattern off with a sentence about it", got, switched.GetSaid())
	}
	next, err := stream.Receive()
	if err != nil {
		t.Fatal(err)
	}
	if exec := ruleOf(t, next, "child_process_exec"); exec.GetOn() || exec.GetActive() || int(next.GetActive()) != all-1 {
		t.Fatalf("Watch() after Rule = child_process_exec %+v, active %d, want it off and one fewer active", exec, next.GetActive())
	}

	c.guidance.Count("default", []guidance.Finding{{Name: "eval_injection"}}, guidance.Warned)
	counted, err := stream.Receive()
	if err != nil {
		t.Fatal(err)
	}
	if eval := ruleOf(t, counted, "eval_injection"); eval.GetWarned() != 1 || eval.GetState() != "1 match" ||
		eval.GetTally() != "Since the server started: warned 1, refused 0." {
		t.Fatalf("Watch() after a match = eval_injection %+v, want one warning counted", eval)
	}

	// A match in another profile changes nothing here, so the next message comes from the setting below.
	c.guidance.Count("other", []guidance.Finding{{Name: "eval_injection"}}, guidance.Refused)
	if err := c.cfg.In("default").Set(securityguidanceconfig.Mode, guidance.Block); err != nil {
		t.Fatal(err)
	}
	moded, err := stream.Receive()
	if err != nil {
		t.Fatal(err)
	}
	if moded.GetMode() != guidance.Block || ruleOf(t, moded, "eval_injection").GetRefused() != 0 {
		t.Fatalf("Watch() after the setting = mode %q, eval_injection refused %d, want block and no match of profile other",
			moded.GetMode(), ruleOf(t, moded, "eval_injection").GetRefused())
	}
}

// TestRuleRefusesAnUnknownPatternAndSaysWhatStillKeepsOneFromChecking verifies that Rule refuses an unknown pattern name as an invalid
// argument, and that switching a pattern on while security guidance is off says the pattern checks nothing yet.
func TestRuleRefusesAnUnknownPatternAndSaysWhatStillKeepsOneFromChecking(t *testing.T) {
	c := compose(t)
	ctx := t.Context()
	if _, err := c.client().Rule(ctx, &securityguidancev1.RuleRequest{Name: "no_such_pattern", On: true}); connect.CodeOf(err) !=
		connect.CodeInvalidArgument || !strings.Contains(err.Error(), "Unknown pattern") {
		t.Fatalf("Rule(no_such_pattern) = %v, want InvalidArgument naming the unknown pattern", err)
	}
	if err := c.cfg.In("default").Set(securityguidanceconfig.Enabled, false); err != nil {
		t.Fatal(err)
	}
	switched, err := c.client().Rule(ctx, &securityguidancev1.RuleRequest{Name: "eval_injection", On: true})
	if err != nil {
		t.Fatal(err)
	}
	if got := switched.GetRule(); !got.GetOn() || got.GetActive() || !strings.Contains(switched.GetSaid(), "Security guidance itself is off") {
		t.Fatalf("Rule(eval_injection, on) with guidance off = %+v, %q, want it on, not active, and said why", got, switched.GetSaid())
	}
}

// TestScanReadsFilesOnTheServersComputerAndSaysWhatMatched verifies Scan with a relative path, both alongside a folder to resolve it
// against and without one, with a folder, a missing file and inline text, and checks the sentence and the pattern facts in each answer.
func TestScanReadsFilesOnTheServersComputerAndSaysWhatMatched(t *testing.T) {
	c := compose(t)
	ctx := t.Context()
	dir := t.TempDir()
	file := filepath.Join(dir, "app.js")
	if err := os.WriteFile(file, []byte("child_process.exec(command)\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	scanned, err := c.client().Scan(ctx, &securityguidancev1.ScanRequest{Path: "app.js", Cwd: dir})
	if err != nil {
		t.Fatal(err)
	}
	if len(scanned.GetFindings()) != 1 || scanned.GetFindings()[0].GetName() != "child_process_exec" ||
		scanned.GetFindings()[0].GetTitle() != "Node exec" || scanned.GetFindings()[0].GetAbout() == "" || scanned.GetPath() != file ||
		scanned.GetSaid() != "1 dangerous code pattern matched "+file+": Node exec." || scanned.GetGuidance() == "" {
		t.Fatalf("Scan(app.js in %s) = %+v, want child_process_exec with its title, the full path and a sentence", dir, scanned)
	}
	for _, refused := range []struct {
		name    string
		request *securityguidancev1.ScanRequest
		code    connect.Code
		said    string
	}{
		{"a relative path with no folder", &securityguidancev1.ScanRequest{Path: "app.js"}, connect.CodeInvalidArgument, "relative path"},
		{"a folder", &securityguidancev1.ScanRequest{Path: dir}, connect.CodeInvalidArgument, "is a folder"},
		{"a missing file", &securityguidancev1.ScanRequest{Path: filepath.Join(dir, "gone.js")}, connect.CodeFailedPrecondition,
			"does not exist"},
		{"nothing at all", &securityguidancev1.ScanRequest{}, connect.CodeInvalidArgument, "Give a file path"},
	} {
		if _, err := c.client().Scan(ctx, refused.request); connect.CodeOf(err) != refused.code || !strings.Contains(err.Error(), refused.said) {
			t.Errorf("Scan(%s) = %v, want %v saying %q", refused.name, err, refused.code, refused.said)
		}
	}
	clean, err := c.client().Scan(ctx, &securityguidancev1.ScanRequest{Path: "notes.py", Text: "total = 1 + 2\n"})
	if err != nil {
		t.Fatal(err)
	}
	if len(clean.GetFindings()) != 0 || clean.GetGuidance() != "" || clean.GetSaid() != "No dangerous code patterns matched notes.py." {
		t.Fatalf("Scan(inline text) = %+v, want zero findings with a sentence about it", clean)
	}
}

// TestMatchCountsBelongToTheirProfile verifies that a match counted in one profile shows only in that profile's status, that a rename
// carries the counts along and that deleting the profile forgets them.
func TestMatchCountsBelongToTheirProfile(t *testing.T) {
	c := compose(t)
	ctx := t.Context()
	c.guidance.Count("default", []guidance.Finding{{Name: "eval_injection"}}, guidance.Warned)
	c.guidance.Count("other", []guidance.Finding{{Name: "eval_injection"}, {Name: "eval_injection"}}, guidance.Refused)
	here, err := c.client().Status(ctx, &securityguidancev1.StatusRequest{})
	if err != nil {
		t.Fatal(err)
	}
	there, err := c.client().Status(ctx, &securityguidancev1.StatusRequest{Profile: "other"})
	if err != nil {
		t.Fatal(err)
	}
	if mine, theirs := ruleOf(t, here, "eval_injection"), ruleOf(t, there, "eval_injection"); mine.GetWarned() != 1 || mine.GetRefused() != 0 ||
		theirs.GetWarned() != 0 || theirs.GetRefused() != 2 {
		t.Fatalf("eval_injection in default = %+v and in other = %+v, want each profile's own counts", mine, theirs)
	}
	c.guidance.Move("other", "renamed")
	if moved := c.guidance.Counts("renamed")[[2]string{"eval_injection", guidance.Refused}]; moved != 2 || len(c.guidance.Counts("other")) != 0 {
		t.Fatalf("after a rename the counts are renamed %d, other %v, want them carried over", moved, c.guidance.Counts("other"))
	}
	c.guidance.Drop("renamed")
	if left := c.guidance.Counts("renamed"); len(left) != 0 {
		t.Fatalf("after deleting the profile its counts are %v, want them gone", left)
	}
}

// TestACommandActsOnTheProfileItNames verifies that a /security-guidance line that starts with @profile changes that profile and
// leaves the caller's own alone, and that an unknown verb answers with the usage.
func TestACommandActsOnTheProfileItNames(t *testing.T) {
	c := compose(t)
	ctx := t.Context()
	said, err := c.client().Command(ctx, &securityguidancev1.CommandRequest{Line: "@other off"})
	if err != nil {
		t.Fatal(err)
	}
	if said.GetSaid() != "Security guidance is off for this profile." || guidance.On(c.cfg.In("other")) || !guidance.On(c.cfg.In("default")) {
		t.Fatalf("Command(@other off) = %q, other on %v, default on %v, want other off alone", said.GetSaid(),
			guidance.On(c.cfg.In("other")), guidance.On(c.cfg.In("default")))
	}
	unknown, err := c.client().Command(ctx, &securityguidancev1.CommandRequest{Line: "frobnicate"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(unknown.GetSaid(), "Unknown /security-guidance command frobnicate.") || !strings.Contains(unknown.GetSaid(), Usage) {
		t.Fatalf("Command(frobnicate) = %q, want the unknown command named with the usage", unknown.GetSaid())
	}
}
