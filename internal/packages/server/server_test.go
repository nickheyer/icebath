package server

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/client"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	"github.com/lotekrelay/icebath/v2/internal/server"
	serverconfig "github.com/lotekrelay/icebath/v2/internal/server/config"
	"github.com/lotekrelay/icebath/v2/internal/server/servertest"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	packagesv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/packages/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/packages/v1/packagesv1connect"
)

// TestTheProgramsAreKeptToTheUser verifies that PackageService holds every call that installs or changes programs to CanLower, that
// the hold /programs and the doctor's repairs use refuses a chat sender, a sender who may not lower a protection and a ticket without
// the capability in a sentence, and that a connection held to one profile is refused what changes every profile's programs.
func TestTheProgramsAreKeptToTheUser(t *testing.T) {
	want := map[string]string{
		packagesv1connect.PackageServiceInstallProcedure:     server.CanLower,
		packagesv1connect.PackageServiceRemoveProcedure:      server.CanLower,
		packagesv1connect.PackageServiceCheckProcedure:       server.CanLower,
		packagesv1connect.PackageServiceUpdateProcedure:      server.CanLower,
		packagesv1connect.PackageServicePinProcedure:         server.CanLower,
		packagesv1connect.PackageServiceCleanProcedure:       server.CanLower,
		packagesv1connect.PackageServiceEnvironmentProcedure: server.CanLower,
	}
	if got := (&service{}).Guards(); !maps.Equal(got, want) {
		t.Fatalf("Guards() = %v, want %v", got, want)
	}
	ran := 0
	repair := Held(func(context.Context) (string, error) {
		ran++
		return "Installed node.", nil
	}, "Installing node")
	const unproven = "icebath cannot verify that you started this client."
	refused := func(name string, ctx context.Context, want string) {
		t.Helper()
		if err := Holds(ctx, "/programs install"); err == nil || !strings.Contains(err.Error(), want) || !strings.HasSuffix(err.Error(), ".") {
			t.Errorf("/programs install from %s = %v, want a sentence containing %q", name, err, want)
		}
		if _, err := repair(ctx); err == nil || !strings.Contains(err.Error(), want) || strings.HasPrefix(err.Error(), "permission_denied") {
			t.Errorf("a doctor repair from %s = %v, want the refusal as a sentence of its own", name, err)
		}
	}
	refused("a chat sender", tools.WithAuthor(context.Background(), tools.Author{ID: "chat-user", Name: "Chat user"}), "not from a chat app")
	refused("a guarded sender", tools.WithGuard(context.Background(), unproven), unproven)
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	servertest.Ticketed(t, config.New(dir))("default", server.PurposeNativeHTTP, server.ScopeProfile, func(ctx context.Context) {
		refused("a ticket without CanLower", ctx, "does not allow")
		if err := Wide(ctx); err == nil || !strings.Contains(err.Error(), "a connection held to one profile cannot do it") {
			t.Errorf("Wide for a connection held to one profile = %v, want it refused", err)
		}
	})
	if ran != 0 {
		t.Fatalf("the doctor repair ran %d times for refused callers, want never", ran)
	}
	if err := Holds(context.Background(), "/programs install"); err != nil {
		t.Fatalf("/programs install from the user = %v, want it allowed", err)
	}
	if err := Wide(context.Background()); err != nil {
		t.Fatalf("Wide for the user = %v, want it allowed", err)
	}
}

// agentAddress and agentPassword name the server a second run of this test binary calls. The server's own process started that run,
// so the server judges it a process the agent started (proc.Started), as it judges every command the agent runs. A connection from
// the server's own process never is one: that process is the user's own server.
const (
	agentAddress  = "ICEBATH_PACKAGES_TEST_AGENT_ADDRESS"
	agentPassword = "ICEBATH_PACKAGES_TEST_AGENT_PASSWORD"
)

// TestMain makes the calls of an agent's own process instead of running the tests when a test runs the test binary as one (agent).
func TestMain(m *testing.M) {
	if address := os.Getenv(agentAddress); address != "" {
		os.Exit(agentCalls(address, os.Getenv(agentPassword)))
	}
	os.Exit(m.Run())
}

// answered returns how a streaming call ended at its first event: the error that refused it, or nil when an event came.
func answered[S interface {
	Receive() (*packagesv1.Event, error)
	Close() error
}](stream S, err error) error {
	if err != nil {
		return err
	}
	defer stream.Close()
	_, err = stream.Receive()
	return err
}

// agentCalls makes every call PackageService holds to CanLower on the server at address with password, and prints each call's name and
// outcome on a line.
func agentCalls(address, password string) int {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	conn := client.Remote("http://icebath:"+password+"@"+address, client.NewIdentity("default"), func(string) string { return "" })
	service := packagesv1connect.NewPackageServiceClient(conn)
	node := []string{packages.Node}
	said := func(name string, err error) {
		answer := "ok"
		if err != nil {
			answer = strings.Join(strings.Fields(err.Error()), " ")
		}
		fmt.Printf("%s\t%s\n", name, answer)
	}
	install, err := service.Install(ctx, &packagesv1.InstallRequest{Names: node})
	said("Install", answered(install, err))
	remove, err := service.Remove(ctx, &packagesv1.RemoveRequest{Names: node})
	said("Remove", answered(remove, err))
	check, err := service.Check(ctx, &packagesv1.CheckRequest{Names: node})
	said("Check", answered(check, err))
	update, err := service.Update(ctx, &packagesv1.UpdateRequest{Names: node})
	said("Update", answered(update, err))
	pin, err := service.Pin(ctx, &packagesv1.PinRequest{Name: packages.Node, Version: "1.0.0"})
	said("Pin", answered(pin, err))
	clean, err := service.Clean(ctx, &packagesv1.CleanRequest{})
	said("Clean", answered(clean, err))
	environment, err := service.Environment(ctx, &packagesv1.EnvironmentRequest{Name: "tools", Requirements: []string{"requests==2.0"}})
	said("Environment", answered(environment, err))
	_, err = service.Verify(ctx, &packagesv1.VerifyRequest{Repair: true})
	said("Verify", err)
	return 0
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
// every call PackageService holds to CanLower, and Verify with repair, in a sentence before anything runs.
func TestAnAgentsOwnConnectionIsRefused(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(packages.RuntimeDirEnv, filepath.Join(dir, "runtime"))
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	// Nothing here may reach the network: a call that wrongly ran would fail at once instead of downloading.
	for _, name := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY"} {
		t.Setenv(name, "http://127.0.0.1:1")
	}
	t.Setenv("NO_PROXY", "127.0.0.1,localhost,::1")
	cfg := config.New(dir)
	p := packages.New(cfg)
	srv := server.New(cfg)
	Register(srv, cfg, p)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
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
	for _, call := range []string{"Install", "Remove", "Check", "Update", "Pin", "Clean", "Environment", "Verify"} {
		if got := said[call]; !strings.HasPrefix(got, "permission_denied") || !strings.Contains(got, "Processes started by the agent") {
			t.Errorf("%s from an agent's own process = %q, want PermissionDenied naming the agent", call, got)
		}
	}
	if runs := p.History(cfg); len(runs) != 0 {
		t.Fatalf("the refused calls left %d runs, want none", len(runs))
	}
}

// TestTheStreamTypesTheRun verifies that a client gets the run as typed events: progress with its stage and bytes, the outcome of each
// program with the end of its failure log, warnings, refusals, and a final event that names every failed step again.
func TestTheStreamTypesTheRun(t *testing.T) {
	var events []*packagesv1.Event
	r := &stream{send: func(event *packagesv1.Event) error {
		events = append(events, event)
		return nil
	}}
	log := filepath.Join(t.TempDir(), "node.log")
	if err := os.WriteFile(log, []byte("fetching node\nthe mirror refused the download\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	r.Line("Installing node...", packages.ToneStep)
	r.Progress(packages.Advance{Stage: packages.StageDownload, Program: "node", Done: 10, Total: 40, Text: "Downloading node: 25%"})
	r.Status("Waiting for another install to finish...")
	r.Stepped(packages.Step{Name: "node", Detail: "The download failed.", Log: log, At: time.Now()})
	r.Stepped(packages.Step{Name: "npm", OK: true, Detail: "10.2.0", At: time.Now()})
	r.Warned("An optional program could not be installed.")
	r.Refused("Downloads when needed are off.")
	if err := (&service{}).finish(r, false, nil); err != nil {
		t.Fatal(err)
	}
	if len(events) != 8 {
		t.Fatalf("sent %d events, want 8: %v", len(events), events)
	}
	if got := events[1].GetProgress(); got.GetStage() != packagesv1.Stage_STAGE_DOWNLOAD || got.GetProgram() != "node" ||
		got.GetDone() != 10 || got.GetTotal() != 40 {
		t.Errorf("download progress = %v", got)
	}
	if got := events[2].GetProgress(); got.GetStage() != packagesv1.Stage_STAGE_STEP || got.GetText() == "" {
		t.Errorf("status progress = %v, want a labelled step", got)
	}
	failed := events[3].GetStep()
	if failed.GetOk() || failed.GetLog() != log || !strings.HasSuffix(failed.GetLogTail(), "the mirror refused the download") {
		t.Errorf("failed step = %v, want its log and the end of it", failed)
	}
	if events[5].GetWarning() == "" || events[6].GetRefusal() == "" {
		t.Errorf("warning and refusal events = %v and %v", events[5], events[6])
	}
	done := events[7].GetDone()
	if done == nil || done.GetOk() || len(done.GetFailed()) != 1 || done.GetFailed()[0].GetName() != "node" {
		t.Errorf("final event = %v, want it failed with the node step", events[7])
	}
}

// TestActionsFollowTheProgramsState verifies what a person can do to a program in each state, the rules a screen once kept: a required
// program or one another needs is never removable, a Python set has no pin, a reset appears only when the pin moved off the build's, a
// kept file is checked and removed, and an unavailable program offers nothing.
func TestActionsFollowTheProgramsState(t *testing.T) {
	verbs := func(p packages.Program) []string {
		var out []string
		for _, action := range Actions(p) {
			out = append(out, action.Verb)
		}
		return out
	}
	for _, c := range []struct {
		name    string
		program packages.Program
		want    []string
	}{
		{"an installed optional program", packages.Program{Name: "chromium", Title: "chromium", Standing: packages.Current, Optional: true,
			Used: true, Pinned: "1.0", Build: "1.0"}, []string{"check", "update", "pin", "remove", "env"}},
		{"a missing required program", packages.Program{Name: "node", Title: "node", Standing: packages.Absent, Pinned: "22.0",
			Build: "22.0"}, []string{"install", "update", "pin"}},
		{"a broken program another needs", packages.Program{Name: "node", Title: "node", Standing: packages.Broken, Optional: true,
			Used: true, NeededBy: []string{"npm"}, Pinned: "22.1", Build: "22.0"}, []string{"check", "update", "pin", "reset", "env"}},
		{"an updated Python set", packages.Program{Name: "documents", Title: "Office documents", Standing: packages.Current, Python: true,
			Used: true, Updated: true}, []string{"check", "update", "reset", "remove"}},
		{"a kept tokenizer", packages.Program{Name: "tokenizer:a", Title: "Tokenizer", Standing: packages.Current, Kept: true},
			[]string{"check", "remove"}},
		{"an unavailable program", packages.Program{Name: "cua-driver", Standing: packages.Unsupported}, nil},
	} {
		if got := verbs(c.program); !slices.Equal(got, c.want) {
			t.Errorf("Actions(%s) = %v, want %v", c.name, got, c.want)
		}
	}
	shared := removal(packages.Program{Title: "chromium", Standing: packages.Current, Default: true, Shared: true})
	if !strings.Contains(shared.About, "keep it for other profiles") || shared.Confirm == "" {
		t.Errorf("removing a shared default = %+v, want it kept for the other profiles", shared)
	}
	if note := Note(packages.Program{Name: "node", Standing: packages.Broken}); !strings.Contains(note, "/programs check node") {
		t.Errorf("Note(broken node) = %q, want the verb that repairs it", note)
	}
	if note := Note(packages.Program{Name: "node", Standing: packages.Absent}); !strings.Contains(note, "/programs pin node <version>") {
		t.Errorf("Note(unpinned node) = %q, want the verb that pins it", note)
	}
}
