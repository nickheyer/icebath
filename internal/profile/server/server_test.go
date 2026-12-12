package server

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/server"
	profilev1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/profile/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/profile/v1/profilev1connect"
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
