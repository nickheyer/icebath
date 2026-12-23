package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"connectrpc.com/connect/v2/connectinprocess"

	"github.com/lotekrelay/icebath/v2/internal/approvals"
	approvalsconfig "github.com/lotekrelay/icebath/v2/internal/approvals/config"
	"github.com/lotekrelay/icebath/v2/internal/auxiliary"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	sqliteconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	sqlitesessions "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/sessions"
	localconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/terminals/local/config"
	localterminal "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/terminals/local/terminal"
	verifyconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/verify/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/verify/recipes"
	verifytools "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/verify/tools"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
	verifyv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/verify/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/verify/v1/verifyv1connect"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

type verifyHarness struct {
	cfg    *config.Config
	ap     *approvals.Approvals
	stores *sessions.Sessions
	srv    *server.Server
}

func newVerifyHarness(t *testing.T) *verifyHarness {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("verify recipe command tests require POSIX sh")
	}
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv("ICEBATH_YOLO_MODE", "")
	t.Setenv("SUDO_PASSWORD", "")

	cfg := config.New(filepath.Join(dir, "icebath"))
	points := hooks.New(cfg)
	stores := sessions.New(cfg, points)
	sqliteconfig.Register(cfg)
	sqlitesessions.Register(&stores.Registry, cfg)
	host := terminal.New(cfg, points)
	localconfig.Register(cfg)
	localterminal.Register(&host.Registry, nil, nil)
	ap := approvals.New(cfg, &auxiliary.Auxiliary{}, points)
	ap.Serve()
	runs := runner.New(cfg, nil, &stores.Registry, host)
	toolReg := &tools.Registry{}
	toolsconfig.Register(cfg, nil, nil, nil)
	verifyconfig.Register(cfg)
	ledger := verifytools.Register(toolReg, host, &stores.Registry, &runs.Registry)
	srv := server.New(cfg)
	Register(&srv.Registry, cfg, toolReg, ap, ledger, host, &stores.Registry)

	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = ledger.Close()
		_ = host.Close()
		cfg.Close()
	})
	return &verifyHarness{cfg: cfg, ap: ap, stores: stores, srv: srv}
}

func (h *verifyHarness) client(yolo bool) verifyv1connect.VerifyServiceClient {
	var interceptors []connect.ClientInterceptor
	if yolo {
		interceptors = append(interceptors, func(next connect.ClientFunc) connect.ClientFunc {
			return func(ctx context.Context, spec connect.Spec) (connect.ClientStream, error) {
				if info, ok := connect.CallInfoForClientContext(ctx); ok {
					info.RequestHeader().Set(server.YoloHeader, "1")
				}
				return next(ctx, spec)
			}
		})
	}
	return verifyv1connect.NewVerifyServiceClient(connect.NewClient(connectinprocess.New(h.srv.Services()), interceptors...))
}

func (h *verifyHarness) session(t *testing.T, id string) string {
	t.Helper()
	store, err := h.stores.Of(h.cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Create(t.Context(), &sessionsv1.Session{Id: id, Profile: "default", Source: "cli"}); err != nil {
		t.Fatal(err)
	}
	h.ap.Watch(id, func() {})
	t.Cleanup(func() { h.ap.Unwatch(id, "test done") })
	return id
}

func (h *verifyHarness) grantForSession(t *testing.T, sessionID, command, cwd string) {
	t.Helper()
	verdict := h.ap.Command(t.Context(), approvals.Context{
		Session: sessionID,
		Config:  h.cfg,
		Source:  "client",
		Viewer:  true,
		Answer:  func(string, string) string { return approvals.Session },
	}, command, cwd, false)
	if verdict.Refusal != nil {
		t.Fatalf("grantForSession(%q) refused: %s", command, verdict.Refusal.Message)
	}
}

func writeManifest(t *testing.T, recipe map[string]any) string {
	t.Helper()
	root := t.TempDir()
	path := recipes.ManifestPath(root)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(recipe)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return root
}

func runRPC(t *testing.T, client verifyv1connect.VerifyServiceClient, req *verifyv1.RunRequest) (*verifyv1.Report, error) {
	t.Helper()
	stream, err := client.Run(t.Context(), req)
	if err != nil {
		return nil, err
	}
	defer stream.Close()
	var report *verifyv1.Report
	for {
		event, err := stream.Receive()
		if errors.Is(err, io.EOF) {
			return report, nil
		}
		if err != nil {
			return report, err
		}
		if r, ok := event.GetKind().(*verifyv1.RunEvent_Report); ok {
			report = r.Report
		}
	}
}

func TestRunAllowsSessionGrantedCommand(t *testing.T) {
	h := newVerifyHarness(t)
	sid := h.session(t, "sess-grant")
	cmd := "rm -rf ./scratch"
	root := writeManifest(t, map[string]any{
		"name": "proj",
		"kind": "custom",
		"test": []string{cmd},
	})
	h.grantForSession(t, sid, cmd, root)

	report, err := runRPC(t, h.client(false), &verifyv1.RunRequest{
		Folder:    root,
		SessionId: sid,
		SkipStart: true,
	})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if report == nil || !report.GetOk() {
		t.Fatalf("Run() report = %+v, want OK", report)
	}
	if len(report.GetNotes()) != 1 {
		t.Fatalf("report.Notes = %v, want 1 note", report.GetNotes())
	}
}

func TestRunRefusesScanIncompleteCommandUnderYoloAndOffMode(t *testing.T) {
	h := newVerifyHarness(t)
	longCmd := "echo " + strings.Repeat("a", 130000)
	root := writeManifest(t, map[string]any{
		"name": "proj",
		"kind": "custom",
		"test": []string{longCmd},
	})

	t.Run("yolo header with no session refuses scan-incomplete command", func(t *testing.T) {
		report, err := runRPC(t, h.client(true), &verifyv1.RunRequest{
			Folder:    root,
			SkipStart: true,
		})
		if err == nil {
			t.Fatalf("Run() succeeded (report=%+v), want scan-incomplete refusal", report)
		}
		if report != nil {
			t.Fatalf("expected nil report on refusal, got %+v", report)
		}
	})

	t.Run("session with mode off refuses scan-incomplete command", func(t *testing.T) {
		sid := h.session(t, "sess-off")
		if _, err := h.ap.SetSessionMode(h.cfg, sid, approvalsconfig.Off); err != nil {
			t.Fatal(err)
		}
		report, err := runRPC(t, h.client(false), &verifyv1.RunRequest{
			Folder:    root,
			SessionId: sid,
			SkipStart: true,
		})
		if err == nil {
			t.Fatalf("Run() succeeded (report=%+v), want scan-incomplete refusal", report)
		}
		if report != nil {
			t.Fatalf("expected nil report on refusal, got %+v", report)
		}
	})
}

// TestRunRefusesAServiceStopScript verifies that a recipe whose script stops the service of an icebath server is refused before any
// phase runs.
func TestRunRefusesAServiceStopScript(t *testing.T) {
	h := newVerifyHarness(t)
	root := writeManifest(t, map[string]any{
		"name": "proj",
		"kind": "custom",
		"test": []string{"./stop.sh"},
	})
	if err := os.WriteFile(filepath.Join(root, "stop.sh"), []byte("#!/bin/sh\nsystemctl --user stop icebath\n"), 0o700); err != nil {
		t.Fatal(err)
	}

	report, err := runRPC(t, h.client(true), &verifyv1.RunRequest{
		Folder:    root,
		SkipStart: true,
	})
	if err == nil {
		t.Fatalf("Run() succeeded (report=%+v), want lifecycle refusal", report)
	}
	if !strings.Contains(err.Error(), "service of an icebath server") {
		t.Fatalf("Run() error = %q, want lifecycle guard message", err.Error())
	}
	if report != nil {
		t.Fatalf("expected no phase report when lifecycle guard refused, got %+v", report)
	}
}

func TestRunReportsNotesInRunOrderAndOmitsUnrunPhases(t *testing.T) {
	h := newVerifyHarness(t)
	sid := h.session(t, "sess-notes")
	first := "rm -rf ./first"
	second := "touch ./second && chmod 777 ./second && exit 1"
	third := "false && TRUNCATE TABLE unused"
	root := writeManifest(t, map[string]any{
		"name":      "proj",
		"kind":      "custom",
		"bootstrap": []string{first},
		"build":     []string{second},
		"test":      []string{third},
	})
	h.grantForSession(t, sid, first, root)
	h.grantForSession(t, sid, second, root)
	h.grantForSession(t, sid, third, root)

	report, err := runRPC(t, h.client(false), &verifyv1.RunRequest{
		Folder:    root,
		SessionId: sid,
		SkipStart: true,
	})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if report == nil || report.GetOk() {
		t.Fatalf("report = %+v, want failed build report", report)
	}
	notes := report.GetNotes()
	if len(notes) != 2 {
		t.Fatalf("notes = %v (len %d), want 2 notes for bootstrap and build only", notes, len(notes))
	}
	if !strings.Contains(notes[0], "recursive delete") || !strings.Contains(notes[1], "world/other-writable") {
		t.Fatalf("notes out of order or unexpected: %v", notes)
	}
	for _, note := range notes {
		if strings.Contains(note, "SQL TRUNCATE") {
			t.Fatalf("notes unexpectedly included unrun test phase: %v", notes)
		}
	}
}

func TestRunYoloNoSessionAllowsFlaggedAndRefusesHardline(t *testing.T) {
	h := newVerifyHarness(t)

	t.Run("flagged readable command runs", func(t *testing.T) {
		root := writeManifest(t, map[string]any{
			"name": "proj",
			"kind": "custom",
			"test": []string{"rm -rf ./scratch"},
		})
		report, err := runRPC(t, h.client(true), &verifyv1.RunRequest{
			Folder:    root,
			SkipStart: true,
		})
		if err != nil {
			t.Fatalf("Run() error = %v", err)
		}
		if report == nil || !report.GetOk() {
			t.Fatalf("report = %+v, want OK", report)
		}
	})

	t.Run("hardline command is still refused", func(t *testing.T) {
		root := writeManifest(t, map[string]any{
			"name": "proj",
			"kind": "custom",
			"test": []string{"rm -rf /"},
		})
		report, err := runRPC(t, h.client(true), &verifyv1.RunRequest{
			Folder:    root,
			SkipStart: true,
		})
		if err == nil {
			t.Fatalf("Run() succeeded (report=%+v), want hardline refusal", report)
		}
		if report != nil {
			t.Fatalf("expected nil report on hardline refusal, got %+v", report)
		}
	})
}

// TestRunRefusesRemoteCallerWithoutGrant verifies that a remote HTTP client with a non-empty peer address and no grant receives PermissionDenied.
func TestRunRefusesRemoteCallerWithoutGrant(t *testing.T) {
	h := newVerifyHarness(t)
	mux := http.NewServeMux()
	connecthttp.Mount(mux, h.srv.Services())
	web := httptest.NewServer(mux)
	defer web.Close()

	remote := verifyv1connect.NewVerifyServiceClient(connect.NewClient(connecthttp.NewTransport(web.Client(), web.URL)))
	_, err := runRPC(t, remote, &verifyv1.RunRequest{Folder: t.TempDir(), SkipStart: true})
	if err == nil || connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("remote Run() err = %v, want PermissionDenied", err)
	}
}
