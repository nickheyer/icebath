package server

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/client"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/server"
	profilev1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/profile/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/profile/v1/profilev1connect"
)

// probe runs the check the test set inside the context of a request a ticket authenticated.
type probe struct {
	mu  sync.Mutex
	run func(ctx context.Context)
}

func (*probe) Mount(*connect.Server) {}

func (p *probe) Routes(mux *http.ServeMux, keyed func(http.Handler) http.Handler) {
	for _, prefix := range []string{"", "/p/{profile}"} {
		mux.Handle("GET "+prefix+"/v1/probe", keyed(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			p.mu.Lock()
			run := p.run
			p.mu.Unlock()
			run(r.Context())
			w.WriteHeader(http.StatusNoContent)
		})))
	}
}

// Creating, importing and installing a profile need the create grant, and a ticket bound to one profile reaches no other through an
// import, plan or install, including one that names no profile and so lands on the name the archive or the manifest carries.
func TestATicketForOneProfileImportsPlansAndInstallsNoOther(t *testing.T) {
	guards := (&service{}).Guards()
	for _, procedure := range []string{profilev1connect.ProfileServiceCreateProcedure, profilev1connect.ProfileServiceImportProcedure,
		profilev1connect.ProfileServiceInstallProcedure} {
		if guards[procedure] != "profiles:create" {
			t.Errorf("Guards()[%s] = %q, want profiles:create", procedure, guards[procedure])
		}
	}

	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	profiles := profile.New(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{profile.Default, "helper", "spare"} {
		if err := os.MkdirAll(cfg.ProfileDir(name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	// An archive names its profile by the one folder at its top, which an export of a profile with nothing in it would not have.
	if err := os.WriteFile(filepath.Join(cfg.ProfileDir("spare"), "notes.md"), []byte("Spare notes.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	archive, _, err := profiles.Export("spare")
	if err != nil {
		t.Fatal(err)
	}
	source := t.TempDir()
	if err := os.WriteFile(filepath.Join(source, profile.ManifestFile), []byte("name: research\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	svc := &service{profiles: profiles}
	denied := func(what string, err error) {
		t.Helper()
		if connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Errorf("%s from a ticket for helper = %v, want permission denied", what, err)
		}
	}

	check := &probe{}
	srv := server.New(cfg)
	srv.Register(check)
	hosted, err := srv.Host(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(hosted.Close)
	ran := false
	check.mu.Lock()
	check.run = func(ctx context.Context) {
		ran = true
		if !server.Reaches(ctx, "helper") || server.Reaches(ctx, "spare") || server.Reaches(ctx, "research") {
			t.Errorf("the probe request is not bound to helper alone")
		}
		_, err := svc.Import(ctx, &profilev1.ImportRequest{Archive: archive})
		denied("Import of an archive of spare", err)
		_, err = svc.Plan(ctx, &profilev1.PlanRequest{Source: source})
		denied("Plan of a distribution named research", err)
		_, err = svc.Install(ctx, &profilev1.InstallRequest{Source: source})
		denied("Install of a distribution named research", err)
		_, err = svc.Plan(ctx, &profilev1.PlanRequest{Source: source, Name: "spare"})
		denied("Plan into spare", err)
	}
	check.mu.Unlock()
	var issued server.TicketAnswer
	if err := server.Query(t.Context(), cfg.Dir(), server.VerbTicket, server.TicketAsk{Profile: "helper", Instance: srv.Instance(),
		Purpose: server.PurposeNativeHTTP, Scope: server.ScopeProfile}, &issued); err != nil {
		t.Fatal(err)
	}
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+hosted.Address()+"/p/helper/v1/probe", nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set(server.TicketHeader, issued.Ticket)
	request.Header.Set(server.ProfileHeader, "helper")
	response, err := (&http.Client{Transport: &http.Transport{DisableKeepAlives: true}}).Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusNoContent || !ran {
		t.Fatalf("probe status = %d (ran=%t), want 204", response.StatusCode, ran)
	}
	if _, err := os.Stat(cfg.ProfileDir("research")); err == nil {
		t.Errorf("a refused install created %s", cfg.ProfileDir("research"))
	}
}

func TestAliasAndAliasesRPCs(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	makeService := func(sub string, names ...string) (*service, *config.Config) {
		t.Helper()
		dir := filepath.Join(t.TempDir(), sub)
		t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
		t.Setenv(config.ManagedSystemEnv, "")
		cfg := config.New(dir)
		t.Cleanup(func() { cfg.Close() })
		p := profile.New(cfg)
		if err := cfg.Load(); err != nil {
			t.Fatal(err)
		}
		for _, name := range append([]string{profile.Default}, names...) {
			if err := os.MkdirAll(cfg.ProfileDir(name), 0o700); err != nil {
				t.Fatal(err)
			}
		}
		return &service{profiles: p}, cfg
	}

	svcA, cfgA := makeService("data-a", "helper", "spare")
	svcB, _ := makeService("data-b", "foreign")
	ctx := t.Context()

	// Create an alias belonging to another data folder in the same command bin directory.
	if _, err := svcB.Alias(ctx, &profilev1.AliasRequest{Name: "foreign"}); err != nil {
		t.Fatalf("other data folder Alias(foreign): %v", err)
	}

	// Round-trip Alias and Aliases scoped to svcA's data folder.
	made, err := svcA.Alias(ctx, &profilev1.AliasRequest{Name: "helper"})
	if err != nil {
		t.Fatalf("Alias(helper): %v", err)
	}
	if made.GetAlias() != "helper" || made.GetPath() == "" {
		t.Fatalf("Alias(helper) = %+v", made)
	}
	listed, err := svcA.Aliases(ctx, &profilev1.AliasesRequest{})
	if err != nil {
		t.Fatalf("Aliases(): %v", err)
	}
	if len(listed.GetAliases()) != 1 || listed.GetAliases()[0].GetAlias() != "helper" || listed.GetAliases()[0].GetPath() != made.GetPath() {
		t.Fatalf("Aliases() = %+v, want only helper (foreign alias must not leak)", listed.GetAliases())
	}

	// Second alias via custom name shows both under helper.
	if _, err := svcA.Alias(ctx, &profilev1.AliasRequest{Name: "helper", Alias: "h2"}); err != nil {
		t.Fatalf("Alias(helper, h2): %v", err)
	}
	listed, err = svcA.Aliases(ctx, &profilev1.AliasesRequest{})
	if err != nil {
		t.Fatalf("Aliases() after second alias: %v", err)
	}
	if len(listed.GetAliases()) != 2 || listed.GetAliases()[0].GetAlias() != "h2" || listed.GetAliases()[1].GetAlias() != "helper" {
		t.Fatalf("Aliases() = %+v, want [h2, helper]", listed.GetAliases())
	}

	// Remove the second alias.
	removed, err := svcA.Alias(ctx, &profilev1.AliasRequest{Name: "helper", Alias: "h2", Remove: true})
	if err != nil || !removed.GetRemoved() || removed.GetAlias() != "h2" {
		t.Fatalf("Alias(remove h2) = (%+v, %v)", removed, err)
	}

	// Alias left by a deleted profile is listed as orphan and removable by its own name.
	if _, err := svcA.Alias(ctx, &profilev1.AliasRequest{Name: "spare"}); err != nil {
		t.Fatalf("Alias(spare): %v", err)
	}
	if err := os.RemoveAll(cfgA.ProfileDir("spare")); err != nil {
		t.Fatal(err)
	}
	listed, err = svcA.Aliases(ctx, &profilev1.AliasesRequest{})
	if err != nil {
		t.Fatal(err)
	}
	var spareAlias *profilev1.ShellAlias
	for _, a := range listed.GetAliases() {
		if a.GetAlias() == "spare" {
			spareAlias = a
		}
	}
	if spareAlias == nil || !spareAlias.GetOrphan() {
		t.Fatalf("expected orphaned alias spare in %+v", listed.GetAliases())
	}
	if gone, err := svcA.Alias(ctx, &profilev1.AliasRequest{Name: "spare", Remove: true}); err != nil || !gone.GetRemoved() {
		t.Fatalf("removing orphaned alias spare = (%+v, %v)", gone, err)
	}
}

// TestProfileServiceListAttendFallbackAndHelloGreeter verifies that List and the Hello part name the default and opening profiles, and
// that Attend names the profile to fall back to when the attended one is deleted.
func TestProfileServiceListAttendFallbackAndHelloGreeter(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	pr := profile.New(cfg)
	t.Cleanup(func() { _ = pr.Close() })
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{profile.Default, "work"} {
		if err := os.MkdirAll(cfg.ProfileDir(name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := cfg.Use(profile.Default); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()

	host := server.New(cfg)
	Register(host, pr, nil)
	conn := client.InProcess(host.Services, nil)
	pc := profilev1connect.NewProfileServiceClient(conn)

	// List reports default_profile and opening_profile before and after SetOpening.
	listed, err := pc.List(ctx, &profilev1.ListRequest{})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if listed.GetDefaultProfile() != profile.Default || listed.GetOpeningProfile() != profile.Default {
		t.Fatalf("List(initial) = (default=%q opening=%q), want (%q, %q)",
			listed.GetDefaultProfile(), listed.GetOpeningProfile(), profile.Default, profile.Default)
	}
	if _, err := pc.SetOpening(ctx, &profilev1.SetOpeningRequest{Name: "work"}); err != nil {
		t.Fatalf("SetOpening(work): %v", err)
	}
	listed, err = pc.List(ctx, &profilev1.ListRequest{})
	if err != nil {
		t.Fatalf("List after SetOpening: %v", err)
	}
	if listed.GetDefaultProfile() != profile.Default || listed.GetOpeningProfile() != "work" {
		t.Fatalf("List(sticky work) = (default=%q opening=%q), want (%q, work)",
			listed.GetDefaultProfile(), listed.GetOpeningProfile(), profile.Default)
	}

	// ServerService.Hello includes the profiles part with active, default, and opening profiles.
	said, err := host.SayHello(ctx, server.Declaration{}, server.Hello{Profile: "work"})
	if err != nil {
		t.Fatalf("SayHello: %v", err)
	}
	if len(said.Refused) != 0 {
		t.Fatalf("SayHello refused parts: %+v", said.Refused)
	}
	var greeted *profilev1.ListResponse
	for _, part := range said.Parts {
		if part.Part == "profiles" {
			var ok bool
			greeted, ok = part.Message.(*profilev1.ListResponse)
			if !ok {
				t.Fatalf("profiles hello part type = %T, want *profilev1.ListResponse", part.Message)
			}
		}
	}
	if greeted == nil {
		t.Fatal("SayHello did not include a profiles part")
	}
	if greeted.GetActive() != "work" || greeted.GetDefaultProfile() != profile.Default || greeted.GetOpeningProfile() != "work" {
		t.Fatalf("profiles hello part = (active=%q default=%q opening=%q), want (work, %q, work)",
			greeted.GetActive(), greeted.GetDefaultProfile(), greeted.GetOpeningProfile(), profile.Default)
	}

	// Attend streams fallback=default when the attended profile is deleted.
	attendCtx, cancelAttend := context.WithCancel(ctx)
	stream, err := pc.Attend(attendCtx, &profilev1.AttendRequest{Profile: "work"})
	if err != nil {
		cancelAttend()
		t.Fatalf("Attend(work): %v", err)
	}
	defer func() {
		cancelAttend()
		_ = stream.Close()
	}()
	type attendEvent struct {
		msg *profilev1.AttendResponse
		err error
	}
	received := make(chan attendEvent, 1)
	go func() {
		msg, err := stream.Receive()
		received <- attendEvent{msg: msg, err: err}
	}()
	deadline := time.Now().Add(5 * time.Second)
	for !pr.Using("work") {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for Attend to register work")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := pc.Delete(ctx, &profilev1.DeleteRequest{Name: "work", Others: true}); err != nil {
		t.Fatalf("Delete(work): %v", err)
	}
	select {
	case res := <-received:
		if res.err != nil {
			t.Fatalf("Attend Receive: %v", res.err)
		}
		if !res.msg.GetDeleted() || res.msg.GetFallback() != profile.Default {
			t.Fatalf("Attend delete event = (deleted=%v fallback=%q), want (true, %q)",
				res.msg.GetDeleted(), res.msg.GetFallback(), profile.Default)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Attend delete event")
	}
	cancelAttend()
	_ = stream.Close()

	// Deleting the sticky profile resets opening_profile back to default.
	listed, err = pc.List(ctx, &profilev1.ListRequest{})
	if err != nil {
		t.Fatalf("List after delete: %v", err)
	}
	if listed.GetDefaultProfile() != profile.Default || listed.GetOpeningProfile() != profile.Default {
		t.Fatalf("List(after delete) = (default=%q opening=%q), want (%q, %q)",
			listed.GetDefaultProfile(), listed.GetOpeningProfile(), profile.Default, profile.Default)
	}
}

// holding holds the folder of one profile, the way running work does, with a reason that names the profile.
type holding struct{ profile string }

func (holding) Delete(string) error { return nil }

func (h holding) Holds(name string) string {
	if name == h.profile {
		return "Room replies are still running for profile " + name + ". Stop the room's work, or wait for it to finish."
	}
	return ""
}

// TestBusyTellsATicketOnlyOfTheProfilesItReaches verifies that the work holding a profile folder counts for a caller only when its
// ticket reaches that profile: a ticket bound to one profile neither waits on work in another profile nor learns that profile's name
// from the reason, while a caller that reaches every profile is told of it.
func TestBusyTellsATicketOnlyOfTheProfilesItReaches(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	profiles := profile.New(cfg)
	t.Cleanup(func() { _ = profiles.Close() })
	profiles.Register(holding{profile: "secret"})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{profile.Default, "helper", "secret"} {
		if err := os.MkdirAll(cfg.ProfileDir(name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	svc := &service{profiles: profiles}
	if held := svc.Busy(t.Context()).Held; !strings.Contains(held, "secret") {
		t.Fatalf("Busy for a caller reaching every profile = %q, want the work holding secret", held)
	}

	check := &probe{}
	srv := server.New(cfg)
	srv.Register(check)
	hosted, err := srv.Host(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(hosted.Close)
	var held string
	ran := false
	check.mu.Lock()
	check.run = func(ctx context.Context) {
		ran = true
		held = svc.Busy(ctx).Held
	}
	check.mu.Unlock()
	var issued server.TicketAnswer
	if err := server.Query(t.Context(), cfg.Dir(), server.VerbTicket, server.TicketAsk{Profile: "helper", Instance: srv.Instance(),
		Purpose: server.PurposeNativeHTTP, Scope: server.ScopeProfile}, &issued); err != nil {
		t.Fatal(err)
	}
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+hosted.Address()+"/p/helper/v1/probe", nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set(server.TicketHeader, issued.Ticket)
	request.Header.Set(server.ProfileHeader, "helper")
	response, err := (&http.Client{Transport: &http.Transport{DisableKeepAlives: true}}).Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusNoContent || !ran {
		t.Fatalf("probe status = %d (ran=%t), want 204", response.StatusCode, ran)
	}
	if held != "" {
		t.Errorf("Busy for a ticket bound to helper = %q, want nothing: the work holds secret, which the ticket does not reach", held)
	}
}
