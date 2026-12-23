package server

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	doctorserver "github.com/lotekrelay/icebath/v2/internal/doctor/server"
	"github.com/lotekrelay/icebath/v2/internal/extensions"
	extensionsconfig "github.com/lotekrelay/icebath/v2/internal/extensions/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/extensionsdk/wire"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
	extensionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/v1/extensionsv1connect"
)

func newExtensionHarness(t *testing.T, extra ...extensions.Registrant) (*config.Config, *extensions.Extensions, *server.Server, *service, extensionsv1connect.ExtensionServiceClient) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	tm := terminal.New(cfg, hooks.New(cfg))
	host := extensions.New(cfg, &tools.Registry{}, &skills.Registry{}, tm, packages.New(cfg), &sessions.Registry{})
	for _, r := range extra {
		host.Register(r)
	}
	checks := doctor.New(cfg)
	srv := server.New(cfg)
	verbs := Register(srv, cfg, host, checks, doctorserver.Register(srv, cfg, checks))
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		host.Close()
		tm.Close()
		cfg.Close()
	})
	client := extensionsv1connect.NewExtensionServiceClient(connect.NewClient(connectinprocess.New(srv.Services())))
	return cfg, host, srv, verbs.service, client
}

func TestGuardsAndOffersAndCatalogFields(t *testing.T) {
	cfg, _, srv, svc, client := newExtensionHarness(t)

	// Check that Offers exposes all advertised extension capabilities.
	features := srv.Capabilities(t.Context()).Features
	for _, want := range []string{"widgets", "extension_signin_remote", "extension_events_ready"} {
		if !slices.Contains(features, want) {
			t.Errorf("Capabilities().Features = %v, missing %q", features, want)
		}
	}

	// Check that Guards covers every mutating and OAuth procedure with server.CanLower.
	guards := svc.Guards()
	wantGuarded := []string{
		extensionsv1connect.ExtensionServiceInstallProcedure,
		extensionsv1connect.ExtensionServiceUpdateProcedure,
		extensionsv1connect.ExtensionServiceUpdateAllProcedure,
		extensionsv1connect.ExtensionServiceTurnProcedure,
		extensionsv1connect.ExtensionServiceRemoveProcedure,
		extensionsv1connect.ExtensionServiceRestartProcedure,
		extensionsv1connect.ExtensionServiceInstallPackProcedure,
		extensionsv1connect.ExtensionServiceExportPackProcedure,
		extensionsv1connect.ExtensionServiceRemovePackProcedure,
		extensionsv1connect.ExtensionServiceAllowProjectProcedure,
		extensionsv1connect.ExtensionServiceTurnProjectProcedure,
		extensionsv1connect.ExtensionServiceForgetProjectProcedure,
		extensionsv1connect.ExtensionServiceSetProjectSettingProcedure,
		extensionsv1connect.ExtensionServicePauseIdleTaskProcedure,
		extensionsv1connect.ExtensionServiceSignInProcedure,
		extensionsv1connect.ExtensionServiceCompleteSignInProcedure,
		extensionsv1connect.ExtensionServiceCancelSignInProcedure,
		extensionsv1connect.ExtensionServiceRefreshSignInProcedure,
		extensionsv1connect.ExtensionServiceSignOutProcedure,
	}
	for _, proc := range wantGuarded {
		if got := guards[proc]; got != server.CanLower {
			t.Errorf("Guards()[%q] = %q, want %q", proc, got, server.CanLower)
		}
	}

	// Seeding a fresh cached catalog document verifies that Catalog populates Platforms, Onboarding, and Disclosure.
	catalogURL := cfg.GetString(extensionsconfig.CatalogURL)
	sum := sha256.Sum256([]byte(catalogURL))
	cachePath := filepath.Join(cfg.ProfileDir("default"), "cache", "extensions", "catalogs", hex.EncodeToString(sum[:8])+".json")
	if err := os.MkdirAll(filepath.Dir(cachePath), 0o755); err != nil {
		t.Fatal(err)
	}
	doc := map[string]any{
		"entries": []map[string]any{{
			"name":        "sample-cat",
			"title":       "Sample Catalog",
			"description": "Connects a sample tool. Disclosure: sends sample queries to example.com.",
			"category":    "tools",
			"tier":        "official",
			"version":     "1.0.0",
			"repo":        "https://example.com/sample-cat",
			"commit":      "0123456789abcdef0123456789abcdef01234567",
			"platforms":   []string{"linux", "darwin"},
			"onboarding":  true,
		}},
		"removed": []any{},
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cachePath, raw, 0o644); err != nil {
		t.Fatal(err)
	}

	resp, err := client.Catalog(t.Context(), &extensionsv1.CatalogRequest{Profile: "default", Fresh: false})
	if err != nil {
		t.Fatalf("Catalog error: %v", err)
	}
	if len(resp.GetEntries()) != 1 {
		t.Fatalf("Catalog entries = %d, want 1", len(resp.GetEntries()))
	}
	entry := resp.GetEntries()[0]
	if !slices.Equal(entry.GetPlatforms(), []string{"linux", "darwin"}) {
		t.Errorf("Entry.Platforms = %v, want [linux darwin]", entry.GetPlatforms())
	}
	if !entry.GetOnboarding() {
		t.Error("Entry.Onboarding = false, want true")
	}
	if entry.GetDisclosure() != "sends sample queries to example.com." {
		t.Errorf("Entry.Disclosure = %q, want %q", entry.GetDisclosure(), "sends sample queries to example.com.")
	}
}

type broadcastProcess struct {
	reader *io.PipeReader
	writer *io.PipeWriter
	cancel context.CancelFunc
	done   chan struct{}
}

func (p *broadcastProcess) Read(b []byte) (int, error)  { return p.reader.Read(b) }
func (p *broadcastProcess) Write(b []byte) (int, error) { return p.writer.Write(b) }
func (p *broadcastProcess) Done() <-chan struct{}       { return p.done }
func (p *broadcastProcess) Err() error                  { return nil }
func (p *broadcastProcess) Stop() error {
	p.cancel()
	p.writer.Close()
	p.reader.Close()
	<-p.done
	return nil
}

type broadcastRuntime struct {
	mu   sync.Mutex
	conn *wire.Conn
}

func (*broadcastRuntime) Name() string { return extensions.Program }

func (r *broadcastRuntime) Start(ctx context.Context, _ extensions.Spec) (extensions.Process, error) {
	hostIn, extOut := io.Pipe()
	extIn, hostOut := io.Pipe()
	runCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	done := make(chan struct{})
	conn := wire.NewConn(extIn, extOut, func(_ context.Context, frame *protocolv1.Frame) (proto.Message, error) {
		switch frame.GetBody().(type) {
		case *protocolv1.Frame_Load:
			return &protocolv1.Registrations{Protocol: wire.Version}, nil
		case *protocolv1.Frame_Unload:
			return nil, nil
		}
		return nil, wire.Unknown("Unsupported call.")
	})
	r.mu.Lock()
	r.conn = conn
	r.mu.Unlock()
	go func() {
		defer close(done)
		defer extOut.Close()
		defer extIn.Close()
		conn.Run(runCtx)
	}()
	return &broadcastProcess{reader: hostIn, writer: hostOut, cancel: cancel, done: done}, nil
}

func (r *broadcastRuntime) emit(t *testing.T, event string, payload map[string]any) int32 {
	t.Helper()
	r.mu.Lock()
	conn := r.conn
	r.mu.Unlock()
	st, err := structpb.NewStruct(payload)
	if err != nil {
		t.Fatal(err)
	}
	reqAny, err := anypb.New(&protocolv1.BroadcastEvent{Event: event, Payload: st})
	if err != nil {
		t.Fatal(err)
	}
	var count protocolv1.Count
	if err := conn.Call(t.Context(), &protocolv1.Frame{Body: &protocolv1.Frame_Ask{Ask: &protocolv1.Ask{Request: reqAny}}}, &count); err != nil {
		t.Fatalf("emit %q error: %v", event, err)
	}
	return count.GetCount()
}

func TestEventsReadySentinelSequenceFilteringAndOverflow(t *testing.T) {
	rt := &broadcastRuntime{}
	cfg, host, _, _, client := newExtensionHarness(t, extensions.Parts{Run: []extensions.Runtime{rt}})

	extDir := filepath.Join(extensions.Folder(cfg), "emitter")
	if err := os.MkdirAll(extDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(extDir, extensions.ManifestFile),
		[]byte("name: emitter\ntitle: Emitter\nruntime: program\nentry: [run.bin]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(extensionsconfig.Of("emitter", extensionsconfig.Enabled), true); err != nil {
		t.Fatal(err)
	}
	if _, ok := host.Guest(cfg, "emitter"); !ok {
		t.Fatal("failed to start emitter guest")
	}

	streamCtx, cancelStreams := context.WithCancel(t.Context())
	defer cancelStreams()

	allStream, err := client.Events(streamCtx, &extensionsv1.EventsRequest{Profile: "default"})
	if err != nil {
		t.Fatalf("Events(all) error: %v", err)
	}
	defer allStream.Close()

	filteredStream, err := client.Events(streamCtx, &extensionsv1.EventsRequest{Profile: "default", Names: []string{"emitter.ping"}})
	if err != nil {
		t.Fatalf("Events(filtered) error: %v", err)
	}
	defer filteredStream.Close()

	// Both streams must emit the sequence 0 ready sentinel immediately on open.
	readyAll, err := allStream.Receive()
	if err != nil {
		t.Fatalf("allStream ready error: %v", err)
	}
	if readyAll.GetSequence() != 0 || readyAll.GetName() != "" || readyAll.GetDropped() != 0 || readyAll.GetAt() == nil {
		t.Errorf("allStream ready sentinel = %+v, want sequence=0 empty name non-nil at", readyAll)
	}
	readyFiltered, err := filteredStream.Receive()
	if err != nil {
		t.Fatalf("filteredStream ready error: %v", err)
	}
	if readyFiltered.GetSequence() != 0 || readyFiltered.GetName() != "" {
		t.Errorf("filteredStream ready sentinel = %+v, want sequence=0 empty name", readyFiltered)
	}

	// Emit two events: the first matches the filter, and the second does not.
	rt.emit(t, "other", map[string]any{"n": 1})
	rt.emit(t, "ping", map[string]any{"n": 2})

	ev1, err := allStream.Receive()
	if err != nil {
		t.Fatalf("allStream ev1 error: %v", err)
	}
	ev2, err := allStream.Receive()
	if err != nil {
		t.Fatalf("allStream ev2 error: %v", err)
	}
	if ev1.GetName() != "emitter.other" || ev1.GetSequence() != 1 || ev1.GetDropped() != 0 {
		t.Errorf("ev1 = (%q, seq=%d, dropped=%d), want (emitter.other, 1, 0)", ev1.GetName(), ev1.GetSequence(), ev1.GetDropped())
	}
	if ev2.GetName() != "emitter.ping" || ev2.GetSequence() != 2 || ev2.GetDropped() != 0 {
		t.Errorf("ev2 = (%q, seq=%d, dropped=%d), want (emitter.ping, 2, 0)", ev2.GetName(), ev2.GetSequence(), ev2.GetDropped())
	}

	fev, err := filteredStream.Receive()
	if err != nil {
		t.Fatalf("filteredStream ev error: %v", err)
	}
	if fev.GetName() != "emitter.ping" || fev.GetSequence() != 1 || fev.GetDropped() != 0 {
		t.Errorf("filtered ev = (%q, seq=%d, dropped=%d), want (emitter.ping, 1, 0)", fev.GetName(), fev.GetSequence(), fev.GetDropped())
	}

	// Verify slow-consumer overflow tracking via Hear: fill the 64-item buffer, drop 6 events, then verify Dropped == 6.
	ch, stop := host.Hear("default", "emitter.")
	defer stop()
	for i := range 70 {
		rt.emit(t, fmt.Sprintf("burst-%d", i+1), map[string]any{"i": i + 1})
	}
	// Drain one slot so the next event is delivered with the accumulated dropped count.
	first := <-ch
	if first.Sequence != 1 || first.Dropped != 0 {
		t.Fatalf("first buffered event = (seq=%d, dropped=%d), want (1, 0)", first.Sequence, first.Dropped)
	}
	rt.emit(t, "burst-71", map[string]any{"i": 71})
	var last extensions.Broadcast
	for range 64 {
		last = <-ch
	}
	if last.Sequence != 71 || last.Dropped != 6 || last.Name != "emitter.burst-71" {
		t.Errorf("after overflow last event = (%q, seq=%d, dropped=%d), want (emitter.burst-71, 71, 6)",
			last.Name, last.Sequence, last.Dropped)
	}
}

func TestExtensionOAuthRemoteLocalAndCancelFlows(t *testing.T) {
	var mu sync.Mutex
	var expectedChallenge string
	var expectedRedirect string
	tokenCalls := 0

	oauthServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/token" {
			http.NotFound(w, r)
			return
		}
		if err := r.ParseForm(); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		tokenCalls++
		challenge := expectedChallenge
		redirect := expectedRedirect
		mu.Unlock()

		grantType := r.FormValue("grant_type")
		switch grantType {
		case "authorization_code":
			if r.FormValue("client_id") != "demo-client-id" {
				http.Error(w, `{"error":"invalid_client"}`, http.StatusBadRequest)
				return
			}
			if redirect != "" && r.FormValue("redirect_uri") != redirect {
				http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
				return
			}
			if challenge != "" {
				sum := sha256.Sum256([]byte(r.FormValue("code_verifier")))
				gotChallenge := base64.RawURLEncoding.EncodeToString(sum[:])
				if gotChallenge != challenge {
					http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
					return
				}
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"access_token":"access-%d","refresh_token":"refresh-1","expires_in":3600,"scope":"read"}`, tokenCalls)
		case "refresh_token":
			if r.FormValue("refresh_token") != "refresh-1" {
				http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"access_token":"access-refreshed","refresh_token":"refresh-2","expires_in":3600,"scope":"read"}`)
		default:
			http.Error(w, `{"error":"unsupported_grant_type"}`, http.StatusBadRequest)
		}
	}))
	t.Cleanup(oauthServer.Close)

	certPath := filepath.Join(t.TempDir(), "oauth-ca.pem")
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: oauthServer.Certificate().Raw})
	if err := os.WriteFile(certPath, certPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SSL_CERT_FILE", certPath)
	t.Setenv("OAUTH_DEMO_CLIENT_ID", "demo-client-id")

	cfg, _, _, _, client := newExtensionHarness(t)
	extDir := filepath.Join(extensions.Folder(cfg), "oauth-demo")
	if err := os.MkdirAll(extDir, 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := fmt.Sprintf(`name: oauth-demo
title: OAuth Demo
needs: [OAUTH_DEMO_CLIENT_ID]
oauth:
  - id: service
    authorize_url: %s/authorize
    token_url: %s/token
    scopes: [read]
    client_id_env: OAUTH_DEMO_CLIENT_ID
    hosts: [api.example.com]
`, oauthServer.URL, oauthServer.URL)
	if err := os.WriteFile(filepath.Join(extDir, extensions.ManifestFile), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}

	ctx := t.Context()

	// 1. SignIns initially reports signed_out with frontend-neutral Detail (no hardcoded slash command).
	initial, err := client.SignIns(ctx, &extensionsv1.SignInsRequest{Profile: "default", Extension: "oauth-demo"})
	if err != nil {
		t.Fatalf("SignIns error: %v", err)
	}
	if len(initial.GetSignIns()) != 1 {
		t.Fatalf("SignIns len = %d, want 1", len(initial.GetSignIns()))
	}
	if st := initial.GetSignIns()[0]; st.GetState() != extensions.SignedOut ||
		!strings.Contains(st.GetDetail(), "/extensions signin oauth-demo:service") || !strings.Contains(st.GetDetail(), "from your icebath client") {
		t.Errorf("initial SignIn = (%q, detail=%q), want signed_out with the command that signs in", st.GetState(), st.GetDetail())
	}

	// 2. The remote SignIn flow completes via CompleteSignIn with PKCE verification.
	remoteStream, err := client.SignIn(ctx, &extensionsv1.SignInRequest{
		Profile:   "default",
		Extension: "oauth-demo",
		Id:        "service",
		Remote:    true,
	})
	if err != nil {
		t.Fatalf("SignIn(remote) error: %v", err)
	}
	defer remoteStream.Close()

	step, err := remoteStream.Receive()
	if err != nil {
		t.Fatalf("SignIn(remote) open error: %v", err)
	}
	openStep := step.GetOpen()
	if openStep == nil || openStep.GetFlowId() == "" || openStep.GetRedirectUri() == "" || openStep.GetUrl() == "" {
		t.Fatalf("SignIn(remote) open = %+v, want non-empty url, flow_id, and redirect_uri", openStep)
	}
	authURL, err := url.Parse(openStep.GetUrl())
	if err != nil {
		t.Fatalf("parse authorize url: %v", err)
	}
	mu.Lock()
	expectedChallenge = authURL.Query().Get("code_challenge")
	expectedRedirect = openStep.GetRedirectUri()
	mu.Unlock()

	// Invalid pasted text returns InvalidArgument and leaves the flow active.
	if _, err := client.CompleteSignIn(ctx, &extensionsv1.CompleteSignInRequest{
		Profile: "default",
		FlowId:  openStep.GetFlowId(),
		Pasted:  "not-a-callback",
	}); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("CompleteSignIn(invalid) code = %v, want CodeInvalidArgument", connect.CodeOf(err))
	}

	// Unknown flow ID returns NotFound.
	if _, err := client.CompleteSignIn(ctx, &extensionsv1.CompleteSignInRequest{
		Profile: "default",
		FlowId:  "missing-flow",
		Pasted:  openStep.GetRedirectUri() + "?code=abc&state=xyz",
	}); connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("CompleteSignIn(unknown) code = %v, want CodeNotFound", connect.CodeOf(err))
	}

	// Valid pasted callback URL completes the sign-in flow and stores the grant.
	pasted := openStep.GetRedirectUri() + "?code=remote-code&state=" + url.QueryEscape(authURL.Query().Get("state"))
	if _, err := client.CompleteSignIn(ctx, &extensionsv1.CompleteSignInRequest{
		Profile: "default",
		FlowId:  openStep.GetFlowId(),
		Pasted:  pasted,
	}); err != nil {
		t.Fatalf("CompleteSignIn(valid) error: %v", err)
	}

	doneStep, err := remoteStream.Receive()
	if err != nil {
		t.Fatalf("SignIn(remote) done error: %v", err)
	}
	if done := doneStep.GetDone(); done == nil || done.GetState() != extensions.SignedIn {
		t.Fatalf("SignIn(remote) done = %+v, want state=signed_in", doneStep)
	}

	// After completion, the flow must be cleaned up from the registry.
	if _, err := client.CompleteSignIn(ctx, &extensionsv1.CompleteSignInRequest{
		Profile: "default",
		FlowId:  openStep.GetFlowId(),
		Pasted:  pasted,
	}); connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("CompleteSignIn(after done) code = %v, want CodeNotFound", connect.CodeOf(err))
	}

	// 3. RefreshSignIn and SignOut.
	refreshed, err := client.RefreshSignIn(ctx, &extensionsv1.SignInGrantRequest{
		Profile:   "default",
		Extension: "oauth-demo",
		Id:        "service",
	})
	if err != nil || refreshed.GetState() != extensions.SignedIn {
		t.Fatalf("RefreshSignIn = (%+v, %v), want signed_in", refreshed, err)
	}
	signedOut, err := client.SignOut(ctx, &extensionsv1.SignInGrantRequest{
		Profile:   "default",
		Extension: "oauth-demo",
		Id:        "service",
	})
	if err != nil || signedOut.GetState() != extensions.SignedOut ||
		!strings.Contains(signedOut.GetDetail(), "/extensions signin oauth-demo:service") || !strings.Contains(signedOut.GetDetail(), "from your icebath client") {
		t.Fatalf("SignOut = (%+v, %v), want signed_out with the command that signs in", signedOut, err)
	}

	// 4. CancelSignIn cancels an in-flight flow cleanly.
	cancelStream, err := client.SignIn(ctx, &extensionsv1.SignInRequest{
		Profile:   "default",
		Extension: "oauth-demo",
		Id:        "service",
		Remote:    true,
	})
	if err != nil {
		t.Fatalf("SignIn(cancel test) error: %v", err)
	}
	defer cancelStream.Close()
	cancelOpen, err := cancelStream.Receive()
	if err != nil {
		t.Fatalf("SignIn(cancel test) open error: %v", err)
	}
	flowToCancel := cancelOpen.GetOpen().GetFlowId()
	if _, err := client.CancelSignIn(ctx, &extensionsv1.CancelSignInRequest{Profile: "default"}); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("CancelSignIn(empty) code = %v, want CodeInvalidArgument", connect.CodeOf(err))
	}
	if _, err := client.CancelSignIn(ctx, &extensionsv1.CancelSignInRequest{Profile: "default", FlowId: flowToCancel}); err != nil {
		t.Fatalf("CancelSignIn error: %v", err)
	}
	if _, err := cancelStream.Receive(); connect.CodeOf(err) != connect.CodeCanceled {
		t.Errorf("cancelled SignIn stream code = %v (err=%v), want CodeCanceled", connect.CodeOf(err), err)
	}
	// Idempotent second cancel returns nil.
	if _, err := client.CancelSignIn(ctx, &extensionsv1.CancelSignInRequest{Profile: "default", FlowId: flowToCancel}); err != nil {
		t.Errorf("CancelSignIn(repeat) error = %v, want nil", err)
	}

	// 5. Local loopback SignIn completes via direct HTTP callback to RedirectUri.
	localStream, err := client.SignIn(ctx, &extensionsv1.SignInRequest{
		Profile:   "default",
		Extension: "oauth-demo",
		Id:        "service",
		Remote:    false,
	})
	if err != nil {
		t.Fatalf("SignIn(local) error: %v", err)
	}
	defer localStream.Close()
	localOpenStep, err := localStream.Receive()
	if err != nil {
		t.Fatalf("SignIn(local) open error: %v", err)
	}
	localOpen := localOpenStep.GetOpen()
	localAuthURL, err := url.Parse(localOpen.GetUrl())
	if err != nil {
		t.Fatalf("parse local authorize url: %v", err)
	}
	mu.Lock()
	expectedChallenge = localAuthURL.Query().Get("code_challenge")
	expectedRedirect = localOpen.GetRedirectUri()
	mu.Unlock()

	cbClient := &http.Client{Timeout: 5 * time.Second}
	cbResp, err := cbClient.Get(localOpen.GetRedirectUri() + "?code=local-code&state=" + url.QueryEscape(localAuthURL.Query().Get("state")))
	if err != nil {
		t.Fatalf("local loopback callback GET error: %v", err)
	}
	cbResp.Body.Close()
	localDone, err := localStream.Receive()
	if err != nil {
		t.Fatalf("SignIn(local) done error: %v", err)
	}
	if localDone.GetDone().GetState() != extensions.SignedIn {
		t.Errorf("SignIn(local) done state = %q, want signed_in", localDone.GetDone().GetState())
	}

	// 6. A pasted address with another sign-in's state, or none, is refused with InvalidArgument before its code is used: nothing is
	// exchanged or stored, the flow keeps waiting, and the address of this sign-in still completes it.
	if _, err := client.SignOut(ctx, &extensionsv1.SignInGrantRequest{Profile: "default", Extension: "oauth-demo", Id: "service"}); err != nil {
		t.Fatalf("SignOut before mismatch test: %v", err)
	}
	badStateStream, err := client.SignIn(ctx, &extensionsv1.SignInRequest{
		Profile:   "default",
		Extension: "oauth-demo",
		Id:        "service",
		Remote:    true,
	})
	if err != nil {
		t.Fatalf("SignIn(bad state) error: %v", err)
	}
	defer badStateStream.Close()
	badOpenStep, err := badStateStream.Receive()
	if err != nil {
		t.Fatalf("SignIn(bad state) open error: %v", err)
	}
	badOpen := badOpenStep.GetOpen()
	badAuthURL, err := url.Parse(badOpen.GetUrl())
	if err != nil {
		t.Fatalf("parse authorize url: %v", err)
	}
	mu.Lock()
	expectedChallenge = badAuthURL.Query().Get("code_challenge")
	expectedRedirect = badOpen.GetRedirectUri()
	callsBefore := tokenCalls
	mu.Unlock()
	const stray = "The pasted address carries the state of another sign-in, or none, so it was not used. Paste the address the " +
		"browser ended on for this sign-in."
	for _, query := range []string{"?code=spoofed&state=wrong-state", "?code=spoofed"} {
		_, err := client.CompleteSignIn(ctx, &extensionsv1.CompleteSignInRequest{
			Profile: "default",
			FlowId:  badOpen.GetFlowId(),
			Pasted:  badOpen.GetRedirectUri() + query,
		})
		refused, ok := errors.AsType[*connect.Error](err)
		if !ok || refused.Code() != connect.CodeInvalidArgument || refused.Message() != stray {
			t.Fatalf("CompleteSignIn(%s) error = %v, want InvalidArgument saying %q", query, err, stray)
		}
	}
	mu.Lock()
	exchanged := tokenCalls - callsBefore
	mu.Unlock()
	if exchanged != 0 {
		t.Fatalf("refused addresses caused %d token requests, want none", exchanged)
	}
	afterMismatch, err := client.SignIns(ctx, &extensionsv1.SignInsRequest{Profile: "default", Extension: "oauth-demo"})
	if err != nil {
		t.Fatalf("SignIns after mismatch error: %v", err)
	}
	if afterMismatch.GetSignIns()[0].GetState() != extensions.SignedOut {
		t.Errorf("state after state mismatch = %q, want signed_out", afterMismatch.GetSignIns()[0].GetState())
	}
	if _, err := client.CompleteSignIn(ctx, &extensionsv1.CompleteSignInRequest{
		Profile: "default",
		FlowId:  badOpen.GetFlowId(),
		Pasted:  badOpen.GetRedirectUri() + "?code=own-code&state=" + url.QueryEscape(badAuthURL.Query().Get("state")),
	}); err != nil {
		t.Fatalf("CompleteSignIn(own state) after the refused addresses error: %v", err)
	}
	ownDone, err := badStateStream.Receive()
	if err != nil {
		t.Fatalf("SignIn(bad state) done error: %v", err)
	}
	if done := ownDone.GetDone(); done == nil || done.GetState() != extensions.SignedIn {
		t.Fatalf("SignIn(bad state) done = %+v, want the flow completed by its own address with state=signed_in", ownDone)
	}
}

// TestCancelSignInDuringTheTokenExchangeEndsItCancelled verifies that a sign-in cancelled after the browser answered, while the code is
// being exchanged for a token, ends as cancelled and stores nothing, rather than reporting a failed token request.
func TestCancelSignInDuringTheTokenExchangeEndsItCancelled(t *testing.T) {
	exchanging, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	oauthServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/token" {
			http.NotFound(w, r)
			return
		}
		once.Do(func() { close(exchanging) })
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"access_token":"access-1","refresh_token":"refresh-1","expires_in":3600,"scope":"read"}`)
	}))
	t.Cleanup(oauthServer.Close)
	t.Cleanup(func() { close(release) })
	certPath := filepath.Join(t.TempDir(), "oauth-ca.pem")
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: oauthServer.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SSL_CERT_FILE", certPath)
	t.Setenv("OAUTH_DEMO_CLIENT_ID", "demo-client-id")

	cfg, _, _, _, client := newExtensionHarness(t)
	extDir := filepath.Join(extensions.Folder(cfg), "oauth-demo")
	if err := os.MkdirAll(extDir, 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := fmt.Sprintf("name: oauth-demo\ntitle: OAuth Demo\nneeds: [OAUTH_DEMO_CLIENT_ID]\noauth:\n  - id: service\n"+
		"    authorize_url: %s/authorize\n    token_url: %s/token\n    scopes: [read]\n    client_id_env: OAUTH_DEMO_CLIENT_ID\n"+
		"    hosts: [api.example.com]\n", oauthServer.URL, oauthServer.URL)
	if err := os.WriteFile(filepath.Join(extDir, extensions.ManifestFile), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	stream, err := client.SignIn(ctx, &extensionsv1.SignInRequest{Profile: "default", Extension: "oauth-demo", Id: "service", Remote: true})
	if err != nil {
		t.Fatalf("SignIn error: %v", err)
	}
	defer stream.Close()
	step, err := stream.Receive()
	if err != nil {
		t.Fatalf("SignIn open error: %v", err)
	}
	open := step.GetOpen()
	address, err := url.Parse(open.GetUrl())
	if err != nil {
		t.Fatal(err)
	}
	pasted := open.GetRedirectUri() + "?code=pasted-code&state=" + url.QueryEscape(address.Query().Get("state"))
	if _, err := client.CompleteSignIn(ctx, &extensionsv1.CompleteSignInRequest{Profile: "default", FlowId: open.GetFlowId(),
		Pasted: pasted}); err != nil {
		t.Fatalf("CompleteSignIn error: %v", err)
	}
	select {
	case <-exchanging:
	case <-time.After(5 * time.Second):
		t.Fatal("the sign-in never began to exchange its code")
	}
	if _, err := client.CancelSignIn(ctx, &extensionsv1.CancelSignInRequest{Profile: "default", FlowId: open.GetFlowId()}); err != nil {
		t.Fatalf("CancelSignIn error: %v", err)
	}
	if _, err := stream.Receive(); connect.CodeOf(err) != connect.CodeCanceled {
		t.Errorf("SignIn cancelled during the token exchange ended with %v (%v), want CodeCanceled", connect.CodeOf(err), err)
	}
	listed, err := client.SignIns(ctx, &extensionsv1.SignInsRequest{Profile: "default", Extension: "oauth-demo"})
	if err != nil {
		t.Fatal(err)
	}
	if state := listed.GetSignIns()[0].GetState(); state != extensions.SignedOut {
		t.Errorf("state after a cancelled sign-in = %q, want signed_out", state)
	}
}
