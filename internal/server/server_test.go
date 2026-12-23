package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/lotekrelay/icebath/v2/internal/config"
	serverconfig "github.com/lotekrelay/icebath/v2/internal/server/config"
)

// telling mounts test routes for open health checks, keyed profile routing, and key ID inspection.
type telling struct{}

func (telling) Mount(*connect.Server) {}

func (telling) Routes(mux *http.ServeMux, keyed func(http.Handler) http.Handler) {
	tell := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "for "+Routed(r.Context()).Profile()) })
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "ok") })
	mux.Handle("GET /v1/thing", keyed(tell))
	mux.Handle("GET /p/{profile}/v1/thing", keyed(tell))
	who := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, KeyID(r.Context())) })
	mux.Handle("GET /v1/key", keyed(who))
	mux.Handle("GET /p/{profile}/v1/key", keyed(who))
}

// serving creates a test Server with default and other profiles in a temp home directory.
func serving(t *testing.T) (*Server, *config.Config) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv(serverconfig.APIKeyVariable, "")
	os.Unsetenv(serverconfig.APIKeyVariable)
	t.Setenv(serverconfig.TokenVariable, "")
	os.Unsetenv(serverconfig.TokenVariable)
	cfg := config.New(dir)
	srv := New(cfg)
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
	return srv, cfg
}

// ask sends an authenticated GET request to the test server and returns the status code and body.
func ask(t *testing.T, at, path, key string) (int, string) {
	t.Helper()
	request, err := http.NewRequest(http.MethodGet, at+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if key != "" {
		request.Header.Set("Authorization", "Bearer "+key)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(response.Body)
	return response.StatusCode, string(body)
}

// code extracts the error code from an OpenAI-formatted error response.
func code(t *testing.T, body string) string {
	t.Helper()
	var refused struct {
		Error struct {
			Message, Type, Code string
		}
	}
	if err := json.Unmarshal([]byte(body), &refused); err != nil || refused.Error.Message == "" || refused.Error.Type != "invalid_request_error" {
		t.Fatalf("unexpected error payload %q: %v", body, err)
	}
	return refused.Error.Code
}

func TestRoutesAreServedUnderTheKeyOfTheirProfile(t *testing.T) {
	srv, cfg := serving(t)
	srv.Register(telling{})
	web := httptest.NewServer(srv.handler("password"))
	defer web.Close()
	// The server generates and saves an API key for the active profile in its .env file.
	key := cfg.Getenv(serverconfig.APIKeyVariable)
	kept, _ := os.ReadFile(cfg.EnvPath())
	if len(key) != 64 || !strings.Contains(string(kept), serverconfig.APIKeyVariable+"=") || !strings.Contains(string(kept), key) {
		t.Fatalf("API key = %q, .env contents = %q", key, kept)
	}
	if info, err := os.Stat(cfg.EnvPath()); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf(".env permissions = %v, err = %v; want 0600", info, err)
	}
	// Open routes require no key; keyed routes require the profile API key.
	if status, body := ask(t, web.URL, "/health", ""); status != http.StatusOK || body != "ok" {
		t.Errorf("open route returned %d %q", status, body)
	}
	if status, body := ask(t, web.URL, "/v1/thing", key); status != http.StatusOK || body != "for default" {
		t.Errorf("keyed route returned %d %q", status, body)
	}
	for what, wrong := range map[string]string{"missing key": "", "wrong key": strings.Repeat("x", 64), "truncated key": key[:40]} {
		if status, body := ask(t, web.URL, "/v1/thing", wrong); status != http.StatusUnauthorized || code(t, body) != "invalid_api_key" {
			t.Errorf("%s returned %d %q", what, status, body)
		}
	}
	// Profile routes initialize and require that profile's own API key.
	if status, body := ask(t, web.URL, "/p/other/v1/thing", key); status != http.StatusUnauthorized || code(t, body) != "invalid_api_key" ||
		len(cfg.In("other").Getenv(serverconfig.APIKeyVariable)) != 64 {
		t.Errorf("first request to other profile returned %d %q", status, body)
	}
	if err := cfg.In("other").SaveEnv(serverconfig.APIKeyVariable, "short"); err != nil {
		t.Fatal(err)
	}
	if status, body := ask(t, web.URL, "/p/other/v1/thing", "short"); status != http.StatusUnauthorized || code(t, body) != "api_key_unset" {
		t.Errorf("short key returned %d %q", status, body)
	}
	own := strings.Repeat("o", 32)
	if err := cfg.In("other").SaveEnv(serverconfig.APIKeyVariable, own); err != nil {
		t.Fatal(err)
	}
	if status, body := ask(t, web.URL, "/p/other/v1/thing", own); status != http.StatusOK || body != "for other" {
		t.Errorf("other profile key returned %d %q", status, body)
	}
	if status, _ := ask(t, web.URL, "/p/other/v1/thing", key); status != http.StatusUnauthorized {
		t.Errorf("default key accepted for other profile: %d", status)
	}
	if status, _ := ask(t, web.URL, "/v1/thing", own); status != http.StatusUnauthorized {
		t.Errorf("other key accepted for default profile: %d", status)
	}
	if status, body := ask(t, web.URL, "/p/nobody/v1/thing", key); status != http.StatusNotFound || code(t, body) != "profile_not_found" {
		t.Errorf("missing profile returned %d %q", status, body)
	}
	// Connect services require the server password.
	response, err := http.Post(web.URL+"/icebath.pause.v1.PauseService/Get", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusUnauthorized || !strings.HasPrefix(response.Header.Get("WWW-Authenticate"), "Basic") {
		t.Errorf("unauthenticated Connect request returned %d", response.StatusCode)
	}
}

func TestTheEnvironmentSuppliesTheKey(t *testing.T) {
	srv, cfg := serving(t)
	t.Setenv(serverconfig.APIKeyVariable, "a-key-from-the-environment")
	srv.Register(telling{})
	web := httptest.NewServer(srv.handler("password"))
	defer web.Close()
	// Environment-supplied keys are used without writing a .env file.
	if _, err := os.Stat(cfg.EnvPath()); !os.IsNotExist(err) {
		t.Errorf("unexpected .env file created when env key is set: %v", err)
	}
	if status, body := ask(t, web.URL, "/v1/thing", "a-key-from-the-environment"); status != http.StatusOK || body != "for default" {
		t.Errorf("env key returned %d %q", status, body)
	}
	// A server without HTTP routes does not generate an API key.
	bare, plain := serving(t)
	bare.handler("password")
	if plain.Getenv(serverconfig.APIKeyVariable) != "" {
		t.Error("server without HTTP routes generated an API key")
	}
}

// TestKeyedNamesTheClientByTheIdOfItsKey verifies that KeyID hashes the profile and key consistently and isolates profiles and rotations.
func TestKeyedNamesTheClientByTheIdOfItsKey(t *testing.T) {
	srv, cfg := serving(t)
	srv.Register(telling{})
	web := httptest.NewServer(srv.handler("password"))
	defer web.Close()
	key := cfg.Getenv(serverconfig.APIKeyVariable)
	sum := sha256.Sum256([]byte("default\x00" + key))
	status, first := ask(t, web.URL, "/v1/key", key)
	if status != http.StatusOK || first != hex.EncodeToString(sum[:16]) || strings.Contains(first, key) {
		t.Fatalf("KeyID returned %d %q", status, first)
	}
	if _, again := ask(t, web.URL, "/v1/key", key); again != first {
		t.Errorf("KeyID changed across requests: %q vs %q", first, again)
	}
	if err := cfg.In("other").SaveEnv(serverconfig.APIKeyVariable, key); err != nil {
		t.Fatal(err)
	}
	if status, other := ask(t, web.URL, "/p/other/v1/key", key); status != http.StatusOK || other == first || len(other) != 32 {
		t.Errorf("other profile KeyID = %d %q, want distinct from %q", status, other, first)
	}
	rotated := strings.Repeat("r", 32)
	if err := cfg.SaveEnv(serverconfig.APIKeyVariable, rotated); err != nil {
		t.Fatal(err)
	}
	if status, now := ask(t, web.URL, "/v1/key", rotated); status != http.StatusOK || now == first || len(now) != 32 {
		t.Errorf("rotated KeyID = %d %q, want distinct from %q", status, now, first)
	}
}

func TestTheAddressIsToldAsWritten(t *testing.T) {
	srv, cfg := serving(t)
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	at := taken.Addr().String()
	t.Setenv("ICEBATH_TEST_ADDRESS", at)
	if err := cfg.Set(serverconfig.Address, "${ICEBATH_TEST_ADDRESS}"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(serverconfig.Token, "hidden-test-password"); err != nil {
		t.Fatal(err)
	}
	// Listening failure reports the unexpanded Address setting rather than the resolved env value.
	err = srv.Serve(context.Background())
	if err == nil || !strings.Contains(err.Error(), "${ICEBATH_TEST_ADDRESS}") || strings.Contains(err.Error(), at) ||
		!strings.Contains(err.Error(), "in use") {
		t.Fatalf("Serve error = %v; want unexpanded address and 'in use'", err)
	}
	// Startup output reports the unexpanded Address and /server hint without the password.
	told := fmt.Sprint(srv.told(taken.Addr()))
	if !strings.Contains(told, "${ICEBATH_TEST_ADDRESS}") || strings.Contains(told, at) || strings.Contains(told, "hidden-test-password") ||
		!strings.Contains(told, "/server") {
		t.Fatalf("told = %s", told)
	}
	// Literal addresses report the actual bound port.
	if err := cfg.Set(serverconfig.Address, "127.0.0.1:0"); err != nil {
		t.Fatal(err)
	}
	if told := fmt.Sprint(srv.told(taken.Addr())); !strings.Contains(told, at) || strings.Contains(told, "hidden-test-password") {
		t.Fatalf("told = %s", told)
	}
}

func TestYieldCarriesReplacementCapabilities(t *testing.T) {
	s := &Server{}
	h := &Hosted{s: s, yielded: make(chan struct{})}
	s.hosted.Store(h)
	if h.SuccessorOffers("sessions_only") {
		t.Fatal("a publication has no successor before yield")
	}
	h.yield([]string{"sessions_only"}, 0)
	<-h.Yielded()
	if s.Hosting() != nil || !h.SuccessorOffers("sessions_only") || h.SuccessorOffers("other") {
		t.Fatal("yield did not transfer control with the replacement's features")
	}
}

type capabilityStub struct {
	offers  Offers
	srv     *Server
	mu      sync.Mutex
	changes []string
	seen    [][]string
	greeted []Hello
}

func (*capabilityStub) Mount(*connect.Server) {}

func (c *capabilityStub) Offers() Offers { return c.offers }

func (c *capabilityStub) CapabilitiesChanged(window string) {
	// Querying s.Windows here verifies Windows.mu was released before observer notification.
	handled := c.srv.Windows.HandledRequests(window)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.changes = append(c.changes, window)
	c.seen = append(c.seen, handled)
}

func (c *capabilityStub) Greeting() string { return "capstub" }

func (c *capabilityStub) Greet(_ context.Context, hello Hello) (proto.Message, error) {
	c.mu.Lock()
	c.greeted = append(c.greeted, hello)
	c.mu.Unlock()
	return &emptypb.Empty{}, nil
}

func TestCapabilityProblem(t *testing.T) {
	valid := append(CoreRequestKinds(), "a", "streaming.markdown", "ui-diff_v2", strings.Repeat("a", 64))
	for _, key := range valid {
		if problem := CapabilityProblem(key); problem != "" {
			t.Errorf("CapabilityProblem(%q) = %q, want empty", key, problem)
		}
	}
	invalid := []string{
		"",
		"Approval",
		"A",
		"1approval",
		"_approval",
		".approval",
		"-approval",
		"a b",
		"a\nb",
		"a/b",
		"a:b",
		"aé",
		strings.Repeat("a", 65),
	}
	for _, key := range invalid {
		if problem := CapabilityProblem(key); problem == "" {
			t.Errorf("CapabilityProblem(%q) = empty, want error", key)
		}
	}
}

func TestDeclareCapabilityStateMachine(t *testing.T) {
	srv, _ := serving(t)
	stub := &capabilityStub{
		srv: srv,
		offers: Offers{
			Requests: []string{RequestSudo, RequestApproval, RequestClarify, "plugin.custom"},
			Features: []string{"feat_b", "feat_a"},
		},
	}
	srv.Register(stub)

	const win = "1122334455667788"
	ctx := context.WithValue(context.Background(), windowIDKey{}, win)
	yes, no := true, false

	// 1. Boolean server_requests=true with empty handled_requests handles all 7 core kinds and excludes unknown plugin kinds.
	declared, err := srv.Declare(ctx, Declaration{
		ServerRequests: &yes,
		Client:         &Client{Name: "my-client", Version: "1.0.0", Kind: "tui"},
		ClientFeatures: []string{"stream.md", "diff_view", "stream.md"},
	})
	if err != nil {
		t.Fatalf("Declare(all-core) error = %v", err)
	}
	if !srv.Windows.DeclaredRequests(win) || !srv.Windows.Answers(win) {
		t.Fatal("all-core Declare did not enable DeclaredRequests and Answers")
	}
	for _, kind := range CoreRequestKinds() {
		if !srv.Windows.AnswersKind(win, kind) {
			t.Errorf("AnswersKind(all-core, %q) = false, want true", kind)
		}
	}
	if srv.Windows.AnswersKind(win, "plugin.custom") {
		t.Error("AnswersKind(all-core, plugin.custom) = true, want false")
	}
	wantAllCoreNeg := []string{RequestApproval, RequestClarify, RequestSudo}
	if !slices.Equal(declared.NegotiatedRequests, wantAllCoreNeg) {
		t.Errorf("Declare(all-core).NegotiatedRequests = %v, want %v", declared.NegotiatedRequests, wantAllCoreNeg)
	}
	if caps := srv.Capabilities(ctx); !slices.Equal(caps.NegotiatedRequests, wantAllCoreNeg) {
		t.Errorf("Capabilities(all-core).NegotiatedRequests = %v, want %v", caps.NegotiatedRequests, wantAllCoreNeg)
	}
	if got := srv.Windows.ClientFeatures(win); !slices.Equal(got, []string{"diff_view", "stream.md"}) {
		t.Errorf("ClientFeatures = %v, want [diff_view stream.md]", got)
	}
	if !srv.Windows.HasFeature(win, "diff_view") || srv.Windows.HasFeature(win, "other") {
		t.Error("HasFeature did not match declared client features")
	}
	if len(stub.changes) != 1 || stub.changes[0] != win || !slices.Equal(stub.seen[0], CoreRequestKinds()) {
		t.Fatalf("observer changes = (%v, %v), want 1 call with core kinds", stub.changes, stub.seen)
	}

	// 2. Explicit handled_requests with nil ServerRequests narrows the effective set and notifies observer.
	declared, err = srv.Declare(ctx, Declaration{
		HandledRequests: []string{RequestClarify, RequestApproval, RequestClarify},
	})
	if err != nil {
		t.Fatalf("Declare(explicit) error = %v", err)
	}
	if !srv.Windows.Answers(win) || !srv.Windows.AnswersKind(win, RequestApproval) || !srv.Windows.AnswersKind(win, RequestClarify) {
		t.Error("explicit Declare did not record approval and clarify")
	}
	for _, omitted := range []string{RequestBrowserCode, RequestDoctor, RequestSecret, RequestStatus, RequestSudo, "plugin.custom"} {
		if srv.Windows.AnswersKind(win, omitted) {
			t.Errorf("AnswersKind(explicit, %q) = true, want false", omitted)
		}
	}
	if got := srv.Windows.HandledRequests(win); !slices.Equal(got, []string{RequestApproval, RequestClarify}) {
		t.Errorf("HandledRequests = %v, want [approval clarify]", got)
	}
	if !slices.Equal(declared.NegotiatedRequests, []string{RequestApproval, RequestClarify}) {
		t.Errorf("NegotiatedRequests = %v, want [approval clarify]", declared.NegotiatedRequests)
	}
	if len(stub.changes) != 2 {
		t.Fatalf("observer calls = %d, want 2", len(stub.changes))
	}

	// 3. Re-declaring the same set with ServerRequests=true keeps state unchanged and does not refire observer.
	if _, err := srv.Declare(ctx, Declaration{
		ServerRequests:  &yes,
		HandledRequests: []string{RequestApproval, RequestClarify},
	}); err != nil {
		t.Fatalf("Declare(idempotent) error = %v", err)
	}
	if len(stub.changes) != 2 {
		t.Fatalf("observer calls after idempotent Declare = %d, want 2", len(stub.changes))
	}

	// 4. A device-only Declare preserves prior handled_requests and client_features without firing observer.
	dev := Device{ID: "device-12345", Mode: "ask", OS: "linux", Hostname: "box"}
	declared, err = srv.Declare(ctx, Declaration{Device: &dev})
	if err != nil {
		t.Fatalf("Declare(device only) error = %v", err)
	}
	if got := srv.Windows.HandledRequests(win); !slices.Equal(got, []string{RequestApproval, RequestClarify}) {
		t.Errorf("HandledRequests after Device-only Declare = %v, want [approval clarify]", got)
	}
	if got := srv.Windows.ClientFeatures(win); !slices.Equal(got, []string{"diff_view", "stream.md"}) {
		t.Errorf("ClientFeatures after Device-only Declare = %v, want [diff_view stream.md]", got)
	}
	if !slices.Equal(declared.NegotiatedRequests, []string{RequestApproval, RequestClarify}) {
		t.Errorf("NegotiatedRequests after Device-only Declare = %v, want [approval clarify]", declared.NegotiatedRequests)
	}
	if gotDev, ok := srv.Windows.Device(win); !ok || gotDev.ID != dev.ID {
		t.Errorf("Device = (%+v, %v), want device-12345", gotDev, ok)
	}
	if len(stub.changes) != 2 {
		t.Fatalf("observer calls after Device-only Declare = %d, want 2", len(stub.changes))
	}

	// 5. Contradictory server_requests=false + non-empty handled_requests fails atomically with exact refusal message.
	_, err = srv.Declare(ctx, Declaration{
		ServerRequests:  &no,
		HandledRequests: []string{RequestApproval},
		Client:          &Client{Name: "mutated-client", Kind: "webapp"},
		ClientFeatures:  []string{"mutated"},
		Device:          &Device{ID: "device-99999", Mode: "off"},
	})
	refused, ok := errors.AsType[*RefusedDeclaration](err)
	if !ok {
		t.Fatalf("contradictory Declare error = %v, want *RefusedDeclaration", err)
	}
	const wantProblem = "Handled requests cannot be set when server requests are disabled."
	if refused.Problem != wantProblem {
		t.Errorf("RefusedDeclaration.Problem = %q, want %q", refused.Problem, wantProblem)
	}
	if strings.HasSuffix(refused.Error(), "..") {
		t.Errorf("RefusedDeclaration.Error() = %q has double trailing period", refused.Error())
	}
	if label, ok := srv.Windows.Label(win); !ok || label.Name != "my-client" {
		t.Errorf("label mutated on refused Declare: (%+v, %v)", label, ok)
	}
	if got := srv.Windows.HandledRequests(win); !slices.Equal(got, []string{RequestApproval, RequestClarify}) {
		t.Errorf("HandledRequests mutated on refused Declare: %v", got)
	}
	if got := srv.Windows.ClientFeatures(win); !slices.Equal(got, []string{"diff_view", "stream.md"}) {
		t.Errorf("ClientFeatures mutated on refused Declare: %v", got)
	}
	if gotDev, ok := srv.Windows.Device(win); !ok || gotDev.ID != dev.ID {
		t.Errorf("Device mutated on refused Declare: (%+v, %v)", gotDev, ok)
	}
	if len(stub.changes) != 2 {
		t.Fatalf("observer calls after refused Declare = %d, want 2", len(stub.changes))
	}

	// 6. Malformed or oversized handled_requests and client_features fail atomically.
	tooMany := make([]string, CapabilitiesMost+1)
	for i := range tooMany {
		tooMany[i] = fmt.Sprintf("cap_%02d", i)
	}
	badCases := []Declaration{
		{HandledRequests: []string{"BadUpper"}, Client: &Client{Name: "mutated"}},
		{HandledRequests: []string{""}},
		{HandledRequests: tooMany},
		{ClientFeatures: []string{"bad space"}, Client: &Client{Name: "mutated"}},
		{ClientFeatures: tooMany},
	}
	for i, bad := range badCases {
		if _, err := srv.Declare(ctx, bad); err == nil {
			t.Errorf("bad declaration %d succeeded, want RefusedDeclaration", i)
		} else if _, ok := errors.AsType[*RefusedDeclaration](err); !ok {
			t.Errorf("bad declaration %d error = %T, want *RefusedDeclaration", i, err)
		}
	}
	if label, ok := srv.Windows.Label(win); !ok || label.Name != "my-client" {
		t.Errorf("label mutated after bad declarations: (%+v, %v)", label, ok)
	}

	// 7. Well-formed unknown request kinds and max-size lists (64) are accepted, and negotiated_requests intersects with offered.
	exactMax := tooMany[:CapabilitiesMost]
	declared, err = srv.Declare(ctx, Declaration{
		HandledRequests: []string{RequestApproval, "plugin.custom", "future.kind"},
		ClientFeatures:  exactMax,
	})
	if err != nil {
		t.Fatalf("Declare(custom + 64 features) error = %v", err)
	}
	if !srv.Windows.AnswersKind(win, "plugin.custom") || !srv.Windows.AnswersKind(win, "future.kind") {
		t.Error("AnswersKind did not accept well-formed unknown request kinds")
	}
	if !slices.Equal(declared.NegotiatedRequests, []string{RequestApproval, "plugin.custom"}) {
		t.Errorf("NegotiatedRequests = %v, want [approval plugin.custom]", declared.NegotiatedRequests)
	}
	if len(srv.Windows.ClientFeatures(win)) != CapabilitiesMost {
		t.Errorf("ClientFeatures len = %d, want %d", len(srv.Windows.ClientFeatures(win)), CapabilitiesMost)
	}
	if len(stub.changes) != 3 {
		t.Fatalf("observer calls = %d, want 3", len(stub.changes))
	}

	// 8. server_requests=false clears both answersAll and handled while preserving client_features.
	declared, err = srv.Declare(ctx, Declaration{ServerRequests: &no})
	if err != nil {
		t.Fatalf("Declare(server_requests=false) error = %v", err)
	}
	if !srv.Windows.DeclaredRequests(win) || srv.Windows.Answers(win) || srv.Windows.AnswersKind(win, RequestApproval) ||
		srv.Windows.HandledRequests(win) != nil || declared.NegotiatedRequests != nil {
		t.Fatal("server_requests=false did not clear request handling")
	}
	if len(srv.Windows.ClientFeatures(win)) != CapabilitiesMost {
		t.Error("server_requests=false cleared client_features")
	}
	if len(stub.changes) != 4 || stub.seen[3] != nil {
		t.Fatalf("observer calls after disable = (%d, %v), want 4 with nil handled", len(stub.changes), stub.seen)
	}
	if _, err := srv.Declare(ctx, Declaration{ServerRequests: &no}); err != nil {
		t.Fatalf("repeat Declare(server_requests=false) error = %v", err)
	}
	if len(stub.changes) != 4 {
		t.Fatalf("observer calls after repeat disable = %d, want 4", len(stub.changes))
	}

	// 9. Client.Kind vocabulary keeps known kinds and drops unknown short kinds.
	for _, kind := range []string{"desktop", "webapp", "tui", "mobile", "cli"} {
		if _, err := srv.Declare(ctx, Declaration{Client: &Client{Name: "app", Kind: kind}}); err != nil {
			t.Fatalf("Declare(kind=%q) error = %v", kind, err)
		}
		if label, ok := srv.Windows.Label(win); !ok || label.Kind != kind {
			t.Errorf("Label.Kind = %q, want %q", label.Kind, kind)
		}
	}
	if _, err := srv.Declare(ctx, Declaration{Client: &Client{Name: "app", Kind: "watch"}}); err != nil {
		t.Fatalf("Declare(unknown kind) error = %v", err)
	}
	if label, ok := srv.Windows.Label(win); !ok || label.Kind != "" {
		t.Errorf("unknown Client.Kind = %q, want empty", label.Kind)
	}

	// 10. Windowless context returns empty NegotiatedRequests and still validates inputs.
	if caps, err := srv.Declare(context.Background(), Declaration{HandledRequests: []string{RequestApproval}}); err != nil {
		t.Fatalf("windowless Declare error = %v", err)
	} else if caps.ClientActivity || caps.NegotiatedRequests != nil {
		t.Errorf("windowless Declare = %+v, want ClientActivity=false NegotiatedRequests=nil", caps)
	}
	if _, err := srv.Declare(context.Background(), Declaration{ServerRequests: &no, HandledRequests: []string{RequestApproval}}); err == nil {
		t.Error("windowless contradictory Declare succeeded, want error")
	}
}

func TestSayHelloPopulatesWindowCapabilities(t *testing.T) {
	srv, _ := serving(t)
	stub := &capabilityStub{
		srv:    srv,
		offers: Offers{Requests: []string{RequestApproval, RequestClarify, RequestSudo}},
	}
	srv.Register(stub)

	const win = "aabbccddeeff0011"
	ctx := context.WithValue(context.Background(), windowIDKey{}, win)

	ans, err := srv.SayHello(ctx, Declaration{
		HandledRequests: []string{RequestClarify, RequestApproval},
		ClientFeatures:  []string{"z.feat", "a.feat"},
	}, Hello{})
	if err != nil {
		t.Fatalf("SayHello(explicit) error = %v", err)
	}
	if !slices.Equal(ans.Declared.NegotiatedRequests, []string{RequestApproval, RequestClarify}) {
		t.Errorf("HelloAnswer.Declared.NegotiatedRequests = %v, want [approval clarify]", ans.Declared.NegotiatedRequests)
	}
	if len(stub.greeted) != 1 {
		t.Fatalf("greeter calls = %d, want 1", len(stub.greeted))
	}
	if !slices.Equal(stub.greeted[0].HandledRequests, []string{RequestApproval, RequestClarify}) {
		t.Errorf("Hello.HandledRequests = %v, want [approval clarify]", stub.greeted[0].HandledRequests)
	}
	if got := srv.Windows.ClientFeatures(win); !slices.Equal(got, []string{"a.feat", "z.feat"}) {
		t.Errorf("Windows.ClientFeatures = %v, want [a.feat z.feat]", got)
	}

	// Empty declaration in SayHello preserves prior capabilities for greeters.
	if _, err := srv.SayHello(ctx, Declaration{}, Hello{}); err != nil {
		t.Fatalf("SayHello(empty) error = %v", err)
	}
	if len(stub.greeted) != 2 || !slices.Equal(stub.greeted[1].HandledRequests, []string{RequestApproval, RequestClarify}) ||
		!slices.Equal(srv.Windows.ClientFeatures(win), []string{"a.feat", "z.feat"}) {
		t.Errorf("preserved capabilities = (%v, %v)", stub.greeted[1].HandledRequests, srv.Windows.ClientFeatures(win))
	}

	// Boolean server_requests=true populates all 7 core kinds on Hello.
	yes := true
	if _, err := srv.SayHello(ctx, Declaration{ServerRequests: &yes}, Hello{}); err != nil {
		t.Fatalf("SayHello(all-core) error = %v", err)
	}
	if len(stub.greeted) != 3 || !slices.Equal(stub.greeted[2].HandledRequests, CoreRequestKinds()) {
		t.Errorf("all-core Hello.HandledRequests = %v, want %v", stub.greeted[2].HandledRequests, CoreRequestKinds())
	}

	// Refused declaration aborts SayHello before invoking greeters.
	no := false
	if _, err := srv.SayHello(ctx, Declaration{ServerRequests: &no, HandledRequests: []string{RequestApproval}}, Hello{}); err == nil {
		t.Fatal("SayHello(contradictory) succeeded, want RefusedDeclaration")
	}
	if len(stub.greeted) != 3 {
		t.Errorf("greeter invoked on refused SayHello: calls = %d, want 3", len(stub.greeted))
	}
}

// TestAnAgentTicketReachesNoRoute verifies that the ticket of an agent process admits no HTTP API route, even with the profile's API key.
func TestAnAgentTicketReachesNoRoute(t *testing.T) {
	srv, cfg := serving(t)
	srv.Register(telling{})
	tickets, err := NewTickets(srv.Instance(), cfg.Exists)
	if err != nil {
		t.Fatal(err)
	}
	srv.tickets.Store(tickets)
	web := httptest.NewServer(srv.handler("password"))
	defer web.Close()
	key := cfg.Getenv(serverconfig.APIKeyVariable)
	call := func(peer Peer) (int, string) {
		t.Helper()
		text, err := tickets.Mint("default", "uid:1000", PurposeInteractive, ScopeHost, false, peer)
		if err != nil {
			t.Fatal(err)
		}
		request, err := http.NewRequest(http.MethodGet, web.URL+"/v1/thing", nil)
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set(TicketHeader, text)
		request.Header.Set("Authorization", "Bearer "+key)
		// A ticket authenticates its connection, so each request dials a connection of its own.
		response, err := (&http.Client{Transport: &http.Transport{DisableKeepAlives: true}}).Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		body, _ := io.ReadAll(response.Body)
		return response.StatusCode, string(body)
	}
	if status, body := call(Peer{Subject: "uid:1000", PID: 99, Agent: true}); status != http.StatusForbidden || code(t, body) != "agent_process" {
		t.Errorf("an agent ticket with the API key = %d %q, want 403 agent_process", status, body)
	}
	if status, body := call(Peer{Subject: "uid:1000", PID: 77, Seated: true}); status != http.StatusOK || body != "for default" {
		t.Errorf("a ticket of a program at a terminal with the API key = %d %q, want 200 'for default'", status, body)
	}
}
