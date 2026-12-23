package signins

import (
	"context"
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

	"github.com/lotekrelay/icebath/v2/internal/backup"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	"github.com/lotekrelay/icebath/v2/internal/extensions"
	extensionsconfig "github.com/lotekrelay/icebath/v2/internal/extensions/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/models"
	"github.com/lotekrelay/icebath/v2/internal/monitoring"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
	providerserver "github.com/lotekrelay/icebath/v2/internal/provider/server"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	"github.com/lotekrelay/icebath/v2/pkg/extensionsdk/wire"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
	providerv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/provider/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/provider/v1/providerv1connect"
)

// guestProcess is the host's end of an extension that runs in this process and speaks the wire protocol over pipes.
type guestProcess struct {
	reader *io.PipeReader
	writer *io.PipeWriter
	cancel context.CancelFunc
	done   chan struct{}
}

func (p *guestProcess) Read(b []byte) (int, error)  { return p.reader.Read(b) }
func (p *guestProcess) Write(b []byte) (int, error) { return p.writer.Write(b) }
func (p *guestProcess) Done() <-chan struct{}       { return p.done }
func (p *guestProcess) Err() error                  { return nil }
func (p *guestProcess) Stop() error {
	p.cancel()
	p.writer.Close()
	p.reader.Close()
	<-p.done
	return nil
}

// signInGuest is an extension with one sign-in method: it has the host listen for the browser, shows a link, takes the code the
// browser came back with, asks one question, and grants a key made of both answers.
type signInGuest struct {
	mu        sync.Mutex
	started   []*protocolv1.SignInStart
	cancelled []string
	flows     int
	// mode varies how the method listens: together has the first step carry the link with the listener it asks for, as an extension
	// that knows its port shows both at once, and then wait for the browser; again has it listen a second time, at the port of its
	// first listener and with the link, as an extension that moves its listener does; astray has its second listener name another
	// computer, which the host refuses.
	mode string
}

// Ways a signInGuest listens.
const (
	together = "together"
	again    = "again"
	astray   = "astray"
)

func (*signInGuest) Name() string { return extensions.Program }

func (g *signInGuest) Start(ctx context.Context, _ extensions.Spec) (extensions.Process, error) {
	hostIn, extOut := io.Pipe()
	extIn, hostOut := io.Pipe()
	runCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	done := make(chan struct{})
	conn := wire.NewConn(extIn, extOut, func(_ context.Context, frame *protocolv1.Frame) (proto.Message, error) {
		switch body := frame.GetBody().(type) {
		case *protocolv1.Frame_Load:
			method, err := anypb.New(&protocolv1.SignInMethod{Name: "device", Title: "Demo sign-in", Providers: []string{"acme"}})
			if err != nil {
				return nil, err
			}
			return &protocolv1.Registrations{Protocol: wire.Version,
				Registrations: []*protocolv1.Registration{{Key: "device", Spec: method}}}, nil
		case *protocolv1.Frame_Unload:
			return nil, nil
		case *protocolv1.Frame_Call:
			return g.call(body.Call.GetRequest())
		}
		return nil, wire.Unknown("Unsupported call.")
	})
	go func() {
		defer close(done)
		defer extOut.Close()
		defer extIn.Close()
		conn.Run(runCtx)
	}()
	return &guestProcess{reader: hostIn, writer: hostOut, cancel: cancel, done: done}, nil
}

// call answers one step of the sign-in method.
func (g *signInGuest) call(request *anypb.Any) (proto.Message, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	var start protocolv1.SignInStart
	var answer protocolv1.SignInAnswer
	var stop protocolv1.SignInCancel
	switch {
	case request.UnmarshalTo(&start) == nil:
		g.started = append(g.started, &start)
		g.flows++
		step := &protocolv1.SignInStep{Flow: "flow-" + string(rune('0'+g.flows)), Say: []string{"Starting the demo sign-in."},
			Listen: "http://127.0.0.1:0/callback", State: "demo-state"}
		switch g.mode {
		case together:
			// The link names the address the extension's provider sends the browser back to, which the pasted address goes past.
			step.Link = "https://auth.acme.test/authorize?state=demo-state&redirect_uri=" + url.QueryEscape("http://127.0.0.1:1/callback")
		case again, astray:
			step.Listen = "http://127.0.0.1:0/first"
		}
		return step, nil
	case request.UnmarshalTo(&stop) == nil:
		g.cancelled = append(g.cancelled, stop.GetFlow())
		return nil, nil
	case request.UnmarshalTo(&answer) == nil:
		first := strings.HasSuffix(answer.GetListening(), "/first")
		switch {
		case first && g.mode == again:
			// The second listener takes the port the first one holds, which the first has to let go of.
			at, err := url.Parse(answer.GetListening())
			if err != nil {
				return nil, err
			}
			moved := "http://127.0.0.1:" + at.Port() + "/callback"
			return &protocolv1.SignInStep{Flow: answer.GetFlow(), Listen: moved, State: "demo-state",
				Link: "https://auth.acme.test/authorize?state=demo-state&redirect_uri=" + url.QueryEscape(moved)}, nil
		case first && g.mode == astray:
			return &protocolv1.SignInStep{Flow: answer.GetFlow(), Listen: "http://192.0.2.1:0/callback", State: "demo-state"}, nil
		case answer.GetListening() != "" && (g.mode == together || g.mode == again):
			return &protocolv1.SignInStep{Flow: answer.GetFlow(), Waits: true}, nil
		case answer.GetListening() != "":
			return &protocolv1.SignInStep{Flow: answer.GetFlow(),
				Link: "https://auth.acme.test/authorize?state=demo-state&redirect_uri=" + url.QueryEscape(answer.GetListening())}, nil
		case answer.GetCode() != "":
			return &protocolv1.SignInStep{Flow: answer.GetFlow() + "|" + answer.GetCode(), Ask: "Workspace"}, nil
		}
		flow, code, _ := cutLast(answer.GetFlow())
		return &protocolv1.SignInStep{Flow: flow, Granted: &protocolv1.SignInGranted{ApiKey: "key-" + code + "-" + answer.GetText(),
			Identity: "dana@acme.test", Kept: map[string]string{"refresh": "kept-refresh"}}}, nil
	}
	return nil, wire.Unknown("Unsupported sign-in call.")
}

// cutLast splits "flow|code" into its two parts.
func cutLast(text string) (string, string, bool) {
	for i := len(text) - 1; i >= 0; i-- {
		if text[i] == '|' {
			return text[:i], text[i+1:], true
		}
	}
	return text, "", false
}

// acmeKinds is a provider kind at base, its own address. A sign-in is sent only to the address its provider kind names.
type acmeKinds struct{ base string }

func (k acmeKinds) Specs() []provider.Spec {
	return []provider.Spec{{Name: "acme", DisplayName: "Acme", BaseURL: k.base, Mode: provider.ModeChatCompletions,
		Auth: provider.AuthAPIKey}}
}

// An extension's sign-in method is listed and run through ProviderService like any provider sign-in: the host listens where the
// extension says, the pasted browser address reaches that listener, the extension's question is asked and answered, the granted key
// is saved as an account that names the method, and a flow cancelled before it finished is cancelled in the extension too.
func TestExtensionSignInRunsThroughProviderService(t *testing.T) {
	extensionSignInThroughProviderService(t, "")
}

// An extension that shows its link in the same step as the listener it asks for has that listener opened before the link shows, so an
// address pasted as soon as the link arrives reaches it.
func TestExtensionSignInListensBeforeItShowsItsLink(t *testing.T) {
	extensionSignInThroughProviderService(t, together)
}

// An extension that asks for a second listener at the port its first one holds has the first closed before the second opens, so the
// second is not refused as busy, and the address the user pastes reaches the second.
func TestExtensionSignInMovesItsListener(t *testing.T) {
	extensionSignInThroughProviderService(t, again)
}

// A listener the extension asks for that cannot be opened ends the sign-in with the reason, after the one it opened before closed, and
// the extension is told the flow is over.
func TestExtensionSignInReportsAListenerItCannotOpen(t *testing.T) {
	guest := &signInGuest{mode: astray}
	client, _, _ := signInHarness(t, guest)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	stream, err := client.StartSignIn(ctx, &providerv1.StartSignInRequest{Profile: "default", Spec: "acme", Method: "demo-ext/device",
		Remote: true})
	if err != nil {
		t.Fatalf("StartSignIn: %v", err)
	}
	defer stream.Close()
	var final *providerv1.SignInStep
	for final == nil {
		step, err := stream.Receive()
		if err != nil {
			t.Fatalf("stream ended before a final step: %v", err)
		}
		if step.GetDone() {
			final = step
		}
	}
	if final.GetFailure() != providerv1.SignInFailure_SIGN_IN_FAILURE_FAILED || final.GetAccount() != nil ||
		!strings.Contains(final.GetError(), "must point to this computer") {
		t.Fatalf("final step = %v, want a failure that says the listener must be on this computer", final)
	}
	guest.mu.Lock()
	dropped := slices.Clone(guest.cancelled)
	guest.mu.Unlock()
	if !slices.Equal(dropped, []string{"flow-1"}) {
		t.Fatalf("extension was told to cancel %v, want [flow-1]", dropped)
	}
}

// signInHarness starts a ProviderService whose profile default has guest enabled as the extension demo-ext, and an acme provider kind
// whose model list answers, and returns a client of the service, the provider registry, and the configuration.
func signInHarness(t *testing.T, guest *signInGuest) (providerv1connect.ProviderServiceClient, *provider.Provider, *config.Config) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	tm := terminal.New(cfg, hooks.New(cfg))
	host := extensions.New(cfg, &tools.Registry{}, &skills.Registry{}, tm, packages.New(cfg), &sessions.Registry{})
	host.Register(extensions.Parts{Run: []extensions.Runtime{guest}})
	// The saved key is checked against the provider's model list, which this server answers.
	listing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"object":"list","data":[{"id":"a1","object":"model"}]}`)
	}))
	t.Cleanup(listing.Close)
	providers := provider.New(cfg)
	providers.Register(acmeKinds{base: listing.URL + "/v1"})
	keys := credentials.New()
	watch := monitoring.New(cfg)
	Register(cfg, &keys.Registry, &providers.Registry, new(backup.Registry), &host.Registry, &watch.Registry)
	srv := server.New(cfg)
	providerserver.Register(srv, cfg, providers, transport.New(cfg), keys, models.New(cfg, &providers.Registry))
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

	extDir := filepath.Join(extensions.Folder(cfg), "demo-ext")
	if err := os.MkdirAll(extDir, 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := "name: demo-ext\ntitle: Demo Ext\nruntime: program\nentry: [run.bin]\ngrants:\n  kinds: [signin]\n"
	if err := os.WriteFile(filepath.Join(extDir, extensions.ManifestFile), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(extensionsconfig.Of("demo-ext", extensionsconfig.Enabled), true); err != nil {
		t.Fatal(err)
	}
	return providerv1connect.NewProviderServiceClient(connect.NewClient(connectinprocess.New(srv.Services()))), providers, cfg
}

// extensionSignInThroughProviderService runs an extension's sign-in through ProviderService, with the extension listening the way mode
// names (signInGuest.mode).
func extensionSignInThroughProviderService(t *testing.T, mode string) {
	guest := &signInGuest{mode: mode}
	client, providers, cfg := signInHarness(t, guest)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()

	listed, err := client.SignInMethods(ctx, &providerv1.SignInMethodsRequest{Profile: "default", Spec: "acme"})
	if err != nil {
		t.Fatalf("SignInMethods: %v", err)
	}
	at := slices.IndexFunc(listed.GetMethods(), func(m *providerv1.SignInMethod) bool { return m.GetName() == "demo-ext/device" })
	if at < 0 {
		t.Fatalf("SignInMethods = %v, want the extension's method demo-ext/device", listed.GetMethods())
	}
	if m := listed.GetMethods()[at]; m.GetSpec() != "acme" || m.GetType() != credentials.OAuth || m.GetTitle() != "Demo sign-in" || m.GetOutside() {
		t.Fatalf("extension method = %v, want an oauth method for acme the server runs", m)
	}

	start := &providerv1.StartSignInRequest{Profile: "default", Spec: "acme", Method: "demo-ext/device", Remote: true}
	stream, err := client.StartSignIn(ctx, start)
	if err != nil {
		t.Fatalf("StartSignIn: %v", err)
	}
	defer stream.Close()
	var flow string
	var said []string
	var final *providerv1.SignInStep
	for final == nil {
		step, err := stream.Receive()
		if err != nil {
			t.Fatalf("stream ended before a final step: %v", err)
		}
		flow = step.GetId()
		said = append(said, step.GetSay()...)
		switch {
		case step.GetDone():
			final = step
		case step.GetLink() != "" && step.GetOpen():
			// The step that asks the client to open the link repeats the link already shown, which was answered.
		case step.GetLink() != "":
			// The browser is away from the server, so the address it ended on is pasted and reaches the listener.
			if step.GetRedirect() == "" {
				t.Fatalf("link step = %v, want the loopback address the host listens on", step)
			}
			if _, err := client.AnswerSignIn(ctx, &providerv1.AnswerSignInRequest{Profile: "default", Id: flow,
				Pasted: step.GetRedirect() + "?code=c1&state=demo-state"}); err != nil {
				t.Fatalf("AnswerSignIn(pasted): %v", err)
			}
		case step.GetAsk() != "":
			if step.GetAsk() != "Workspace" || step.GetQuestion() == 0 {
				t.Fatalf("ask step = %v, want the extension's question with a number", step)
			}
			if _, err := client.AnswerSignIn(ctx, &providerv1.AnswerSignInRequest{Profile: "default", Id: flow, Text: "w1",
				Question: step.GetQuestion()}); err != nil {
				t.Fatalf("AnswerSignIn(text): %v", err)
			}
		}
	}
	if !slices.Contains(said, "Starting the demo sign-in.") {
		t.Fatalf("said = %v, want the extension's line", said)
	}
	if final.GetFailure() != providerv1.SignInFailure_SIGN_IN_FAILURE_UNSPECIFIED || final.GetAccount() == nil || !final.GetAdded() ||
		final.GetProvider().GetSpec() != "acme" || final.GetIdentity() != "dana@acme.test" {
		t.Fatalf("final step = %v, want a saved account on a new acme provider", final)
	}
	saved, ok := providers.Instance(cfg.In("default"), final.GetProvider().GetName())
	if !ok {
		t.Fatalf("provider %q was not saved", final.GetProvider().GetName())
	}
	fields := saved.AccountFields(final.GetAccount().GetName())
	if got := fields.GetString(providerconfig.APIKeyField); got != "key-c1-w1" {
		t.Fatalf("saved key = %q, want key-c1-w1", got)
	}
	if got := fields.GetString(providerconfig.SignIn); got != "demo-ext/device" {
		t.Fatalf("saved sign-in method = %q, want demo-ext/device", got)
	}
	guest.mu.Lock()
	begun, stopped := len(guest.started), len(guest.cancelled)
	remote := begun == 1 && guest.started[0].GetRemote() && guest.started[0].GetProvider() == "acme"
	guest.mu.Unlock()
	if !remote || stopped != 0 {
		t.Fatalf("extension saw %d starts (remote acme: %v) and %d cancels, want one remote start and no cancel", begun, remote, stopped)
	}

	// A flow cancelled while it waits for the browser ends cancelled, and the extension is told to drop it.
	again, err := client.StartSignIn(ctx, start)
	if err != nil {
		t.Fatalf("StartSignIn (second): %v", err)
	}
	defer again.Close()
	var ended *providerv1.SignInStep
	for ended == nil {
		step, err := again.Receive()
		if err != nil {
			t.Fatalf("second stream ended before a final step: %v", err)
		}
		switch {
		case step.GetDone():
			ended = step
		case step.GetLink() != "":
			if _, err := client.CancelSignIn(ctx, &providerv1.CancelSignInRequest{Profile: "default", Id: step.GetId()}); err != nil {
				t.Fatalf("CancelSignIn: %v", err)
			}
		}
	}
	if ended.GetFailure() != providerv1.SignInFailure_SIGN_IN_FAILURE_CANCELLED || ended.GetAccount() != nil {
		t.Fatalf("cancelled flow ended with %v, want SIGN_IN_FAILURE_CANCELLED and no account", ended)
	}
	guest.mu.Lock()
	dropped := slices.Clone(guest.cancelled)
	guest.mu.Unlock()
	if !slices.Equal(dropped, []string{"flow-2"}) {
		t.Fatalf("extension was told to cancel %v, want [flow-2]", dropped)
	}
}
