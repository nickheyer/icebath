package server

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/client"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/security"
	securityconfig "github.com/lotekrelay/icebath/v2/internal/security/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	serverconfig "github.com/lotekrelay/icebath/v2/internal/server/config"
	"github.com/lotekrelay/icebath/v2/internal/server/servertest"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	securityv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/security/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/security/v1/securityv1connect"
)

// risky returns the settings of a fresh folder and its security audit with one check whose finding has a repair, which counts how often
// it ran. The profile is audited once, so its findings can be named.
func risky(t *testing.T) (*config.Config, *security.Security, *atomic.Int32) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv(serverconfig.TokenVariable, "")
	cfg := config.New(dir)
	audit := security.New(cfg)
	repaired := new(atomic.Int32)
	audit.Register(security.Checks{{Name: "test.own", Title: "Profile settings", Run: func(context.Context, *config.Config) (
		[]security.Finding, error) {
		return []security.Finding{{Severity: security.High, Title: "A risky setting", Fix: "Turn it off with /settings test.risky.",
			Setting: "test.risky", Repairs: "Turns it off.", Repair: func(context.Context) (string, error) {
				repaired.Add(1)
				return "Turned it off.", nil
			}}}, nil
	}}})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	// The audit after a repair runs every check the profile does not skip, and the advisories check asks OSV over the network.
	if err := cfg.Set(securityconfig.Skip, []string{security.Advisories}); err != nil {
		t.Fatal(err)
	}
	if _, err := audit.Audit(context.Background(), cfg, security.Audit{Offline: true}); err != nil {
		t.Fatal(err)
	}
	return cfg, audit, repaired
}

// TestRepairsAndDismissalsAreKeptToTheUser verifies that SecurityService holds Repair and Dismiss to CanLower, and that the verb layer
// /security, the HTTP API and /doctor fix go through refuses a chat sender, a sender who may not lower a protection and a connection
// whose ticket does not carry the capability, each with a whole sentence, before any repair runs or any finding is dismissed.
func TestRepairsAndDismissalsAreKeptToTheUser(t *testing.T) {
	want := map[string]string{
		securityv1connect.SecurityServiceRepairProcedure:  server.CanLower,
		securityv1connect.SecurityServiceDismissProcedure: server.CanLower,
	}
	if got := (&service{}).Guards(); !maps.Equal(got, want) {
		t.Fatalf("Guards() = %v, want %v", got, want)
	}
	cfg, audit, repaired := risky(t)
	report, _ := audit.Last(cfg)
	finding := security.Finding{Title: "A risky setting", Repair: func(context.Context) (string, error) {
		repaired.Add(1)
		return "Turned it off.", nil
	}}
	const unproven = "icebath cannot verify that you started this client."
	refused := func(name string, ctx context.Context, want string) {
		t.Helper()
		if _, _, err := Repair(ctx, audit, cfg, nil, "/security fix"); err == nil || !strings.Contains(err.Error(), want) ||
			!strings.HasSuffix(err.Error(), ".") {
			t.Errorf("a repair from %s = %v, want a sentence containing %q", name, err, want)
		}
		if _, err := Dismiss(ctx, audit, cfg, []string{"test.own"}, false, "/security dismiss"); err == nil ||
			!strings.Contains(err.Error(), want) {
			t.Errorf("a dismissal from %s = %v, want it refused with %q", name, err, want)
		}
		if _, err := Guarded(finding)(ctx); err == nil || !strings.Contains(err.Error(), want) ||
			strings.HasPrefix(err.Error(), "permission_denied") {
			t.Errorf("/doctor fix from %s = %v, want the refusal as a sentence of its own", name, err)
		}
	}
	refused("a chat sender", tools.WithAuthor(context.Background(), tools.Author{ID: "chat-user", Name: "Chat user"}), "not from a chat app")
	refused("a guarded sender", tools.WithGuard(context.Background(), unproven), unproven)
	servertest.Ticketed(t, cfg)("default", server.PurposeNativeHTTP, server.ScopeProfile, func(ctx context.Context) {
		refused("a ticket without CanLower", ctx, "does not allow")
	})
	if n := repaired.Load(); n != 0 {
		t.Fatalf("the repair ran %d times for refused callers, want never", n)
	}
	if got := security.Dismissed(cfg); len(got) != 0 {
		t.Fatalf("dismissed after the refusals = %v, want nothing", got)
	}
	if len(report.Findings) != 1 || report.Findings[0].Setting != "test.risky" {
		t.Fatalf("the audit reported %+v, want the one finding with its setting", report.Findings)
	}
	// The user of an icebath client, in process, repairs and dismisses.
	if _, _, err := Repair(context.Background(), audit, cfg, nil, "/security fix"); err != nil || repaired.Load() != 1 {
		t.Fatalf("a repair from the user = %v after %d runs, want it run once", err, repaired.Load())
	}
	if _, err := Dismiss(context.Background(), audit, cfg, []string{"test.own"}, false, "/security dismiss"); err != nil {
		t.Fatalf("a dismissal from the user = %v, want it done", err)
	}
}

// agentAddress and agentPassword name the server a second run of this test binary calls. The server's own process started that run,
// so the server judges it a process the agent started (proc.Started), as it judges every command the agent runs. A connection from
// the server's own process never is one: that process is the user's own server.
const (
	agentAddress  = "ICEBATH_SECURITY_TEST_AGENT_ADDRESS"
	agentPassword = "ICEBATH_SECURITY_TEST_AGENT_PASSWORD"
)

// TestMain makes the calls of an agent's own process instead of running the tests when a test runs the test binary as one (agent).
func TestMain(m *testing.M) {
	if address := os.Getenv(agentAddress); address != "" {
		os.Exit(agentCalls(address, os.Getenv(agentPassword)))
	}
	os.Exit(m.Run())
}

// agentCalls calls Repair and Dismiss on the server at address with password, and prints each call's name and outcome on a line.
func agentCalls(address, password string) int {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	conn := client.Remote("http://icebath:"+password+"@"+address, client.NewIdentity("default"), func(string) string { return "" })
	service := securityv1connect.NewSecurityServiceClient(conn)
	_, repaired := service.Repair(ctx, &securityv1.RepairRequest{})
	_, dismissed := service.Dismiss(ctx, &securityv1.DismissRequest{Ids: []string{"test.own"}})
	fmt.Printf("Repair\t%s\nDismiss\t%s\n", outcome(repaired), outcome(dismissed))
	return 0
}

// outcome says how a call ended on one line: ok, or its error.
func outcome(err error) string {
	if err == nil {
		return "ok"
	}
	return strings.Join(strings.Fields(err.Error()), " ")
}

// agent runs this test binary again, as a process this test's server process started, to make agentCalls against the server at
// address, and returns what each call answered by its name.
func agent(t *testing.T, address, password string) map[string]string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^$")
	cmd.Env = append(os.Environ(), agentAddress+"="+address, agentPassword+"="+password)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("the agent's process failed: %v\n%s", err, stderr.String())
	}
	said := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		name, answer, _ := strings.Cut(line, "\t")
		said[name] = answer
	}
	return said
}

// TestAnAgentsOwnConnectionIsRefused verifies that a process started for the agent, connected with the server password, is refused
// SecurityService.Repair and Dismiss in a sentence and changes nothing.
func TestAnAgentsOwnConnectionIsRefused(t *testing.T) {
	cfg, audit, repaired := risky(t)
	srv := server.New(cfg)
	Register(srv, cfg, audit)
	const password = "agent-test-password"
	if err := cfg.Set(serverconfig.Token, password); err != nil {
		t.Fatal(err)
	}
	hosted, err := srv.Host(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(hosted.Close)
	said := agent(t, hosted.Address(), password)
	for _, call := range []string{"Repair", "Dismiss"} {
		if got := said[call]; !strings.HasPrefix(got, "permission_denied") || !strings.Contains(got, "Processes started by the agent") {
			t.Errorf("%s from an agent's own process = %q, want PermissionDenied naming the agent", call, got)
		}
	}
	if repaired.Load() != 0 || len(security.Dismissed(cfg)) != 0 {
		t.Fatalf("an agent's own process repaired %d times and dismissed %v, want nothing", repaired.Load(), security.Dismissed(cfg))
	}
}
